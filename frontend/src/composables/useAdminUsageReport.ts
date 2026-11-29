import { onScopeDispose, ref, shallowRef, watch } from 'vue'
import { usageReportsAPI, type UsageReport, type UsageReportQuery, type UsageReportResult } from '@/api/admin/usageReports'
import type { AdminUsageQueryParams } from '@/api/admin/usage'

const reportFilters = ['user_id', 'api_key_id', 'account_id', 'group_id', 'platform', 'model', 'request_type',
  'native_compaction_v2', 'billing_type', 'billing_mode', 'upstream_model_mismatch', 'request_id'] as const

export function buildUsageReportQuery(filters: Readonly<AdminUsageQueryParams>, granularity: UsageReportQuery['granularity']): UsageReportQuery {
  const query: UsageReportQuery = {
    start_date: filters.start_date || '', end_date: filters.end_date || '',
    timezone: Intl.DateTimeFormat().resolvedOptions().timeZone, granularity,
  }
  for (const key of reportFilters) {
    const value = filters[key]
    if (value != null && value !== '') Object.assign(query, { [key]: value })
  }
  if (!query.request_type && filters.stream != null) query.stream = filters.stream
  if (filters.as_of) query.as_of = filters.as_of
  return query
}

function refreshKey() {
  if (crypto.randomUUID) return crypto.randomUUID()
  // Self-hosted HTTP origins only expose getRandomValues.
  const bytes = crypto.getRandomValues(new Uint8Array(16))
  bytes[6] = (bytes[6] & 15) | 64
  bytes[8] = (bytes[8] & 63) | 128
  const hex = Array.from(bytes, byte => byte.toString(16).padStart(2, '0')).join('')
  return [hex.slice(0, 8), hex.slice(8, 12), hex.slice(12, 16), hex.slice(16, 20), hex.slice(20)].join('-')
}

export type ReportState = UsageReport['status'] | 'loading' | 'interrupted' | 'expired' | 'paused' | 'invalid'
type Operation = 'create' | 'get' | 'retry'

function completeResult(result?: UsageReportResult): result is UsageReportResult {
  const stats = result?.stats
  return !!stats && [stats.total_requests, stats.total_input_tokens, stats.total_output_tokens, stats.total_cache_tokens,
    stats.total_cache_creation_tokens, stats.total_cache_read_tokens, stats.total_tokens, stats.total_cost,
    stats.total_actual_cost, stats.total_account_cost, stats.average_duration_ms].every(Number.isFinite)
    && [stats.endpoints, stats.upstream_endpoints, stats.endpoint_paths, result.trend, result.groups,
      result.models?.requested, result.models?.upstream, result.models?.mapping].every(Array.isArray)
}

// Keep a separate unfinished job for each applied selection. Neither key nor
// value includes report results. Null/empty filters and a redundant legacy
// stream flag have the same meaning as their omission from the POST body.
function pendingKey(owner: number, query: UsageReportQuery) {
  const values = reportFilters.map(key => query[key] === '' ? null : query[key] ?? null)
  return 'admin-usage-report:' + JSON.stringify([owner, query.start_date, query.end_date, query.timezone,
    query.granularity, ...values, query.request_type ? null : query.stream ?? null])
}

interface PendingReport { id?: string; as_of?: string; refresh_key?: string }

function readPending(key: string): PendingReport | undefined {
  try {
    const saved = JSON.parse(sessionStorage.getItem(key) || 'null')
    if (!saved || typeof saved !== 'object' || Array.isArray(saved)) return
    if (saved.id !== undefined && (typeof saved.id !== 'string' || !saved.id)) return
    if (saved.as_of !== undefined && (typeof saved.as_of !== 'string' || !Number.isFinite(Date.parse(saved.as_of)))) return
    if (saved.refresh_key !== undefined && typeof saved.refresh_key !== 'string') return
    return saved
  } catch { /* Browser storage is optional. */ }
}

export function readPendingReportCutoff(owner: number, query: UsageReportQuery): string | undefined {
  return readPending(pendingKey(owner, query))?.as_of
}

export function useAdminUsageReport(adminID: () => number | undefined) {
  const state = ref<ReportState>('loading')
  const completed = ref(0)
  const total = ref(0)
  const error = ref('')
  const retainedFrom = ref<string>()
  const ready = shallowRef<{ result: UsageReportResult; start: string; end: string; granularity: UsageReportQuery['granularity'] }>()
  let query: UsageReportQuery | undefined
  let id: string | undefined
  let controller: AbortController | undefined
  let timer: ReturnType<typeof setTimeout> | undefined
  let storageKey: string | undefined

  function persist(record: PendingReport | null) {
    if (!storageKey) return
    try {
      if (record) sessionStorage.setItem(storageKey, JSON.stringify(record))
      else sessionStorage.removeItem(storageKey)
    } catch { /* Polling also works with browser storage disabled. */ }
  }

  function stop() {
    clearTimeout(timer)
    controller?.abort()
  }
  onScopeDispose(stop)

  function clearActiveReport() {
    stop()
    query = undefined
    id = undefined
    storageKey = undefined
    retainedFrom.value = undefined
    ready.value = undefined
    completed.value = 0
    total.value = 0
    error.value = ''
    state.value = 'paused'
  }

  watch(adminID, clearActiveReport, { flush: 'sync' })

  async function run(operation: Operation) {
    if (!query) return
    stop()
    const request = new AbortController()
    controller = request
    error.value = ''
    try {
      // A reload may interrupt the first POST before an id arrives. Its
      // original cutoff and refresh UUID let the server deduplicate a replay.
      if (operation === 'create') persist({ as_of: query.as_of, refresh_key: query.refresh_key })
      const response = operation === 'create'
        ? await usageReportsAPI.create(query, request.signal)
        : await usageReportsAPI[operation](id!, request.signal)
      if (request.signal.aborted) return
      if (id && response.id && response.id !== id) {
        state.value = 'invalid'
        return
      }
      id = response.id || id
      if (id) persist({ id, as_of: query.as_of })
      if (!Number.isSafeInteger(response.completed) || !Number.isSafeInteger(response.total) ||
          response.completed < 0 || response.total < response.completed) {
        state.value = 'invalid'
        return
      }
      completed.value = response.completed
      total.value = response.total
      // A progress response may omit this optional metadata for the same job.
      if (response.retained_from && Number.isFinite(Date.parse(response.retained_from))) {
        retainedFrom.value = response.retained_from
      }
      if (response.status === 'ready') {
        const { start, end, result } = response
        if (completed.value !== total.value || !start?.includes('T') || !end?.includes('T') || !(Date.parse(end) >= Date.parse(start)) || !completeResult(result)) {
          state.value = 'invalid'
          return
        }
        ready.value = { result, start, end, granularity: query.granularity }
        state.value = 'ready'
        id = undefined
        persist(null)
        return
      }
      if (response.status === 'failed') {
        state.value = 'failed'
        error.value = response.error || ''
      } else if (id && (response.status === 'pending' || response.status === 'running')) {
        state.value = response.status
        timer = setTimeout(() => void run('get'), 1000)
      } else {
        state.value = 'invalid'
      }
    } catch (cause) {
      if (request.signal.aborted) return
      const problem = cause as { status?: number; reason?: string; code?: string; message?: string } | null
      if (operation === 'create' && problem?.status === 400) persist(null)
      if (operation !== 'create' && (problem?.reason === 'USAGE_REPORT_NOT_FOUND' || problem?.code === 'USAGE_REPORT_NOT_FOUND')) {
        id = undefined
        persist(null)
        state.value = 'expired'
        retainedFrom.value = undefined
      } else {
        state.value = 'interrupted'
        error.value = problem?.message || ''
      }
    }
  }

  function start(input: UsageReportQuery, mode: 'apply' | 'restore' | 'refresh' = 'apply') {
    clearActiveReport()
    const user = adminID()
    if (user == null) return
    state.value = 'loading'
    query = mode === 'refresh' ? { ...input, refresh_key: refreshKey() } : { ...input }
    storageKey = pendingKey(user, input)
    if (mode !== 'refresh') {
      const saved = readPending(storageKey)
      if (saved && saved.as_of === input.as_of) {
        id = saved.id
        if (saved.refresh_key) query.refresh_key = saved.refresh_key
      }
    }
    return run(id ? 'get' : 'create')
  }

  function resume() {
    if (!query) return
    const operation = !id ? 'create' : state.value === 'failed' ? 'retry' : 'get'
    state.value = 'loading'
    return run(operation)
  }

  function pause() {
    stop()
    state.value = 'paused'
  }

  return { state, completed, total, error, retainedFrom, ready, start, resume, pause }
}
