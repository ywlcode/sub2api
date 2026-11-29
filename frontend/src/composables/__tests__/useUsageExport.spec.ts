import { expect, it, vi } from 'vitest'
import { readUsageExportPages } from '../useUsageExport'

it('finishes on a full final batch without a redundant read and uses only the key for id sorting', async () => {
  const row = (id: number) => ({ id, created_at: '2026-11-01T11:21:55.123456Z' })
  const list = vi.fn().mockResolvedValueOnce({ items: [row(4), row(3)], total: 3 })
    .mockResolvedValueOnce({ items: [row(2), row(1)], total: 4 })
  const query = { sort_by: 'id', page_size: 2, as_of: '2026-11-02T00:00:00Z' }
  const ids: number[] = []
  for await (const { items } of readUsageExportPages(query, list)) ids.push(...items.map(r => r.id))
  expect(ids).toEqual([4, 3, 2, 1])
  const fast = { ...query, skip_total: true, exact_total: false }
  expect(list.mock.calls).toEqual([[{ ...fast, page: 1 }], [{ ...fast, page: 2, after_id: 3 }]])
})
