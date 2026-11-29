<template>
  <AppLayout>
    <div class="space-y-6">
      <div v-if="loadingStats" class="flex justify-center py-6"><LoadingSpinner /></div>
      <UserDashboardStats v-else-if="stats" :stats="stats" :balance="authStore.user?.balance"
        :is-simple="authStore.isSimpleMode" :platform-quotas="platformQuotas" />
      <p v-else role="status" class="card p-4 text-sm text-gray-500">{{ t('usage.statsUnavailable') }}</p>
      <UserDashboardCharts v-model:startDate="startDate" v-model:endDate="endDate" v-model:granularity="granularity"
        :loading="loadingCharts" :failed="chartsFailed" :trend="trendData" :models="modelStats"
        @dateRangeChange="onDateRangeChange" @granularityChange="loadCharts" @refresh="refreshAll" />
      <div class="grid grid-cols-1 gap-6 lg:grid-cols-3">
        <div class="lg:col-span-2">
          <UserDashboardRecentUsage :data="recentUsage" :loading="loadingUsage" :failed="recentFailed" />
        </div>
        <div><UserDashboardQuickActions /></div>
      </div>
    </div>
  </AppLayout>
</template>

<script setup lang="ts">
import { onBeforeUnmount, onMounted, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { useAuthStore } from '@/stores/auth'
import { usageAPI, type UserDashboardStats as UserStatsType } from '@/api/usage'
import { getMyPlatformQuotas } from '@/api/user'
import AppLayout from '@/components/layout/AppLayout.vue'
import LoadingSpinner from '@/components/common/LoadingSpinner.vue'
import UserDashboardStats from '@/components/user/dashboard/UserDashboardStats.vue'
import UserDashboardCharts from '@/components/user/dashboard/UserDashboardCharts.vue'
import UserDashboardRecentUsage from '@/components/user/dashboard/UserDashboardRecentUsage.vue'
import UserDashboardQuickActions from '@/components/user/dashboard/UserDashboardQuickActions.vue'
import type { UsageLog, TrendDataPoint, ModelStat, PlatformQuotaItem } from '@/types'
import { alignedRangeNow, getTodayRangeDates } from '@/utils/dateRange'

const { t } = useI18n()
const authStore = useAuthStore()
const stats = ref<UserStatsType | null>(null)
const platformQuotas = ref<PlatformQuotaItem[] | null>(null)
const trendData = ref<TrendDataPoint[]>([])
const modelStats = ref<ModelStat[]>([])
const recentUsage = ref<UsageLog[]>([])
const loadingStats = ref(true)
const loadingCharts = ref(true)
const loadingUsage = ref(true)
const chartsFailed = ref(false)
const recentFailed = ref(false)
const defaultRange = getTodayRangeDates()
const startDate = ref(defaultRange.start)
const endDate = ref(defaultRange.end)
const granularity = ref<'day' | 'hour'>('hour')
const datePreset = ref<string | null>('today')
let cutoff = ''
let statsVersion = 0
let chartVersion = 0
let recentRequest: AbortController | undefined
const selectedRange = () => ({ start_date: startDate.value, end_date: endDate.value, as_of: cutoff })

async function loadStats() {
  const version = ++statsVersion
  loadingStats.value = true
  void authStore.refreshUser().catch(() => {})
  void getMyPlatformQuotas().then(data => {
    if (version === statsVersion) platformQuotas.value = data.platform_quotas ?? []
  }).catch(() => { if (version === statsVersion) platformQuotas.value = null })
  try {
    const result = await usageAPI.getDashboardStats()
    if (version === statsVersion) stats.value = result
  } catch {
    if (version === statsVersion) stats.value = null
  } finally {
    if (version === statsVersion) loadingStats.value = false
  }
}

async function loadCharts() {
  const version = ++chartVersion
  loadingCharts.value = true
  chartsFailed.value = false
  try {
    const result = await usageAPI.getDashboardSnapshotV2({ ...selectedRange(), granularity: granularity.value,
      include_trend: true, include_model_stats: true, include_group_stats: false })
    if (version !== chartVersion) return
    trendData.value = result.trend ?? []
    modelStats.value = result.models ?? []
  } catch {
    if (version === chartVersion) chartsFailed.value = true
  } finally {
    if (version === chartVersion) loadingCharts.value = false
  }
}

async function loadRecent() {
  recentRequest?.abort()
  const request = new AbortController()
  recentRequest = request
  loadingUsage.value = true
  recentFailed.value = false
  try {
    const result = await usageAPI.query({
      ...selectedRange(), page: 1, page_size: 5, sort_by: 'created_at', sort_order: 'desc', skip_total: true,
    }, { signal: request.signal })
    if (!request.signal.aborted) recentUsage.value = result.items
  } catch {
    if (!request.signal.aborted) recentFailed.value = true
  } finally {
    if (!request.signal.aborted) loadingUsage.value = false
  }
}

function loadRange() {
  cutoff = alignedRangeNow().toISOString()
  void loadCharts()
  void loadRecent()
}
function onDateRangeChange(range: { preset: string | null }) {
  datePreset.value = range.preset
  loadRange()
}
function refreshAll() {
  if (datePreset.value === 'today') {
    const range = getTodayRangeDates()
    startDate.value = range.start
    endDate.value = range.end
  }
  void loadStats()
  loadRange()
}
onMounted(refreshAll)
onBeforeUnmount(() => {
  recentRequest?.abort()
  statsVersion++
  chartVersion++
})
</script>
