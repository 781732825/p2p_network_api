/**
 * HTTP 客户端。
 *
 * 关键约束：**同一套代码必须同时跑在 http 与 https 下**。
 * 因此所有请求都用相对路径（`/api/...`），从不硬编码协议或主机；
 * WebSocket 的协议由 `location.protocol` 推导（`https:` → `wss:`）。
 */

import { PROTOCOL_VERSION } from './version'

export type Role = 'system' | 'group'

const TOKEN_KEY = 'p2p_token'
const GROUP_TOKEN_KEY = 'p2p_group_token'
const GROUP_NAME_KEY = 'p2p_group_name'

export function getToken(role: Role): string {
  return (role === 'system' ? localStorage.getItem(TOKEN_KEY) : localStorage.getItem(GROUP_TOKEN_KEY)) ?? ''
}

export function setToken(role: Role, token: string) {
  if (role === 'system') localStorage.setItem(TOKEN_KEY, token)
  else localStorage.setItem(GROUP_TOKEN_KEY, token)
}

export function clearToken(role: Role) {
  if (role === 'system') {
    localStorage.removeItem(TOKEN_KEY)
    localStorage.removeItem('p2p_group_name')
  } else {
    localStorage.removeItem(GROUP_TOKEN_KEY)
    localStorage.removeItem(GROUP_NAME_KEY)
  }
}

/**
 * 会话失效时的全局回调。
 *
 * 为什么需要它：401 清凭据后如果没人跳转，用户会停在一个只显示空表格的页面上，
 * 不知道发生了什么——尤其是 24h 后会话过期、或者密码被别的管理员重置（
 * 后者会 RevokeScope 踢掉全部会话）。
 *
 * 用回调而不在这里直接 router.push：api 层不应该依赖路由（ws.ts 也用它，
 * 且单元测试里没有路由）。
 */
let onUnauthorized: ((role: Role) => void) | null = null

export function setUnauthorizedHandler(fn: (role: Role) => void) {
  onUnauthorized = fn
}

export function getGroupName(): string {
  return localStorage.getItem(GROUP_NAME_KEY) ?? ''
}

export function setGroupName(name: string) {
  localStorage.setItem(GROUP_NAME_KEY, name)
}

export class ApiError extends Error {
  constructor(public status: number, message: string) {
    super(message)
  }
}

async function request<T>(role: Role, path: string, init: RequestInit = {}): Promise<T> {
  const headers = new Headers(init.headers)
  headers.set('Content-Type', 'application/json')
  // 协议版本：服务器据此判定 min_api_version 门槛（拒时返回 426）。
  // 缺失会被视为 0，因此这里总是发送。
  headers.set('X-Protocol-Version', String(PROTOCOL_VERSION))
  const token = getToken(role)
  if (token) headers.set(role === 'system' ? 'X-Auth-Token' : 'X-Group-Token', token)

  const res = await fetch(path, { ...init, headers })
  if (!res.ok) {
    let msg = `HTTP ${res.status}`
    try {
      const j = await res.json()
      if (j?.error) msg = j.error
    } catch {
      /* 响应体非 JSON：保留状态码文案 */
    }
    // 401 一律清凭据：避免前端拿着已失效 token 反复请求
    if (res.status === 401) {
      const alreadyLoggedOut = !getToken(role)
      clearToken(role)
      // 只在"原本有凭据"时跳转：登录页本身也会发请求（密码错误也是 401），
      // 那种情况跳转会变成刷新循环。
      if (!alreadyLoggedOut) onUnauthorized?.(role)
    }
    throw new ApiError(res.status, msg)
  }
  if (res.status === 204) return undefined as T
  return (await res.json()) as T
}

export const ok = <T,>(role: Role, path: string) => request<T>(role, path)
export const post = <T,>(role: Role, path: string, body?: unknown) =>
  request<T>(role, path, { method: 'POST', body: JSON.stringify(body ?? {}) })

// ---------- 类型（与 pkg/server 的 JSON 字段一一对应） ----------

/** 单个阶段的计数（/api/p2p-stats 的 udp/tcp/session/fallback）。 */
export interface P2PStageCounter {
  attempts: number
  success: number
  failure: number
  timeout: number
  /** 百分比（0~100），服务端已算好 */
  success_rate: number
}

/**
 * P2P 统计（`GET /api/p2p-stats`）。
 *
 * 服务端同时给"嵌套阶段对象"与"扁平同名计数"两套字段（兼容早期消费者）。
 * 前端只用嵌套的那套；扁平字段保留在类型里以便将来需要时不改接口。
 */
export interface P2PStats {
  started_at?: string
  uptime?: number
  uptime_sec?: number
  run_id?: string
  udp?: P2PStageCounter
  tcp?: P2PStageCounter
  session?: P2PStageCounter
  fallback?: P2PStageCounter
  p2p_upload_bytes?: number
  p2p_download_bytes?: number
  p2p_chunks?: number
  http_chunks?: number
  active_files?: number
  active_peers?: number
  metrics_enabled?: boolean
}

export interface Overview {
  total: number
  online: number
  swarm_files?: number
  uptime?: number
  /** 运行时长（秒），与 uptime 同值、命名更明确 */
  uptime_sec?: number
  /** 运行时信息：服务器一直在返回，此前前端未声明也未渲染 */
  go_version?: string
  mem_mb?: number
  heap_mb?: number
  sys_mb?: number
  goroutines?: number
  port?: number
  web_port?: number
  /** 服务器发行版本（与 buildinfo.Version 同源） */
  version?: string
  /** 服务器协议版本（wire.ProtocolVersion） */
  proto?: number
  /** 当前生效的协议版本门槛（0 = 不校验） */
  min_proto?: number
  /** 累计上传清零周期（天），0 = 不清零 */
  upload_reset_days?: number
  /** 下一次清零的人读文案（与 upload_reset_days 同源） */
  upload_next_reset?: string
}

export interface Device {
  id: number
  name: string
  addr: string
  tcp_pub: string
  key: string
  nat: string
  online: boolean
  banned: boolean
  uploaded: number
  last_seen: string
  last_seen_ts: number
  groups: string[]
  os?: string
  arch?: string
  version?: string
}

export interface SwarmPeer {
  node_id: number
  addr?: string
  bitmap: string
  chunk_count: number
  uploaded: number
  downloaded: number
  p2p_chunks?: number
  http_chunks?: number
}

export interface SwarmFile {
  file_key: string
  group: string
  manifest: {
    name?: string
    url?: string
    size: number
    chunk_size: number
    sha256?: string
  }
  peers: SwarmPeer[]
  total_chunks: number
  total_uploaded: number
  total_downloaded: number
}

export interface AdminGroup {
  name: string
  note: string
  created_at: number
  created_by: string
  disabled: boolean
  nodes: number
  online: number
  files: number
  files_size: number
  p2p_upload: number
  p2p_download: number
}

export interface AdminGroupsResp {
  groups: AdminGroup[]
  total: number
  storage: {
    groups_total: number
    groups_disabled: number
    nodes: number
    online: number
    files: number
    files_size: number
    p2p_upload: number
    p2p_download: number
  }
  memory_mode: boolean
}

export interface GroupNode {
  id: number
  name: string
  online: boolean
  /** 相对秒数（-1 = 从未） */
  last_seen: number
  /** 绝对 Unix 秒（0 = 从未），可排序 */
  last_seen_ts: number
  addr?: string
  uploaded: number
  swarm: boolean
}

export interface GroupFile {
  file_key: string
  name: string
  size: number
  chunks: number
  peers: number
  seeders: number
  url?: string
  uploaded: number
  /** 最近活动的距今秒数 */
  age_sec: number
  /** 最近活动绝对 Unix 秒（0 = 从无 peer） */
  last_seen_ts: number
}

export interface GroupOverview {
  group: string
  note: string
  created_at: number
  created_by: string
  nodes: number
  online: number
  files: number
  files_bytes: number
  files_chunks: number
  p2p_upload: number
  p2p_download: number
  /** 与 files_bytes 同义（兼容字段，新代码用 files_bytes） */
  storage: number
}

// ---------- 工具 ----------

export function fmtBytes(n: number | undefined | null): string {
  if (!n || n < 0) return '0 B'
  const u = ['B', 'KB', 'MB', 'GB', 'TB']
  let i = 0
  let v = n
  while (v >= 1024 && i < u.length - 1) {
    v /= 1024
    i++
  }
  return `${v < 10 && i > 0 ? v.toFixed(1) : Math.round(v)} ${u[i]}`
}

export function fmtTime(sec: number | undefined | null): string {
  if (!sec) return '-'
  const d = new Date(sec * 1000)
  const pad = (x: number) => String(x).padStart(2, '0')
  return `${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`
}

export function fmtAgo(sec: number | undefined | null): string {
  if (sec === undefined || sec === null || sec < 0) return '-'
  if (sec < 60) return `${sec}s 前`
  if (sec < 3600) return `${Math.floor(sec / 60)}m 前`
  if (sec < 86400) return `${Math.floor(sec / 3600)}h 前`
  return `${Math.floor(sec / 86400)}d 前`
}

/** 位图可用块数（服务端传的是 base64 编码的字节串）。 */
export function bitmapBits(b64: string | undefined): number {
  if (!b64) return 0
  let bytes: Uint8Array
  try {
    const bin = atob(b64)
    bytes = new Uint8Array(bin.length)
    for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i)
  } catch {
    return 0
  }
  let n = 0
  for (const b of bytes) for (let i = 0; i < 8; i++) if (b & (1 << i)) n++
  return n
}
