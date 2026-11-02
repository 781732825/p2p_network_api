<script setup lang="ts">
import { ref } from 'vue'
import DarkToggle from './DarkToggle.vue'

defineProps<{
  title: string
  subtitle?: string
  nav: { to: string; label: string; icon: string }[]
  wsState?: string
}>()
const emit = defineEmits<{ (e: 'logout'): void }>()

// 移动端侧栏抽屉：桌面端常驻，窄屏点击遮罩关闭
const open = ref(false)
</script>

<template>
  <div class="min-h-full">
    <!-- 顶栏 -->
    <header class="sticky top-0 z-30 border-b border-slate-200 bg-white/90 backdrop-blur dark:border-slate-800 dark:bg-slate-900/90">
      <div class="flex h-14 items-center gap-3 px-3 sm:px-5">
        <button class="btn-ghost !px-2 lg:hidden" @click="open = !open">☰</button>
        <div class="min-w-0 flex-1">
          <div class="truncate text-sm font-semibold">{{ title }}</div>
          <div v-if="subtitle" class="truncate text-xs text-slate-500">{{ subtitle }}</div>
        </div>
        <span
          v-if="wsState"
          class="hidden items-center gap-1 text-xs text-slate-400 sm:flex"
          :title="wsState === 'open' ? '实时推送已连接' : '实时推送未连接，使用轮询'"
        >
          <span class="dot" :class="wsState === 'open' ? 'bg-emerald-500' : 'bg-slate-400'" />
          {{ wsState === 'open' ? '实时' : '轮询' }}
        </span>
        <DarkToggle />
        <button class="btn-ghost" @click="emit('logout')">退出</button>
      </div>
    </header>

    <div class="mx-auto flex max-w-[1600px]">
      <!-- 侧栏：桌面常驻 -->
      <aside class="hidden w-52 shrink-0 border-r border-slate-200 p-3 lg:block dark:border-slate-800">
        <nav class="space-y-1">
          <RouterLink
            v-for="n in nav"
            :key="n.to"
            :to="n.to"
            class="flex items-center gap-2 rounded-lg px-3 py-2 text-sm text-slate-600 hover:bg-slate-100 dark:text-slate-300 dark:hover:bg-slate-800"
            active-class="!bg-brand-50 !text-brand-700 dark:!bg-brand-950 dark:!text-brand-300"
          >
            <span>{{ n.icon }}</span><span>{{ n.label }}</span>
          </RouterLink>
        </nav>
      </aside>

      <!-- 移动端抽屉 -->
      <div v-if="open" class="fixed inset-0 z-40 lg:hidden">
        <div class="absolute inset-0 bg-black/40" @click="open = false" />
        <aside class="absolute left-0 top-0 h-full w-56 bg-white p-3 shadow-xl dark:bg-slate-900">
          <nav class="space-y-1">
            <RouterLink
              v-for="n in nav"
              :key="n.to"
              :to="n.to"
              class="flex items-center gap-2 rounded-lg px-3 py-2 text-sm"
              active-class="!bg-brand-50 !text-brand-700 dark:!bg-brand-950 dark:!text-brand-300"
              @click="open = false"
            >
              <span>{{ n.icon }}</span><span>{{ n.label }}</span>
            </RouterLink>
          </nav>
        </aside>
      </div>

      <main class="min-w-0 flex-1 p-3 sm:p-5">
        <slot />
      </main>
    </div>
  </div>
</template>
