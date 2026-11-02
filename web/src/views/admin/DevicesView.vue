<script setup lang="ts">
import { computed, ref } from 'vue'
import StatCard from '../../components/StatCard.vue'
import { ok, post, fmtBytes, fmtTime, type Device, type Overview, ApiError } from '../../lib/api'
import { usePolling } from '../../lib/usePolling'
import { usePagedFilter } from '../../components/usePagedFilter'

const { data: devices, error, reload } = usePolling<Device[]>(
  async () => {
    const j = await ok<{ devices: Device[] }>('system', '/api/devices')
    return j.devices ?? []
  },
  5000,
)

const items = computed(() => devices.value ?? [])
const { kw, page, pages, filtered, paged, setKeyword } = usePagedFilter<Device>(
  items,
  (d, k) =>
    String(d.id).includes(k) ||
    (d.name ?? '').toLowerCase().includes(k) ||
    (d.addr ?? '').toLowerCase().includes(k),
)

const detail = ref<Device | null>(null)
const msg = ref('')

async function act(d: Device, action: 'kick' | 'unban' | 'delete') {
  if (action === 'delete' && !confirm(`确认删除设备 ${d.id}？`)) return
  try {
    await post('system', `/api/device/${action}`, { id: d.id })
    await reload()
    detail.value = null
  } catch (e) {
    msg.value = e instanceof ApiError ? e.message : '操作失败'
    window.setTimeout(() => (msg.value = ''), 4000)
  }
}

const onlineCount = computed(() => items.value.filter((d) => d.online).length)

// 累计上传清零周期：/api/overview 给的是人读文案，直接展示。
// 这不只是装饰——按贡献发奖励时，运营必须知道下一个结算点是什么时候。
const { data: ov } = usePolling<Overview>(() => ok('system', '/api/overview'), 30_000)
const resetHint = computed(() => {
  const d = ov.value?.upload_reset_days
  if (d === 0) return '累计上传不清零'
  const next = ov.value?.upload_next_reset
  return next ? `下次清零：${next}` : ''
})
</script>

<template>
  <div class="space-y-4">
    <div class="grid grid-cols-2 gap-3 lg:grid-cols-4">
      <StatCard label="设备总数" :value="items.length" />
      <StatCard label="在线" :value="onlineCount" tone="green" />
      <StatCard label="封禁" :value="items.filter((d) => d.banned).length" tone="amber" />
      <StatCard label="当前筛选" :value="filtered.length" />
    </div>

    <p v-if="resetHint" class="text-xs text-slate-500">{{ resetHint }}</p>

    <div v-if="msg" class="rounded-lg bg-red-50 px-3 py-2 text-sm text-red-600 dark:bg-red-950/40 dark:text-red-400">{{ msg }}</div>
    <div v-if="error" class="rounded-lg bg-red-50 px-3 py-2 text-sm text-red-600 dark:bg-red-950/40 dark:text-red-400">{{ error }}</div>

    <div class="card">
      <div class="flex flex-wrap items-center gap-2 border-b border-slate-200 p-3 dark:border-slate-800">
        <input
          :value="kw"
          class="input max-w-xs"
          placeholder="搜索 ID / 名称 / 地址…"
          @input="setKeyword(($event.target as HTMLInputElement).value)"
        />
        <button class="btn-ghost" @click="reload">刷新</button>
        <span class="ml-auto text-xs text-slate-400">共 {{ filtered.length }} 条</span>
      </div>

      <!-- 桌面表格 -->
      <div class="hidden overflow-x-auto md:block">
        <table class="tbl">
          <thead>
            <tr>
              <th>ID</th><th>名称</th><th>状态</th><th>群组</th>
              <th>NAT</th><th>累计上传</th><th>最近</th><th class="text-right">操作</th>
            </tr>
          </thead>
          <tbody>
            <tr
              v-for="d in paged"
              :key="d.id"
              class="cursor-pointer hover:bg-slate-50 dark:hover:bg-slate-800/50"
              @click="detail = d"
            >
              <td class="font-mono font-medium">{{ d.id }}</td>
              <td>{{ d.name || '未命名' }}</td>
              <td>
                <span class="dot mr-1" :class="d.banned ? 'bg-red-500' : d.online ? 'bg-emerald-500' : 'bg-slate-400'" />
                {{ d.banned ? '封禁' : d.online ? '在线' : '离线' }}
              </td>
              <td>
                <span
                  v-for="g in d.groups"
                  :key="g"
                  class="badge mr-1 bg-brand-100 text-brand-700 dark:bg-brand-900/50 dark:text-brand-300"
                >{{ g }}</span>
                <span v-if="!d.groups?.length" class="text-slate-400">-</span>
              </td>
              <td class="text-xs text-slate-500">{{ d.nat || '-' }}</td>
              <td class="tabular-nums">{{ fmtBytes(d.uploaded) }}</td>
              <td class="text-xs text-slate-500">{{ fmtTime(d.last_seen_ts) }}</td>
              <td>
                <div class="flex justify-end gap-1" @click.stop>
                  <button v-if="!d.banned" class="btn-ghost !px-2 !py-1 !text-xs" @click="act(d, 'kick')">下线</button>
                  <button v-else class="btn-ghost !px-2 !py-1 !text-xs" @click="act(d, 'unban')">解封</button>
                  <button class="btn-danger !px-2 !py-1 !text-xs" @click="act(d, 'delete')">删除</button>
                </div>
              </td>
            </tr>
          </tbody>
        </table>
      </div>

      <!-- 移动端卡片 -->
      <div class="divide-y divide-slate-100 md:hidden dark:divide-slate-800">
        <div v-for="d in paged" :key="d.id" class="p-3" @click="detail = d">
          <div class="flex items-center justify-between">
            <span class="font-mono text-sm font-medium">{{ d.id }}</span>
            <span
              class="text-xs"
              :class="d.banned ? 'text-red-500' : d.online ? 'text-emerald-600' : 'text-slate-400'"
            >{{ d.banned ? '封禁' : d.online ? '在线' : '离线' }}</span>
          </div>
          <div class="mt-1 truncate text-sm">{{ d.name || '未命名' }}</div>
          <div class="mt-1 flex flex-wrap gap-1 text-xs text-slate-500">
            <span>{{ fmtBytes(d.uploaded) }}</span><span>·</span><span>{{ fmtTime(d.last_seen_ts) }}</span>
          </div>
        </div>
      </div>

      <p v-if="!paged.length" class="py-10 text-center text-sm text-slate-400">无设备</p>

      <div
        v-if="pages > 1"
        class="flex items-center justify-center gap-2 border-t border-slate-200 p-3 dark:border-slate-800"
      >
        <button class="btn-ghost !py-1" :disabled="page <= 1" @click="page--">上一页</button>
        <span class="text-xs text-slate-500">{{ page }} / {{ pages }}</span>
        <button class="btn-ghost !py-1" :disabled="page >= pages" @click="page++">下一页</button>
      </div>
    </div>

    <!-- 详情抽屉 -->
    <div v-if="detail" class="fixed inset-0 z-40" @click.self="detail = null">
      <div class="absolute inset-0 bg-black/40" />
      <div class="absolute right-0 top-0 h-full w-full max-w-md overflow-y-auto bg-white p-4 shadow-2xl dark:bg-slate-900">
        <div class="mb-3 flex items-start justify-between">
          <h3 class="text-base font-semibold">设备详情</h3>
          <button class="btn-ghost !px-2" @click="detail = null">✕</button>
        </div>
        <dl class="space-y-2 text-sm">
          <div class="flex gap-2"><dt class="w-24 shrink-0 text-slate-500">ID</dt><dd class="font-mono">{{ detail.id }}</dd></div>
          <div class="flex gap-2"><dt class="w-24 shrink-0 text-slate-500">名称</dt><dd>{{ detail.name || '-' }}</dd></div>
          <div class="flex gap-2"><dt class="w-24 shrink-0 text-slate-500">KEY</dt><dd class="min-w-0 break-all font-mono text-xs">{{ detail.key || '-' }}</dd></div>
          <div class="flex gap-2"><dt class="w-24 shrink-0 text-slate-500">UDP</dt><dd class="break-all font-mono text-xs">{{ detail.addr || '-' }}</dd></div>
          <div class="flex gap-2"><dt class="w-24 shrink-0 text-slate-500">TCP</dt><dd class="break-all font-mono text-xs">{{ detail.tcp_pub || '-' }}</dd></div>
          <div class="flex gap-2"><dt class="w-24 shrink-0 text-slate-500">系统</dt><dd>{{ detail.os || '-' }} / {{ detail.arch || '-' }} {{ detail.version }}</dd></div>
          <div class="flex gap-2"><dt class="w-24 shrink-0 text-slate-500">NAT</dt><dd>{{ detail.nat || '-' }}</dd></div>
          <div class="flex gap-2"><dt class="w-24 shrink-0 text-slate-500">累计上传</dt><dd>{{ fmtBytes(detail.uploaded) }}</dd></div>
          <div class="flex gap-2"><dt class="w-24 shrink-0 text-slate-500">最近活动</dt><dd>{{ fmtTime(detail.last_seen_ts) }}</dd></div>
          <div class="flex gap-2">
            <dt class="w-24 shrink-0 text-slate-500">群组</dt>
            <dd>
              <span
                v-for="g in detail.groups"
                :key="g"
                class="badge mr-1 bg-brand-100 text-brand-700 dark:bg-brand-900/50"
              >{{ g }}</span>
              <span v-if="!detail.groups?.length" class="text-slate-400">无</span>
            </dd>
          </div>
        </dl>
      </div>
    </div>
  </div>
</template>
