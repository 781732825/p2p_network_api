<script setup lang="ts">
import { onBeforeUnmount, ref } from 'vue'
import { useRouter } from 'vue-router'
import AppShell from '../../components/AppShell.vue'
import { clearToken, getGroupName, post } from '../../lib/api'
import { connectWS, type WsHandle, type WsState } from '../../lib/ws'
import { groupSnapshot } from '../../lib/store'

const router = useRouter()
const wsState = ref<WsState>('idle')
let ws: WsHandle | null = null

// 群组通道只推送本群组数据，作用域由票据继承，前端无法越权
ws = connectWS({
  role: 'group',
  onSnapshot: (d) => (groupSnapshot.value = d),
  onState: (s) => (wsState.value = s),
})

onBeforeUnmount(() => ws?.close())

const nav = [
  { to: '/group/overview', label: '概览', icon: '📊' },
  { to: '/group/security', label: '安全', icon: '🔐' },
]

async function logout() {
  ws?.close()
  try {
    await post('group', '/api/group/logout')
  } catch {
    // 刻意静默，不是疏漏：登出是**用户明确的离开意图**，
    // 服务端吊销失败（网络断/服务器已停）也必须清本地凭据并跳走。
    // 在这里弹提示只会让用户卡在已登录界面，反而更不安全。
    // 服务端会话有 TTL 兜底，且 token 已从 localStorage 移除。
  }
  clearToken('group')
  router.replace('/login')
}
</script>

<template>
  <AppShell
    :title="`群组「${getGroupName()}」`"
    subtitle="群组管理员"
    :nav="nav"
    :ws-state="wsState"
    @logout="logout"
  >
    <RouterView />
  </AppShell>
</template>
