/**
 * 轮询 + WS 混合数据源。
 *
 * 原则：**WS 有数据时用 WS，没有就用轮询**。
 * 这样在 WS 可用的环境里延迟低，在 WS 被阻断的环境里也能正常工作，
 * 不必让每个视图自己判断。
 */
import { onBeforeUnmount, onMounted, ref, watch, type Ref } from 'vue'

export function usePolling<T>(
  fetcher: () => Promise<T>,
  intervalMs = 5000,
  snapshot?: Ref<any>,
  mapSnapshot?: (snap: any) => T | null,
): { data: Ref<T | null>; error: Ref<string>; loading: Ref<boolean>; reload: () => Promise<void> } {
  const data = ref<T | null>(null) as Ref<T | null>
  const error = ref('')
  const loading = ref(false)
  let timer: number | undefined
  let stopped = false

  const reload = async () => {
    if (stopped) return
    loading.value = true
    try {
      data.value = await fetcher()
      error.value = ''
    } catch (e: any) {
      // 401 已由 api 层清理凭据，这里只提示
      error.value = e?.message ?? '请求失败'
    } finally {
      loading.value = false
    }
  }

  // WS 快照到达时优先采用（轮询仍保留，作为兜底与最终一致）
  if (snapshot && mapSnapshot) {
    watch(
      snapshot,
      (snap) => {
        const mapped = snap ? mapSnapshot(snap) : null
        if (mapped) data.value = mapped
      },
      { deep: true },
    )
  }

  onMounted(() => {
    reload()
    timer = window.setInterval(reload, intervalMs)
  })
  onBeforeUnmount(() => {
    stopped = true
    if (timer) window.clearInterval(timer)
  })

  return { data, error, loading, reload }
}
