<script setup lang="ts">
import { computed, ref } from 'vue'
import StatCard from '../../components/StatCard.vue'
import { ok, post, fmtBytes, bitmapBits, type SwarmFile, type SwarmPeer, ApiError } from '../../lib/api'
import { usePolling } from '../../lib/usePolling'
import { usePagedFilter } from '../../components/usePagedFilter'

const { data: files, error, reload } = usePolling<SwarmFile[]>(
  async () => {
    const j = await ok<{ files: SwarmFile[] }>('system', '/api/swarm/files')
    return j.files ?? []
  },
  5000,
)

const items = computed(() => files.value ?? [])
const groups = computed(() => [...new Set(items.value.map((f) => f.group).filter(Boolean))])
const groupFilter = ref('')

const visible = computed(() => {
  const base = groupFilter.value ? items.value.filter((f) => f.group === groupFilter.value) : items.value
  return base
})

const { kw, page, pages, filtered, paged, setKeyword } = usePagedFilter<SwarmFile>(
  visible,
  (f, k) =>
    (f.manifest.name ?? '').toLowerCase().includes(k) ||
    (f.manifest.sha256 ?? '').toLowerCase().includes(k) ||
    (f.group ?? '').toLowerCase().includes(k),
  20,
)

const expanded = ref<Record<string, boolean>>({})
const msg = ref('')

function name(f: SwarmFile): string {
  if (f.manifest.name) return f.manifest.name
  const u = f.manifest.url ?? ''
  const i = Math.max(u.lastIndexOf('/'), u.lastIndexOf('\\'))
  return i >= 0 ? u.slice(i + 1) : f.file_key.slice(0, 16)
}

function pct(p: SwarmPeer, total: number): number {
  if (!total) return 0
  return Math.min(100, Math.round((bitmapBits(p.bitmap) / total) * 100))
}

async function del(f: SwarmFile) {
  if (!confirm(`删除「${name(f)}」的登记？删除后下载者将回退到 HTTP 源。\n（只删服务器登记，不影响任何节点磁盘上的文件）`)) return
  try {
    await post('system', '/api/swarm/delete', { file_key: f.file_key })
    await reload()
  } catch (e) {
    msg.value = e instanceof ApiError ? e.message : '删除失败'
    window.setTimeout(() => (msg.value = ''), 4000)
  }
}

const totalSize = computed(() => items.value.reduce((s, f) => s + f.manifest.size, 0))

/** 清空全部 swarm 登记（POST /api/swarm/clear）。 */
async function clearAll() {
  if (items.value.length === 0) return
  const count = items.value.length
  const okToClear = confirm(
    `清空全部 ${count} 条 swarm 登记？\n\n` +
      '这是「全部群组」的一次性操作，无法撤销。清空后所有下载者都会回退到 HTTP 源。\n' +
      '（只删服务器登记，不影响任何节点磁盘上的文件）',
  )
  if (!okToClear) return
  try {
    await post('system', '/api/swarm/clear')
    await reload()
    msg.value = '已清空全部登记'
    window.setTimeout(() => (msg.value = ''), 3000)
  } catch (e) {
    msg.value = e instanceof ApiError ? e.message : '清空失败'
    window.setTimeout(() => (msg.value = ''), 4000)
  }
}
const totalPeers = computed(() => items.value.reduce((s, f) => s + f.peers.length, 0))
</script>

<template>
  <div class="space-y-4">
    <div class="grid grid-cols-2 gap-3 lg:grid-cols-4">
      <StatCard label="共享文件" :value="items.length" />
      <StatCard label="总大小" :value="fmtBytes(totalSize)" tone="brand" />
      <StatCard label="做种条目" :value="totalPeers" />
      <StatCard label="群组数" :value="groups.length" />
    </div>

    <div v-if="msg" class="rounded-lg bg-red-50 px-3 py-2 text-sm text-red-600 dark:bg-red-950/40 dark:text-red-400">{{ msg }}</div>
    <div v-if="error" class="rounded-lg bg-red-50 px-3 py-2 text-sm text-red-600 dark:bg-red-950/40 dark:text-red-400">{{ error }}</div>

    <div class="card">
      <div class="flex flex-wrap items-center gap-2 border-b border-slate-200 p-3 dark:border-slate-800">
        <input
          :value="kw"
          class="input max-w-xs"
          placeholder="搜索 文件名 / SHA256 / 群组…"
          @input="setKeyword(($event.target as HTMLInputElement).value)"
        />
        <select v-model="groupFilter" class="input max-w-[10rem]">
          <option value="">全部群组</option>
          <option v-for="g in groups" :key="g" :value="g">{{ g }}</option>
        </select>
        <button class="btn-ghost" @click="reload">刷新</button>
        <button
          v-if="items.length > 0"
          class="btn-danger !px-2 !py-1 !text-xs"
          title="清空全部群组的 swarm 登记（不影响磁盘文件）"
          @click="clearAll"
        >
          清空全部
        </button>
        <span class="ml-auto text-xs text-slate-400">共 {{ filtered.length }} 个</span>
      </div>

      <div class="divide-y divide-slate-100 dark:divide-slate-800">
        <div v-for="f in paged" :key="f.file_key" class="p-3">
          <div class="flex flex-wrap items-start justify-between gap-2">
            <div class="flex min-w-0 items-center gap-2">
              <span class="badge shrink-0 bg-brand-100 text-brand-700 dark:bg-brand-900/50 dark:text-brand-300">
                {{ f.group || '未分组' }}
              </span>
              <span class="min-w-0 truncate text-sm font-medium" :title="f.manifest.url">{{ name(f) }}</span>
            </div>
            <div class="flex shrink-0 items-center gap-1">
              <span class="badge bg-slate-100 text-slate-600 dark:bg-slate-800 dark:text-slate-300">
                {{ f.peers.length }} 节点
              </span>
              <button class="btn-ghost !px-2 !py-1 !text-xs" @click="expanded[f.file_key] = !expanded[f.file_key]">
                {{ expanded[f.file_key] ? '收起' : '文件块' }}
              </button>
              <button class="btn-danger !px-2 !py-1 !text-xs" @click="del(f)">删除</button>
            </div>
          </div>

          <div class="mt-1.5 grid grid-cols-2 gap-x-4 gap-y-0.5 text-xs text-slate-500 sm:grid-cols-4">
            <div>大小 {{ fmtBytes(f.manifest.size) }}</div>
            <div>{{ f.total_chunks }} 块 × {{ fmtBytes(f.manifest.chunk_size) }}</div>
            <div>↑ {{ fmtBytes(f.total_uploaded) }}</div>
            <div>↓ {{ fmtBytes(f.total_downloaded) }}</div>
          </div>
          <div class="mt-1 truncate font-mono text-[11px] text-slate-400" :title="f.manifest.sha256">
            SHA256 {{ f.manifest.sha256 || f.file_key }}
          </div>

          <!-- 块级视图：每个 peer 的可用块与来源地址 -->
          <div v-if="expanded[f.file_key]" class="mt-2 space-y-1.5">
            <div
              v-for="p in f.peers"
              :key="p.node_id"
              class="rounded-lg bg-slate-50 p-2 dark:bg-slate-800/60"
            >
              <div class="flex items-center gap-2">
                <span class="badge shrink-0 bg-slate-200 font-mono text-[11px] text-slate-700 dark:bg-slate-700 dark:text-slate-300">
                  {{ p.node_id }}
                </span>
                <span class="min-w-0 flex-1 truncate font-mono text-[11px] text-slate-400" :title="p.addr">
                  {{ p.addr || '-' }}
                </span>
                <span class="shrink-0 text-[11px] text-slate-500">
                  {{ Math.round((bitmapBits(p.bitmap) / (f.total_chunks || 1)) * 100) }}%
                </span>
              </div>
              <div class="mt-1 h-1.5 overflow-hidden rounded-full bg-slate-200 dark:bg-slate-700">
                <div
                  class="h-full rounded-full transition-all"
                  :class="pct(p, f.total_chunks) >= 100 ? 'bg-emerald-500' : 'bg-amber-500'"
                  :style="{ width: pct(p, f.total_chunks) + '%' }"
                />
              </div>
              <div class="mt-1 flex flex-wrap gap-x-3 text-[11px] text-slate-400">
                <span>{{ p.chunk_count }}/{{ f.total_chunks }} 块</span>
                <span>↑ {{ fmtBytes(p.uploaded) }}</span>
                <span>↓ {{ fmtBytes(p.downloaded) }}</span>
                <span v-if="p.p2p_chunks !== undefined">P2P {{ p.p2p_chunks }} / HTTP {{ p.http_chunks }}</span>
              </div>
            </div>
            <p v-if="!f.peers.length" class="text-xs text-slate-400">暂无做种节点</p>
          </div>
        </div>
      </div>

      <p v-if="!paged.length" class="py-10 text-center text-sm text-slate-400">暂无共享文件</p>

      <div v-if="pages > 1" class="flex items-center justify-center gap-2 border-t border-slate-200 p-3 dark:border-slate-800">
        <button class="btn-ghost !py-1" :disabled="page <= 1" @click="page--">上一页</button>
        <span class="text-xs text-slate-500">{{ page }} / {{ pages }}</span>
        <button class="btn-ghost !py-1" :disabled="page >= pages" @click="page++">下一页</button>
      </div>
    </div>

    <p class="text-xs text-slate-400">
      「删除」只移除服务器上的登记，让其他节点不再被告知该源；不会触碰任何节点磁盘上的文件。
    </p>
  </div>
</template>
