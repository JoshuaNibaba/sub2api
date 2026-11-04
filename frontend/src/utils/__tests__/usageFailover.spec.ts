import { describe, expect, it } from 'vitest'
import type { AdminUsageLog } from '@/types'
import { parseUpstreamAttempts, usageFailoverQuery } from '../usageFailover'

const row = { request_id: 'local:request-1', api_key_id: 42, created_at: '2026-10-24T12:00:00Z', duration_ms: 120_000 } as AdminUsageLog

describe('usage failover correlation', () => {
  it('uses exact namespaced request IDs and API key scope rather than free-text matching', () => {
    expect(usageFailoverQuery(row)).toEqual({
      request_id: 'request-1', api_key_id: 42, page: 1, page_size: 20, view: 'all',
      start_time: '2026-10-24T11:53:00.000Z', end_time: '2026-10-24T12:05:00.000Z'
    })
    expect(usageFailoverQuery({ ...row, request_id: 'client:caller-1' })).toMatchObject({ client_request_id: 'caller-1', api_key_id: 42 })
    expect(usageFailoverQuery({ ...row, request_id: 'historical-upstream-id' })).toBeNull()
    expect(usageFailoverQuery({ ...row, request_id: 'local:' })).toBeNull()
  })

  it('handles historical and malformed events without exposing extra payload fields', () => {
    expect(parseUpstreamAttempts('not-json')).toEqual([])
    expect(parseUpstreamAttempts('{}')).toEqual([])
    expect(parseUpstreamAttempts('[null, 1, []]')).toEqual([])
    expect(parseUpstreamAttempts('[{"account_id":2,"at_unix_ms":"bad","next_account_id":-1,"authorization":"secret","rate_limit_class":"unknown"}]')).toEqual([{ account_id: 2, rate_limit_class: 'unknown' }])
  })
})
