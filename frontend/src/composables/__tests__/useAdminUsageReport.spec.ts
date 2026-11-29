import { effectScope, ref, type EffectScope } from 'vue'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { buildUsageReportQuery, readPendingReportCutoff, useAdminUsageReport } from '../useAdminUsageReport'
import { readyUsageReport } from '@/views/admin/__tests__/fixtures/usageReport'

const http = vi.hoisted(() => ({ get: vi.fn(), post: vi.fn() }))
vi.mock('@/api/client', () => ({ apiClient: http }))

const url = '/admin/usage/reports'
const query = buildUsageReportQuery({
  start_date: '2026-11-01', end_date: '2026-11-15', as_of: '2026-11-15T16:48:00Z',
  api_key_id: 3, account_id: 4, user_id: 9, group_id: 8, model: 'A', platform: 'openai',
  request_type: 'sync', stream: true, billing_type: 0, billing_mode: 'token',
  native_compaction_v2: false, upstream_model_mismatch: false, request_id: 'rid',
  sort_by: 'created_at', page: 2, error_phase: 'upstream',
}, 'day')
const polling = { id: 'job', status: 'running', completed: 1, total: 3, start: query.start_date, end: query.end_date }
const config = { signal: expect.any(AbortSignal) }

describe('admin usage report lifecycle', () => {
  let scope: EffectScope
  function mount(owner: () => number | undefined = () => 1) {
    scope = effectScope()
    return scope.run(() => useAdminUsageReport(owner))!
  }

  beforeEach(() => {
    vi.useFakeTimers()
    vi.resetAllMocks()
    sessionStorage.clear()
  })
  afterEach(() => {
    scope?.stop()
    vi.useRealTimers()
  })

  it('sends only report fields and accepts an inline complete result without polling', async () => {
    const report = mount()
    const response = readyUsageReport(query)
    http.post.mockResolvedValue({ data: response })
    await report.start(query)
    expect(http.post).toHaveBeenCalledWith(url, {
      start_date: '2026-11-01', end_date: '2026-11-15', as_of: query.as_of, granularity: 'day',
      timezone: Intl.DateTimeFormat().resolvedOptions().timeZone, user_id: 9, api_key_id: 3, account_id: 4,
      group_id: 8, model: 'A', platform: 'openai', request_type: 'sync', billing_type: 0,
      billing_mode: 'token', native_compaction_v2: false, upstream_model_mismatch: false, request_id: 'rid',
    }, config)
    expect(report.state.value).toBe('ready')
    expect(report.ready.value).toEqual({ result: response.result, start: response.start, end: response.end, granularity: 'day' })
    await vi.advanceTimersByTimeAsync(5000)
    expect(http.get).not.toHaveBeenCalled()
    expect(buildUsageReportQuery({ stream: false, billing_type: null }, 'hour')).toMatchObject({ stream: false })
  })

  it('recovers via GET after network errors and mixed-version route 404s; retries failed shards only on demand', async () => {
    const report = mount()
    http.post.mockResolvedValueOnce({ data: { ...polling, status: 'pending', completed: 0 } })
    http.get.mockRejectedValueOnce({ status: 0, message: 'offline' })
      .mockRejectedValueOnce({ status: 404, message: 'unknown route' })
      .mockResolvedValueOnce({ data: { ...polling, status: 'failed', error: 'shard read failed' } })
    await report.start(query)
    await vi.advanceTimersByTimeAsync(1000)
    expect(report.state.value).toBe('interrupted')
    expect(report.error.value).toBe('offline')
    await report.resume()
    expect(report.state.value).toBe('interrupted')
    await report.resume()
    expect(report.state.value).toBe('failed')
    expect(report.completed.value).toBe(1)
    expect(report.total.value).toBe(3)
    expect(report.error.value).toBe('shard read failed')
    expect(report.ready.value).toBeUndefined()
    await vi.advanceTimersByTimeAsync(5000)
    expect(http.post).toHaveBeenCalledOnce()
    for (const call of http.get.mock.calls) expect(call).toEqual([url + '/job', config])

    http.post.mockRejectedValueOnce({ status: 0 })
    await report.resume()
    expect(http.post).toHaveBeenLastCalledWith(url + '/job/retry', {}, config)
    http.get.mockResolvedValueOnce({ data: polling }).mockResolvedValueOnce({ data: readyUsageReport(query) })
    await report.resume()
    expect(report.state.value).toBe('running')
    await vi.advanceTimersByTimeAsync(1000)
    expect(report.state.value).toBe('ready')
    expect(http.post).toHaveBeenCalledTimes(2)
    expect(sessionStorage.length).toBe(0)
  })

  it('recreates an expired job only after the server identifies it and the user resumes', async () => {
    const report = mount()
    http.post.mockResolvedValue({ data: polling })
    http.get.mockRejectedValueOnce({ status: 404, reason: 'USAGE_REPORT_NOT_FOUND' })
    await report.start(query)
    await vi.advanceTimersByTimeAsync(1000)
    expect(report.state.value).toBe('expired')
    expect(readPendingReportCutoff(1, query)).toBeUndefined()
    expect(http.post).toHaveBeenCalledOnce()
    await report.resume()
    expect(http.post).toHaveBeenLastCalledWith(url, query, config)
  })

  it('keeps the retention notice with a failed job and its retry, and clears it on a new report', async () => {
    const report = mount()
    const boundary = '2026-11-07T09:00:00+08:00'
    http.post.mockResolvedValueOnce({ data: polling })
    http.get.mockResolvedValueOnce({ data: { ...polling, status: 'failed', error: 'shard failed', retained_from: boundary } })
    await report.start(query)
    await vi.advanceTimersByTimeAsync(1000)
    expect(report.state.value).toBe('failed')
    expect(report.error.value).toBe('shard failed')
    expect(report.retainedFrom.value).toBe(boundary)
    http.post.mockResolvedValueOnce({ data: readyUsageReport(query) })
    await report.resume()
    expect(http.post).toHaveBeenLastCalledWith(url + '/job/retry', {}, config)
    expect(report.state.value).toBe('ready')
    expect(report.retainedFrom.value).toBe(boundary)
    const nextQuery = { ...query, start_date: '2026-11-10' }
    http.post.mockResolvedValueOnce({ data: readyUsageReport(nextQuery) })
    await report.start(nextQuery)
    expect(report.state.value).toBe('ready')
    expect(report.retainedFrom.value).toBeUndefined()
  })

  it('remembers only a matching owner, selection and cutoff on remount', async () => {
    const report = mount()
    http.post.mockResolvedValue({ data: polling })
    await report.start(query)
    scope.stop()
    expect(JSON.parse(sessionStorage.getItem(sessionStorage.key(0)!)!)).toEqual({ id: 'job', as_of: query.as_of })
    expect(readPendingReportCutoff(1, { ...query, refresh_key: 'ignored', as_of: undefined, stream: false })).toBe(query.as_of)
    expect(readPendingReportCutoff(2, query)).toBeUndefined()
    for (const field of ['platform', 'request_type', 'user_id', 'api_key_id', 'account_id', 'model', 'group_id',
      'native_compaction_v2', 'billing_type', 'billing_mode', 'upstream_model_mismatch', 'request_id'] as const) {
      expect(readPendingReportCutoff(1, { ...query, [field]: undefined })).toBeUndefined()
    }
    for (const field of ['start_date', 'end_date', 'timezone', 'granularity']) {
      expect(readPendingReportCutoff(1, { ...query, [field]: 'different' })).toBeUndefined()
    }

    const restored = mount()
    http.get.mockResolvedValue({ data: polling })
    await restored.start(query)
    expect(http.get).toHaveBeenCalledWith(url + '/job', config)
    expect(http.post).toHaveBeenCalledOnce()
    await restored.start({ ...query, as_of: '2026-11-15T16:55:00Z' })
    expect(http.post).toHaveBeenCalledTimes(2)
  })

  it('replays the original creation after a reload before the server returns an id', async () => {
    const first = mount()
    let finish!: (value: unknown) => void
    http.post.mockReturnValueOnce(new Promise(resolve => { finish = resolve }))
    const inFlight = first.start(query, 'refresh')
    const originalBody = http.post.mock.lastCall![1]
    scope.stop()
    expect(readPendingReportCutoff(1, query)).toBe(query.as_of)
    const restored = mount()
    http.post.mockResolvedValueOnce({ data: polling })
    await restored.start(query)
    expect(http.post).toHaveBeenLastCalledWith(url, originalBody, config)
    finish({ data: readyUsageReport(query) })
    await inFlight
    expect(restored.state.value).toBe('running')
    expect(JSON.parse(sessionStorage.getItem(sessionStorage.key(0)!)!).id).toBe('job')
  })

  it('keeps the applied cutoff and job in memory when session storage is unavailable', async () => {
    const storage = vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => { throw new Error('unavailable') })
    try {
      const report = mount()
      http.post.mockResolvedValue({ data: polling })
      await report.start(query)
      expect(http.post.mock.lastCall![1].as_of).toBe(query.as_of)
      http.get.mockRejectedValueOnce({ status: 0 }).mockResolvedValueOnce({ data: readyUsageReport(query) })
      await vi.advanceTimersByTimeAsync(1000)
      expect(report.state.value).toBe('interrupted')
      await report.resume()
      expect(http.get).toHaveBeenLastCalledWith(url + '/job', config)
      expect(http.post).toHaveBeenCalledOnce()
      expect(report.ready.value?.end).toBe(readyUsageReport(query).end)
    } finally {
      storage.mockRestore()
    }
  })

  it('pins refresh keys for retries before getting an id, and rotates them on a new refresh', async () => {
    const report = mount()
    http.post.mockRejectedValueOnce({ status: 0 }).mockResolvedValue({ data: polling })
    await report.start(query, 'refresh')
    const body = http.post.mock.calls[0][1]
    expect(body.refresh_key).toMatch(/^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i)
    expect(body.as_of).toBe(query.as_of)
    await report.resume()
    expect(http.post).toHaveBeenLastCalledWith(url, body, config)
    await report.start(query, 'refresh')
    expect(http.post.mock.lastCall![1].refresh_key).not.toBe(body.refresh_key)
  })

  it('pauses locally and disregards late completions after replacement or unmount', async () => {
    const report = mount()
    http.post.mockResolvedValueOnce({ data: polling })
    await report.start(query)
    report.pause()
    await vi.advanceTimersByTimeAsync(3000)
    expect(http.get).not.toHaveBeenCalled()
    let finish!: (value: unknown) => void
    http.get.mockReturnValueOnce(new Promise(resolve => { finish = resolve }))
    const previous = report.resume()
    const { signal } = http.get.mock.lastCall![1]
    let finishNew!: (value: unknown) => void
    http.post.mockReturnValueOnce(new Promise(resolve => { finishNew = resolve }))
    const next = report.start({ ...query, model: 'B' })
    expect(signal.aborted).toBe(true)
    finish({ data: readyUsageReport(query) })
    await previous
    expect(report.ready.value).toBeUndefined()
    expect(report.state.value).toBe('loading')
    scope.stop()
    finishNew({ data: polling })
    await next
    await vi.advanceTimersByTimeAsync(3000)
    expect(http.get).toHaveBeenCalledOnce()
  })

  it.each([2, undefined])('clears ready synchronously when the owner changes to %s', async nextOwner => {
    const owner = ref<number | undefined>(1)
    const report = mount(() => owner.value)
    const boundary = '2026-11-07T06:00:00Z'
    http.post.mockResolvedValue({ data: { ...readyUsageReport(query), retained_from: boundary } })
    await report.start(query)
    expect(report.ready.value).toBeDefined()
    expect(report.retainedFrom.value).toBe(boundary)

    owner.value = nextOwner
    expect(report.ready.value).toBeUndefined()
    expect(report.retainedFrom.value).toBeUndefined()
    expect(report.completed.value).toBe(0)
    expect(report.total.value).toBe(0)
    await report.resume()
    if (nextOwner === undefined) await report.start(query)
    expect(http.post).toHaveBeenCalledOnce()
    expect(http.get).not.toHaveBeenCalled()
  })

  it('aborts creation on an owner switch and ignores the old response after the new owner loads', async () => {
    const owner = ref(1)
    const report = mount(() => owner.value)
    let finish!: (value: unknown) => void
    http.post.mockReturnValueOnce(new Promise(resolve => { finish = resolve }))
    const first = report.start(query)
    const { signal } = http.post.mock.lastCall![2]
    owner.value = 2
    expect(signal.aborted).toBe(true)

    const second = readyUsageReport(query)
    second.result.stats.total_requests = 17
    http.post.mockResolvedValueOnce({ data: second })
    await report.start(query)
    finish({ data: readyUsageReport(query) })
    await first
    expect(report.ready.value?.result.stats.total_requests).toBe(17)
    expect(http.get).not.toHaveBeenCalled()
  })

  it('cancels both scheduled and in-flight polling on logout and ignores a late GET', async () => {
    const owner = ref<number | undefined>(1)
    const report = mount(() => owner.value)
    http.post.mockResolvedValue({ data: polling })
    await report.start(query)
    owner.value = undefined
    await vi.advanceTimersByTimeAsync(1000)
    expect(http.get).not.toHaveBeenCalled()

    owner.value = 2
    await report.start(query)
    let finish!: (value: unknown) => void
    http.get.mockReturnValueOnce(new Promise(resolve => { finish = resolve }))
    await vi.advanceTimersByTimeAsync(1000)
    const { signal } = http.get.mock.lastCall![1]
    owner.value = undefined
    expect(signal.aborted).toBe(true)
    finish({ data: readyUsageReport(query) })
    await vi.advanceTimersByTimeAsync(2000)
    expect(report.ready.value).toBeUndefined()
    expect(report.state.value).toBe('paused')
    expect(http.get).toHaveBeenCalledOnce()
  })

  it.each([
    ['endpoints', undefined], ['upstream_endpoints', undefined], ['endpoint_paths', undefined],
    ['endpoints', null], ['upstream_endpoints', {}], ['endpoint_paths', ''],
    ['total_account_cost', undefined], ['total_account_cost', null],
    ['total_account_cost', '0'], ['total_account_cost', Infinity],
  ] as const)('rejects ready stats with %s set to %s', async (field, value) => {
    const report = mount()
    const response = readyUsageReport(query)
    const stats = { ...response.result.stats, [field]: value }
    http.post.mockResolvedValue({ data: { ...response, result: { ...response.result, stats } } })
    await report.start(query)
    expect(report.state.value).toBe('invalid')
    expect(report.ready.value).toBeUndefined()
  })

  it('displays zero only for a complete ready response and rejects incomplete results', async () => {
    const report = mount()
    const empty = readyUsageReport(query)
    empty.result.stats.total_requests = 0
    empty.result.stats.total_account_cost = 0
    http.post.mockResolvedValueOnce({ data: empty })
    await report.start(query)
    expect(report.ready.value?.result.stats.total_requests).toBe(0)
    expect(report.ready.value?.result.stats).toMatchObject({
      total_account_cost: 0, endpoints: [], upstream_endpoints: [], endpoint_paths: [],
    })
    for (const invalid of [
      { ...empty, completed: 0 },
      { ...empty, result: undefined },
      { ...empty, end: '' },
      { ...empty, result: { ...empty.result, models: { requested: [] } } },
      { ...empty, result: { ...empty.result, stats: {} } },
    ]) {
      http.post.mockResolvedValueOnce({ data: invalid })
      await report.start(query)
      expect(report.state.value).toBe('invalid')
      expect(report.ready.value).toBeUndefined()
    }
  })
})
