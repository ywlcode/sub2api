export type RequestCompression = 'off' | 'gzip' | 'auto'

export function readRequestCompression(extra?: Record<string, unknown> | null): RequestCompression {
  if (extra?.request_gzip_enabled !== true) return 'off'
  return extra.request_gzip_only === true ? 'gzip' : 'auto'
}

export function requestCompressionExtra(mode: RequestCompression) {
  return {
    request_gzip_enabled: mode !== 'off',
    request_gzip_only: mode === 'gzip'
  }
}
