import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, shallowMount, type VueWrapper } from '@vue/test-utils'
import { createPinia } from 'pinia'
import { createI18n } from 'vue-i18n'
import UsageView from '../UsageView.vue'
import en from '@/i18n/locales/en'
import { readyUsageReport } from './fixtures/usageReport'

const api = vi.hoisted(() => ({
  list: vi.fn(), export: vi.fn(), ownList: vi.fn(), report: vi.fn(), ownStats: vi.fn(),
  save: vi.fn(), append: vi.fn(),
}))
vi.mock('vue-router', () => ({ useRoute: () => ({ query: { user_id: '123' } }) }))
vi.mock('@/stores/auth', () => ({ useAuthStore: () => ({ user: { id: 41 } }) }))
vi.mock('@/stores/app', () => ({ useAppStore: () => ({ cachedPublicSettings: {}, showSuccess: vi.fn(), showError: vi.fn() }) }))
vi.mock('@/api/admin/usageReports', () => ({ usageReportsAPI: { create: api.report } }))
vi.mock('@/api/admin', () => ({ adminAPI: { usage: { list: api.list }, users: { getById: vi.fn().mockResolvedValue({}) } } }))
vi.mock('@/api/admin/usage', () => ({ adminUsageAPI: { list: api.export } }))
vi.mock('@/api/observerUsage', () => ({ observerUsageAPI: {
  list: api.ownList, getStats: api.ownStats, getModelStats: vi.fn().mockResolvedValue({ models: [] }),
  getSnapshotV2: vi.fn().mockResolvedValue({}),
} }))
vi.mock('xlsx', () => ({ utils: { aoa_to_sheet: () => ({}), sheet_add_aoa: api.append, book_new: () => ({}), book_append_sheet: vi.fn() }, write: () => new Uint8Array() }))
vi.mock('file-saver', () => ({ saveAs: api.save }))

const time = '2026-11-01T01:02:03.123456+08:00'
const rows = (length: number, last: number) => Array.from({ length }, (_, i) => ({
  id: last + length - i - 1, created_at: time, model: 'sample',
}))
const deferred = () => {
  let resolve!: (value: { items: ReturnType<typeof rows>; total: number }) => void
  return { promise: new Promise<{ items: ReturnType<typeof rows>; total: number }>(r => { resolve = r }), resolve }
}
let wrapper: VueWrapper
beforeEach(() => {
  localStorage.clear()
  sessionStorage.clear()
  vi.clearAllMocks()
  api.report.mockReset()
})
afterEach(() => wrapper?.unmount())

it.each([false, true])('keeps display and export cursors separate and never counts (observer=%s)', async observerMode => {
  const first = deferred(), second = deferred()
  const display = observerMode ? api.ownList : api.list
  const exportCall = observerMode ? api.ownList : api.export
  const page = (p: { page: number; page_size: number }) => p.page === 1 ? first.promise : second.promise
  if (!observerMode) api.export.mockImplementation(page)
  display.mockImplementation(p => p.page_size === 100 ? page(p) : { items: rows(p.page_size, 82), total: p.page * p.page_size + 1 })
  api.report.mockImplementationOnce(async q => readyUsageReport(q)).mockImplementation(() => new Promise(() => {}))
  api.ownStats.mockResolvedValue({ total_requests: 1 })
  wrapper = shallowMount(UsageView, { props: { observerMode }, global: {
    plugins: [createPinia(), createI18n({ legacy: false, locale: 'en', messages: { en } })],
    stubs: { AppLayout: { template: '<main><slot /></main>' }, UsageExportProgress: false,
      ExportProgressDialog: false, BaseDialog: { props: ['show'], template: '<div v-if="show"><slot /></div>' } },
  } })
  await flushPromises()
  const vm = wrapper.vm as any
  vm.filters.api_key_id = 7
  vm.applyFilters() // The previous admin report is ready; the new one is pending.
  await flushPromises()
  const applied = display.mock.lastCall![0]
  expect(applied.user_id).toBe(observerMode ? undefined : 123)
  vm.handlePageChange(2)
  await flushPromises()
  expect(display.mock.lastCall![0]).toMatchObject({ ...applied, page: 2, after_id: 82, after_created_at: time })
  vm.handlePageChange(7)
  await flushPromises()
  expect(display.mock.lastCall![0]).not.toHaveProperty('after_id')

  const exporting = vm.exportToExcel()
  await flushPromises()
  expect(wrapper.get('[role="status"]').text()).toBe(observerMode ? 'Exported 0/1 records' : 'Exported 0 records (total unknown)')
  const requests = () => exportCall.mock.calls.map(([q]) => q).filter(q => q.page_size === 100)
  expect(requests()).toEqual([{ ...applied, page: 1, page_size: 100, exact_total: false, skip_total: true }])
  first.resolve({ items: rows(100, 42), total: 101 })
  await flushPromises()
  expect(wrapper.get('[role="status"]').text()).toBe('Exported 100 records (total unknown)')
  expect(wrapper.find('[role="progressbar"]').exists()).toBe(false)
  expect(requests()[1]).toEqual({ ...requests()[0], page: 2, after_id: 42, after_created_at: time })
  // A short batch closes the stream even if its total hint is too high.
  second.resolve({ items: rows(1, 41), total: 999 })
  await exporting
  expect(requests()).toHaveLength(2)
  expect(api.append.mock.calls.map(([, cells]) => cells.length)).toEqual([100, 1])
  expect(api.save).toHaveBeenCalledOnce()
  for (const unused of observerMode ? [api.list, api.export, api.report] : [api.ownList, api.ownStats]) {
    expect(unused).not.toHaveBeenCalled()
  }
})
