import { computed, reactive, ref } from 'vue'
import type { UsageLog, UsageQueryParams } from '@/types'
import { createUsagePageAnchor } from './useUsagePagination'

// Fast lists signal a lookahead row as total > page * page_size. Only the
// current batch can end the export; a report total may describe older data.
export async function* readUsageExportPages<Q extends UsageQueryParams, R extends Pick<UsageLog, 'id' | 'created_at'>>(
  query: Q, list: (params: Q) => Promise<{ items: R[]; total: number }>,
) {
  const anchor = createUsagePageAnchor()
  const pageSize = query.page_size ?? 100
  for (let page = 1; ; page++) {
    const params = anchor.request({ ...query, page, page_size: pageSize, skip_total: true, exact_total: false })
    const { items, total } = await list(params)
    const hasMore = items.length === pageSize && (!Number.isFinite(total) || total > page * pageSize)
    if (hasMore) anchor.remember(params, items)
    yield { items, hasMore }
    if (!hasMore) return
  }
}

export function useUsageExportProgress() {
  const current = ref(0)
  const total = ref<number | null>(null)
  const progress = computed(() => total.value ? Math.min(100, Math.round(current.value * 100 / total.value)) : 0)
  function start(knownTotal: number | null | undefined) {
    current.value = 0
    total.value = knownTotal != null && Number.isSafeInteger(knownTotal) && knownTotal >= 0 ? knownTotal : null
  }
  function add(count: number, hasMore: boolean) {
    current.value += count
    if (total.value != null && (hasMore ? current.value >= total.value : current.value !== total.value)) {
      total.value = null
    }
  }
  return reactive({ current, total, progress, start, add })
}
