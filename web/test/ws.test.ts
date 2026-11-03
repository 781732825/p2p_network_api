/**
 * WebSocket 客户端的重连与降级逻辑。
 *
 * 只测**状态机**：这个模块的价值在于"任何失败都安静降级到轮询"，
 * 而它错了的表现是"用户看到报错"或"服务器重启时全员同时重连打死服务"。
 * 这两点都不是肉眼能验证的。
 */
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { connectWS, type WsState } from '../src/lib/ws'
import { setToken } from '../src/lib/api'

type Handler = ((ev: any) => void) | null

class FakeWS {
  static instances: FakeWS[] = []
  url: string
  onopen: Handler = null
  onmessage: Handler = null
  onclose: Handler = null
  onerror: Handler = null
  closed = false

  constructor(url: string) {
    this.url = url
    FakeWS.instances.push(this)
  }

  close() {
    if (this.closed) return
    this.closed = true
    this.onclose?.({})
  }
}

function installStorage() {
  const store = new Map<string, string>()
  Object.defineProperty(globalThis, 'localStorage', {
    configurable: true,
    value: {
      getItem: (k: string) => (store.has(k) ? store.get(k)! : null),
      setItem: (k: string, v: string) => void store.set(k, v),
      removeItem: (k: string) => void store.delete(k),
      clear: () => store.clear(),
      key: (i: number) => Array.from(store.keys())[i] ?? null,
      get length() {
        return store.size
      },
    },
  })
}

/**
 * 环境桩：node 环境没有 window，而 ws.ts 用 window.setTimeout 排重连。
 * 这里让 window 指向 globalThis，让 vitest 的 fake timers 也能接管。
 */
function installWindow() {
  Object.defineProperty(globalThis, 'window', {
    configurable: true,
    value: globalThis,
  })
}

function installLocation(protocol = 'http:', host = 'example.test') {
  Object.defineProperty(globalThis, 'location', {
    configurable: true,
    value: { protocol, host },
  })
}

/** 一次性票据接口的桩；`fail` 为 true 时返回 503（模拟服务端无 WS 支持）。 */
function stubTicket(fail = false, channel: 'admin' | 'group' = 'admin') {
  return vi.fn(async () =>
    fail
      ? new Response('{}', { status: 503 })
      : new Response(JSON.stringify({ ticket: 'tk-1', channel }), { status: 200 }),
  )
}

const flush = () => new Promise((r) => setTimeout(r, 0))

describe('connectWS', () => {
  beforeEach(() => {
    installStorage()
    installWindow()
    installLocation()
    FakeWS.instances = []
    // @ts-expect-error 测试替换全局
    globalThis.WebSocket = FakeWS
  })

  it('无 token 时不发起连接（最终停在 closed）', async () => {
    globalThis.fetch = stubTicket() as any
    const states: WsState[] = []
    connectWS({ role: 'system', onSnapshot: () => {}, onState: (s) => states.push(s) })
    await flush()
    // 状态序列是 connecting → closed：open() 先置 connecting 再检查 token。
    // 这里断言"最终态"和"没真的建连"，不断言中间态（那是实现细节）。
    expect(states[states.length - 1]).toBe('closed')
    expect(FakeWS.instances).toHaveLength(0)
  })

  it('票据接口失败时安静降级，不抛错', async () => {
    setToken('system', 'tok')
    globalThis.fetch = stubTicket(true) as any
    const states: WsState[] = []
    expect(() =>
      connectWS({ role: 'system', onSnapshot: () => {}, onState: (s) => states.push(s) }),
    ).not.toThrow()
    await flush()
    expect(states[states.length - 1]).toBe('closed')
    expect(FakeWS.instances).toHaveLength(0)
  })

  it('http 页面用 ws:，https 页面用 wss:', async () => {
    setToken('system', 'tok')

    globalThis.fetch = stubTicket() as any
    connectWS({ role: 'system', onSnapshot: () => {} })
    await flush()
    expect(FakeWS.instances[0].url.startsWith('ws://example.test')).toBe(true)

    installLocation('https:')
    FakeWS.instances = []
    globalThis.fetch = stubTicket() as any
    connectWS({ role: 'system', onSnapshot: () => {} })
    await flush()
    expect(FakeWS.instances[0].url.startsWith('wss://example.test')).toBe(true)
  })

  it('票据里的 channel 决定路径：admin / group', async () => {
    setToken('system', 'tok')
    globalThis.fetch = stubTicket(false, 'admin') as any
    connectWS({ role: 'system', onSnapshot: () => {} })
    await flush()
    expect(FakeWS.instances[0].url).toContain('/ws/admin')

    FakeWS.instances = []
    setToken('group', 'gtok')
    globalThis.fetch = stubTicket(false, 'group') as any
    connectWS({ role: 'group', onSnapshot: () => {} })
    await flush()
    expect(FakeWS.instances[0].url).toContain('/ws/group')
  })

  it('票据进 URL 且被正确编码（长期 token 不进 URL）', async () => {
    setToken('system', 'long-lived-token')
    globalThis.fetch = vi.fn(async () =>
      new Response(JSON.stringify({ ticket: 'a b&c=d', channel: 'admin' }), { status: 200 }),
    ) as any

    connectWS({ role: 'system', onSnapshot: () => {} })
    await flush()
    const url = FakeWS.instances[0].url
    expect(url).toContain('ticket=a%20b%26c%3Dd')
    expect(url).not.toContain('long-lived-token')
  })

  it('收到 snapshot 帧才回调，其他类型忽略', async () => {
    setToken('system', 'tok')
    globalThis.fetch = stubTicket() as any
    const got: any[] = []
    connectWS({ role: 'system', onSnapshot: (d) => got.push(d) })
    await flush()

    const ws = FakeWS.instances[0]
    ws.onmessage?.({ data: JSON.stringify({ type: 'snapshot', data: { total: 3 } }) })
    ws.onmessage?.({ data: JSON.stringify({ type: 'ping' }) })
    ws.onmessage?.({ data: 'not json' }) // 必须被吞掉而不是抛
    expect(got).toEqual([{ total: 3 }])
  })

  it('断线后按指数退避重连', async () => {
    vi.useFakeTimers()
    try {
      setToken('system', 'tok')
      globalThis.fetch = stubTicket() as any
      const states: WsState[] = []
      connectWS({ role: 'system', onSnapshot: () => {}, onState: (s) => states.push(s) })
      // 票据是 await 的，先让微任务跑完
      await vi.advanceTimersByTimeAsync(0)
      expect(FakeWS.instances).toHaveLength(1)

      // 第 1 次断线 → 退避 1000ms（含 ≤30% 抖动，即 1000~1300）
      FakeWS.instances[0].close()
      await vi.advanceTimersByTimeAsync(1400)
      expect(FakeWS.instances.length).toBe(2)

      // 第 2 次断线 → 退避 2000ms（2000~2600）
      FakeWS.instances[1].close()
      await vi.advanceTimersByTimeAsync(2000)
      expect(FakeWS.instances.length).toBe(2) // 还没到点
      await vi.advanceTimersByTimeAsync(700)
      expect(FakeWS.instances.length).toBe(3)
    } finally {
      vi.useRealTimers()
    }
  })

  it('连接成功后退避计数归零（下次断线仍从 1s 起）', async () => {
    vi.useFakeTimers()
    try {
      setToken('system', 'tok')
      globalThis.fetch = stubTicket() as any
      connectWS({ role: 'system', onSnapshot: () => {} })
      await vi.advanceTimersByTimeAsync(0)

      // 快速连断两次，把 attempt 推高
      FakeWS.instances[0].onclose?.({})
      await vi.advanceTimersByTimeAsync(1400)
      FakeWS.instances[1].onclose?.({})
      await vi.advanceTimersByTimeAsync(2700)
      const beforeOpen = FakeWS.instances.length

      // 现在让它成功 open（attempt 归零）
      FakeWS.instances[beforeOpen - 1].onopen?.({})

      // 再断线：退避应回到 1s 档
      FakeWS.instances[beforeOpen - 1].close()
      await vi.advanceTimersByTimeAsync(1400)
      expect(FakeWS.instances.length).toBe(beforeOpen + 1)
    } finally {
      vi.useRealTimers()
    }
  })

  it('close() 之后不再重连', async () => {
    vi.useFakeTimers()
    try {
      setToken('system', 'tok')
      globalThis.fetch = stubTicket() as any
      const h = connectWS({ role: 'system', onSnapshot: () => {} })
      await vi.advanceTimersByTimeAsync(0)
      expect(FakeWS.instances).toHaveLength(1)

      h.close()
      const n = FakeWS.instances.length
      await vi.advanceTimersByTimeAsync(60_000)
      expect(FakeWS.instances.length).toBe(n)
      expect(h.state()).toBe('closed')
    } finally {
      vi.useRealTimers()
    }
  })

  it('退避有上限（不会无限增长）', async () => {
    vi.useFakeTimers()
    try {
      setToken('system', 'tok')
      globalThis.fetch = stubTicket() as any
      connectWS({ role: 'system', onSnapshot: () => {}, maxBackoff: 3000 })
      await vi.advanceTimersByTimeAsync(0)

      for (let i = 0; i < 6; i++) {
        FakeWS.instances[FakeWS.instances.length - 1].onclose?.({})
        // 上限 3000 + 30% 抖动 = 3900
        await vi.advanceTimersByTimeAsync(4000)
      }
      // 每次都在上限内重连成功发起
      expect(FakeWS.instances.length).toBe(7)
    } finally {
      vi.useRealTimers()
    }
  })
})
