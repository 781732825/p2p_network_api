import { defineConfig } from 'vite'
import vue from '@vitejs/plugin-vue'

// 产物直接落到 Go 的 embed 目录：`go build` 不依赖 Node。
// 构建产物**提交进仓库**，CI 校验"源码与产物是否同步"。
export default defineConfig({
  plugins: [vue()],
  build: {
    outDir: '../pkg/server/web/dist',
    emptyOutDir: true,
    chunkSizeWarningLimit: 4096,
    rollupOptions: {
      output: {
        manualChunks: {
          // echarts 单独分包：首屏只需表格时可延后加载
          echarts: ['echarts/core', 'echarts/charts', 'echarts/components', 'echarts/renderers'],
        },
      },
    },
  },
})
