import { computed, reactive, ref } from 'vue'
import type { UsageQueryParams } from '@/types'
import { getPersistedPageSize } from './usePersistedPageSize'

// A keyset anchor belongs to a single applied query and its immediate next page.
// Keep timestamps exactly as received: converting through Date loses microseconds.
type AnchorRow = { id: number; created_at: string }
const instant = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,6}0{0,3})?(?:Z|[+-]\d{2}:\d{2})$/
const pageOnly = new Set(['page', 'after_id', 'after_created_at', 'skip_total', 'exact_total'])
const cohort = (params: UsageQueryParams) => JSON.stringify(Object.entries(params)
  .filter(([key, value]) => !pageOnly.has(key) && value != null)
  .sort(([a], [b]) => a.localeCompare(b)))

export function createUsagePageAnchor() {
  let last: { page: number; cohort: string; id: number; createdAt: string } | undefined
  function reset() { last = undefined }
  function remember(params: UsageQueryParams, rows: AnchorRow[]) {
    reset()
    const row = rows[rows.length - 1]
    if (!row || !Number.isSafeInteger(row.id) || row.id <= 0) return
    if (params.sort_by !== 'id' && (params.sort_by !== 'created_at' || !instant.test(row.created_at))) return
    last = { page: params.page ?? 1, cohort: cohort(params), id: row.id, createdAt: row.created_at }
  }
  function request<T extends UsageQueryParams & { exact_total?: boolean }>(params: T): T {
    if (!last || !params.skip_total || params.exact_total || params.page !== last.page + 1 || cohort(params) !== last.cohort) return params
    return params.sort_by === 'id' ? { ...params, after_id: last.id }
      : { ...params, after_id: last.id, after_created_at: last.createdAt }
  }
  return { request, remember, reset }
}

// The list reads one extra row. The stats request already counts this same cohort.
export function useUsagePagination() {
  const anchor = createUsagePageAnchor()
  const pageTotal = ref(0)
  const statsTotal = ref<number | null>(null)
  const pageCountIsExact = ref(false)
  const pagination = reactive({
    page: 1,
    page_size: getPersistedPageSize(),
    total: computed(() => Math.max(pageTotal.value, statsTotal.value ?? 0)),
  })
  const totalIsLowerBound = computed(() => !pageCountIsExact.value && pageTotal.value > (statsTotal.value ?? 0))
  const resetTotals = ({ preserveAnchor = false } = {}) => {
    if (!preserveAnchor) anchor.reset()
    pageTotal.value = 0
    statsTotal.value = null
    pageCountIsExact.value = false
  }
  const acceptPage = (total: number) => {
    const lookahead = total === pagination.page * pagination.page_size + 1
    // Returning to an earlier page cannot erase a known next page or a proven last page.
    if (!lookahead || total > pageTotal.value) {
      pageTotal.value = total
      pageCountIsExact.value = !lookahead
    }
  }
  return { pagination, statsTotal, totalIsLowerBound, resetTotals, acceptPage, anchor }
}
