<script setup lang="ts">
import { ref, onMounted } from 'vue'

const dark = ref(false)
onMounted(() => {
  dark.value = document.documentElement.classList.contains('dark')
})
function toggle() {
  dark.value = !dark.value
  document.documentElement.classList.toggle('dark', dark.value)
  localStorage.setItem('p2p_dark', dark.value ? '1' : '0')
}
</script>

<template>
  <button class="btn-ghost !px-2" :title="dark ? '切换亮色' : '切换暗色'" @click="toggle">
    <span v-if="dark">☀️</span><span v-else>🌙</span>
  </button>
</template>
