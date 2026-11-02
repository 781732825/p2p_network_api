<script setup lang="ts">
import { computed, ref } from 'vue'
import StatCard from '../../components/StatCard.vue'
import { ok, post, fmtBytes, fmtAgo, fmtTime, type GroupNode, type GroupFile, type GroupOverview, ApiError } from '../../lib/api'
import { usePolling } from '../../lib/usePolling'
import { usePagedFilter } from '../../components/usePagedFilter'
import { groupSnapshot } from '../../lib/store'

const { data: ov, error, reload } = usePolling<GroupOverview>(
  () => ok('group', '/api/group/overview'),
  5000,
  groupSnapshot,
  // 快照与 /api/group/overview 同名同类型（服务端有 TestWSGroupSnapshotFieldTypesMatchHTTP 守住）
  (snap) => (snap?.group ? (snap as GroupOverview) : null),
)

const { data: nodes } = usePolling<GroupNode[]>(
  async () => {
    const j = await ok<{ nodes: GroupNode[] }>('group', '/api/group/nodes')
    return j.nodes ?? []
  },
  5000,
  groupSnapshot,
  // 明细在 node_list（`nodes` 是计数，不能当列表用）
  (snap) => (Array.isArray(snap?.node_list) ? (snap.node_list as GroupNode[]) : null),
)

const { data: files, reload: reloadFiles } = usePolling<GroupFile[]>(
  async () => {
    const j = await ok<{ files: GroupFile[] }>('group', '/api/group/files')
    return j.files ?? []
  },
  5000,
  groupSnapshot,
  (snap) => (Array.isArray(snap?.file_list) ? (snap.file_list as GroupFile[]) : null),
)

const nodeItems = computed(() => nodes.value ?? [])
const fileItems = computed(() => files.value ?? [])

const { kw: nodeKw, page: nodePage, pages: nodePages, paged: nodePaged, setKeyword: setNodeKw } =
  usePagedFilter<GroupNode>(
    nodeItems,
    (n, k) => String(n.id).includes(k) || (n.name ?? '').toLowerCase().includes(k),
  )

const { kw: fileKw, page: filePage, pages: filePages, paged: filePaged, setKeyword: setFileKw } =
  usePagedFilter<GroupFile>(
    fileItems,
    (f, k) => (f.name ?? '').toLowerCase().includes(k) || (f.file_key ?? '').toLowerCase().includes(k),
  )

const msg = ref('')
const groupName = computed(() => ov.value?.group ?? groupSnapshot.value?.group ?? '')

// 删除文件登记：只删 tracker 记录，不动任何节点磁盘
async function delFile(f: GroupFile) {
  if (!confirm(`删除「${f.name || f.file_key.slice(0, 16)}」的共享登记？\n下载者此后将无法通过 P2P 找到该文件。`)) return
  try {
    await post('group', '/api/group/file/delete', { file_key: f.file_key })
    await reloadFiles()
  } catch (e) {
    msg.value = e instanceof ApiError ? e.message : '删除失败'
    window.setTimeout(() => (msg.value = ''), 4000)
  }
}

const tab = ref<'nodes' | 'files'>('nodes')
</script>

<template>
  <div class="space-y-4">
    <div v-if="msg" class="rounded-lg bg-red-50 px-3 py-2 text-sm text-red-600 dark:bg-red-950/40 dark:text-red-400">{{ msg }}</div>
    <div v-if="error" class="rounded-lg bg-red-50 px-3 py-2 text-sm text-red-600 dark:bg-red-950/40 dark:text-red-400">{{ error }}</div>

    <!-- 群组元信息：服务器一直在返回，此前页面完全不展示。
         群组管理员看不到"我管的是哪个群组、谁建的、备注是什么"，
         也没法确认 files_chunks 这个决定存储成本的关键指标。 -->
    <div class="card card-pad">
      <div class="flex flex-wrap items-baseline gap-x-4 gap-y-1 text-sm">
        <span class="text-base font-semibold">{{ ov?.group ?? '-' }}</span>
        <span v-if="ov?.note" class="text-slate-500">{{ ov.note }}</span>
        <span v-else class="text-xs text-slate-400">（无备注）</span>
      </div>
      <p class="mt-1 text-xs text-slate-400">
        创建于 {{ ov?.created_at ? fmtTime(ov.created_at) : '-' }}
        <span v-if="ov?.created_by"> · 创建者 {{ ov.created_by }}</span>
      </p>
    </div>

    <div class="grid grid-cols-2 gap-3 lg:grid-cols-4">
      <StatCard label="群组节点" :value="ov?.nodes ?? 0" :hint="`${ov?.online ?? 0} 在线`" />
      <StatCard label="共享文件" :value="ov?.files ?? 0" tone="brand" />
      <StatCard label="文件总大小" :value="fmtBytes(ov?.files_bytes)" />
      <StatCard label="P2P 上传" :value="fmtBytes(ov?.p2p_upload)" tone="green" />
    </div>

    <div class="grid grid-cols-2 gap-3 lg:grid-cols-4">
      <StatCard label="P2P 下载" :value="fmtBytes(ov?.p2p_download)" />
      <!-- chunks 是存储成本的真实指标：每个块都要存 32 字节哈希 -->
      <StatCard label="总块数" :value="ov?.files_chunks ?? 0" hint="每块 32 字节哈希开销" />
    </div>

    <div class="card">
      <div class="flex gap-1 border-b border-slate-200 p-2 dark:border-slate-800">
        <button
          class="rounded-lg px-3 py-1.5 text-sm font-medium transition"
          :class="tab === 'nodes' ? 'bg-brand-50 text-brand-700 dark:bg-brand-950 dark:text-brand-300' : 'text-slate-500 hover:bg-slate-100 dark:hover:bg-slate-800'"
          @click="tab = 'nodes'"
        >
          节点 ({{ nodeItems.length }})
        </button>
        <button
          class="rounded-lg px-3 py-1.5 text-sm font-medium transition"
          :class="tab === 'files' ? 'bg-brand-50 text-brand-700 dark:bg-brand-950 dark:text-brand-300' : 'text-slate-500 hover:bg-slate-100 dark:hover:bg-slate-800'"
          @click="tab = 'files'"
        >
          文件 ({{ fileItems.length }})
        </button>
        <button class="btn-ghost ml-auto" @click="reload(); reloadFiles()">刷新</button>
      </div>

      <!-- 节点 -->
      <div v-show="tab === 'nodes'">
        <div class="border-b border-slate-200 p-3 dark:border-slate-800">
          <input
            :value="nodeKw"
            class="input max-w-xs"
            placeholder="搜索 ID / 名称…"
            @input="setNodeKw(($event.target as HTMLInputElement).value)"
          />
        </div>

        <div class="hidden overflow-x-auto md:block">
          <table class="tbl">
            <thead><tr><th>ID</th><th>名称</th><th>状态</th><th>最近活动</th><th>本群组上传</th><th>地址</th></tr></thead>
            <tbody>
              <tr v-for="n in nodePaged" :key="n.id">
                <td class="font-mono font-medium">{{ n.id }}</td>
                <td>{{ n.name || '未命名' }}</td>
                <td>
                  <span class="dot mr-1" :class="n.online ? 'bg-emerald-500' : 'bg-slate-400'" />
                  {{ n.online ? '在线' : '离线' }}
                </td>
                <td class="text-xs text-slate-500" :title="fmtTime(n.last_seen_ts)">{{ fmtAgo(n.last_seen) }}</td>
                <td class="tabular-nums">{{ fmtBytes(n.uploaded) }}</td>
                <td class="font-mono text-xs text-slate-500">{{ n.addr || '-' }}</td>
              </tr>
            </tbody>
          </table>
        </div>

        <div class="divide-y divide-slate-100 md:hidden dark:divide-slate-800">
          <div v-for="n in nodePaged" :key="n.id" class="flex items-center justify-between p-3">
            <div class="min-w-0">
              <div class="truncate text-sm font-medium">{{ n.name || '未命名' }}</div>
              <div class="font-mono text-xs text-slate-400">{{ n.id }}</div>
            </div>
            <div class="shrink-0 text-right">
              <div class="text-xs" :class="n.online ? 'text-emerald-600' : 'text-slate-400'">{{ n.online ? '在线' : '离线' }}</div>
              <div class="text-xs text-slate-500">{{ fmtBytes(n.uploaded) }}</div>
              <div class="text-[11px] text-slate-400">{{ fmtAgo(n.last_seen) }}</div>
            </div>
          </div>
        </div>

        <p v-if="!nodePaged.length" class="py-10 text-center text-sm text-slate-400">该群组暂无节点</p>
        <div v-if="nodePages > 1" class="flex items-center justify-center gap-2 border-t border-slate-200 p-3 dark:border-slate-800">
          <button class="btn-ghost !py-1" :disabled="nodePage <= 1" @click="nodePage--">上一页</button>
          <span class="text-xs text-slate-500">{{ nodePage }} / {{ nodePages }}</span>
          <button class="btn-ghost !py-1" :disabled="nodePage >= nodePages" @click="nodePage++">下一页</button>
        </div>
      </div>

      <!-- 文件 -->
      <div v-show="tab === 'files'">
        <div class="border-b border-slate-200 p-3 dark:border-slate-800">
          <input
            :value="fileKw"
            class="input max-w-xs"
            placeholder="搜索 文件名 / SHA256…"
            @input="setFileKw(($event.target as HTMLInputElement).value)"
          />
        </div>

        <div class="divide-y divide-slate-100 dark:divide-slate-800">
          <div v-for="f in filePaged" :key="f.file_key" class="p-3">
            <div class="flex flex-wrap items-start justify-between gap-2">
              <div class="min-w-0">
                <div class="truncate text-sm font-medium">{{ f.name || f.file_key.slice(0, 16) }}</div>
                <div class="mt-0.5 flex flex-wrap gap-x-3 text-xs text-slate-500">
                  <span>{{ fmtBytes(f.size) }}</span>
                  <span>{{ f.chunks }} 块</span>
                  <span>{{ f.peers }} 节点</span>
                  <span v-if="f.seeders">完整做种 {{ f.seeders }}</span>
                  <span>↑ {{ fmtBytes(f.uploaded) }}</span>
                  <span :title="fmtTime(f.last_seen_ts)">最近活动 {{ fmtAgo(f.age_sec) }}</span>
                </div>
              </div>
              <button class="btn-danger !px-2 !py-1 !text-xs" @click="delFile(f)">删除登记</button>
            </div>
            <div class="mt-1 truncate font-mono text-[11px] text-slate-400">{{ f.file_key }}</div>
          </div>
        </div>

        <p v-if="!filePaged.length" class="py-10 text-center text-sm text-slate-400">该群组暂无共享文件</p>
        <div v-if="filePages > 1" class="flex items-center justify-center gap-2 border-t border-slate-200 p-3 dark:border-slate-800">
          <button class="btn-ghost !py-1" :disabled="filePage <= 1" @click="filePage--">上一页</button>
          <span class="text-xs text-slate-500">{{ filePage }} / {{ filePages }}</span>
          <button class="btn-ghost !py-1" :disabled="filePage >= filePages" @click="filePage++">下一页</button>
        </div>
      </div>
    </div>

    <p class="text-xs text-slate-400">
      群组「{{ groupName }}」的数据每 5 秒刷新。实时推送可用时自动切换为推模式。
    </p>
  </div>
</template>
