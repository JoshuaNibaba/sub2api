import type { AdminUsageLog } from '@/types'
import type { OpsErrorListQueryParams } from '@/api/admin/ops'

export interface UpstreamAttempt {
  at_unix_ms?: number
  account_id?: number
  account_name?: string
  proxy_name?: string
  upstream_status_code?: number
  rate_limit_class?: string
  rate_limit_evidence?: string
  failover_decision?: string
  next_account_id?: number
  message?: string
  dropped_earlier_attempts?: number
}

export function parseUpstreamAttempts(raw?: string): UpstreamAttempt[] {
  try {
    const value: unknown = JSON.parse(raw || '[]')
    if (!Array.isArray(value)) return []
    return value.slice(0, 256).filter(item => item !== null && typeof item === 'object' && !Array.isArray(item)).map(item => {
      const event: UpstreamAttempt = {}
      for (const key of ['at_unix_ms', 'account_id', 'upstream_status_code', 'next_account_id', 'dropped_earlier_attempts'] as const) {
        const candidate: unknown = item[key]
        if (typeof candidate === 'number' && Number.isSafeInteger(candidate) && candidate >= 0 && (key !== 'at_unix_ms' || candidate <= 8.64e15)) event[key] = candidate
      }
      for (const key of ['account_name', 'proxy_name', 'rate_limit_class', 'rate_limit_evidence', 'failover_decision', 'message'] as const) {
        const candidate: unknown = item[key]
        if (typeof candidate === 'string') event[key] = candidate
      }
      return event
    })
  } catch {
    return []
  }
}

// Billing IDs use a namespace. Do not fall back to a message substring search
// for historical/generated IDs; it could show another request's accounts.
export function usageFailoverQuery(row: AdminUsageLog): OpsErrorListQueryParams | null {
  const id = row.request_id?.trim() || ''
  const query: OpsErrorListQueryParams = { view: 'all', page: 1, page_size: 20, api_key_id: row.api_key_id }
  if (id.startsWith('local:')) query.request_id = id.slice(6)
  else if (id.startsWith('client:')) query.client_request_id = id.slice(7)
  else return null
  const key = query.request_id || query.client_request_id
  const created = Date.parse(row.created_at)
  if (!key || !row.api_key_id || !Number.isFinite(created)) return null
  const duration = Number(row.duration_ms)
  query.start_time = new Date(created - Math.max(0, Number.isFinite(duration) ? duration : 0) - 300_000).toISOString()
  query.end_time = new Date(created + 300_000).toISOString()
  return query
}
