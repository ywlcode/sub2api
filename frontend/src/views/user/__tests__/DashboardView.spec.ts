import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { enableAutoUnmount, flushPromises, shallowMount } from '@vue/test-utils'
import DashboardView from '../DashboardView.vue'
import Charts from '@/components/user/dashboard/UserDashboardCharts.vue'
import Recent from '@/components/user/dashboard/UserDashboardRecentUsage.vue'

const api = vi.hoisted(() => ({ getDashboardSnapshotV2: vi.fn(), getDashboardStats: vi.fn(), query: vi.fn() }))
vi.mock('@/api/usage', () => ({ usageAPI: api }))
vi.mock('@/api/user', () => ({ getMyPlatformQuotas: async () => ({ platform_quotas: [] }) }))
vi.mock('@/stores/auth', () => ({ useAuthStore: () => ({ user: { id: 8 }, isSimpleMode: false, refreshUser: vi.fn().mockResolvedValue(undefined) }) }))
vi.mock('vue-i18n', async importActual => ({ ...await importActual<typeof import('vue-i18n')>(), useI18n: () => ({ t: (s: string) => s }) }))

enableAutoUnmount(afterEach)
const mountPage = () => shallowMount(DashboardView, { global: { stubs: { AppLayout: { template: '<main><slot /></main>' } } } })
beforeEach(() => {
  vi.resetAllMocks()
  api.getDashboardStats.mockResolvedValue({ total_requests: 1 })
  api.getDashboardSnapshotV2.mockResolvedValue({ trend: [], models: [] })
  api.query.mockResolvedValue({ items: [{ id: 8 }] })
})

describe('user dashboard', () => {
  it('reads five owned recent rows and pins the snapshot when the chart granularity changes', async () => {
    const page = mountPage()
    await flushPromises()
    expect(api.query).toHaveBeenCalledTimes(1)
    const { start_date, end_date, as_of } = api.query.mock.calls[0][0]
    expect(Number.isFinite(Date.parse(as_of))).toBe(true)
    expect(api.query.mock.calls[0][0]).toEqual({
      start_date, end_date, as_of, page: 1, page_size: 5, sort_by: 'created_at', sort_order: 'desc', skip_total: true,
    })
    const charts = page.getComponent(Charts)
    expect(api.getDashboardSnapshotV2).toHaveBeenCalledWith({ start_date, end_date, as_of, granularity: 'hour',
      include_trend: true, include_model_stats: true, include_group_stats: false })
    charts.vm.$emit('update:granularity', 'day')
    charts.vm.$emit('granularityChange')
    await flushPromises()
    expect(api.getDashboardSnapshotV2.mock.lastCall?.[0]).toMatchObject({ granularity: 'day', as_of })
    expect(api.query).toHaveBeenCalledTimes(1)
    charts.vm.$emit('update:startDate', '2026-02-06')
    charts.vm.$emit('update:endDate', '2026-02-07')
    charts.vm.$emit('dateRangeChange', { preset: null })
    await flushPromises()
    expect(api.query.mock.lastCall?.[0]).toMatchObject({ start_date: '2026-02-06', end_date: '2026-02-07',
      as_of: api.getDashboardSnapshotV2.mock.lastCall?.[0].as_of, page_size: 5, skip_total: true })
  })
  it('keeps the picker and recent records available if statistics fail', async () => {
    api.getDashboardStats.mockRejectedValue(new Error('offline'))
    api.getDashboardSnapshotV2.mockRejectedValue(new Error('timeout'))
    const page = mountPage()
    await flushPromises()
    expect(page.get('[role=status]').text()).toBe('usage.statsUnavailable')
    expect(page.getComponent(Charts).props('failed')).toBe(true)
    expect(page.getComponent(Recent).props('data')).toEqual([{ id: 8 }])
    api.query.mockRejectedValueOnce(new Error('offline'))
    page.getComponent(Charts).vm.$emit('refresh')
    await flushPromises()
    expect(page.getComponent(Recent).props('failed')).toBe(true)
  })
})
