<script setup lang="ts">
/**
 * P2P 统计页（F-39）。
 *
 * 为什么单独一页而不是塞进「性能指标」：那里的图是**服务器自身**的
 * 内存/协程/请求耗时；这里是**打洞与块来源的成功率**——排查"为什么
 * 我的下载走了 HTTP 而不是 P2P"时，看的就是这一页。
 *
 * 数据来自 `/api/p2p-stats`（GET，需系统管理员）。字段既有嵌套的
 * `udp/tcp/session/fallback`（带 success_rate），也有扁平的同名计数
 * ——服务端同时给两套是为了兼容早期消费者，这里统一用嵌套的。
 */
import { computed } from 'vue'
import StatCard from '../../components/StatCard.vue'
import { defineAsyncComponent } from 'vue'
const Chart = defineAsyncComponent(() => import('../../components/Chart.vue'))
import { ok, fmtBytes, type P2PStats } from '../../lib/api'
import { usePolling } from '../../lib/usePolling'

const { data: st, error, reload } = usePolling<P2PStats>(
  () => ok<P2PStats>('system', '/api/p2p-stats'),
  5000,
)

const udp = computed(() => st.value?.udp)
const tcp = computed(() => st.value?.tcp)
const session = computed(() => st.value?.session)
const fallback = computed(() => st.value?.fallback)

/** 成功率饼图：失败与超时分开显示（超时通常是对端不在线，值得区分）。 */
const rateOption = computed(() => {
  const u = udp.value
  if (!u || u.attempts === 0) return null
  const other = Math.max(0, u.attempts - u.success - u.failure - u.timeout)
  return {
    tooltip: { trigger: 'item' },
    legend: { bottom: 0, textStyle: { fontSize: 11 } },
    series: [{
      type: 'pie',
      radius: ['45%', '70%'],
      center: ['50%', '45%'],
      label: { show: false },
      data: [
        { name: '成功', value: u.success, itemStyle: { color: '#10b981' } },
        { name: '失败', value: u.failure, itemStyle: { color: '#ef4444' } },
        { name: '超时', value: u.timeout, itemStyle: { color: '#f59e0b' } },
        ...(other > 0 ? [{ name: '未归类', value: other, itemStyle: { color: '#94a3b8' } }] : []),
      ].filter((d) => d.value > 0),
    }],
  }
})

/** 块来源：P2P 拉到的块 vs 回退 HTTP 拉到的块。 */
const sourceOption = computed(() => {
  const p2p = st.value?.p2p_chunks ?? 0
  const http = st.value?.http_chunks ?? 0
  if (p2p + http === 0) return null
  return {
    tooltip: { trigger: 'item' },
    legend: { bottom: 0, textStyle: { fontSize: 11 } },
    series: [{
      type: 'pie',
      radius: ['45%', '70%'],
      center: ['50%', '45%'],
      label: { show: false },
      data: [
        { name: 'P2P', value: p2p, itemStyle: { color: '#6366f1' } },
        { name: 'HTTP 兜底', value: http, itemStyle: { color: '#94a3b8' } },
      ].filter((d) => d.value > 0),
    }],
  }
})

const p2pShare = computed(() => {
  const p2p = st.value?.p2p_chunks ?? 0
  const http = st.value?.http_chunks ?? 0
  const all = p2p + http
  return all === 0 ? '-' : `${Math.round((p2p / all) * 100)}%`
})

function rate(r: { success_rate: number } | undefined): string {
  return r ? `${r.success_rate.toFixed(1)}%` : '-'
}
</script>

<template>
  <div class="space-y-4">
    <div v-if="error" class="rounded-lg bg-red-50 px-3 py-2 text-sm text-red-600 dark:bg-red-950/40 dark:text-red-400">
      {{ error }}
    </div>

    <div class="grid grid-cols-2 gap-3 lg:grid-cols-4">
      <StatCard label="UDP 打洞成功率" :value="rate(udp)" tone="brand" />
      <StatCard label="TCP 直连成功率" :value="rate(tcp)" />
      <StatCard label="会话握手成功率" :value="rate(session)" />
      <StatCard label="P2P 块占比" :value="p2pShare" tone="brand" />
    </div>

    <div class="grid grid-cols-2 gap-3 lg:grid-cols-4">
      <StatCard label="P2P 上传" :value="fmtBytes(st?.p2p_upload_bytes)" />
      <StatCard label="P2P 下载" :value="fmtBytes(st?.p2p_download_bytes)" />
      <StatCard label="活跃文件" :value="st?.active_files ?? 0" />
      <StatCard label="活跃做种节点" :value="st?.active_peers ?? 0" />
    </div>

    <div class="grid gap-3 lg:grid-cols-2">
      <div class="card p-3">
        <div class="mb-2 flex items-center justify-between">
          <h3 class="text-sm font-medium">UDP 打洞结果</h3>
          <button class="btn-ghost !px-2 !py-1 !text-xs" @click="reload">刷新</button>
        </div>
        <div v-if="rateOption" class="h-56"><Chart :option="rateOption" /></div>
        <p v-else class="py-8 text-center text-xs text-slate-400">
          还没有打洞尝试（客户端连过一次对端后才有数据）
        </p>
      </div>

      <div class="card p-3">
        <div class="mb-2 flex items-center justify-between">
          <h3 class="text-sm font-medium">块来源</h3>
          <span class="text-xs text-slate-400">
            P2P {{ st?.p2p_chunks ?? 0 }} / HTTP {{ st?.http_chunks ?? 0 }}
          </span>
        </div>
        <div v-if="sourceOption" class="h-56"><Chart :option="sourceOption" /></div>
        <p v-else class="py-8 text-center text-xs text-slate-400">还没有块下载记录</p>
      </div>
    </div>

    <div class="card overflow-x-auto">
      <table class="w-full text-sm">
        <thead class="border-b border-slate-200 text-left text-xs text-slate-500 dark:border-slate-800">
          <tr>
            <th class="p-2">阶段</th>
            <th class="p-2">尝试</th>
            <th class="p-2">成功</th>
            <th class="p-2">失败</th>
            <th class="p-2">超时</th>
            <th class="p-2">成功率</th>
          </tr>
        </thead>
        <tbody class="divide-y divide-slate-100 dark:divide-slate-800">
          <tr v-for="row in [
            { name: 'UDP 打洞', c: udp },
            { name: 'TCP 直连', c: tcp },
            { name: '会话握手', c: session },
            { name: 'HTTP 兜底', c: fallback },
          ]" :key="row.name">
            <td class="p-2">{{ row.name }}</td>
            <td class="p-2 tabular-nums">{{ row.c?.attempts ?? 0 }}</td>
            <td class="p-2 tabular-nums text-emerald-600 dark:text-emerald-400">{{ row.c?.success ?? 0 }}</td>
            <td class="p-2 tabular-nums text-red-600 dark:text-red-400">{{ row.c?.failure ?? 0 }}</td>
            <td class="p-2 tabular-nums text-amber-600 dark:text-amber-400">{{ row.c?.timeout ?? 0 }}</td>
            <td class="p-2 tabular-nums">{{ rate(row.c) }}</td>
          </tr>
        </tbody>
      </table>
      <p class="border-t border-slate-100 p-2 text-xs text-slate-400 dark:border-slate-800">
        「超时」通常是对端不在线或 NAT 太严；成功率长期偏低时先看
        <RouterLink to="/admin/devices" class="text-brand-600 hover:underline">设备页</RouterLink>
        的 NAT 类型分布。数据自服务器启动起累计，重启清零。
      </p>
    </div>
  </div>
</template>
