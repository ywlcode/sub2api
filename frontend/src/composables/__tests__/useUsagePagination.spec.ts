import { expect, it } from 'vitest'
import { createUsagePageAnchor, useUsagePagination } from '../useUsagePagination'

it('retains visited pages until the cohort changes and upgrades a lower bound to an exact count', () => {
  const { pagination, acceptPage, statsTotal, resetTotals, totalIsLowerBound } = useUsagePagination()
  pagination.page_size = 5
  acceptPage(6)
  expect(totalIsLowerBound.value).toBe(true)
  pagination.page = 2
  acceptPage(11)
  pagination.page = 1
  acceptPage(6)
  expect(pagination.total).toBe(11)
  statsTotal.value = 17
  expect(pagination.total).toBe(17)
  expect(totalIsLowerBound.value).toBe(false)
  resetTotals()
  expect(pagination.total).toBe(0)
  pagination.page = 2
  acceptPage(9)
  pagination.page = 1
  acceptPage(6)
  expect(pagination.total).toBe(9)
  expect(totalIsLowerBound.value).toBe(false)
})

it('anchors only the immediate next page in the same query, preserving timestamp precision', () => {
  const anchor = createUsagePageAnchor()
  const time = '2026-10-04T01:00:00.123456+08:00'
  const first = { page: 1, page_size: 100, sort_by: 'created_at', sort_order: 'asc' as const,
    model: 'm', as_of: time, exact_total: true, skip_total: false }
  const next = { ...first, page: 2, exact_total: false, skip_total: true }
  anchor.remember(first, [{ id: 8, created_at: time }, { id: 9, created_at: time }])
  expect(anchor.request(next)).toEqual({ ...next, after_id: 9, after_created_at: time })
  for (const change of [{ page: 3 }, { page_size: 20 }, { sort_order: 'desc' as const }, { sort_by: 'model' },
    { as_of: 'later' }, { model: 'other' }, { skip_total: false }, { exact_total: true }]) {
    const query = { ...next, ...change }
    expect(anchor.request(query)).toEqual(query)
  }
  anchor.reset()
  expect(anchor.request(next)).toEqual(next)
  for (const row of [{ id: Number.MAX_SAFE_INTEGER + 1, created_at: time }, { id: -1, created_at: time },
    { id: 1, created_at: 'not-a-timestamp' }, { id: 1, created_at: '2026-10-04T01:00:00.1234567Z' }]) {
    anchor.remember(first, [row])
    expect(anchor.request(next)).toEqual(next)
  }
  anchor.remember({ ...first, sort_by: 'id' }, [{ id: 9, created_at: '' }])
  expect(anchor.request({ ...next, sort_by: 'id' })).toEqual({ ...next, sort_by: 'id', after_id: 9 })
})
