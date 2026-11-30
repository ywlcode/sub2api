import { readyUsageReport } from './fixtures/usageReport'
import { getTodayRangeDates } from '@/utils/dateRange'
import { describe, expect, it, vi, beforeEach, afterEach } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { defineComponent, ref } from 'vue'

import UsageView from '../UsageView.vue'
import DateRangePicker from '@/components/common/DateRangePicker.vue'
import UsageStatsCards from '@/components/admin/usage/UsageStatsCards.vue'
import TokenUsageTrend from '@/components/charts/TokenUsageTrend.vue'
import { useAppStore } from '@/stores/app'
import UsageCleanupDialog from '@/components/admin/usage/UsageCleanupDialog.vue'
import { usagePerMinute } from '@/utils/usageRate'

vi.mock('@/stores/auth', () => ({ useAuthStore: () => ({ user: { id: 41 } }) }))

const { list, exportList, getStats, getSnapshotV2, getById, getModelStats, listErrorLogs, routeQuery, aoaToSheet, sheetAddAoa, saveAs, xlsxWrite, listCleanupTasks, createCleanupTask, showWarning } = vi.hoisted(() => {
  vi.stubGlobal('localStorage', {
    getItem: vi.fn(() => null),
    setItem: vi.fn(),
    removeItem: vi.fn(),
  })

  return {
    listCleanupTasks: vi.fn(),
    createCleanupTask: vi.fn(),
    showWarning: vi.fn(),
    list: vi.fn(),
		exportList: vi.fn(),
    getStats: vi.fn(),
    getSnapshotV2: vi.fn(),
    getById: vi.fn(),
    getModelStats: vi.fn(),
    listErrorLogs: vi.fn(),
    routeQuery: {} as Record<string, string>,
		aoaToSheet: vi.fn(() => ({})),
		sheetAddAoa: vi.fn(),
		saveAs: vi.fn(),
		xlsxWrite: vi.fn(() => new Uint8Array([1, 2, 3])),
  }
})

const own = vi.hoisted(() => ({
  list: vi.fn(), getStats: vi.fn(), getModelStats: vi.fn(), getSnapshotV2: vi.fn(), listErrors: vi.fn(),
  settings: { allow_user_view_error_requests: true },
}))
vi.mock('@/api/observerUsage', () => ({ observerUsageAPI: own }))
const reports = vi.hoisted(() => ({ create: vi.fn(), get: vi.fn(), retry: vi.fn() }))
vi.mock('@/api/admin/usageReports', () => ({ usageReportsAPI: reports }))
beforeEach(() => {
  sessionStorage.clear()
  reports.create.mockReset().mockImplementation(async query => readyUsageReport(query))
  reports.get.mockReset()
  reports.retry.mockReset()
})

const messages: Record<string, string> = {
  'admin.dashboard.timeRange': 'Time Range',
  'admin.dashboard.day': 'Day',
  'admin.dashboard.hour': 'Hour',
  'admin.usage.failedToLoadUser': 'Failed to load user',
  'admin.usage.user': 'User',
  'admin.usage.username': 'Username',
	'admin.usage.requestId': 'Request ID',
	'admin.usage.upstreamRequestId': 'Upstream ID',
	'latencyObservability.reasoning_first_ms': 'First reasoning event',
	'latencyObservability.visible_text_first_ms': 'First visible text',
	'latencyObservability.response_byte_first_ms': 'First response byte',
	'usage.requestedModel': 'Requested model',
	'usage.sentUpstreamModel': 'Sent upstream model',
	'usage.upstreamResponseModel': 'Upstream response model',
	'usage.upstreamModelMismatch': 'Upstream model mismatch',
	'common.yes': 'Yes',
	'common.no': 'No',
}

vi.mock('@/api/admin', () => ({
  adminAPI: {
    usage: {
      list,
      getStats,
    },
    dashboard: {
      getSnapshotV2,
      getModelStats,
    },
    users: {
      getById,
    },
  },
}))

vi.mock('@/api/admin/usage', () => ({
  adminUsageAPI: {
    listCleanupTasks, createCleanupTask,
		list: exportList,
  },
}))

vi.mock('file-saver', () => ({ saveAs }))

vi.mock('xlsx', () => ({
	utils: {
		aoa_to_sheet: aoaToSheet,
		sheet_add_aoa: sheetAddAoa,
		book_new: vi.fn(() => ({})),
		book_append_sheet: vi.fn(),
	},
	write: xlsxWrite,
}))

vi.mock('@/api/admin/ops', () => ({
  listErrorLogs,
}))

vi.mock('@/stores/app', async () => {
  const { reactive } = await vi.importActual<typeof import('vue')>('vue')
  // Reactive like the real store, so settings that load later reach computed state.
  const settings = reactive(own.settings) as Record<string, unknown>
  return {
    useAppStore: () => ({
      cachedPublicSettings: settings,
      showError: vi.fn(),
      showWarning,
      showSuccess: vi.fn(),
      showInfo: vi.fn(),
    }),
  }
})

vi.mock('@/utils/format', () => ({
  formatReasoningEffort: (value: string | null | undefined) => value ?? '-',
}))

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return {
    ...actual,
    useI18n: () => ({
      t: (key: string) => messages[key] ?? key,
      locale: ref('en'),
    }),
  }
})

vi.mock('vue-router', () => ({
  useRoute: () => ({
    query: routeQuery
  })
}))

const AppLayoutStub = { template: '<div><slot /></div>' }
const UsageFiltersStub = defineComponent({
  emits: ['cleanup', 'update:modelValue', 'change', 'export'],
  setup(_, { expose }) {
    const userKeyword = ref('')
    let userSearchRevision = 0
    const setUserKeyword = (email: string) => {
      userSearchRevision += 1
      userKeyword.value = email
    }
    expose({
      getUserSearchRevision: () => userSearchRevision,
      setUserKeyword,
      simulateUserInput: setUserKeyword,
    })
    return { userKeyword }
  },
  template: '<div><button data-test="cleanup-open" @click="$emit(\'cleanup\')">cleanup</button><span data-test="user-filter-label">{{ userKeyword }}</span><slot name="after-reset" /></div>',
})
const UsageTableStub = {
  props: ['columns'],
  emits: ['userClick'],
  template: '<div data-test="usage-table"><button class="user-click" @click="$emit(\'userClick\', 2)">user</button></div>',
}
const UsageConnectionsStub = { props: ['filters', 'refreshKey'], template: '<div data-test="connection-tab" />' }
const LatencyObservabilityPanelStub = {
  props: {
    startDate: String,
    endDate: String,
    model: String,
    userId: Number,
    apiKeyId: Number,
    accountId: Number,
    groupId: Number,
    refreshToken: Number,
    flat: Boolean,
    hideTitle: Boolean,
  },
  template: '<div data-test="latency-tab" />',
}
const UserTokenRankingStub = {
  emits: ['select-user'],
  template: '<div data-test="ranking"><button class="pick-user" @click="$emit(\'select-user\', 5, \'rank@test.com\')">pick</button></div>',
}
const ModelDistributionChartStub = {
  props: ['metric'],
  emits: ['update:metric'],
  template: `
    <div data-test="model-chart">
      <span class="metric">{{ metric }}</span>
      <button class="switch-metric" @click="$emit('update:metric', 'actual_cost')">switch</button>
    </div>
  `,
}
const GroupDistributionChartStub = {
  props: ['metric'],
  emits: ['update:metric'],
  template: `
    <div data-test="group-chart">
      <span class="metric">{{ metric }}</span>
      <button class="switch-metric" @click="$emit('update:metric', 'actual_cost')">switch</button>
    </div>
  `,
}

const mountRouteFilteredUsageView = (realDatePicker = false, realCleanupDialog = false) => mount(UsageView, {
  global: { stubs: {
    AppLayout: AppLayoutStub, UsageStatsCards: true, UsageFilters: UsageFiltersStub,
    UsageTable: true, UsageExportProgress: true, UsageCleanupDialog: !realCleanupDialog,
    BaseDialog: { props: ['show'], template: '<div v-if="show"><slot /><slot name="footer" /></div>' },
    ConfirmDialog: { props: ['show'], emits: ['confirm'], template: '<button v-if="show" data-test="cleanup-confirm" @click="$emit(\'confirm\')">confirm</button>' },
    UserBalanceHistoryModal: true, Pagination: true, Select: true,
    DateRangePicker: !realDatePicker, Icon: true, TokenUsageTrend: true,
    ModelDistributionChart: true, GroupDistributionChart: true,
    EndpointDistributionChart: true, UserTokenRanking: true,
    LatencyObservabilityPanel: LatencyObservabilityPanelStub,
  } },
})

describe('admin UsageView route filters', () => {
  beforeEach(() => {
    vi.useFakeTimers()
    Object.keys(routeQuery).forEach((key) => delete routeQuery[key])
    list.mockReset().mockResolvedValue({ items: [], total: 0, pages: 0 })
    getById.mockReset()
  })

  afterEach(() => {
    Object.keys(routeQuery).forEach((key) => delete routeQuery[key])
    vi.useRealTimers()
  })

  it('mounts the latency panel only after selecting its tab and passes supported filters', async () => {
    const wrapper = mountRouteFilteredUsageView()
    await flushPromises()
    expect(wrapper.find('[data-test="latency-tab"]').exists()).toBe(false)

    const vm = wrapper.vm as any
    vm.filters.model = 'gpt-5.6-sol'
    vm.filters.user_id = 42
    vm.filters.api_key_id = 8
    vm.filters.account_id = 7
    vm.filters.group_id = 3
    await wrapper.vm.$nextTick()

    const latencyTab = wrapper.findAll('[data-testid="usage-detail-tab"]').find(tab => tab.text() === 'latencyObservability.title')!
    await latencyTab.trigger('click')
    await flushPromises()

    expect(wrapper.find('[data-test="latency-tab"]').exists()).toBe(true)
    expect(wrapper.findComponent(LatencyObservabilityPanelStub).props()).toMatchObject({
      startDate: expect.any(String),
      endDate: expect.any(String),
      model: 'gpt-5.6-sol',
      userId: 42,
      apiKeyId: 8,
      accountId: 7,
      groupId: 3,
      flat: true,
      hideTitle: true,
    })
    wrapper.unmount()
  })

  it('pairs card and trend rates with the completed server window and applied granularity', async () => {
    const response = readyUsageReport({ start_date: '2026-11-01T07:00:00Z', end_date: '2026-11-01T12:05:30Z' })
    reports.create.mockResolvedValue(response)
    const wrapper = mountRouteFilteredUsageView()
    await flushPromises()
    const cards = () => wrapper.findComponent(UsageStatsCards)
    const trend = () => wrapper.findComponent(TokenUsageTrend)
    const window = { start: response.start, end: response.end, now: Date.parse(response.end) }
    expect(cards().props('showRate')).toBe(true)
    expect(cards().props('rateWindow')).toEqual(window)
    expect(trend().props('showRate')).toBe(true)
    expect(trend().props('noticeUserId')).toBe(41)
    expect(trend().props('rateContext')).toMatchObject({ window, granularity: 'hour' })

    const settings = useAppStore().cachedPublicSettings as Record<string, unknown>
    try {
      Object.assign(settings, { server_timezone: 'Asia/Shanghai', server_utc_offset: '+08:00' })
      await flushPromises()
      expect(reports.create).toHaveBeenCalledTimes(1)
      expect(trend().props('rateContext')).toMatchObject({ serverTimezone: 'Asia/Shanghai', serverUTCOffset: '+08:00' })

      let finish!: (value: unknown) => void
      reports.create.mockReturnValueOnce(new Promise(resolve => { finish = resolve }))
      ;(wrapper.vm as any).onDateRangeChange({ startDate: '2026-11-01', endDate: '2026-11-07', preset: null })
      await flushPromises()
      expect(reports.create).toHaveBeenCalledTimes(2)
      const query = reports.create.mock.lastCall![0]
      expect(query).toMatchObject({ start_date: '2026-11-01', end_date: '2026-11-07', granularity: 'day' })
      expect(cards().exists() && cards().isVisible()).toBe(false)
      expect(trend().exists() && trend().isVisible()).toBe(false)

      const updated = readyUsageReport(query)
      finish(updated)
      await flushPromises()
      expect(trend().props('rateContext')).toMatchObject({ window: { start: updated.start, end: updated.end }, granularity: 'day' })
    } finally {
      delete settings.server_timezone
      delete settings.server_utc_offset
      wrapper.unmount()
    }
  })

  it('keeps the picker and details available while a long report progresses, fails and resumes', async () => {
    const range = { start_date: '2026-07-01', end_date: '2026-07-20' }
    Object.assign(routeQuery, range)
    const ready = readyUsageReport(range)
    const pending = { status: 'pending', id: 'long', completed: 0, total: 2, start: ready.start, end: ready.end }
    reports.create.mockResolvedValueOnce(pending)
    reports.get.mockResolvedValueOnce({ ...pending, status: 'failed', completed: 1, error: 'fixture shard failed' })
    reports.retry.mockResolvedValueOnce({ ...pending, status: 'running', completed: 1 })
    const endpoints = [{ endpoint: '/v1/responses' }]
    const upstream_endpoints = [{ endpoint: '/v1/chat/completions' }]
    const endpoint_paths = [{ endpoint: '/v1/responses → /v1/chat/completions' }]
    reports.get.mockResolvedValueOnce({ ...ready, id: 'long', result: {
      ...ready.result, stats: { ...ready.result.stats, endpoints, upstream_endpoints, endpoint_paths },
    } })
    const wrapper = mountRouteFilteredUsageView()
    try {
      await flushPromises()
      expect(reports.create).toHaveBeenCalledOnce()
      expect(wrapper.findComponent(UsageStatsCards).exists()).toBe(false)
      expect(wrapper.findComponent(DateRangePicker).exists()).toBe(true)
      expect(wrapper.findComponent(UsageFiltersStub).exists()).toBe(true)
      expect(list).toHaveBeenCalledOnce()
      expect(list.mock.lastCall?.[0]).toMatchObject({ ...range, skip_total: true })
      expect(list.mock.lastCall?.[0].as_of).toBe(reports.create.mock.lastCall?.[0].as_of)

      await vi.advanceTimersByTimeAsync(1000)
      await flushPromises()
      expect(wrapper.get('[role="status"]').text()).toContain('fixture shard failed')
      expect(wrapper.findComponent(UsageStatsCards).exists()).toBe(false)
      const resume = wrapper.findAll('button').find(el => el.text() === 'admin.usage.report.resume')!
      await resume.trigger('click')
      await flushPromises()
      expect(reports.retry).toHaveBeenCalledWith('long', expect.any(AbortSignal))
      await vi.advanceTimersByTimeAsync(1000)
      await flushPromises()
      expect(wrapper.findComponent(UsageStatsCards).props('stats')).toMatchObject({ total_requests: 2 })
      expect(wrapper.findComponent('endpoint-distribution-chart-stub').props()).toMatchObject({
        endpointStats: endpoints, upstreamEndpointStats: upstream_endpoints, endpointPathStats: endpoint_paths,
      })
      expect(reports.get).toHaveBeenCalledTimes(2)
      expect(reports.create).toHaveBeenCalledOnce()
    } finally {
      wrapper.unmount()
    }
  })

  it('sends one report on a granularity change with the applied filters', async () => {
    const wrapper = mountRouteFilteredUsageView()
    try {
      await flushPromises()
      const select = wrapper.findComponent('select-stub')
      select.vm.$emit('update:modelValue', 'day')
      select.vm.$emit('change', 'day')
      await flushPromises()
      expect(reports.create).toHaveBeenCalledTimes(2)
      expect(reports.create.mock.calls.map(call => call[0].granularity)).toEqual(['hour', 'day'])
      expect(getStats).not.toHaveBeenCalled()
      expect(getModelStats).not.toHaveBeenCalled()
      expect(getSnapshotV2).not.toHaveBeenCalled()
    } finally {
      wrapper.unmount()
    }
  })

  it.each([
    { startDate: '', endDate: '2026-11-07' },
    { startDate: '2026-11-01', endDate: '' },
    { startDate: '', endDate: '' },
  ])('pins the admin today-so-far default for partial dates: %j', async (dates) => {
    const now = new Date(2026, 10, 10, 6, 30)
    vi.setSystemTime(now)
    const wrapper = mountRouteFilteredUsageView(true)
    await flushPromises()
    const picker = wrapper.findComponent(DateRangePicker)
    await picker.get('.date-picker-trigger').trigger('click')
    const inputs = picker.findAll('.date-picker-input')
    await inputs[0].setValue(dates.startDate)
    await inputs[1].setValue(dates.endDate)
    await picker.get('.date-picker-apply').trigger('click')
    await flushPromises()
    const start = new Date(2026, 10, 10).toISOString()
    const end = now.toISOString()
    expect(reports.create.mock.lastCall?.[0]).toMatchObject({ start_date: start, end_date: end })
    const window = wrapper.findComponent(UsageStatsCards).props('rateWindow')
    expect(window).toEqual({ start, end, now: now.getTime() })
    expect(usagePerMinute(390, window)).toBe(1)
    wrapper.unmount()
  })

  it('shows the routed user while applying user_id to usage requests', async () => {
    routeQuery.user_id = '42'
    getById.mockResolvedValue({ id: 42, email: 'route-user@test.com' })

    const wrapper = mountRouteFilteredUsageView()
    await flushPromises()

    expect(getById).toHaveBeenCalledWith(42, true)
    expect(list).toHaveBeenCalledWith(expect.objectContaining({ user_id: 42 }), expect.anything())
    expect(wrapper.find('[data-test="user-filter-label"]').text()).toBe('route-user@test.com')
  })

  it('does not apply a stale routed user label after user_id changes', async () => {
    routeQuery.user_id = '42'
    let resolveLookup!: (user: { id: number; email: string }) => void
    getById.mockReturnValue(new Promise((resolve) => { resolveLookup = resolve }))

    const wrapper = mountRouteFilteredUsageView()
    await wrapper.vm.$nextTick()
    ;(wrapper.vm as any).filters.user_id = 84
    ;(wrapper.findComponent(UsageFiltersStub).vm as any).setUserKeyword('current-user@test.com')

    resolveLookup({ id: 42, email: 'stale-user@test.com' })
    await flushPromises()

    expect(wrapper.find('[data-test="user-filter-label"]').text()).toBe('current-user@test.com')
  })

  it('does not overwrite newer user input when the routed user lookup succeeds', async () => {
    routeQuery.user_id = '42'
    let resolveLookup!: (user: { id: number; email: string }) => void
    getById.mockReturnValue(new Promise((resolve) => { resolveLookup = resolve }))

    const wrapper = mountRouteFilteredUsageView()
    await wrapper.vm.$nextTick()
    ;(wrapper.findComponent(UsageFiltersStub).vm as any).simulateUserInput('new-search@test.com')

    resolveLookup({ id: 42, email: 'route-user@test.com' })
    await flushPromises()

    expect((wrapper.vm as any).filters.user_id).toBe(42)
    expect(wrapper.find('[data-test="user-filter-label"]').text()).toBe('new-search@test.com')
  })

  it('does not overwrite newer user input when the routed user lookup fails', async () => {
    routeQuery.user_id = '42'
    let rejectLookup!: (error: Error) => void
    getById.mockReturnValue(new Promise((_, reject) => { rejectLookup = reject }))

    const wrapper = mountRouteFilteredUsageView()
    await wrapper.vm.$nextTick()
    ;(wrapper.findComponent(UsageFiltersStub).vm as any).simulateUserInput('new-search@test.com')

    rejectLookup(new Error('lookup failed'))
    await flushPromises()

    expect((wrapper.vm as any).filters.user_id).toBe(42)
    expect(wrapper.find('[data-test="user-filter-label"]').text()).toBe('new-search@test.com')
  })

  it('shows the routed user ID when its label lookup fails', async () => {
    routeQuery.user_id = '42'
    getById.mockRejectedValue(new Error('lookup failed'))

    const wrapper = mountRouteFilteredUsageView()
    await flushPromises()

    expect(list).toHaveBeenCalledWith(expect.objectContaining({ user_id: 42 }), expect.anything())
    expect(wrapper.find('[data-test="user-filter-label"]').text()).toBe('42')
  })
})

describe('admin UsageView native compaction filter', () => {
  beforeEach(() => {
    vi.useFakeTimers()
    list.mockReset().mockResolvedValue({ items: [], total: 0, pages: 0 })
  })

  afterEach(() => {
    vi.useRealTimers()
  })

  it('propagates the filter to list and report requests and clears it on reset', async () => {
    const wrapper = mountRouteFilteredUsageView()
    vi.advanceTimersByTime(120)
    await flushPromises()

    list.mockClear()

    ;(wrapper.vm as any).filters.native_compaction_v2 = true
    ;(wrapper.vm as any).applyFilters()
    await flushPromises()

    expect((wrapper.vm as any).breakdownFilters.native_compaction_v2).toBe(true)
    expect(list).toHaveBeenCalledWith(
      expect.objectContaining({ native_compaction_v2: true }),
      expect.anything()
    )
    expect(reports.create).toHaveBeenCalledTimes(2)
    expect(reports.create.mock.lastCall?.[0]).toMatchObject({ native_compaction_v2: true })

    list.mockClear()

    ;(wrapper.vm as any).resetFilters()
    await flushPromises()

    expect((wrapper.vm as any).filters.native_compaction_v2).toBeNull()
    expect((wrapper.vm as any).breakdownFilters.native_compaction_v2).toBeUndefined()
    expect(list).toHaveBeenCalledWith(
      expect.not.objectContaining({ native_compaction_v2: true }),
      expect.anything()
    )
    expect(reports.create).toHaveBeenCalledTimes(3)
    expect(reports.create.mock.lastCall?.[0]).not.toHaveProperty('native_compaction_v2')
  })
})

describe('admin UsageView distribution metric toggles', () => {
  beforeEach(() => {
    vi.useFakeTimers()
    list.mockReset()

    getById.mockReset()

    list.mockResolvedValue({
      items: [],
      total: 0,
      pages: 0,
    })

  })

  afterEach(() => {
    vi.useRealTimers()
  })

  it('hides stale stats during manual refresh and switches model sources from one response', async () => {
    const response = readyUsageReport({ start_date: '2026-10-01', end_date: '2026-10-02' })
    const models = { requested: [{ model: 'A' }], upstream: [{ model: 'U' }], mapping: [{ model: 'A → U' }] }
    reports.create.mockResolvedValueOnce({ ...response, result: { ...response.result, models } })
    const wrapper = mountRouteFilteredUsageView()
    await flushPromises()
    const chart = () => wrapper.findComponent('model-distribution-chart-stub')
    expect(chart().props('modelStats')).toEqual(models.requested)
    chart().vm.$emit('update:source', 'upstream')
    await flushPromises()
    expect(chart().props('upstreamModelStats')).toEqual(models.upstream)
    chart().vm.$emit('update:source', 'mapping')
    await flushPromises()
    expect(chart().props('mappingModelStats')).toEqual(models.mapping)
    expect(reports.create).toHaveBeenCalledOnce()
    expect(getModelStats).not.toHaveBeenCalled()

    let finish!: (value: unknown) => void
    reports.create.mockReturnValueOnce(new Promise(resolve => { finish = resolve }))
    ;(wrapper.vm as any).refreshData()
    await flushPromises()
    expect(chart().exists() && chart().isVisible()).toBe(false)
    expect(reports.create.mock.lastCall?.[0].refresh_key).toEqual(expect.any(String))
    finish(response)
    await flushPromises()
    expect(chart().props('modelStats')).toEqual([])
    wrapper.unmount()
  })

  it('keeps model and group metric toggles independent without refetching chart data', async () => {
    const wrapper = mount(UsageView, {
      global: {
        stubs: {
          AppLayout: AppLayoutStub,
          UsageStatsCards: true,
          UsageFilters: UsageFiltersStub,
          UsageTable: true,
          UsageExportProgress: true,
          UsageCleanupDialog: true,
          UserBalanceHistoryModal: true,
          Pagination: true,
          Select: true,
          DateRangePicker: true,
          Icon: true,
          TokenUsageTrend: true,
          ModelDistributionChart: ModelDistributionChartStub,
          GroupDistributionChart: GroupDistributionChartStub,
          UserTokenRanking: true,
        },
      },
    })

    vi.advanceTimersByTime(120)
    await flushPromises()

    expect(reports.create).toHaveBeenCalledTimes(1)
    const now = new Date(Date.now() - 120) // The applied snapshot was captured before advancing timers.
    const today = getTodayRangeDates(now)
    expect(reports.create.mock.lastCall?.[0]).toMatchObject({
      start_date: today.start,
      end_date: today.end,
      granularity: 'hour'
    })

    const modelChart = wrapper.find('[data-test="model-chart"]')
    const groupChart = wrapper.find('[data-test="group-chart"]')

    expect(modelChart.find('.metric').text()).toBe('tokens')
    expect(groupChart.find('.metric').text()).toBe('tokens')

    await modelChart.find('.switch-metric').trigger('click')
    await flushPromises()

    expect(modelChart.find('.metric').text()).toBe('actual_cost')
    expect(groupChart.find('.metric').text()).toBe('tokens')
    expect(reports.create).toHaveBeenCalledTimes(1)

    await groupChart.find('.switch-metric').trigger('click')
    await flushPromises()

    expect(modelChart.find('.metric').text()).toBe('actual_cost')
    expect(groupChart.find('.metric').text()).toBe('actual_cost')
    expect(reports.create).toHaveBeenCalledTimes(1)
  })
})

describe('admin UsageView request ID column visibility', () => {
  beforeEach(() => {
    vi.useFakeTimers()
    vi.mocked(localStorage.getItem).mockReset().mockReturnValue(null)
    vi.mocked(localStorage.setItem).mockReset()
    list.mockReset().mockResolvedValue({ items: [], total: 0, pages: 0 })
  })

  afterEach(() => {
    vi.useRealTimers()
  })

  it('keeps request ID hidden by default and allows enabling it from column settings', async () => {
    const wrapper = mount(UsageView, {
      global: {
        stubs: {
          AppLayout: AppLayoutStub,
          UsageStatsCards: true,
          UsageFilters: UsageFiltersStub,
          UsageTable: UsageTableStub,
          UsageExportProgress: true,
          UsageCleanupDialog: true,
          UserBalanceHistoryModal: true,
          AuditLogModal: true,
          Pagination: true,
          Select: true,
          DateRangePicker: true,
          Icon: true,
          TokenUsageTrend: true,
          ModelDistributionChart: true,
          GroupDistributionChart: true,
          EndpointDistributionChart: true,
          UserTokenRanking: true,
        },
      },
    })
    await wrapper.vm.$nextTick()

    const usageTable = wrapper.findComponent(UsageTableStub)
    const usageColumnKeys = usageTable.props('columns').map((column: { key: string }) => column.key)
    expect(usageColumnKeys).toEqual(expect.arrayContaining(['session_id', 'request_source']))
    const latencyColumnIndex = usageColumnKeys.indexOf('latency')
    expect(usageColumnKeys[latencyColumnIndex + 1]).toBe('created_at')
    expect(usageColumnKeys).not.toEqual(expect.arrayContaining([
      'content_reasoning_first_ms', 'content_visible_text_first_ms', 'content_response_byte_first_ms',
    ]))
    expect(usageTable.props('columns')).not.toEqual(
      expect.arrayContaining([expect.objectContaining({ key: 'request_id' })]),
    )

    await wrapper.get('button[title="admin.users.columnSettings"]').trigger('click')
    const requestIdToggle = wrapper.findAll('button').find((button) => button.text() === 'Request ID')
    expect(requestIdToggle).toBeDefined()
    await requestIdToggle!.trigger('click')

    expect(usageTable.props('columns')).toEqual(
      expect.arrayContaining([expect.objectContaining({ key: 'request_id', label: 'Request ID' })]),
    )
    expect(localStorage.setItem).toHaveBeenCalledWith(
      'usage-hidden-columns-version',
      'upstream-request-id-hidden-by-default',
    )

    expect(wrapper.findAll('button').some(button =>
      ['First reasoning event', 'First visible text', 'First response byte'].includes(button.text()),
    )).toBe(false)
  })

  it('keeps upstream ID hidden by default and allows enabling it from column settings', async () => {
    const wrapper = mount(UsageView, {
      global: {
        stubs: {
          AppLayout: AppLayoutStub,
          UsageStatsCards: true,
          UsageFilters: UsageFiltersStub,
          UsageTable: UsageTableStub,
          UsageExportProgress: true,
          UsageCleanupDialog: true,
          UserBalanceHistoryModal: true,
          AuditLogModal: true,
          Pagination: true,
          Select: true,
          DateRangePicker: true,
          Icon: true,
          TokenUsageTrend: true,
          ModelDistributionChart: true,
          GroupDistributionChart: true,
          EndpointDistributionChart: true,
          UserTokenRanking: true,
        },
      },
    })
    await wrapper.vm.$nextTick()

    const usageTable = wrapper.findComponent(UsageTableStub)
    expect(usageTable.props('columns')).not.toEqual(
      expect.arrayContaining([expect.objectContaining({ key: 'upstream_request_id' })]),
    )

    await wrapper.get('button[title="admin.users.columnSettings"]').trigger('click')
    const upstreamToggle = wrapper.findAll('button').find((button) => button.text() === 'Upstream ID')
    expect(upstreamToggle).toBeDefined()
    await upstreamToggle!.trigger('click')

    expect(usageTable.props('columns')).toEqual(
      expect.arrayContaining([expect.objectContaining({ key: 'upstream_request_id', label: 'Upstream ID' })]),
    )
  })

  it('shows username column by default and allows hiding it from column settings', async () => {
    const wrapper = mount(UsageView, {
      global: {
        stubs: {
          AppLayout: AppLayoutStub,
          UsageStatsCards: true,
          UsageFilters: UsageFiltersStub,
          UsageTable: UsageTableStub,
          UsageExportProgress: true,
          UsageCleanupDialog: true,
          UserBalanceHistoryModal: true,
          AuditLogModal: true,
          Pagination: true,
          Select: true,
          DateRangePicker: true,
          Icon: true,
          TokenUsageTrend: true,
          ModelDistributionChart: true,
          GroupDistributionChart: true,
          EndpointDistributionChart: true,
          UserTokenRanking: true,
        },
      },
    })
    await wrapper.vm.$nextTick()

    const usageTable = wrapper.findComponent(UsageTableStub)
    expect(usageTable.props('columns')).toEqual(
      expect.arrayContaining([expect.objectContaining({ key: 'username', label: 'Username' })]),
    )

    await wrapper.get('button[title="admin.users.columnSettings"]').trigger('click')
    const usernameToggle = wrapper.get('[data-testid="usage-column-toggle-username"]')
    await usernameToggle.trigger('click')

    expect(usageTable.props('columns')).not.toEqual(
      expect.arrayContaining([expect.objectContaining({ key: 'username' })]),
    )
  })
})

describe('admin UsageView handleUserClick', () => {
  beforeEach(() => {
    vi.useFakeTimers()
    list.mockReset()

    getById.mockReset()

    list.mockResolvedValue({ items: [], total: 0, pages: 0 })

  })

  afterEach(() => {
    vi.useRealTimers()
  })

  it('opens user via include_deleted when clicking a usage row user', async () => {
    getById.mockResolvedValue({ id: 2, email: 'd@test.com', deleted_at: '2026-05-28T00:00:00Z' })

    const wrapper = mount(UsageView, {
      global: {
        stubs: {
          AppLayout: AppLayoutStub,
          UsageStatsCards: true,
          UsageFilters: UsageFiltersStub,
          UsageTable: UsageTableStub,
          UsageExportProgress: true,
          UsageCleanupDialog: true,
          UserBalanceHistoryModal: true,
          AuditLogModal: true,
          Pagination: true,
          Select: true,
          DateRangePicker: true,
          Icon: true,
          TokenUsageTrend: true,
          ModelDistributionChart: true,
          GroupDistributionChart: true,
          EndpointDistributionChart: true,
          UserTokenRanking: true,
        },
      },
    })

    vi.advanceTimersByTime(120)
    await flushPromises()

    await wrapper.find('[data-test="usage-table"] .user-click').trigger('click')
    await flushPromises()

    expect(getById).toHaveBeenCalledWith(2, true)
  })
})

describe('admin UsageView errors tab filter forwarding', () => {
  beforeEach(() => {
    vi.useFakeTimers()
    list.mockReset()

    listErrorLogs.mockReset()

    list.mockResolvedValue({ items: [], total: 0, pages: 0 })

    listErrorLogs.mockResolvedValue({ items: [], total: 0, pages: 0 })
  })

  afterEach(() => {
    vi.useRealTimers()
  })

  it('forwards model/account_id/group_id to listErrorLogs on the errors tab', async () => {
    const wrapper = mount(UsageView, {
      global: { stubs: {
        AppLayout: AppLayoutStub, UsageStatsCards: true, UsageFilters: UsageFiltersStub,
        UsageTable: true, UsageExportProgress: true, UsageCleanupDialog: true,
        UserBalanceHistoryModal: true, AuditLogModal: true, Pagination: true, Select: true,
        DateRangePicker: true, Icon: true, TokenUsageTrend: true,
        ModelDistributionChart: true, GroupDistributionChart: true, EndpointDistributionChart: true,
        UserTokenRanking: true, OpsErrorLogTable: true, OpsErrorDetailModal: true,
      } },
    })
    vi.advanceTimersByTime(120)
    await flushPromises()

    // 模拟用户在过滤器里选择了模型/账户/分组
    const vm = wrapper.vm as any
    vm.filters.model = 'gpt-5.3-codex'
    vm.filters.account_id = 7
    vm.filters.group_id = 3
    await flushPromises()

    // 切换到「错误请求」标签（第二个 tab 按钮）触发 loadAdminErrors
    const tabs = wrapper.findAll('[data-testid="usage-detail-tab"]')
    await tabs[1].trigger('click')
    await flushPromises()

    expect(listErrorLogs).toHaveBeenCalledWith(expect.objectContaining({
      view: 'all',
      model: 'gpt-5.3-codex',
      account_id: 7,
      group_id: 3,
    }))
  })
})

describe('admin UsageView ranking tab', () => {
  beforeEach(() => {
    vi.useFakeTimers()
    list.mockReset()

    list.mockResolvedValue({ items: [], total: 0, pages: 0 })

  })

  afterEach(() => {
    vi.useRealTimers()
  })

  it('mounts ranking lazily and drill-down sets user filter then jumps back to usage tab', async () => {
    const wrapper = mount(UsageView, {
      global: { stubs: {
        AppLayout: AppLayoutStub, UsageStatsCards: true, UsageFilters: UsageFiltersStub,
        UsageTable: true, UsageExportProgress: true, UsageCleanupDialog: true,
        UserBalanceHistoryModal: true, Pagination: true, Select: true,
        DateRangePicker: true, Icon: true, TokenUsageTrend: true,
        ModelDistributionChart: true, GroupDistributionChart: true, EndpointDistributionChart: true,
        UserTokenRanking: UserTokenRankingStub,
        UsageConnections: UsageConnectionsStub, OpsErrorLogTable: true, OpsErrorDetailModal: true,
        LatencyObservabilityPanel: LatencyObservabilityPanelStub,
      } },
    })
    vi.advanceTimersByTime(120)
    await flushPromises()

    // 懒挂载:切到排行 tab 前不渲染
    expect(wrapper.find('[data-test="ranking"]').exists()).toBe(false)

    const tabs = wrapper.findAll('[data-testid="usage-detail-tab"]')
    expect(tabs).toHaveLength(6)
    expect(wrapper.find('[data-test="connection-tab"]').exists()).toBe(false)
    await tabs[2].trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-test="connection-tab"]').exists()).toBe(true)
    expect(wrapper.find('[data-test="ranking"]').exists()).toBe(false)
    await tabs[3].trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-test="ranking"]').exists()).toBe(true)

    // 下钻:设置 user_id、切回用量明细 tab 并按新筛选重新拉取列表
    list.mockClear()
    await wrapper.find('[data-test="ranking"] .pick-user').trigger('click')
    await flushPromises()

    expect((wrapper.vm as any).activeTab).toBe('usage')
    expect((wrapper.vm as any).filters.user_id).toBe(5)
    expect(list).toHaveBeenCalledWith(expect.objectContaining({ user_id: 5 }), expect.anything())
  })
})

describe('admin UsageView model audit export', () => {
	beforeEach(() => {
		vi.useFakeTimers()
		list.mockReset().mockResolvedValue({ items: [], total: 0, pages: 0 })
		exportList.mockReset().mockResolvedValue({
			items: [{
				id: 1,
				created_at: '2026-08-04T00:00:00Z',
				user: { id: 7, email: 'alice@test.com', username: 'Alice' },
				model: 'gpt-5.6-sol',
				upstream_model: 'gpt-5.5',
				upstream_response_model: 'gpt-5.4',
				upstream_model_mismatch: true,
				cache_billing: { algorithm: 'private-cache-algorithm', channel_revision: 92481 },
				request_type: 'sync',
				input_tokens: 1,
				output_tokens: 1,
				cache_read_tokens: 0,
				cache_creation_tokens: 0,
				duration_ms: 10,
			}],
			total: 1,
			pages: 1,
		})
		aoaToSheet.mockClear()
		sheetAddAoa.mockClear()
		saveAs.mockClear()
		xlsxWrite.mockClear()
	})

	afterEach(() => {
		vi.useRealTimers()
	})

	it('exports requested, sent, response, and mismatch as separate admin columns', async () => {
		const wrapper = mountRouteFilteredUsageView()
		vi.advanceTimersByTime(120)
		await flushPromises()
		;(wrapper.vm as any).filters.native_compaction_v2 = true
		;(wrapper.vm as any).applyFilters()
		await flushPromises()

		await (wrapper.vm as any).exportToExcel()
		await flushPromises()

		expect(exportList).toHaveBeenCalledWith(
			expect.objectContaining({ native_compaction_v2: true }),
			expect.anything()
		)

		const headers = aoaToSheet.mock.calls[0][0][0]
		expect(headers.slice(1, 3)).toEqual(['User', 'Username'])
		expect(headers.slice(5, 9)).toEqual([
			'Requested model',
			'Sent upstream model',
			'Upstream response model',
			'Upstream model mismatch',
		])
		const row = sheetAddAoa.mock.calls[0][1][0]
		expect(JSON.stringify(row)).not.toContain('private-cache-algorithm')
		expect(row).not.toContain(92481)
		expect(row.slice(1, 3)).toEqual(['alice@test.com', 'Alice'])
		expect(row.slice(5, 9)).toEqual(['gpt-5.6-sol', 'gpt-5.5', 'gpt-5.4', 'Yes'])
		const cacheRateIndex = headers.indexOf('usage.latencyCacheRate')
		expect(cacheRateIndex).toBe(headers.indexOf('admin.usage.cacheCreationTokens') + 1)
		expect(row[cacheRateIndex]).toBe('0%')
		expect(saveAs).toHaveBeenCalledTimes(1)
	})
})

describe('observer own usage view', () => {
  beforeEach(() => {
    vi.useFakeTimers()
    vi.clearAllMocks()
    Object.keys(routeQuery).forEach(key => delete routeQuery[key])
    own.settings.allow_user_view_error_requests = true
    own.list.mockResolvedValue({ items: [], total: 0 })
    own.getStats.mockResolvedValue({ total_requests: 2, total_account_cost: 3 })
    own.getModelStats.mockResolvedValue({ models: [] })
    own.getSnapshotV2.mockResolvedValue({ trend: [], groups: [] })
    own.listErrors.mockResolvedValue({ items: [], total: 0 })
  })
  afterEach(() => { vi.useRealTimers() })
  const mountObserver = (realDatePickerAndCards = false) => mount(UsageView, {
    props: { observerMode: true },
    global: { stubs: {
      AppLayout: AppLayoutStub, UsageStatsCards: !realDatePickerAndCards, UsageFilters: UsageFiltersStub,
      UsageTable: UsageTableStub, UsageExportProgress: true, UsageCleanupDialog: true,
      UserBalanceHistoryModal: true, Pagination: true, Select: true, DateRangePicker: !realDatePickerAndCards,
      Icon: true, TokenUsageTrend: true, ModelDistributionChart: true, GroupDistributionChart: true,
      EndpointDistributionChart: true, UserTokenRanking: true, OpsErrorLogTable: true, OpsErrorDetailModal: true,
      LatencyObservabilityPanel: LatencyObservabilityPanelStub,
    } },
  })
  it('shows trend RPM/TPM without the admin new-feature badge', async () => {
    const wrapper = mountObserver()
    vi.advanceTimersByTime(120)
    await flushPromises()
    const trend = wrapper.findComponent(TokenUsageTrend)
    const request = own.getSnapshotV2.mock.lastCall![0]
    expect(trend.props('showRate')).toBe(true)
    expect(trend.props('noticeUserId') ?? null).toBeNull()
    expect(trend.props('rateContext')).toMatchObject({
      window: { start: request.start_date, end: request.end_date },
      granularity: request.granularity,
    })
    wrapper.unmount()
  })

  it.each([
    { startDate: '', endDate: '2026-11-05', start: '2026-11-03', end: '2026-11-05', minutes: 4320 },
    { startDate: '2026-11-04', endDate: '', start: '2026-11-04', end: '2026-11-10', minutes: 9030 },
    { startDate: '', endDate: '', start: '2026-11-03', end: '2026-11-10', minutes: 10470 },
  ])('uses the observer stats range after clearing picker dates: %j', async ({ startDate, endDate, start, end, minutes }) => {
    const now = new Date(2026, 10, 10, 6, 30)
    vi.setSystemTime(now)
    const wrapper = mountObserver(true)
    await flushPromises()
    const picker = wrapper.findComponent(DateRangePicker)
    await picker.get('.date-picker-trigger').trigger('click')
    const inputs = picker.findAll('.date-picker-input')
    await inputs[0].setValue(startDate)
    await inputs[1].setValue(endDate)
    own.getStats.mockResolvedValueOnce({ total_requests: minutes, total_tokens: minutes * 100 })
    await picker.get('.date-picker-apply').trigger('click')
    await flushPromises()
    expect(own.getStats).toHaveBeenLastCalledWith(expect.objectContaining({ start_date: start, end_date: end }))
    expect(wrapper.findComponent(UsageStatsCards).props('rateWindow')).toEqual({ start, end, now: now.getTime() })
    expect(wrapper.get('[data-testid="usage-rpm"]').text()).toBe('1.00')
    expect(wrapper.get('[data-testid="usage-tpm"]').text()).toBe('100.0')
    expect(getStats).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('keeps old stats on their window while pending or failed and discards out-of-order responses', async () => {
    const now = new Date(2026, 10, 10, 6, 30)
    vi.setSystemTime(now)
    const wrapper = mountObserver()
    await flushPromises()
    const cards = () => wrapper.findComponent(UsageStatsCards)
    const originalStats = { ...cards().props('stats')! }
    const originalWindow = { ...cards().props('rateWindow')! }
    let resolveA!: (stats: unknown) => void
    let resolveB!: (stats: unknown) => void
    own.getStats.mockReturnValueOnce(new Promise(resolve => { resolveA = resolve }))
    own.getStats.mockReturnValueOnce(new Promise(resolve => { resolveB = resolve }))

    ;(wrapper.vm as any).onDateRangeChange({ startDate: '', endDate: '2026-11-05', preset: null })
    await flushPromises()
    expect(own.getStats).toHaveBeenLastCalledWith(expect.objectContaining({ start_date: '2026-11-03', end_date: '2026-11-05' }))
    expect(cards().props('stats')).toEqual(originalStats)
    expect(cards().props('rateWindow')).toEqual(originalWindow)

    const newerNow = new Date(2026, 10, 11, 7)
    vi.setSystemTime(newerNow)
    ;(wrapper.vm as any).onDateRangeChange({ startDate: '2026-11-04', endDate: '', preset: null })
    await flushPromises()
    expect(own.getStats).toHaveBeenLastCalledWith(expect.objectContaining({ start_date: '2026-11-04', end_date: '2026-11-11' }))
    expect(cards().props('stats')).toEqual(originalStats)
    expect(cards().props('rateWindow')).toEqual(originalWindow)

    const newerStats = { total_requests: 21000, total_tokens: 42000 }
    const newerWindow = { start: '2026-11-04', end: '2026-11-11', now: newerNow.getTime() }
    vi.setSystemTime(new Date(2026, 10, 12, 8))
    resolveB(newerStats)
    await flushPromises()
    expect(cards().props('stats')).toEqual(newerStats)
    expect(cards().props('rateWindow')).toEqual(newerWindow)
    expect(usagePerMinute(cards().props('stats')!.total_requests, cards().props('rateWindow'))).toBe(2)

    resolveA({ total_requests: 4320, total_tokens: 432000 })
    await flushPromises()
    expect(cards().props('stats')).toEqual(newerStats)
    expect(cards().props('rateWindow')).toEqual(newerWindow)

    const consoleError = vi.spyOn(console, 'error').mockImplementation(() => {})
    try {
      own.getStats.mockRejectedValueOnce(new Error('fixture stats unavailable'))
      ;(wrapper.vm as any).onDateRangeChange({ startDate: '', endDate: '', preset: null })
      await flushPromises()
      expect(consoleError).toHaveBeenCalled()
      expect(cards().props('stats')).toEqual(newerStats)
      expect(cards().props('rateWindow')).toEqual(newerWindow)
    } finally {
      consoleError.mockRestore()
      wrapper.unmount()
    }
  })

  it('uses own APIs for filters, charts and export, without admin actions', async () => {
    routeQuery.user_id = '999'
    const wrapper = mountObserver()
    await vi.advanceTimersByTimeAsync(150)
    await flushPromises()
    expect(own.list).toHaveBeenCalledWith(expect.objectContaining({ user_id: undefined }), expect.anything())
    expect(own.getStats).toHaveBeenCalled()
    expect(own.getModelStats).toHaveBeenCalled()
    expect(own.getSnapshotV2).toHaveBeenCalled()
    expect(wrapper.find('usage-cleanup-dialog-stub').exists()).toBe(false)
    expect(wrapper.find('user-balance-history-modal-stub').exists()).toBe(false)
    expect(wrapper.text()).not.toContain('usage.tabs.ranking')
    expect(wrapper.text()).not.toContain('connections.title')
    expect(wrapper.text()).not.toContain('latencyObservability.title')
    for (const name of ['model-distribution-chart-stub', 'group-distribution-chart-stub', 'endpoint-distribution-chart-stub']) {
      expect(wrapper.findComponent(name).props('enableBreakdown')).toBe(false)
    }
    await wrapper.find('.user-click').trigger('click')
    const filter = wrapper.findComponent(UsageFiltersStub)
    filter.vm.$emit('update:modelValue', { account_id: 7, group_id: 8, api_key_id: 9, model: 'gpt', start_date: '2026-09-01', end_date: '2026-09-02' })
    filter.vm.$emit('change')
    await flushPromises()
    expect(own.list).toHaveBeenLastCalledWith(expect.objectContaining({ account_id: 7, group_id: 8, api_key_id: 9 }), expect.anything())
    filter.vm.$emit('cleanup')
    filter.vm.$emit('export')
    await flushPromises()
    expect(own.list).toHaveBeenLastCalledWith(expect.objectContaining({ page_size: 100, exact_total: false, skip_total: true, account_id: 7 }), expect.anything())
    expect(saveAs).toHaveBeenCalled()
    const errorTab = wrapper.findAll('[data-testid="usage-detail-tab"]').find(tab => tab.text() === 'usage.tabs.errors')!
    await errorTab.trigger('click')
    await flushPromises()
    expect(own.listErrors).toHaveBeenCalledWith(expect.objectContaining({ start_date: '2026-09-01', account_id: 7, group_id: 8 }))
    for (const fn of [list, exportList, getStats, getModelStats, getSnapshotV2, reports.create, reports.get, reports.retry, getById, listErrorLogs]) expect(fn).not.toHaveBeenCalled()
    wrapper.unmount()
  })
  it('honors the user error visibility switch', async () => {
    own.settings.allow_user_view_error_requests = false
    const wrapper = mountObserver()
    await vi.advanceTimersByTimeAsync(150)
    await flushPromises()
    expect(wrapper.findAll('[data-testid="usage-detail-tab"]')).toHaveLength(1)
    expect(own.listErrors).not.toHaveBeenCalled()
    wrapper.unmount()
  })
})

describe('admin UsageView rolling 24 hour requests', () => {
  let wrapper: ReturnType<typeof mountRouteFilteredUsageView> | undefined
  const now = new Date('2026-10-01T00:01:02.123+09:00')

  beforeEach(() => {
    vi.useFakeTimers()
    vi.setSystemTime(now)
    Object.keys(routeQuery).forEach(key => delete routeQuery[key])
    list.mockReset().mockResolvedValue({ items: [], total: 0, pages: 0 })
    exportList.mockReset().mockResolvedValue({ items: [], total: 0, pages: 0 })
    listErrorLogs.mockReset().mockResolvedValue({ items: [], total: 0 })
  })
  afterEach(() => {
    wrapper?.unmount()
    wrapper = undefined
    Object.keys(routeQuery).forEach(key => delete routeQuery[key])
    vi.useRealTimers()
  })

  const expectRequests = (instant: Date) => {
    const end = new Date(Math.floor(instant.getTime() / 30_000) * 30_000)
    const range = { start_date: new Date(end.getTime() - 86_400_000).toISOString(), end_date: end.toISOString() }
    for (const request of [list, reports.create]) {
      expect(request.mock.lastCall?.[0]).toMatchObject(range)
      const params = request.mock.lastCall![0]
      expect(Date.parse(params.end_date) - Date.parse(params.start_date)).toBe(86_400_000)
    }
    expect(reports.create.mock.lastCall?.[0].granularity).toBe('hour')
    return range
  }

  it.each([
    ['rolling', '2026-09-30T00:01:00Z', '2026-10-01T00:01:00Z'],
    ['routed exact', '2026-09-30T00:00:00Z', '2026-10-01T00:00:00Z'],
    ['mixed', '2026-09-30', '2026-10-01T00:00:00Z'],
  ])('blocks %s cleanup until calendar dates are explicitly selected', async (_, start, end) => {
    if (start) routeQuery.start_date = start
    if (end) routeQuery.end_date = end
    listCleanupTasks.mockReset().mockResolvedValue({ items: [], total: 0 })
    createCleanupTask.mockReset()
    showWarning.mockClear()
    wrapper = mountRouteFilteredUsageView(true, true)
    await flushPromises()
    await wrapper.get('[data-test="cleanup-open"]').trigger('click')
    await flushPromises()
    expect(wrapper.findAll('button').some(b => b.text() === 'admin.usage.cleanup.submit')).toBe(false)
    expect(wrapper.find('[data-test="cleanup-confirm"]').exists()).toBe(false)
    expect(listCleanupTasks).not.toHaveBeenCalled()
    expect(createCleanupTask).not.toHaveBeenCalled()
    expect(showWarning).toHaveBeenCalledWith('admin.usage.cleanup.calendarRangeRequired')
  })

  it('submits unchanged natural dates after an explicit picker selection', async () => {
    listCleanupTasks.mockReset().mockResolvedValue({ items: [], total: 0 })
    createCleanupTask.mockReset().mockResolvedValue({ id: 1 })
    wrapper = mountRouteFilteredUsageView(true, true)
    await flushPromises()
    await wrapper.get('[data-test="cleanup-open"]').trigger('click')
    const picker = wrapper.findComponent(DateRangePicker)
    await picker.get('.date-picker-trigger').trigger('click')
    await picker.findAll('.date-picker-preset').find(b => b.text() === 'dates.today')!.trigger('click')
    await picker.get('.date-picker-apply').trigger('click')
    await flushPromises()
    await wrapper.get('[data-test="cleanup-open"]').trigger('click')
    await flushPromises()
    const dialog = wrapper.findComponent(UsageCleanupDialog)
    const today = `${now.getFullYear()}-${String(now.getMonth() + 1).padStart(2, '0')}-${String(now.getDate()).padStart(2, '0')}`
    expect(dialog.props()).toMatchObject({ show: true, startDate: today, endDate: today })
    await dialog.findAll('button').find(b => b.text() === 'admin.usage.cleanup.submit')!.trigger('click')
    await wrapper.get('[data-test="cleanup-confirm"]').trigger('click')
    await flushPromises()
    expect(createCleanupTask).toHaveBeenCalledOnce()
    expect(createCleanupTask).toHaveBeenCalledWith({ start_date: today, end_date: today, timezone: Intl.DateTimeFormat().resolvedOptions().timeZone })
  })

  it('defaults list, cards and charts to today', async () => {
    wrapper = mountRouteFilteredUsageView(true)
    vi.advanceTimersByTime(120)
    await flushPromises()
    const today = getTodayRangeDates(now)
    for (const request of [list, reports.create]) {
      expect(request.mock.lastCall?.[0]).toMatchObject({ start_date: today.start, end_date: today.end })
    }
    expect(wrapper.findComponent(DateRangePicker).get('.date-picker-trigger').text()).toContain('dates.today')
    expect(wrapper.findComponent(UsageStatsCards).props('stats')).toMatchObject({
      total_actual_cost: 3, total_cost: 12, total_account_cost: 5,
      average_user_upload_ms: 2000, average_processing_ms: 6000,
    })
    expect(wrapper.findComponent(UsageStatsCards).props('showRequestPhases')).toBe(true)
  })

  it('keeps the same 90-day report and detail cutoff when refreshed before and after the job ID arrives', async () => {
    const range = { start_date: '2026-07-01', end_date: '2026-09-28' }
    Object.assign(routeQuery, range)
    const ready = readyUsageReport(range)
    const id = 'ninety-days'
    let finish!: (value: unknown) => void
    reports.create.mockReturnValueOnce(new Promise(resolve => { finish = resolve }))
    reports.get.mockResolvedValueOnce({ ...ready, id })
    wrapper = mountRouteFilteredUsageView()
    await flushPromises()
    const cutoff = reports.create.mock.calls[0][0].as_of
    vi.setSystemTime(now.getTime() + 120_000)
    wrapper.vm.refreshData()
    finish({ id, status: 'pending', completed: 0, total: 2, start: ready.start, end: ready.end })
    await flushPromises()
    wrapper.vm.refreshData()
    await vi.advanceTimersByTimeAsync(1000)
    expect({
      creates: reports.create.mock.calls.length,
      pollIDs: reports.get.mock.calls.map(([jobID]) => jobID),
      detailCutoffs: list.mock.calls.map(([params]) => params.as_of),
    }).toEqual({ creates: 1, pollIDs: [id], detailCutoffs: [cutoff, cutoff, cutoff] })
  })

  it('refreshes the rolling window once and keeps pagination/export on that applied snapshot', async () => {
    routeQuery.start_date = new Date(now.getTime() - 86_400_000).toISOString()
    routeQuery.end_date = now.toISOString()
    wrapper = mountRouteFilteredUsageView()
    await flushPromises()
    ;(wrapper.vm as any).onDateRangeChange({ startDate: routeQuery.start_date, endDate: routeQuery.end_date, preset: 'last24Hours' })
    await flushPromises()
    const refreshedAt = new Date('2026-10-02T00:00:00.456+09:00')
    vi.setSystemTime(refreshedAt)
    ;(wrapper.vm as any).refreshData()
    await flushPromises()
    const range = expectRequests(refreshedAt)
    vi.setSystemTime(new Date('2026-10-02T00:05:00.789+09:00'))
    ;(wrapper.vm as any).handlePageChange(2)
    await flushPromises()
    expect(list.mock.lastCall?.[0]).toMatchObject({ ...range, page: 2 })
    await (wrapper.vm as any).exportToExcel()
    expect(exportList.mock.lastCall?.[0]).toMatchObject(range)
    expect((wrapper.vm as any).connectionFilters).toMatchObject({ start_time: range.start_date, end_time: range.end_date })
    ;(wrapper.vm as any).switchTab('errors')
    await flushPromises()
    expect(listErrorLogs.mock.lastCall?.[0]).toMatchObject({ start_time: range.start_date, end_time: range.end_date })
  })

  it('applies the actual picker selection after midnight and resets back to today', async () => {
    routeQuery.start_date = '2026-09-20'
    routeQuery.end_date = '2026-09-25'
    wrapper = mountRouteFilteredUsageView(true)
    await flushPromises()
    const picker = wrapper.findComponent(DateRangePicker)
    await picker.get('.date-picker-trigger').trigger('click')
    await picker.findAll('.date-picker-preset').find(b => b.text() === 'dates.last24Hours')!.trigger('click')
    await picker.get('.date-picker-apply').trigger('click')
    await flushPromises()
    expectRequests(now)
    const resetAt = new Date('2026-10-02T00:00:00.789+09:00')
    vi.setSystemTime(resetAt)
    ;(wrapper.vm as any).resetFilters()
    await flushPromises()
    const today = getTodayRangeDates(resetAt)
    for (const request of [list, reports.create]) {
      expect(request.mock.lastCall?.[0]).toMatchObject({ start_date: today.start, end_date: today.end })
    }
  })

  it('preserves manual/routed calendar dates on refresh', async () => {
    routeQuery.start_date = '2026-09-30'
    routeQuery.end_date = '2026-10-01'
    wrapper = mountRouteFilteredUsageView(true)
    await flushPromises()
    ;(wrapper.vm as any).refreshData()
    await flushPromises()
    for (const request of [list, reports.create]) {
      expect(request.mock.lastCall?.[0]).toMatchObject({ start_date: '2026-09-30', end_date: '2026-10-01' })
    }
    expect(wrapper.findComponent(DateRangePicker).get('.date-picker-trigger').text()).not.toContain('dates.last24Hours')
  })
})
