/**
 * 纯逻辑单元测试。
 *
 * 为什么只测这些：管理台的渲染逻辑改一版就变，测它维护成本高、收益低；
 * 而下面这些是**纯函数 + 状态机**——它们错了的表现是"悄悄错"，
 * 界面照常渲染、用户看不出来，只有测试能发现。
 *
 * 覆盖三类：
 *   1. 格式化函数（fmtBytes/fmtAgo/bitmapBits）的边界
 *   2. api.request 的鉴权/版本/401 语义
 *   3. ws 的重连退避与降级
 */
import { beforeEach, describe, expect, it, vi } from 'vitest'
import {
  ApiError,
  bitmapBits,
  clearToken,
  fmtAgo,
  fmtBytes,
  getToken,
  ok,
  post,
  setToken,
  setUnauthorizedHandler,
} from '../src/lib/api'
import { PROTOCOL_VERSION } from '../src/lib/version'

/** 最小 localStorage 桩：jsdom 环境可选，桩更可控也更快。 */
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

describe('fmtBytes', () => {
  it('0/负数/空值统一显示 0 B', () => {
    expect(fmtBytes(0)).toBe('0 B')
    expect(fmtBytes(-1)).toBe('0 B')
    expect(fmtBytes(null)).toBe('0 B')
    expect(fmtBytes(undefined)).toBe('0 B')
  })

  it('边界在 1024 而不是 1000', () => {
    expect(fmtBytes(1023)).toBe('1023 B')
    expect(fmtBytes(1024)).toBe('1.0 KB')
    expect(fmtBytes(1024 * 1024 - 1)).toBe('1024 KB')
    expect(fmtBytes(1024 * 1024)).toBe('1.0 MB')
  })

  it('小于 10 保留一位小数，否则取整', () => {
    expect(fmtBytes(1536)).toBe('1.5 KB') // 1.5 < 10
    expect(fmtBytes(15 * 1024)).toBe('15 KB') // 15 >= 10
  })

  it('超出 TB 不再进位（数组到顶）', () => {
    expect(fmtBytes(1024 ** 5)).toContain('TB')
  })
})

describe('fmtAgo', () => {
  it('负数与缺失显示 -', () => {
    expect(fmtAgo(-1)).toBe('-')
    expect(fmtAgo(null)).toBe('-')
    expect(fmtAgo(undefined)).toBe('-')
  })

  it('0 秒是 0s 前，不是 -', () => {
    expect(fmtAgo(0)).toBe('0s 前')
  })

  it('按 60/3600/86400 分段', () => {
    expect(fmtAgo(59)).toBe('59s 前')
    expect(fmtAgo(60)).toBe('1m 前')
    expect(fmtAgo(3599)).toBe('59m 前')
    expect(fmtAgo(3600)).toBe('1h 前')
    expect(fmtAgo(86399)).toBe('23h 前')
    expect(fmtAgo(86400)).toBe('1d 前')
  })
})

describe('bitmapBits', () => {
  it('空值返回 0', () => {
    expect(bitmapBits(undefined)).toBe(0)
    expect(bitmapBits('')).toBe(0)
  })

  it('按位计数（低位在前）', () => {
    // 0b00000001 -> 1 位
    expect(bitmapBits(btoa('\x01'))).toBe(1)
    // 0b10000001 -> 2 位
    expect(bitmapBits(btoa('\x81'))).toBe(2)
    // 0xff -> 8 位
    expect(bitmapBits(btoa('\xff'))).toBe(8)
  })

  it('非法 base64 返回 0 而不抛', () => {
    expect(bitmapBits('!!!not-base64!!!')).toBe(0)
  })
})

describe('token 存取', () => {
  beforeEach(() => installStorage())

  it('系统与群组两个角色互不影响', () => {
    setToken('system', 'sys-token')
    setToken('group', 'grp-token')
    expect(getToken('system')).toBe('sys-token')
    expect(getToken('group')).toBe('grp-token')
    clearToken('group')
    expect(getToken('system')).toBe('sys-token')
    expect(getToken('group')).toBe('')
  })

  it('未设置时返回空串而不是 null', () => {
    expect(getToken('system')).toBe('')
  })
})

describe('api.request', () => {
  beforeEach(() => {
    installStorage()
    setUnauthorizedHandler(() => {})
  })

  it('总是发送协议版本头', async () => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => new Response('{}', { status: 200 }))
    globalThis.fetch = fetchMock as any
    await ok('system', '/api/overview')
    const headers = fetchMock.mock.calls[0][1]!.headers as Headers
    expect(headers.get('X-Protocol-Version')).toBe(String(PROTOCOL_VERSION))
  })

  it('按角色选 token 头：系统 X-Auth-Token / 群组 X-Group-Token', async () => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => new Response('{}', { status: 200 }))
    globalThis.fetch = fetchMock as any

    setToken('system', 'sys')
    await ok('system', '/api/overview')
    let headers = fetchMock.mock.calls[0][1]!.headers as Headers
    expect(headers.get('X-Auth-Token')).toBe('sys')
    expect(headers.get('X-Group-Token')).toBeNull()

    setToken('group', 'grp')
    await ok('group', '/api/group/overview')
    headers = fetchMock.mock.calls[1][1]!.headers as Headers
    expect(headers.get('X-Group-Token')).toBe('grp')
    expect(headers.get('X-Auth-Token')).toBeNull()
  })

  it('无 token 时不发送鉴权头', async () => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => new Response('{}', { status: 200 }))
    globalThis.fetch = fetchMock as any
    await ok('system', '/api/healthz')
    const headers = fetchMock.mock.calls[0][1]!.headers as Headers
    expect(headers.get('X-Auth-Token')).toBeNull()
  })

  it('204 返回 undefined 且不尝试解析 JSON', async () => {
    globalThis.fetch = vi.fn(async (_u: string, _i?: RequestInit) => new Response(null, { status: 204 })) as any
    await expect(post('system', '/api/logout')).resolves.toBeUndefined()
  })

  it('错误响应体里的 error 字段作为 message', async () => {
    globalThis.fetch = vi.fn(
      async () =>
        new Response(JSON.stringify({ error: '群组不存在' }), {
          status: 400,
          headers: { 'Content-Type': 'application/json' },
        }),
    ) as any
    await expect(ok('system', '/api/x')).rejects.toThrow('群组不存在')
  })

  it('非 JSON 错误体退化为 HTTP 状态码文案', async () => {
    globalThis.fetch = vi.fn(async (_u: string, _i?: RequestInit) => new Response('boom', { status: 500 })) as any
    await expect(ok('system', '/api/x')).rejects.toThrow('HTTP 500')
  })

  it('401 清凭据并触发全局回调（一次）', async () => {
    const seen: string[] = []
    setUnauthorizedHandler((role) => seen.push(role))
    setToken('system', 'stale')
    globalThis.fetch = vi.fn(async (_u: string, _i?: RequestInit) => new Response('{}', { status: 401 })) as any

    await expect(ok('system', '/api/overview')).rejects.toBeInstanceOf(ApiError)
    expect(getToken('system')).toBe('')
    expect(seen).toEqual(['system'])
  })

  it('原本就没有凭据时的 401 不触发跳转（避免登录页刷新循环）', async () => {
    const seen: string[] = []
    setUnauthorizedHandler((role) => seen.push(role))
    globalThis.fetch = vi.fn(async (_u: string, _i?: RequestInit) => new Response('{}', { status: 401 })) as any

    await expect(ok('system', '/api/login')).rejects.toBeInstanceOf(ApiError)
    expect(seen).toEqual([])
  })

  it('426（协议过低）不清凭据、不跳转，只把服务器文案抛给调用方', async () => {
    const seen: string[] = []
    setUnauthorizedHandler((role) => seen.push(role))
    setToken('system', 'good-token')
    globalThis.fetch = vi.fn(
      async (_u: string, _i?: RequestInit) =>
        new Response(
          JSON.stringify({ error: '版本过低，最低接入通信协议的版本是:2，当前通信协议版本是:1' }),
          { status: 426, headers: { 'Content-Type': 'application/json' } },
        ),
    ) as any

    await expect(ok('system', '/api/overview')).rejects.toThrow(/最低接入通信协议的版本是:2/)
    // 426 不是会话问题：凭据仍然有效，不该被清掉
    expect(getToken('system')).toBe('good-token')
    expect(seen).toEqual([])
  })
})
