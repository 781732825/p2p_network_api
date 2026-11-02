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
    /* 网络异常也要退出 */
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
