/**
 * WebSocket 客户端。
 *
 * 设计原则：**WS 是可选加速，不是主路径**。
 * 任何失败（票据签发失败、握手失败、断线）都必须安静降级到轮询，
 * 用户不应因为 WS 不可用而看到报错。
 */

import { getToken, type Role } from './api'

export type WsState = 'idle' | 'connecting' | 'open' | 'closed'

export interface WsHandle {
  close(): void
  state: () => WsState
}

interface Options {
  role: Role
  onSnapshot: (data: any) => void
  onState?: (s: WsState) => void
  /** 重连退避上限（毫秒） */
  maxBackoff?: number
}

export function connectWS(opts: Options): WsHandle {
  const { role, onSnapshot, onState, maxBackoff = 30_000 } = opts
  let ws: WebSocket | null = null
  let closed = false
  let attempt = 0
  let timer: number | undefined
  let state: WsState = 'idle'

  const setState = (s: WsState) => {
    state = s
    onState?.(s)
  }

  const scheduleReconnect = () => {
    if (closed) return
    // 指数退避 + 抖动：避免服务器重启时全体客户端同时冲击
    const base = Math.min(maxBackoff, 1000 * 2 ** attempt)
    const jitter = Math.random() * 0.3 * base
    attempt++
    timer = window.setTimeout(open, base + jitter)
  }

  const open = async () => {
    if (closed) return
    setState('connecting')

    const token = getToken(role)
    if (!token) {
      setState('closed')
      return
    }

    // 1) 换一次性票据（长期 token 不进 URL）
    let ticket = ''
    let channel = 'admin'
    try {
      const res = await fetch('/api/ws-ticket', {
        method: 'POST',
        headers: role === 'system' ? { 'X-Auth-Token': token } : { 'X-Group-Token': token },
      })
      if (!res.ok) throw new Error(String(res.status))
      const j = await res.json()
      ticket = j.ticket
      channel = j.channel
    } catch {
      // 票据拿不到：服务端可能没有 WS 支持，直接放弃 WS，走轮询
      setState('closed')
      return
    }

    // 2) 协议自适应：https → wss，http → ws
    const proto = location.protocol === 'https:' ? 'wss:' : 'ws:'
    const path = channel === 'group' ? '/ws/group' : '/ws/admin'
    const url = `${proto}//${location.host}${path}?ticket=${encodeURIComponent(ticket)}`

    try {
      ws = new WebSocket(url)
    } catch {
      setState('closed')
      scheduleReconnect()
      return
    }

    ws.onopen = () => {
      attempt = 0
      setState('open')
    }
    ws.onmessage = (ev) => {
      try {
        const msg = JSON.parse(ev.data)
        if (msg?.type === 'snapshot') onSnapshot(msg.data)
      } catch {
        /* 非 JSON 帧忽略：服务端只发 JSON，出现即协议异常 */
      }
    }
    ws.onclose = () => {
      ws = null
      if (closed) {
        setState('closed')
        return
      }
      setState('closed')
      scheduleReconnect()
    }
    ws.onerror = () => {
      // onerror 之后必然触发 onclose，重连逻辑统一放那里
      ws?.close()
    }
  }

  open()

  return {
    close() {
      closed = true
      if (timer) window.clearTimeout(timer)
      ws?.close()
      ws = null
      setState('closed')
    },
    state: () => state,
  }
}
