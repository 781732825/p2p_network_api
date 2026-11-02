<script setup lang="ts">
import { computed, ref } from 'vue'
import { ok, fmtTime } from '../../lib/api'
import { usePolling } from '../../lib/usePolling'

interface EventItem {
  time: string
  kind: string
  text: string
  status?: string
  result?: string
  transport?: string
  actor_id?: number
  actor_name?: string
  actor_addr?: string
  target_id?: number
  target_name?: string
  group?: string
}

const { data, error, reload } = usePolling<EventItem[]>(
  () => ok<EventItem[]>('system', '/api/events'),
  5000,
)

const items = computed(() => (data.value ?? []).slice().reverse()) // 最新在前

const kinds = [
  { v: '', label: '全部' },
  { v: 'register', label: '注册' },
  { v: 'login', label: '登录' },
  { v: 'connect', label: '连接' },
  { v: 'keyfail', label: 'KEY 失败' },
  { v: 'system', label: '系统' },
  { v: 'manage', label: '管理' },
]

const kind = ref('')
const kw = ref('')

const filtered = computed(() => {
  const k = kw.value.trim().toLowerCase()
  return items.value.filter((e) => {
    if (kind.value && e.kind !== kind.value) return false
    if (!k) return true
    return (
      (e.text ?? '').toLowerCase().includes(k) ||
      (e.actor_name ?? '').toLowerCase().includes(k) ||
      (e.actor_addr ?? '').toLowerCase().includes(k) ||
      (e.group ?? '').toLowerCase().includes(k) ||
      String(e.actor_id ?? '').includes(k)
    )
  })
})

const PAGE = 50
const page = ref(1)
const pages = computed(() => Math.max(1, Math.ceil(filtered.value.length / PAGE)))
const paged = computed(() => {
  const p = Math.min(page.value, pages.value)
  return filtered.value.slice((p - 1) * PAGE, p * PAGE)
})

function setKind(v: string) {
  kind.value = v
  page.value = 1
}
function setKw(v: string) {
  kw.value = v
  page.value = 1
}

// 事件类型配色：视觉上能快速区分"正常"与"异常"
const kindTone: Record<string, string> = {
  register: 'bg-brand-100 text-brand-700 dark:bg-brand-900/50 dark:text-brand-300',
  login: 'bg-slate-100 text-slate-600 dark:bg-slate-800 dark:text-slate-300',
  connect: 'bg-emerald-100 text-emerald-700 dark:bg-emerald-900/50 dark:text-emerald-400',
  keyfail: 'bg-red-100 text-red-700 dark:bg-red-900/50 dark:text-red-400',
  system: 'bg-amber-100 text-amber-700 dark:bg-amber-900/50 dark:text-amber-400',
  manage: 'bg-purple-100 text-purple-700 dark:bg-purple-900/50 dark:text-purple-400',
}

const counts = computed(() => {
  const m: Record<string, number> = {}
  for (const e of items.value) m[e.kind] = (m[e.kind] ?? 0) + 1
  return m
})
</script>

<template>
  <div class="space-y-4">
    <div v-if="error" class="rounded-lg bg-red-50 px-3 py-2 text-sm text-red-600 dark:bg-red-950/40 dark:text-red-400">{{ error }}</div>

    <div class="card">
      <div class="flex flex-wrap items-center gap-2 border-b border-slate-200 p-3 dark:border-slate-800">
        <input
          :value="kw"
          class="input max-w-xs"
          placeholder="搜索文本 / 设备名 / 地址 / 群组…"
          @input="setKw(($event.target as HTMLInputElement).value)"
        />
        <button class="btn-ghost" @click="reload">刷新</button>
        <span class="ml-auto text-xs text-slate-400">
          {{ filtered.length }} / {{ items.length }} 条
        </span>
      </div>

      <div class="flex flex-wrap gap-1 border-b border-slate-200 p-2 dark:border-slate-800">
        <button
          v-for="k in kinds"
          :key="k.v"
          class="rounded-lg px-2.5 py-1 text-xs font-medium transition"
          :class="kind === k.v
            ? 'bg-brand-600 text-white'
            : 'text-slate-600 hover:bg-slate-100 dark:text-slate-300 dark:hover:bg-slate-800'"
          @click="setKind(k.v)"
        >
          {{ k.label }}
          <span v-if="k.v && counts[k.v]" class="ml-1 opacity-70">{{ counts[k.v] }}</span>
        </button>
      </div>

      <div class="divide-y divide-slate-100 dark:divide-slate-800">
        <div v-for="(e, i) in paged" :key="i" class="p-3">
          <div class="flex flex-wrap items-center gap-2">
            <span class="badge shrink-0" :class="kindTone[e.kind] ?? 'bg-slate-100 text-slate-600 dark:bg-slate-800'">
              {{ e.kind }}
            </span>
            <span class="min-w-0 flex-1 text-sm">{{ e.text }}</span>
            <span class="shrink-0 text-xs text-slate-400">{{ fmtTime(Date.parse(e.time) / 1000) }}</span>
          </div>
          <div class="mt-1 flex flex-wrap gap-x-3 text-[11px] text-slate-400">
            <span v-if="e.actor_name || e.actor_id">
              发起 {{ e.actor_name || '-' }}<span v-if="e.actor_id"> ({{ e.actor_id }})</span>
            </span>
            <span v-if="e.actor_addr" class="font-mono">{{ e.actor_addr }}</span>
            <span v-if="e.target_name || e.target_id">
              目标 {{ e.target_name || '-' }}<span v-if="e.target_id"> ({{ e.target_id }})</span>
            </span>
            <span v-if="e.group">群组 {{ e.group }}</span>
            <span v-if="e.transport">传输 {{ e.transport }}</span>
            <span v-if="e.result">结果 {{ e.result }}</span>
          </div>
        </div>
      </div>

      <p v-if="!paged.length" class="py-10 text-center text-sm text-slate-400">暂无事件</p>

      <div v-if="pages > 1" class="flex items-center justify-center gap-2 border-t border-slate-200 p-3 dark:border-slate-800">
        <button class="btn-ghost !py-1" :disabled="page <= 1" @click="page--">上一页</button>
        <span class="text-xs text-slate-500">{{ page }} / {{ pages }}</span>
        <button class="btn-ghost !py-1" :disabled="page >= pages" @click="page++">下一页</button>
      </div>
    </div>

    <p class="text-xs text-slate-400">
      事件保存在服务器内存中，重启即清空；保留条数由 <code>event_max</code> 配置。
    </p>
  </div>
</template>
