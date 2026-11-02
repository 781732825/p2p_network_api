/**
 * 跨视图共享的快照状态。
 *
 * 用 `ref` 而不是 Pinia：状态量极小（两份快照），引入状态库只会增加抽象。
 */
import { ref } from 'vue'

export const adminSnapshot = ref<any>(null)
export const groupSnapshot = ref<any>(null)
