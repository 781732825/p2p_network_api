import { computed, ref, type Ref } from 'vue'

/** 客户端分页：服务端已返回全量时避免一次渲染上千行。 */
export function usePagedFilter<T>(
  items: Ref<T[]>,
  match: (item: T, kw: string) => boolean,
  pageSize = 30,
) {
  const kw = ref('')
  const page = ref(1)

  const filtered = computed(() => {
    const k = kw.value.trim().toLowerCase()
    if (!k) return items.value
    return items.value.filter((it) => match(it, k))
  })

  const pages = computed(() => Math.max(1, Math.ceil(filtered.value.length / pageSize)))

  const paged = computed(() => {
    const p = Math.min(page.value, pages.value)
    return filtered.value.slice((p - 1) * pageSize, p * pageSize)
  })

  // 关键词变化时回到第一页：否则会停在一个不存在的页码上显示空白
  function setKeyword(v: string) {
    kw.value = v
    page.value = 1
  }

  return { kw, page, pages, filtered, paged, setKeyword }
}
