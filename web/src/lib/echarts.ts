/**
 * ECharts 按需引入。
 *
 * 只注册用到的图表与组件：全量 echarts 约 1MB，按需后主包大幅缩小，
 * 这对移动端首屏很关键。
 */
import * as echarts from 'echarts/core'
import { LineChart, BarChart, PieChart } from 'echarts/charts'
import {
  GridComponent,
  TooltipComponent,
  LegendComponent,
  TitleComponent,
  DatasetComponent,
} from 'echarts/components'
import { CanvasRenderer } from 'echarts/renderers'

echarts.use([
  LineChart, BarChart, PieChart,
  GridComponent, TooltipComponent, LegendComponent, TitleComponent, DatasetComponent,
  CanvasRenderer,
])

export default echarts
export type { EChartsOption } from 'echarts'
