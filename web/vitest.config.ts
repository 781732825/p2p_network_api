import { defineConfig } from 'vitest/config'
import vue from '@vitejs/plugin-vue'

// 单独一份 vitest 配置：vite.config.ts 里的 build.outDir 会直接写进
// pkg/server/web/dist，测试时不该触发产物构建，所以不复用。
export default defineConfig({
  plugins: [vue()],
  test: {
    environment: 'happy-dom',
    include: ['test/**/*.test.ts'],
    // 组件测试不追求覆盖率数字，只锁行为；纯逻辑测试在 api.test.ts/ws.test.ts
    globals: false,
  },
})
