<script setup lang="ts">
import { onBeforeUnmount, onMounted, ref, watch } from 'vue'
import echarts from '../lib/echarts'

// 用宽松类型：ECharts 的 XAXisOption 等联合类型对动态构造的配置过于苛刻，
// 而 setOption 在运行期自行校验。这里牺牲静态检查换取可维护性。
const props = defineProps<{ option: Record<string, any>; height?: string }>()
const el = ref<HTMLDivElement>()
let inst: echarts.ECharts | null = null
let ro: ResizeObserver | null = null

// resize 用 ResizeObserver 而不是 window.onresize：
// 侧栏折叠、移动端旋转都会改变容器宽度但不触发 window resize。
onMounted(() => {
  if (!el.value) return
  inst = echarts.init(el.value)
  inst.setOption(props.option)
  ro = new ResizeObserver(() => inst?.resize())
  ro.observe(el.value)
})

watch(
  () => props.option,
  (o) => inst?.setOption(o, true),
  { deep: true },
)

onBeforeUnmount(() => {
  ro?.disconnect()
  inst?.dispose()
  inst = null
})
</script>

<template>
  <div ref="el" :style="{ height: height ?? '260px', width: '100%' }" />
</template>
