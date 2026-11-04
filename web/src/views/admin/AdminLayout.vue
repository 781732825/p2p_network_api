<script setup lang="ts">
import { onBeforeUnmount, ref } from 'vue'
import { useRouter } from 'vue-router'
import AppShell from '../../components/AppShell.vue'
import { clearToken, post } from '../../lib/api'
import { connectWS, type WsHandle, type WsState } from '../../lib/ws'
import { adminSnapshot } from '../../lib/store'

const router = useRouter()
const wsState = ref<WsState>('idle')
let ws: WsHandle | null = null

// WS 是加速通道：连不上就静默降级到轮询，不打扰用户
ws = connectWS({
  role: 'system',
  onSnapshot: (d) => adminSnapshot.value = d,
  onState: (s) => (wsState.value = s),
})

onBeforeUnmount(() => ws?.close())

const nav = [
  { to: '/admin/overview', label: '总览', icon: '📊' },
  { to: '/admin/groups', label: '群组', icon: '👥' },
  { to: '/admin/devices', label: '设备', icon: '📡' },
  { to: '/admin/files', label: '共享文件', icon: '📁' },
  { to: '/admin/events', label: '事件日志', icon: '📋' },
  { to: '/admin/metrics', label: '性能指标', icon: '📈' },
  { to: '/admin/p2p', label: 'P2P 统计', icon: '🔗' },
  { to: '/admin/config', label: '配置', icon: '⚙️' },
]

async function logout() {
  ws?.close()
  // 必须先吊销服务端会话：只清本地 token 会让它在服务端继续有效直到过期，
  // 共享电脑上退出后历史记录里的 token 仍可操作。失败也要清本地。
  try {
    await post('system', '/api/logout')
  } catch {
    // 刻意静默，不是疏漏：登出是**用户明确的离开意图**，
    // 服务端吊销失败（网络断/服务器已停）也必须清本地凭据并跳走。
    // 在这里弹提示只会让用户卡在已登录界面，反而更不安全。
    // 服务端会话有 24h TTL 兜底，且 token 已从 localStorage 移除。
  }
  clearToken('system')
  router.replace('/login')
}
</script>

<template>
  <AppShell title="P2P 管理台" subtitle="系统管理员" :nav="nav" :ws-state="wsState" @logout="logout">
    <RouterView />
  </AppShell>
</template>
