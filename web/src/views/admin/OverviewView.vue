<script setup lang="ts">
import { computed, defineAsyncComponent, watch } from 'vue'
import StatCard from '../../components/StatCard.vue'
// 异步加载：总览页的图表是次要信息（数字卡片才是主体）。
// 让 echarts 延迟到首个图表渲染时才加载，登录后首屏更快。
const Chart = defineAsyncComponent(() => import('../../components/Chart.vue'))
import { ok, fmtBytes, type Overview, type AdminGroupsResp } from '../../lib/api'
import { usePolling } from '../../lib/usePolling'
import { adminSnapshot } from '../../lib/store'

const { data: ov, error } = usePolling<Overview>(() => ok('system', '/api/overview'), 5000)
const { data: groups, error: groupsErr } = usePolling<AdminGroupsResp>(() => ok('system', '/api/admin/groups'), 5000)
const errorMsg = computed(() => error.value || groupsErr.value)

// WS 快照**只能驱动 total/online**：admin 频道的 overview 是 HTTP 的子集
// （没有 mem_mb / goroutines / upload_next_reset 等），设备列表也是精简版
// （无 addr / key / nat / uploaded）。因此这里用"定点打补丁"而不是整块替换：
// 整块替换会让没上报的字段变 undefined，页面上静默归零。
// 必选字段齐全时才应用（否则保留轮询值）。
watch(
  adminSnapshot,
  (snap) => {
    const s = snap?.overview
    if (!s || typeof s.total !== 'number' || typeof s.online !== 'number') return
    if (!ov.value) return
    ov.value = { ...ov.value, total: s.total, online: s.online, uptime: s.uptime ?? ov.value.uptime }
  },
  { deep: true },
)

const storage = computed(() => groups.value?.storage)
const groupList = computed(() => groups.value?.groups ?? [])

// 存储占用条形图：按文件大小排序取前 8，避免图例过长
const sizeOption = computed(() => {
  const top = [...groupList.value].sort((a, b) => b.files_size - a.files_size).slice(0, 8)
  return {
    grid: { left: 8, right: 16, top: 24, bottom: 8, containLabel: true },
    tooltip: { trigger: 'axis', axisPointer: { type: 'shadow' } },
    xAxis: { type: 'value', axisLabel: { formatter: (v: number) => fmtBytes(v) } },
    yAxis: { type: 'category', data: top.map((g) => g.name) },
    series: [{
      type: 'bar',
      data: top.map((g) => g.files_size),
      itemStyle: { borderRadius: [0, 4, 4, 0] },
    }],
  }
})

// 群组节点分布：在线 vs 离线堆叠
const nodeOption = computed(() => {
  const top = [...groupList.value].sort((a, b) => b.nodes - a.nodes).slice(0, 8)
  return {
    grid: { left: 8, right: 16, top: 32, bottom: 8, containLabel: true },
    tooltip: { trigger: 'axis' },
    legend: { top: 0, textStyle: { fontSize: 11 } },
    xAxis: { type: 'category', data: top.map((g) => g.name), axisLabel: { interval: 0, rotate: 30, fontSize: 10 } },
    yAxis: { type: 'value' },
    series: [
      { name: '在线', type: 'bar', stack: 'n', data: top.map((g) => g.online), itemStyle: { color: '#10b981' } },
      { name: '离线', type: 'bar', stack: 'n', data: top.map((g) => Math.max(0, g.nodes - g.online)), itemStyle: { color: '#cbd5e1' } },
    ],
  }
})

const wsLive = computed(() => (adminSnapshot.value ? '实时推送中' : '轮询（30s 内到达即切实时）'))

// fmtUptime 把秒数渲染成人读形式。
// 服务器同时给 uptime 与 uptime_sec，这里用前者（数值相同但语义更明确）。
function fmtUptime(sec: number | undefined): string {
  if (!sec || sec <= 0) return '-'
  const d = Math.floor(sec / 86400)
  const h = Math.floor((sec % 86400) / 3600)
  const m = Math.floor((sec % 3600) / 60)
  if (d > 0) return `${d} 天 ${h} 小时`
  if (h > 0) return `${h} 小时 ${m} 分`
  return `${m} 分`
}
</script>

<template>
  <div class="space-y-4">
    <div v-if="errorMsg" class="rounded-lg bg-red-50 px-3 py-2 text-sm text-red-600 dark:bg-red-950/40 dark:text-red-400">
      {{ errorMsg }}
    </div>

    <div class="grid grid-cols-2 gap-3 lg:grid-cols-4">
      <StatCard label="在线设备" :value="ov?.online ?? 0" tone="green" :hint="wsLive" />
      <StatCard label="设备总数" :value="ov?.total ?? 0" />
      <StatCard label="群组数" :value="storage?.groups_total ?? 0" :hint="`${storage?.groups_disabled ?? 0} 个已禁用`" />
      <StatCard label="共享文件" :value="storage?.files ?? 0" tone="brand" />
    </div>

    <div class="grid grid-cols-2 gap-3 lg:grid-cols-4">
      <StatCard label="文件总大小" :value="fmtBytes(storage?.files_size)" />
      <StatCard label="P2P 上传" :value="fmtBytes(storage?.p2p_upload)" tone="green" />
      <StatCard label="P2P 下载" :value="fmtBytes(storage?.p2p_download)" />
      <StatCard label="登记设备" :value="storage?.nodes ?? 0" />
    </div>

    <!-- 运行时长与上传清零周期：服务器一直在算这两个值，
         但此前前端从不渲染（upload_next_reset 是 README 明确承诺要显示的）。 -->
    <div class="grid grid-cols-2 gap-3 lg:grid-cols-4">
      <StatCard label="运行时长" :value="fmtUptime(ov?.uptime)" :hint="ov?.go_version" />
      <StatCard label="版本" :value="ov?.version || 'dev'" :hint="`proto=${ov?.proto ?? '?'} 最低=${ov?.min_proto ?? 0}`" />
      <StatCard label="上传清零周期" :value="`${ov?.upload_reset_days ?? 0} 天`" :hint="ov?.upload_next_reset" />
      <StatCard label="内存占用" :value="`${ov?.mem_mb ?? 0} MB`" :hint="`堆 ${ov?.heap_mb ?? 0} MB`" />
      <StatCard label="协程数" :value="ov?.goroutines ?? 0" />
    </div>

    <div v-if="groups?.memory_mode" class="rounded-lg bg-amber-50 px-3 py-2 text-sm text-amber-700 dark:bg-amber-950/40 dark:text-amber-400">
      ⚠️ 群组存储运行在内存模式：服务器重启后群组与管理员凭据会全部丢失。
    </div>

    <div class="grid gap-4 lg:grid-cols-2">
      <div class="card card-pad">
        <h3 class="mb-2 text-sm font-semibold">各群组存储占用</h3>
        <Chart v-if="groupList.length" :option="sizeOption" />
        <p v-else class="py-8 text-center text-sm text-slate-400">暂无群组</p>
      </div>
      <div class="card card-pad">
        <h3 class="mb-2 text-sm font-semibold">各群组节点分布</h3>
        <Chart v-if="groupList.length" :option="nodeOption" />
        <p v-else class="py-8 text-center text-sm text-slate-400">暂无群组</p>
      </div>
    </div>
  </div>
</template>
