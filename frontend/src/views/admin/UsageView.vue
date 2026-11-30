<template>
  <AppLayout>
    <div class="space-y-6">
      <AdminUsageReportRetentionNotice
        v-if="activeTab !== 'traffic' && report?.retainedFrom.value"
        :retained-from="report.retainedFrom.value"
      />
      <UsageStatsCards
        v-if="activeTab !== 'traffic' && (!report || report.ready.value)"
        :stats="usageStats" :loading="endpointStatsLoading" :failed="statsFailed"
        show-rate
        show-request-phases
        :rate-window="usageStatsWindow"
        :notice-user-id="props.observerMode ? undefined : authStore.user?.id"
      />
      <!-- Charts Section -->
      <div v-if="activeTab !== 'traffic'" class="space-y-4">
        <div class="card p-4">
          <div class="flex flex-wrap items-center gap-4">
            <div class="flex items-center gap-2">
              <span class="text-sm font-medium text-gray-700 dark:text-gray-300">{{ t('admin.dashboard.timeRange') }}:</span>
              <DateRangePicker
                v-model:start-date="startDate"
                v-model:end-date="endDate"
                :rolling24-hours="!props.observerMode"
                @change="onDateRangeChange"
              />
            </div>
            <div class="ml-auto flex items-center gap-2">
              <span class="text-sm font-medium text-gray-700 dark:text-gray-300">{{ t('admin.dashboard.granularity') }}:</span>
              <div class="w-28">
                <Select v-model="granularity" :options="granularityOptions" @change="onGranularityChange" />
              </div>
            </div>
          </div>
        </div>
        <AdminUsageReportStatus
          v-if="report && !report.ready.value"
          :state="report.state.value" :completed="report.completed.value" :total="report.total.value"
          :error="report.error.value" @pause="report.pause" @resume="report.resume"
        />
        <div v-else class="grid grid-cols-1 gap-6 lg:grid-cols-2">
          <ModelDistributionChart
            v-model:source="modelDistributionSource"
            v-model:metric="modelDistributionMetric"
            :model-stats="requestedModelStats"
            :upstream-model-stats="upstreamModelStats"
            :mapping-model-stats="mappingModelStats"
            :loading="modelStatsLoading" :failed="modelStatsFailed"
            :show-source-toggle="true"
            :show-metric-toggle="true"
            :start-date="appliedQuery.start_date"
            :end-date="appliedQuery.end_date"
            :filters="breakdownFilters"
            :enable-breakdown="!props.observerMode && !filters.platform"
          />
          <GroupDistributionChart
            v-model:metric="groupDistributionMetric"
            :group-stats="groupStats"
            :loading="chartsLoading" :failed="chartsFailed"
            :show-metric-toggle="true"
            :start-date="appliedQuery.start_date"
            :end-date="appliedQuery.end_date"
            :filters="breakdownFilters"
            :enable-breakdown="!props.observerMode && !filters.platform"
          />
        </div>
        <div v-if="!report || report.ready.value" class="grid grid-cols-1 gap-6 lg:grid-cols-2">
          <EndpointDistributionChart
            v-model:source="endpointDistributionSource"
            v-model:metric="endpointDistributionMetric"
            :endpoint-stats="inboundEndpointStats"
            :upstream-endpoint-stats="upstreamEndpointStats"
            :endpoint-path-stats="endpointPathStats"
            :loading="endpointStatsLoading" :failed="statsFailed"
            :show-source-toggle="true"
            :show-metric-toggle="true"
            :title="t('usage.endpointDistribution')"
            :start-date="appliedQuery.start_date"
            :end-date="appliedQuery.end_date"
            :filters="breakdownFilters"
            :enable-breakdown="!props.observerMode && !filters.platform"
          />
          <TokenUsageTrend
            :trend-data="trendData"
            :loading="chartsLoading" :failed="chartsFailed"
            show-rate
            :rate-context="trendRateContext"
            :notice-user-id="props.observerMode ? undefined : authStore.user?.id"
          />
        </div>
      </div>
      <!-- 明细区：tab 栏 + 筛选 + 内容收进同一张卡片，消除割裂感 -->
      <div class="card">
        <div class="flex flex-wrap items-center border-b border-gray-200 px-2 dark:border-dark-700 sm:px-4">
          <button
            v-for="tab in detailTabs"
            :key="tab.key"
            type="button"
            data-testid="usage-detail-tab"
            class="-mb-px inline-flex items-center gap-1.5 border-b-2 px-3 py-3 text-sm font-medium transition-colors sm:px-4"
            :class="activeTab === tab.key
              ? 'border-primary-500 text-primary-600 dark:text-primary-400'
              : 'border-transparent text-gray-500 hover:border-gray-300 hover:text-gray-700 dark:text-gray-400 dark:hover:border-dark-500 dark:hover:text-gray-200'"
            @click="switchTab(tab.key)"
          >
            <Icon :name="tab.icon" size="sm" />
            {{ tab.label }}
          </button>
        </div>

        <UsageFilters v-if="activeTab !== 'traffic'" v-model="filters" ref="usageFiltersRef" flat :mode="activeTab" :notice-user-id="props.observerMode ? undefined : authStore.user?.id" class="border-b border-gray-100 dark:border-dark-700/50" :start-date="startDate" :end-date="endDate" :exporting="exporting" :model-options="modelNameOptions" @change="applyFilters" @refresh="refreshData" @reset="resetFilters" @cleanup="openCleanupDialog" @export="exportToExcel">
          <template #after-reset>
            <div v-if="activeTab === 'usage' || activeTab === 'errors'" class="relative" ref="columnDropdownRef">
              <button
                data-testid="usage-column-settings"
                @click="showColumnDropdown = !showColumnDropdown"
                class="btn btn-secondary px-2 md:px-3"
                :title="t('admin.users.columnSettings')"
              >
                <svg class="h-4 w-4 md:mr-1.5" fill="none" stroke="currentColor" viewBox="0 0 24 24" stroke-width="1.5">
                  <path stroke-linecap="round" stroke-linejoin="round" d="M9 4.5v15m6-15v15m-10.875 0h15.75c.621 0 1.125-.504 1.125-1.125V5.625c0-.621-.504-1.125-1.125-1.125H4.125C3.504 4.5 3 5.004 3 5.625v12.75c0 .621.504 1.125 1.125 1.125z" />
                </svg>
                <span class="hidden md:inline">{{ t('admin.users.columnSettings') }}</span>
              </button>
              <div
                v-if="showColumnDropdown"
                class="absolute right-0 top-full z-50 mt-1 max-h-80 w-48 overflow-y-auto rounded-lg border border-gray-200 bg-white py-1 shadow-lg dark:border-dark-600 dark:bg-dark-800"
              >
                <button
                  v-for="col in currentToggleableColumns"
                  :key="col.key"
                  :data-testid="`usage-column-toggle-${col.key}`"
                  @click="toggleCurrentColumn(col.key)"
                  class="flex w-full items-center justify-between px-4 py-2 text-left text-sm text-gray-700 hover:bg-gray-100 dark:text-gray-300 dark:hover:bg-dark-700"
                >
                  <span>{{ col.label }}</span>
                  <Icon
                    v-if="isCurrentColumnVisible(col.key)"
                    name="check"
                    size="sm"
                    class="text-primary-500"
                    :stroke-width="2"
                  />
                </button>
              </div>
            </div>
          </template>
        </UsageFilters>

        <div v-show="activeTab === 'usage'" class="overflow-hidden rounded-b-2xl">
          <UsageTable
            enable-timing-details
            :show-cache-billing="!props.observerMode"
            :notice-user-id="props.observerMode ? undefined : authStore.user?.id"
            flat
            :data="usageLogs"
            :loading="loading"
            :columns="visibleColumns"
            :server-side-sort="true"
            :default-sort-key="'created_at'"
            :default-sort-order="'desc'"
            :cache-rate-audience="props.observerMode ? 'user' : 'admin'"
            @sort="handleSort"
            @userClick="handleUserClick"
            @ipGeoBatchFailed="handleIpGeoBatchFailed"
          />
          <Pagination v-if="pagination.total > 0" :page="pagination.page" :total="pagination.total" :total-is-lower-bound="totalIsLowerBound" :page-size="pagination.page_size" @update:page="handlePageChange" @update:pageSize="handlePageSizeChange" />
        </div>
        <div v-show="activeTab === 'errors'" class="overflow-hidden rounded-b-2xl">
          <OpsErrorLogTable
            flat
            :rows="errRows" :total="errTotal" :loading="errLoading"
            :page="errPage" :page-size="errPageSize"
            :visible-column-keys="errVisibleColumnKeys"
            :user-clickable="!props.observerMode"
            :summary-only="props.observerMode"
            @userClick="handleUserClick"
            @openErrorDetail="openError"
            @sort="onErrSort"
            @update:page="onErrPage"
            @update:pageSize="onErrPageSize"
            @ipGeoBatchFailed="handleIpGeoBatchFailed" />
        </div>
        <UsageConnections
          v-if="!props.observerMode && activeTab === 'connections'"
          :filters="connectionFilters"
          :refresh-key="connectionRefreshKey"
        />
        <TrafficPanel v-if="!props.observerMode && activeTab === 'traffic'" admin />
        <LatencyObservabilityPanel
          v-if="!props.observerMode && activeTab === 'latency'"
          flat
          hide-title
          :start-date="appliedQuery.start_date"
          :end-date="appliedEndTime"
          :model="filters.model"
          :user-id="filters.user_id"
          :api-key-id="filters.api_key_id"
          :account-id="filters.account_id"
          :group-id="filters.group_id"
          :refresh-token="connectionRefreshKey"
        />
        <!-- 懒挂载：首次切到该 tab 才请求排行数据，之后随筛选自动刷新 -->
        <div v-if="!props.observerMode && rankingMounted" v-show="activeTab === 'ranking'" class="overflow-hidden rounded-b-2xl">
          <UserTokenRanking
            :refresh-token="connectionRefreshKey"
            :start-date="appliedQuery.start_date"
            :end-date="appliedQuery.end_date"
            :filters="breakdownFilters"
            :model="appliedQuery.model"
            @select-user="handleRankingSelectUser"
          />
        </div>
      </div>
      <OpsErrorDetailModal v-if="!props.observerMode" v-model:show="showErrorModal" :error-id="selectedErrorId" :error-type="'request'" />
    </div>
  </AppLayout>
  <UsageExportProgress :show="exporting" :progress="exportProgress.progress" :current="exportProgress.current" :total="exportProgress.total" estimated-time="" @cancel="cancelExport" />
  <UsageCleanupDialog
    v-if="!props.observerMode && cleanupUsesCalendarDates"
    :show="cleanupDialogVisible"
    :filters="filters"
    :start-date="startDate"
    :end-date="endDate"
    @close="cleanupDialogVisible = false"
  />
  <!-- Balance history modal triggered from usage table user click -->
  <UserBalanceHistoryModal
    v-if="!props.observerMode"
    :show="showBalanceHistoryModal"
    :user="balanceHistoryUser"
    :hide-actions="true"
    @close="showBalanceHistoryModal = false; balanceHistoryUser = null"
  />
</template>

<script setup lang="ts">
import { usageSessionText, usageRequestSourceText } from '@/utils/usageClientContext'
import { alignedRangeNow, getRollingRangeDates, getTodayRangeDates } from '@/utils/dateRange'
import { ref, reactive, computed, onMounted, onUnmounted, watch, provide } from 'vue'
import { observerUsageAPI } from '@/api/observerUsage'
import { observerUsageContext } from '@/components/admin/usage/observerUsageContext'
import { useI18n } from 'vue-i18n'
import { useAuthStore } from '@/stores/auth'
import { saveAs } from 'file-saver'
import { useRoute } from 'vue-router'
import { useAppStore } from '@/stores/app'; import { adminAPI } from '@/api/admin'; import { adminUsageAPI } from '@/api/admin/usage'
import { useUsagePagination } from '@/composables/useUsagePagination'
import { readUsageExportPages, useUsageExportProgress } from '@/composables/useUsageExport'
import { buildUsageReportQuery, readPendingReportCutoff, useAdminUsageReport } from '@/composables/useAdminUsageReport'
import AdminUsageReportStatus from '@/components/admin/usage/AdminUsageReportStatus.vue'
import AdminUsageReportRetentionNotice from '@/components/admin/usage/AdminUsageReportRetentionNotice.vue'
import { formatReasoningEffort } from '@/utils/format'
import { formatUsageCacheRate, showUsageCacheRate } from '@/utils/usageCacheRate'
import { resolveUsageRequestType, requestTypeToLegacyStream } from '@/utils/usageRequestType'
import { resolveUsageStatsWindow, type UsageRateWindow, type UsageTrendRateContext } from '@/utils/usageRate'
import AppLayout from '@/components/layout/AppLayout.vue'; import Pagination from '@/components/common/Pagination.vue'; import Select from '@/components/common/Select.vue'; import DateRangePicker from '@/components/common/DateRangePicker.vue'
import UsageStatsCards from '@/components/admin/usage/UsageStatsCards.vue'; import UsageFilters from '@/components/admin/usage/UsageFilters.vue'
import UsageTable from '@/components/admin/usage/UsageTable.vue'; import UsageExportProgress from '@/components/admin/usage/UsageExportProgress.vue'
import UsageConnections from '@/components/admin/usage/UsageConnections.vue'
import LatencyObservabilityPanel from '@/components/admin/usage/LatencyObservabilityPanel.vue'
import TrafficPanel from '@/components/usage/TrafficPanel.vue'
import UserTokenRanking from '@/components/admin/usage/UserTokenRanking.vue'
import UsageCleanupDialog from '@/components/admin/usage/UsageCleanupDialog.vue'
import UserBalanceHistoryModal from '@/components/admin/user/UserBalanceHistoryModal.vue'
import OpsErrorLogTable from '@/views/admin/ops/components/OpsErrorLogTable.vue'
import OpsErrorDetailModal from '@/views/admin/ops/components/OpsErrorDetailModal.vue'
import { listErrorLogs } from '@/api/admin/ops'
import type { OpsErrorLog } from '@/api/admin/ops'
import ModelDistributionChart from '@/components/charts/ModelDistributionChart.vue'; import GroupDistributionChart from '@/components/charts/GroupDistributionChart.vue'; import TokenUsageTrend from '@/components/charts/TokenUsageTrend.vue'
import EndpointDistributionChart from '@/components/charts/EndpointDistributionChart.vue'
import Icon from '@/components/icons/Icon.vue'
import type { AdminUsageLog, FullAdminUsageLog, TrendDataPoint, ModelStat, GroupStat, EndpointStat, AdminUser } from '@/types'; import type { AdminUsageStatsResponse, AdminUsageQueryParams } from '@/api/admin/usage'

const props = withDefaults(defineProps<{ observerMode?: boolean }>(), { observerMode: false })
provide(observerUsageContext, props.observerMode)
const { t } = useI18n()
const appStore = useAppStore()
const authStore = useAuthStore()
const report = props.observerMode ? null : useAdminUsageReport(() => authStore.user?.id)
type DistributionMetric = 'tokens' | 'actual_cost'
type EndpointSource = 'inbound' | 'upstream' | 'path'
type ModelDistributionSource = 'requested' | 'upstream' | 'mapping'
const route = useRoute()
const usageStats = ref<AdminUsageStatsResponse | null>(null); const usageStatsWindow = ref<UsageRateWindow | null>(null); const usageLogs = ref<FullAdminUsageLog[]>([]); const loading = ref(false); const exporting = ref(false)
const trendData = ref<TrendDataPoint[]>([]); const trendRateRequest = ref<Pick<UsageTrendRateContext, 'window' | 'granularity'> | null>(null); const requestedModelStats = ref<ModelStat[]>([]); const upstreamModelStats = ref<ModelStat[]>([]); const mappingModelStats = ref<ModelStat[]>([]); const groupStats = ref<GroupStat[]>([]); const chartsLoading = ref(false); const modelStatsLoading = ref(false); const granularity = ref<'day' | 'hour'>('hour')
// Bucket labels are in the server zone. Public settings can load after the trend,
// so read them live; until then the tooltip shows the rates as unknown.
const trendRateContext = computed<UsageTrendRateContext | null>(() => trendRateRequest.value && {
  ...trendRateRequest.value,
  serverTimezone: appStore.cachedPublicSettings?.server_timezone ?? null,
  serverUTCOffset: appStore.cachedPublicSettings?.server_utc_offset ?? null,
})
const modelDistributionMetric = ref<DistributionMetric>('tokens')
const modelDistributionSource = ref<ModelDistributionSource>('requested')
const loadedModelSources = reactive<Record<ModelDistributionSource, boolean>>({
  requested: false,
  upstream: false,
  mapping: false,
})
const groupDistributionMetric = ref<DistributionMetric>('tokens')
const endpointDistributionMetric = ref<DistributionMetric>('tokens')
const endpointDistributionSource = ref<EndpointSource>('inbound')
const inboundEndpointStats = ref<EndpointStat[]>([])
const upstreamEndpointStats = ref<EndpointStat[]>([])
const endpointPathStats = ref<EndpointStat[]>([])
const endpointStatsLoading = ref(false)
let abortController: AbortController | null = null; let exportAbortController: AbortController | null = null
let chartReqSeq = 0
let statsReqSeq = 0
let modelStatsReqSeq = 0
const exportProgress = useUsageExportProgress()
const cleanupDialogVisible = ref(false)
// Balance history modal state
const showBalanceHistoryModal = ref(false)
const balanceHistoryUser = ref<AdminUser | null>(null)

const breakdownFilters = computed(() => {
  const { model, platform, user_id, api_key_id, account_id, group_id, request_type, stream,
    native_compaction_v2, billing_type, billing_mode, upstream_model_mismatch, request_id, as_of } = appliedQuery.value
  return { model, platform, user_id, api_key_id, account_id, group_id, request_type, stream: request_type ? undefined : stream,
    native_compaction_v2, billing_type, billing_mode, upstream_model_mismatch, request_id, as_of }
})

const modelNameOptions = computed(() =>
  Array.from(new Set(requestedModelStats.value.map((m) => m.model).filter(Boolean))).sort()
)

const handleUserClick = async (userId: number) => {
  if (props.observerMode) return
  try {
    const user = await adminAPI.users.getById(userId, true)
    balanceHistoryUser.value = user
    showBalanceHistoryModal.value = true
  } catch {
    appStore.showError(t('admin.usage.failedToLoadUser'))
  }
}

// Drill down from the per-user token ranking: scope the whole usage view to
// that user and jump to the usage-detail tab so the drill-down is visible.
const handleRankingSelectUser = (userId: number, email: string) => {
  if (props.observerMode) return
  filters.value = { ...filters.value, user_id: userId }
  usageFiltersRef.value?.setUserKeyword?.(email || '')
  activeTab.value = 'usage'
  applyFilters()
}

const granularityOptions = computed(() => [{ value: 'day', label: t('admin.dashboard.day') }, { value: 'hour', label: t('admin.dashboard.hour') }])
// Use local timezone to avoid UTC timezone issues
const formatLD = (d: Date) => {
  const year = d.getFullYear()
  const month = String(d.getMonth() + 1).padStart(2, '0')
  const day = String(d.getDate()).padStart(2, '0')
  return `${year}-${month}-${day}`
}
const calendarDate = (value: string) => value.includes('T') ? formatLD(new Date(value)) : value
const getGranularityForRange = (start: string, end: string): 'day' | 'hour' => {
  const startTime = new Date(start.includes('T') ? start : `${start}T00:00:00`).getTime()
  const endTime = new Date(end.includes('T') ? end : `${end}T00:00:00`).getTime()
  const daysDiff = Math.ceil((endTime - startTime) / (1000 * 60 * 60 * 24))
  return daysDiff <= 1 ? 'hour' : 'day'
}
const defaultRange = getTodayRangeDates()
const startDate = ref(defaultRange.start); const endDate = ref(defaultRange.end)
const cleanupUsesCalendarDates = computed(() =>
  /^\d{4}-\d{2}-\d{2}$/.test(startDate.value) && /^\d{4}-\d{2}-\d{2}$/.test(endDate.value)
)
const datePreset = ref<string | null>('today')
const filters = ref<AdminUsageQueryParams>({ user_id: undefined, model: undefined, group_id: undefined, request_type: undefined, native_compaction_v2: null, billing_type: null, start_date: startDate.value, end_date: endDate.value })
const { pagination, acceptPage, statsTotal, resetTotals, totalIsLowerBound, anchor } = useUsagePagination()
const appliedQuery = ref<AdminUsageQueryParams & { start_date: string; end_date: string }>({
  start_date: startDate.value, end_date: endDate.value,
})
const sortState = reactive({
  sort_by: 'created_at',
  sort_order: 'desc' as 'asc' | 'desc'
})

const getSingleQueryValue = (value: string | null | Array<string | null> | undefined): string | undefined => {
  if (Array.isArray(value)) return value.find((item): item is string => typeof item === 'string' && item.length > 0)
  return typeof value === 'string' && value.length > 0 ? value : undefined
}

const getNumericQueryValue = (value: string | null | Array<string | null> | undefined): number | undefined => {
  const raw = getSingleQueryValue(value)
  if (!raw) return undefined
  const parsed = Number(raw)
  return Number.isFinite(parsed) ? parsed : undefined
}

const applyRouteQueryFilters = () => {
  const queryStartDate = getSingleQueryValue(route.query.start_date)
  const queryEndDate = getSingleQueryValue(route.query.end_date)
  const queryUserId = props.observerMode ? undefined : getNumericQueryValue(route.query.user_id)

  if (queryStartDate || queryEndDate) {
    datePreset.value = null
    // A partial calendar-date link keeps the old default for its missing day.
    startDate.value = calendarDate(startDate.value)
    endDate.value = calendarDate(endDate.value)
  }

  if (queryStartDate) {
    startDate.value = queryStartDate
  }
  if (queryEndDate) {
    endDate.value = queryEndDate
  }

  filters.value = {
    ...filters.value,
    user_id: queryUserId,
    start_date: startDate.value,
    end_date: endDate.value
  }
  granularity.value = getGranularityForRange(startDate.value, endDate.value)
}

const loadRouteUserFilterLabel = async () => {
  if (props.observerMode) return
  const requestedUserId = filters.value.user_id
  if (!requestedUserId) return
  const userSearchRevision = usageFiltersRef.value?.getUserSearchRevision?.()

  const routeUserFilterIsCurrent = () => (
    filters.value.user_id === requestedUserId
    && usageFiltersRef.value?.getUserSearchRevision?.() === userSearchRevision
  )

  try {
    const user = await adminAPI.users.getById(requestedUserId, true)
    if (!routeUserFilterIsCurrent()) return
    usageFiltersRef.value?.setUserKeyword?.(user.email || String(requestedUserId))
  } catch {
    if (!routeUserFilterIsCurrent()) return
    usageFiltersRef.value?.setUserKeyword?.(String(requestedUserId))
  }
}

const onDateRangeChange = (range: { startDate: string; endDate: string; preset: string | null }) => {
  datePreset.value = range.preset
  startDate.value = range.startDate
  endDate.value = range.endDate
  filters.value = {
    ...filters.value,
    start_date: range.startDate,
    end_date: range.endDate
  }
  granularity.value = getGranularityForRange(range.startDate, range.endDate)
  applyFilters()
}

// Refresh relative presets once per action so every read shares the same range.
// Pagination, sorting and export keep the applied snapshot stable.
const refreshRollingRange = () => {
  if ((filters.value.start_date && filters.value.start_date !== startDate.value) ||
      (filters.value.end_date && filters.value.end_date !== endDate.value)) {
    datePreset.value = null
    startDate.value = filters.value.start_date || startDate.value
    endDate.value = filters.value.end_date || endDate.value
    return
  }
  if (datePreset.value !== 'today' && (props.observerMode || datePreset.value !== 'last24Hours')) return
  const range = datePreset.value === 'today' ? getTodayRangeDates() : getRollingRangeDates()
  startDate.value = range.start
  endDate.value = range.end
  filters.value = { ...filters.value, start_date: range.start, end_date: range.end }
}

const buildUsageListParams = (page: number, pageSize: number): AdminUsageQueryParams => ({
  ...appliedQuery.value,
  page,
  page_size: pageSize,
  exact_total: false,
  skip_total: true,
  sort_by: sortState.sort_by,
  sort_order: sortState.sort_order,
})

const loadLogs = async () => {
  abortController?.abort()
  const controller = new AbortController()
  abortController = controller
  loading.value = true
  try {
    const list = props.observerMode ? observerUsageAPI.list : adminAPI.usage.list
    const params = anchor.request(buildUsageListParams(pagination.page, pagination.page_size))
    const res = await list(params, { signal: controller.signal })
    if (!controller.signal.aborted) {
      usageLogs.value = res.items
      anchor.remember(params, res.items)
      acceptPage(res.total)
    }
  } catch (error) {
    if (!controller.signal.aborted) {
      usageLogs.value = []
      appStore.showError(t('usage.failedToLoad'))
    }
  } finally {
    if (abortController === controller) loading.value = false
  }
}

const modelStatsFailed = ref(false)
const chartsFailed = ref(false)
const statsFailed = ref(false)

const assignStats = (stats: AdminUsageStatsResponse, window: UsageRateWindow) => {
  usageStats.value = stats
  usageStatsWindow.value = window
  statsTotal.value = stats.total_requests
  inboundEndpointStats.value = stats.endpoints ?? []
  upstreamEndpointStats.value = stats.upstream_endpoints ?? []
  endpointPathStats.value = stats.endpoint_paths ?? []
}

if (report) {
  watch(report.ready, ready => {
    if (!ready) return
    const { result, start, end, granularity } = ready
    const window = { start, end, now: Date.parse(end) }
    assignStats(result.stats, window)
    requestedModelStats.value = result.models.requested
    upstreamModelStats.value = result.models.upstream
    mappingModelStats.value = result.models.mapping
    groupStats.value = result.groups
    trendData.value = result.trend
    trendRateRequest.value = { window, granularity }
  })
}

const loadStats = async () => {
  const seq = ++statsReqSeq
  const query = appliedQuery.value
  const window = { start: query.start_date, end: query.end_date, now: Date.parse(query.as_of!) }
  endpointStatsLoading.value = true
  statsFailed.value = false
  try {
    const stats = await observerUsageAPI.getStats(query)
    if (seq === statsReqSeq) assignStats(stats, window)
  } catch (error) {
    if (seq !== statsReqSeq) return
    console.error('Failed to load usage stats:', error)
    statsFailed.value = true
  } finally {
    if (seq === statsReqSeq) endpointStatsLoading.value = false
  }
}

const loadModelStats = async (source: ModelDistributionSource) => {
  const seq = ++modelStatsReqSeq
  modelStatsFailed.value = false
  modelStatsLoading.value = !loadedModelSources[source]
  if (loadedModelSources[source]) return
  try {
    const { models } = await observerUsageAPI.getModelStats({ ...appliedQuery.value, model_source: source })
    if (seq !== modelStatsReqSeq) return
    const rows = { requested: requestedModelStats, upstream: upstreamModelStats, mapping: mappingModelStats }
    rows[source].value = models ?? []
    loadedModelSources[source] = true
  } catch (error) {
    if (seq !== modelStatsReqSeq) return
    console.error('Failed to load model stats:', error)
    modelStatsFailed.value = true
  } finally {
    if (seq === modelStatsReqSeq) modelStatsLoading.value = false
  }
}

const loadChartData = async () => {
  const seq = ++chartReqSeq
  chartsLoading.value = true
  chartsFailed.value = false
  const query = appliedQuery.value
  const step = granularity.value
  try {
    const snapshot = await observerUsageAPI.getSnapshotV2({
      ...query, granularity: step, include_trend: true, include_model_stats: false, include_group_stats: true,
      include_stats: false, include_users_trend: false,
    })
    if (seq !== chartReqSeq) return
    trendData.value = snapshot.trend ?? []
    groupStats.value = snapshot.groups ?? []
    trendRateRequest.value = {
      window: { start: query.start_date, end: query.end_date, now: Date.parse(query.as_of!) },
      granularity: step,
    }
  } catch (error) {
    if (seq !== chartReqSeq) return
    console.error('Failed to load chart data:', error)
    chartsFailed.value = true
  } finally {
    if (seq === chartReqSeq) chartsLoading.value = false
  }
}

const reportSelection = computed(() => JSON.stringify([
  authStore.user?.id, buildUsageReportQuery({ ...filters.value, as_of: undefined }, granularity.value),
]))
let appliedReportSelection: string | undefined

const loadUsage = (force = false) => {
  if (force && report && reportSelection.value === appliedReportSelection &&
      ['loading', 'pending', 'running'].includes(report.state.value)) {
    // The existing POST or poll owns the cutoff, including before the first job ID arrives.
    void loadLogs()
    return
  }
  if (force) refreshRollingRange()
  resetTotals()
  const now = alignedRangeNow()
  if (report) {
    const { start, end } = resolveUsageStatsWindow({
      start: filters.value.start_date, end: filters.value.end_date, now: now.getTime(),
    }, 'admin')
    const base = buildUsageReportQuery({ ...filters.value, start_date: start, end_date: end }, granularity.value)
    const owner = authStore.user?.id
    const restored = owner != null ? readPendingReportCutoff(owner, base) : undefined
    const query = { ...base, as_of: restored ?? now.toISOString() }
    appliedReportSelection = reportSelection.value
    appliedQuery.value = query
    if (force && !restored) void report.start(query, 'refresh')
    else void report.start(query)
  } else {
    const { start, end } = resolveUsageStatsWindow({
      start: filters.value.start_date, end: filters.value.end_date, now: now.getTime(),
    }, 'observer')
    const { request_type, stream } = filters.value
    appliedQuery.value = {
      ...filters.value, start_date: start, end_date: end, as_of: now.toISOString(),
      stream: request_type ? requestTypeToLegacyStream(request_type) ?? undefined : stream,
    }
    loadedModelSources.requested = loadedModelSources.upstream = loadedModelSources.mapping = false
    void loadStats()
    void loadModelStats(modelDistributionSource.value)
    void loadChartData()
  }
  void loadLogs()
}

const onGranularityChange = () => {
  if (report) loadUsage()
  else void loadChartData()
}
const applyFilters = () => {
  refreshRollingRange()
  pagination.page = 1
  loadUsage()
  errPage.value = 1
  if (activeTab.value === 'errors') {
    loadAdminErrors()
  } else {
    errRows.value = []
  }
}
const refreshData = () => {
  connectionRefreshKey.value++
  loadUsage(true)
  if (activeTab.value === 'errors') loadAdminErrors()
}
const resetFilters = () => {
  datePreset.value = 'today'
  const range = getTodayRangeDates()
  startDate.value = range.start
  endDate.value = range.end
  filters.value = { start_date: startDate.value, end_date: endDate.value, request_type: undefined, native_compaction_v2: null, billing_type: null, billing_mode: undefined }
  granularity.value = getGranularityForRange(startDate.value, endDate.value)
  applyFilters()
}
const handlePageChange = (p: number) => { pagination.page = p; loadLogs() }
const handlePageSizeChange = (s: number) => { anchor.reset(); pagination.page_size = s; pagination.page = 1; loadLogs() }
const handleSort = (key: string, order: 'asc' | 'desc') => {
  anchor.reset()
  sortState.sort_by = key
  sortState.sort_order = order
  pagination.page = 1
  loadLogs()
}

const handleIpGeoBatchFailed = () => {
  appStore.showError(t('usage.ipGeo.batchFailed'))
}
const cancelExport = () => exportAbortController?.abort()
const openCleanupDialog = () => {
  if (props.observerMode) return
  if (filters.value.platform) {
    appStore.showWarning(t('admin.usage.platformCleanupUnavailable'))
    return
  }
  if (!cleanupUsesCalendarDates.value) {
    appStore.showWarning(t('admin.usage.cleanup.calendarRangeRequired'))
    return
  }
  cleanupDialogVisible.value = true
}
const getRequestTypeLabel = (log: AdminUsageLog): string => {
  const requestType = resolveUsageRequestType(log)
  if (requestType === 'cyber') return t('usage.cyber')
  if (requestType === 'live') return t('usage.live')
  if (requestType === 'ws_v2') return t('usage.ws')
  if (requestType === 'stream') return t('usage.stream')
  if (requestType === 'sync') return t('usage.sync')
  return t('usage.unknown')
}

const exportToExcel = async () => {
  if (exporting.value) return
  exporting.value = true
  const c = new AbortController(); exportAbortController = c
  const exportParams = buildUsageListParams(1, 100)
  exportProgress.start(report ? report.ready.value?.result.stats.total_requests : statsTotal.value)
  try {
    const list = props.observerMode ? observerUsageAPI.list : adminUsageAPI.list
    const XLSX = await import('xlsx')
    const withCacheRate = showUsageCacheRate(appStore.cachedPublicSettings, props.observerMode ? 'user' : 'admin')
    const headers = [
      t('usage.time'), t('admin.usage.user'), t('admin.usage.username'), t('usage.apiKeyFilter'),
      t('admin.usage.account'), t('usage.requestedModel'), t('usage.sentUpstreamModel'), t('usage.upstreamResponseModel'), t('usage.upstreamModelMismatch'), t('usage.requestedReasoningEffort'), t('usage.reasoningEffort'), t('admin.usage.group'),
      t('usage.attribution.session'), t('usage.attribution.source'),
      t('usage.inboundEndpoint'), t('usage.upstreamEndpoint'),
      t('usage.type'),
      t('admin.usage.inputTokens'), t('admin.usage.outputTokens'),
      t('admin.usage.cacheReadTokens'), t('admin.usage.cacheCreationTokens'),
      ...(withCacheRate ? [t('usage.latencyCacheRate')] : []),
      t('admin.usage.inputCost'), t('admin.usage.outputCost'),
      t('admin.usage.cacheReadCost'), t('admin.usage.cacheCreationCost'),
      t('usage.rate'), t('usage.accountMultiplier'), t('usage.original'), t('usage.userBilled'), t('usage.accountBilled'),
      t('usage.firstToken'), t('usage.duration'),
      t('admin.usage.requestId'), t('admin.usage.upstreamRequestId'), t('usage.userAgent'), t('admin.usage.ipAddress')
    ]
    const ws = XLSX.utils.aoa_to_sheet([headers])
    for await (const { items, hasMore } of readUsageExportPages(exportParams, params => list(params, { signal: c.signal }))) {
      if (c.signal.aborted) break
      const rows = items.map(log => [
        log.created_at, log.user?.email || '', log.user?.username?.trim() || '', log.api_key?.name || '', log.account?.name || '', log.model,
        log.upstream_model || log.model, log.upstream_response_model || '', log.upstream_model_mismatch == null ? '' : t(log.upstream_model_mismatch ? 'common.yes' : 'common.no'), formatReasoningEffort(log.reasoning_effort), formatReasoningEffort(log.upstream_reasoning_effort || log.reasoning_effort), log.group?.name || '',
        usageSessionText(log, t), usageRequestSourceText(log, t),
        log.inbound_endpoint || '', log.upstream_endpoint || '', getRequestTypeLabel(log),
        log.input_tokens, log.output_tokens, log.cache_read_tokens, log.cache_creation_tokens,
        ...(withCacheRate ? [formatUsageCacheRate(log) ?? ''] : []),
        log.input_cost?.toFixed(6) ?? '', log.output_cost?.toFixed(6) ?? '',
        log.cache_read_cost?.toFixed(6) ?? '', log.cache_creation_cost?.toFixed(6) ?? '',
        log.rate_multiplier?.toPrecision(4) || '1.00', (log.account_rate_multiplier ?? 1).toPrecision(4),
        log.total_cost?.toFixed(6) ?? '', log.actual_cost?.toFixed(6) ?? '',
        (log.account_stats_cost ?? log.total_cost) == null ? '' : ((log.account_stats_cost ?? log.total_cost) * (log.account_rate_multiplier ?? 1)).toFixed(6), log.first_token_ms ?? '', log.duration_ms,
        log.request_id || '', log.upstream_request_id || '', log.user_agent || '', log.ip_address || ''
      ])
      if (rows.length) {
        XLSX.utils.sheet_add_aoa(ws, rows, { origin: -1 })
      }
      exportProgress.add(rows.length, hasMore)
    }
    if(!c.signal.aborted) {
      const wb = XLSX.utils.book_new()
      XLSX.utils.book_append_sheet(wb, ws, 'Usage')
      saveAs(new Blob([XLSX.write(wb, { bookType: 'xlsx', type: 'array' })], { type: 'application/vnd.openxmlformats-officedocument.spreadsheetml.sheet' }), `usage_${exportParams.start_date}_to_${exportParams.end_date}.xlsx`)
      appStore.showSuccess(t('usage.exportSuccess'))
    }
  } catch (error) { if (!c.signal.aborted) { console.error('Failed to export:', error); appStore.showError(t('usage.exportFailed')) } }
  finally { if(exportAbortController === c) { exportAbortController = null; exporting.value = false } }
}

// Column visibility
const ALWAYS_VISIBLE = ['user', 'created_at']
const DEFAULT_HIDDEN_COLUMNS = ['request_id', 'upstream_request_id', 'user_agent']
const HIDDEN_COLUMNS_KEY = 'usage-hidden-columns'
const HIDDEN_COLUMNS_VERSION_KEY = 'usage-hidden-columns-version'
// 隐藏列版本链：每级只把当级新增列加入隐藏集，不重置用户已显式打开的列。
const HIDDEN_COLUMNS_PREV_VERSION = 'request-id-hidden-by-default'
const HIDDEN_COLUMNS_CURRENT_VERSION = 'upstream-request-id-hidden-by-default'

const allColumns = computed(() => [
  { key: 'user', label: t('admin.usage.user'), sortable: false },
  { key: 'username', label: t('admin.usage.username'), sortable: false },
  { key: 'api_key', label: t('usage.apiKeyFilter'), sortable: false },
  { key: 'account', label: t('admin.usage.account'), sortable: false },
  { key: 'model', label: t('usage.model'), sortable: true },
  { key: 'session_id', label: t('usage.attribution.session'), sortable: false },
  { key: 'request_source', label: t('usage.attribution.source'), sortable: false },
  { key: 'reasoning_effort', label: t('usage.reasoningEffort'), sortable: false },
  { key: 'endpoint', label: t('usage.endpoint'), sortable: false },
  { key: 'group', label: t('admin.usage.group'), sortable: false },
  { key: 'stream', label: t('usage.type'), sortable: false },
  { key: 'billing_mode', label: t('admin.usage.billingMode'), sortable: false },
  { key: 'tokens', label: t('usage.tokens'), sortable: false },
  { key: 'cost', label: t('usage.cost'), sortable: false },
  { key: 'latency', label: t('usage.latency'), sortable: false },
  { key: 'created_at', label: t('usage.time'), sortable: true },
  { key: 'request_id', label: t('admin.usage.requestId'), sortable: false },
  { key: 'upstream_request_id', label: t('admin.usage.upstreamRequestId'), sortable: false },
  { key: 'user_agent', label: t('usage.userAgent'), sortable: false },
  { key: 'ip_address', label: t('admin.usage.ipAddress'), sortable: false }
])

const hiddenColumns = reactive<Set<string>>(new Set())

const toggleableColumns = computed(() =>
  allColumns.value.filter(col => !ALWAYS_VISIBLE.includes(col.key))
)

const visibleColumns = computed(() =>
  allColumns.value.filter(col =>
    ALWAYS_VISIBLE.includes(col.key) || !hiddenColumns.has(col.key)
  )
)

const isColumnVisible = (key: string) => !hiddenColumns.has(key)

const toggleColumn = (key: string) => {
  if (hiddenColumns.has(key)) {
    hiddenColumns.delete(key)
  } else {
    hiddenColumns.add(key)
  }
  try {
    localStorage.setItem(HIDDEN_COLUMNS_KEY, JSON.stringify([...hiddenColumns]))
    localStorage.setItem(HIDDEN_COLUMNS_VERSION_KEY, HIDDEN_COLUMNS_CURRENT_VERSION)
  } catch (e) {
    console.error('Failed to save columns:', e)
  }
}

// ---- 错误请求 tab 列设置(与用量明细同机制,独立存储) ----
const ERR_ALWAYS_VISIBLE = ['user', 'status', 'created_at', 'actions']
const ERR_DEFAULT_HIDDEN_COLUMNS = ['user_agent']
const ERR_HIDDEN_COLUMNS_KEY = 'usage-error-hidden-columns'

// key 集合须与 OpsErrorLogTable 内部 allColumns 一致
const errAllColumns = computed(() => [
  { key: 'user', label: t('admin.ops.errorLog.user') },
  { key: 'api_key', label: t('admin.ops.errorLog.apiKey') },
  { key: 'account', label: t('admin.ops.errorLog.account') },
  { key: 'platform', label: t('admin.ops.errorLog.platform') },
  { key: 'model', label: t('admin.ops.errorLog.model') },
  { key: 'endpoint', label: t('admin.ops.errorLog.endpoint') },
  { key: 'group', label: t('admin.ops.errorLog.group') },
  { key: 'type', label: t('admin.ops.errorLog.type') },
  { key: 'category', label: t('usage.errors.category') },
  { key: 'status', label: t('admin.ops.errorLog.status') },
  { key: 'message', label: t('admin.ops.errorLog.message') },
  { key: 'created_at', label: t('admin.ops.errorLog.time') },
  { key: 'user_agent', label: t('usage.userAgent') },
  { key: 'client_ip', label: t('admin.ops.errorLog.ip') },
  { key: 'actions', label: t('admin.ops.errorLog.action') },
])

const errHiddenColumns = reactive<Set<string>>(new Set())

const errToggleableColumns = computed(() =>
  errAllColumns.value.filter(col => !ERR_ALWAYS_VISIBLE.includes(col.key))
)

const errVisibleColumnKeys = computed(() =>
  errAllColumns.value
    .filter(col => ERR_ALWAYS_VISIBLE.includes(col.key) || !errHiddenColumns.has(col.key))
    .map(col => col.key)
)

const toggleErrColumn = (key: string) => {
  if (errHiddenColumns.has(key)) {
    errHiddenColumns.delete(key)
  } else {
    errHiddenColumns.add(key)
  }
  try {
    localStorage.setItem(ERR_HIDDEN_COLUMNS_KEY, JSON.stringify([...errHiddenColumns]))
  } catch (e) {
    console.error('Failed to save error columns:', e)
  }
}

const loadSavedErrColumns = () => {
  try {
    const saved = localStorage.getItem(ERR_HIDDEN_COLUMNS_KEY)
    const keys = saved ? (JSON.parse(saved) as string[]) : ERR_DEFAULT_HIDDEN_COLUMNS
    keys.forEach((key) => errHiddenColumns.add(key))
  } catch {
    ERR_DEFAULT_HIDDEN_COLUMNS.forEach((key) => errHiddenColumns.add(key))
  }
}

// 列设置下拉按当前 tab 分发
const currentToggleableColumns = computed(() =>
  activeTab.value === 'errors' ? errToggleableColumns.value : toggleableColumns.value
)
const isCurrentColumnVisible = (key: string) =>
  activeTab.value === 'errors' ? !errHiddenColumns.has(key) : isColumnVisible(key)
const toggleCurrentColumn = (key: string) =>
  activeTab.value === 'errors' ? toggleErrColumn(key) : toggleColumn(key)

const loadSavedColumns = () => {
  try {
    const saved = localStorage.getItem(HIDDEN_COLUMNS_KEY)
    if (saved) {
      (JSON.parse(saved) as string[]).forEach((key) => {
        hiddenColumns.add(key)
      })
      const savedVersion = localStorage.getItem(HIDDEN_COLUMNS_VERSION_KEY)
      if (savedVersion !== HIDDEN_COLUMNS_CURRENT_VERSION) {
        if (savedVersion !== HIDDEN_COLUMNS_PREV_VERSION) {
          hiddenColumns.add('request_id')
        }
        hiddenColumns.add('upstream_request_id')
        localStorage.setItem(HIDDEN_COLUMNS_KEY, JSON.stringify([...hiddenColumns]))
        localStorage.setItem(HIDDEN_COLUMNS_VERSION_KEY, HIDDEN_COLUMNS_CURRENT_VERSION)
      }
    } else {
      DEFAULT_HIDDEN_COLUMNS.forEach((key) => {
        hiddenColumns.add(key)
      })
      localStorage.setItem(HIDDEN_COLUMNS_VERSION_KEY, HIDDEN_COLUMNS_CURRENT_VERSION)
    }
  } catch {
    DEFAULT_HIDDEN_COLUMNS.forEach((key) => {
      hiddenColumns.add(key)
    })
  }
}

// Detail tabs
type DetailTab = 'usage' | 'errors' | 'connections' | 'ranking' | 'traffic' | 'latency'
const activeTab = ref<DetailTab>('usage')
const canViewErrors = computed(() => !props.observerMode || !!appStore.cachedPublicSettings?.allow_user_view_error_requests)
const detailTabs = computed(() => [
  { key: 'usage' as const, label: t('usage.tabs.usage'), icon: 'document' as const },
  ...(canViewErrors.value ? [{ key: 'errors' as const, label: t('usage.tabs.errors'), icon: 'exclamationTriangle' as const }] : []),
  ...(!props.observerMode ? [{ key: 'connections' as const, label: t('connections.title'), icon: 'clock' as const }] : []),
  ...(!props.observerMode ? [{ key: 'ranking' as const, label: t('usage.tabs.ranking'), icon: 'chart' as const }] : []),
  ...(!props.observerMode ? [{ key: 'traffic' as const, label: t('traffic.title'), icon: 'chart' as const }] : []),
  ...(!props.observerMode ? [{ key: 'latency' as const, label: t('latencyObservability.title'), icon: 'clock' as const }] : []),
])
const usageFiltersRef = ref<InstanceType<typeof UsageFilters> | null>(null)
const connectionRefreshKey = ref(0)
const connectionFilters = computed(() => ({
  start_time: toRFC3339(appliedQuery.value.start_date),
  end_time: appliedEndTime.value,
  user_id: filters.value.user_id ?? undefined,
  api_key_id: filters.value.api_key_id ?? undefined,
  account_id: filters.value.account_id ?? undefined,
  group_id: filters.value.group_id ?? undefined,
  model: filters.value.model || undefined,
}))
const rankingMounted = ref(false)

const switchTab = (tab: DetailTab) => {
  if (!detailTabs.value.some(item => item.key === tab)) return
  const clearPlatform = tab !== 'usage' && !!filters.value.platform
  if (clearPlatform) filters.value.platform = undefined
  activeTab.value = tab
  if (clearPlatform) applyFilters()
  else if (tab === 'errors' && errRows.value.length === 0) loadAdminErrors()
  if (tab === 'ranking') rankingMounted.value = true
}

// Error tab state
const errRows = ref<OpsErrorLog[]>([])
const errLoading = ref(false)
const errPage = ref(1)
const errPageSize = ref(20)
const errTotal = ref(0)
const errSortBy = ref('created_at')
const errSortOrder = ref<'asc' | 'desc'>('desc')
const showErrorModal = ref(false)
const selectedErrorId = ref<number | null>(null)

const toRFC3339 = (value: string | undefined, endExclusive = false): string | undefined => {
  if (!value) return undefined
  if (value.includes('T')) return value // Preserve the exact instant and exclusive upper bound.
  const date = new Date(`${value}T00:00:00`) // Calendar dates use the browser's local timezone.
  if (endExclusive) date.setDate(date.getDate() + 1)
  return date.toISOString()
}

// Diagnostics accept an exclusive timestamp; use the same instant as the applied report.
const appliedEndTime = computed(() => {
  const end = toRFC3339(appliedQuery.value.end_date, true)
  const cutoff = appliedQuery.value.as_of
  return cutoff && (!end || Date.parse(cutoff) < Date.parse(end)) ? cutoff : end
})

const loadAdminErrors = async () => {
  if (!canViewErrors.value) return
  errLoading.value = true
  try {
    const resp = await (props.observerMode ? observerUsageAPI.listErrors : listErrorLogs)({
      ...(props.observerMode ? { start_date: appliedQuery.value.start_date, end_date: appliedQuery.value.end_date, as_of: appliedQuery.value.as_of, status_code: filters.value.status_code } : {}),
      page: errPage.value,
      page_size: errPageSize.value,
      view: 'all',
      start_time: toRFC3339(appliedQuery.value.start_date),
      end_time: appliedEndTime.value,
      user_id: filters.value.user_id ?? undefined,
      api_key_id: filters.value.api_key_id ?? undefined,
      account_id: filters.value.account_id ?? undefined,
      group_id: filters.value.group_id ?? undefined,
      model: filters.value.model || undefined,
      phase: filters.value.error_phase || undefined,
      category: filters.value.error_category || undefined,
      status_codes: filters.value.status_code != null ? String(filters.value.status_code) : undefined,
      sort_by: errSortBy.value,
      sort_order: errSortOrder.value,
    })
    errRows.value = resp.items
    errTotal.value = resp.total
  } catch (error) {
    console.error('Failed to load admin errors:', error)
    appStore.showError(t('usage.errors.failedToLoad'))
  } finally {
    errLoading.value = false
  }
}

const onErrSort = (sortBy: string, sortOrder: 'asc' | 'desc') => {
  errSortBy.value = sortBy
  errSortOrder.value = sortOrder
  errPage.value = 1
  loadAdminErrors()
}
const onErrPage = (p: number) => { errPage.value = p; loadAdminErrors() }
const onErrPageSize = (s: number) => { errPageSize.value = s; errPage.value = 1; loadAdminErrors() }
const openError = (id: number) => { selectedErrorId.value = id; showErrorModal.value = true }

const showColumnDropdown = ref(false)
const columnDropdownRef = ref<HTMLElement | null>(null)

const handleColumnClickOutside = (event: MouseEvent) => {
  if (columnDropdownRef.value && !columnDropdownRef.value.contains(event.target as HTMLElement)) {
    showColumnDropdown.value = false
  }
}

onMounted(() => {
  applyRouteQueryFilters()
  void loadRouteUserFilterLabel()
  loadUsage()
  loadSavedColumns()
  loadSavedErrColumns()
  document.addEventListener('click', handleColumnClickOutside)
})
onUnmounted(() => { abortController?.abort(); exportAbortController?.abort(); document.removeEventListener('click', handleColumnClickOutside) })

watch(modelDistributionSource, (source) => {
  if (!report) void loadModelStats(source)
})

defineExpose({ requestedModelStats, refreshData })
</script>
