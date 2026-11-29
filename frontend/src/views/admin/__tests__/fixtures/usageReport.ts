import type { UsageReport, UsageReportQuery } from '@/api/admin/usageReports'

// The report service returns instants even when the picker sends calendar days.
export function readyUsageReport(query: Pick<UsageReportQuery, 'start_date' | 'end_date' | 'as_of'>) {
  const boundary = (value: string, exclusive: boolean) => {
    if (value.includes('T')) return Date.parse(value)
    const date = new Date(value + 'T00:00:00')
    if (exclusive) date.setDate(date.getDate() + 1)
    return date.getTime()
  }
  return {
    status: 'ready', completed: 1, total: 1,
    start: new Date(boundary(query.start_date, false)).toISOString(),
    end: new Date(Math.min(boundary(query.end_date, true), query.as_of ? Date.parse(query.as_of) : Infinity)).toISOString(),
    result: {
      stats: {
        total_requests: 2, total_input_tokens: 0, total_output_tokens: 0, total_cache_tokens: 0,
        total_cache_creation_tokens: 0, total_cache_read_tokens: 0, total_tokens: 0, total_cost: 12,
        total_actual_cost: 3, total_account_cost: 5, average_duration_ms: 0,
        endpoints: [], upstream_endpoints: [], endpoint_paths: [],
        average_user_upload_ms: 2000, average_processing_ms: 6000, timing_sample_count: 2,
      },
      trend: [], groups: [], models: { requested: [], upstream: [], mapping: [] },
    },
  } satisfies UsageReport
}
