<script setup lang="ts">
import { computed, defineAsyncComponent, ref } from 'vue'
import StatCard from '../../components/StatCard.vue'
// 异步加载：echarts 约 537KB，是首屏 JS 的最大头。
// 静态 import 会把它拉进路由组件的依赖图，即使只打开登录页也要下完。
// 图表只在「性能指标」页可见，延后到真正渲染时才拉。
const Chart = defineAsyncComponent(() => import('../../components/Chart.vue'))
import { ok, fmtBytes, fmtTime } from '../../lib/api'
import { usePolling } from '../../lib/usePolling'

interface Sample {
  time: string
  online: number
  registered: number
  conn_total: number
  swarm_up: number
  swarm_down: number
  mem_mb: number
  goroutines: number
}

interface MetricsResp {
  enabled: boolean
  samples: Sample[]
  conn_total: number
}

const { data, error, reload } = usePolling<MetricsResp>(
  () => ok<MetricsResp>('system', '/api/metrics'),
  10_000,
)

const samples = computed(() => data.value?.samples ?? [])
const latest = computed(() => samples.value[samples.value.length - 1])

// 时间轴：只显示时:分，样本多时更紧凑
const labels = computed(() =>
  samples.value.map((s) => {
    const t = new Date(s.time)
    return `${String(t.getHours()).padStart(2, '0')}:${String(t.getMinutes()).padStart(2, '0')}`
  }),
)

// 量纲差异大：在线数/协程数与字节量分两张图，避免小值被压成直线
const connOption = computed(() => ({
  grid: { left: 8, right: 16, top: 32, bottom: 8, containLabel: true },
  tooltip: { trigger: 'axis' },
  legend: { top: 0, textStyle: { fontSize: 11 } },
  xAxis: { type: 'category', data: shownLabels.value, boundaryGap: false },
  yAxis: { type: 'value' },
  series: [
    { name: '在线设备', type: 'line', smooth: true, showSymbol: false, data: shown.value.map((s) => s.online) },
    { name: '注册设备', type: 'line', smooth: true, showSymbol: false, data: shown.value.map((s) => s.registered) },
    { name: '协程数', type: 'line', smooth: true, showSymbol: false, data: shown.value.map((s) => s.goroutines) },
  ],
}))

const swarmOption = computed(() => ({
  grid: { left: 8, right: 16, top: 32, bottom: 8, containLabel: true },
  tooltip: {
    trigger: 'axis',
    valueFormatter: (v: number) => fmtBytes(v),
  },
  legend: { top: 0, textStyle: { fontSize: 11 } },
  xAxis: { type: 'category', data: shownLabels.value, boundaryGap: false },
  yAxis: {
    type: 'value',
    axisLabel: { formatter: (v: number) => fmtBytes(v) },
  },
  series: [
    { name: 'P2P 上传', type: 'line', smooth: true, showSymbol: false, areaStyle: { opacity: 0.15 }, data: shown.value.map((s) => s.swarm_up) },
    { name: 'P2P 下载', type: 'line', smooth: true, showSymbol: false, areaStyle: { opacity: 0.15 }, data: shown.value.map((s) => s.swarm_down) },
  ],
}))

const memOption = computed(() => ({
  grid: { left: 8, right: 16, top: 24, bottom: 8, containLabel: true },
  tooltip: { trigger: 'axis', valueFormatter: (v: number) => `${v.toFixed(1)} MB` },
  xAxis: { type: 'category', data: shownLabels.value, boundaryGap: false },
  yAxis: { type: 'value', axisLabel: { formatter: (v: number) => `${v} MB` } },
  series: [{
    name: '堆内存',
    type: 'line', smooth: true, showSymbol: false,
    areaStyle: { opacity: 0.2 },
    data: shown.value.map((s) => s.mem_mb),
  }],
}))

const range = ref(60)
const shown = computed(() => {
  const n = range.value
  return samples.value.slice(Math.max(0, samples.value.length - n))
})
const shownLabels = computed(() => labels.value.slice(Math.max(0, labels.value.length - range.value)))
</script>

<template>
  <div class="space-y-4">
    <div v-if="error" class="rounded-lg bg-red-50 px-3 py-2 text-sm text-red-600 dark:bg-red-950/40 dark:text-red-400">{{ error }}</div>

    <div v-if="data && !data.enabled" class="rounded-lg bg-amber-50 px-3 py-2 text-sm text-amber-700 dark:bg-amber-950/40 dark:text-amber-400">
      指标采样未启用。在「配置」中打开 <code>metrics_enabled</code> 后重启服务器。
    </div>

    <div class="grid grid-cols-2 gap-3 lg:grid-cols-4">
      <StatCard label="在线设备" :value="latest?.online ?? 0" tone="green" />
      <StatCard label="注册设备" :value="latest?.registered ?? 0" />
      <StatCard label="累计连接" :value="latest?.conn_total ?? data?.conn_total ?? 0" />
      <StatCard label="样本数" :value="samples.length" :hint="latest ? `最新 ${fmtTime(Date.parse(latest.time) / 1000)}` : ''" />
    </div>

    <div class="card card-pad">
      <div class="mb-2 flex flex-wrap items-center justify-between gap-2">
        <h3 class="text-sm font-semibold">连接与协程</h3>
        <div class="flex gap-1">
          <button
            v-for="n in [30, 60, 144]"
            :key="n"
            class="rounded-lg px-2.5 py-1 text-xs font-medium transition"
            :class="range === n ? 'bg-brand-600 text-white' : 'text-slate-600 hover:bg-slate-100 dark:text-slate-300 dark:hover:bg-slate-800'"
            @click="range = n"
          >
            最近 {{ n }}
          </button>
          <button class="btn-ghost !py-1 !text-xs" @click="reload">刷新</button>
        </div>
      </div>
      <Chart v-if="samples.length" :option="connOption" />
      <p v-else class="py-10 text-center text-sm text-slate-400">暂无采样数据</p>
    </div>

    <div class="grid gap-4 lg:grid-cols-2">
      <div class="card card-pad">
        <h3 class="mb-2 text-sm font-semibold">P2P 流量累计</h3>
        <Chart v-if="samples.length" :option="swarmOption" height="220px" />
        <p v-else class="py-8 text-center text-sm text-slate-400">暂无数据</p>
      </div>
      <div class="card card-pad">
        <h3 class="mb-2 text-sm font-semibold">堆内存</h3>
        <Chart v-if="samples.length" :option="memOption" height="220px" />
        <p v-else class="py-8 text-center text-sm text-slate-400">暂无数据</p>
      </div>
    </div>

    <p class="text-xs text-slate-400">
      采样间隔由 <code>metrics_interval_min</code>（分钟）决定，保留条数由 <code>metrics_max</code> 决定。
      样本存在内存中，重启即清空。
    </p>
  </div>
</template>
