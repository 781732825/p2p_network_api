<script setup lang="ts">
import { onMounted, ref } from 'vue'

// 暗色模式：跟随系统，用户可覆盖。存 localStorage 避免闪烁。
const dark = ref(false)

onMounted(() => {
  const saved = localStorage.getItem('p2p_dark')
  dark.value = saved ? saved === '1' : window.matchMedia('(prefers-color-scheme: dark)').matches
  apply()
})

function apply() {
  document.documentElement.classList.toggle('dark', dark.value)
  localStorage.setItem('p2p_dark', dark.value ? '1' : '0')
}

function toggleDark() {
  dark.value = !dark.value
  apply()
}

// 供子组件通过 provide 使用；用简单事件也行，这里直接暴露到 window 太脏，
// 改由各布局自己维护一份简单状态。
defineExpose({ toggleDark })
</script>

<template>
  <RouterView />
</template>
