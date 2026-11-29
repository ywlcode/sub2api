import { apiClient } from '../client'
import type { AdminUsageQueryParams, AdminUsageStatsResponse } from './usage'
import type { GroupStat, ModelStat, TrendDataPoint } from '@/types'

type ReportFilter = 'user_id' | 'api_key_id' | 'account_id' | 'group_id' | 'platform' | 'model'
  | 'request_type' | 'stream' | 'native_compaction_v2' | 'billing_type' | 'billing_mode'
  | 'upstream_model_mismatch' | 'request_id'

export interface UsageReportQuery extends Pick<AdminUsageQueryParams, ReportFilter> {
  start_date: string
  end_date: string
  timezone: string
  granularity: 'hour' | 'day'
  as_of?: string
  refresh_key?: string
}

export interface UsageReportResult {
  stats: AdminUsageStatsResponse
  trend: TrendDataPoint[]
  groups: GroupStat[]
  models: Record<'requested' | 'upstream' | 'mapping', ModelStat[]>
}

export interface UsageReport {
  id?: string
  status: 'pending' | 'running' | 'ready' | 'failed'
  completed: number
  total: number
  start: string
  end: string
  /** Earlier usage details may be incomplete when the requested range crosses this instant. */
  retained_from?: string
  result?: UsageReportResult
  error?: string
}

const path = '/admin/usage/reports'

export const usageReportsAPI = {
  async create(query: UsageReportQuery, signal: AbortSignal) {
    return (await apiClient.post<UsageReport>(path, query, { signal })).data
  },
  async get(id: string, signal: AbortSignal) {
    return (await apiClient.get<UsageReport>(`${path}/${encodeURIComponent(id)}`, { signal })).data
  },
  async retry(id: string, signal: AbortSignal) {
    return (await apiClient.post<UsageReport>(`${path}/${encodeURIComponent(id)}/retry`, {}, { signal })).data
  },
}
