import { flushPromises, shallowMount } from '@vue/test-utils'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import type { AdminUsageLog } from '@/types'
import UsageFailoverModal from '../UsageFailoverModal.vue'

const mocks = vi.hoisted(() => ({ list: vi.fn(), detail: vi.fn() }))
vi.mock('@/api/admin/ops', () => ({ listUpstreamErrors: mocks.list, getUpstreamErrorDetail: mocks.detail }))
vi.mock('vue-i18n', async (importOriginal) => ({
  ...await importOriginal<typeof import('vue-i18n')>(),
  useI18n: () => ({ t: (key: string) => key })
}))

const first = { id: 1, request_id: 'local:request-1', api_key_id: 42, created_at: '2026-10-24T12:00:00Z' } as AdminUsageLog
const options = { global: { stubs: { BaseDialog: { template: '<div><slot /></div>' }, UpstreamAttemptTimeline: true } } }

describe('UsageFailoverModal', () => {
  beforeEach(() => { mocks.list.mockReset(); mocks.detail.mockReset() })

  it('shows recovered attempts and keeps repeated correlation matches separate', async () => {
    mocks.list.mockResolvedValue({ items: [{ id: 1 }, { id: 2 }], total: 2 })
    mocks.detail.mockImplementation((id: number) => Promise.resolve({ id, request_id: `internal-${id}`, status_code: id === 1 ? 200 : 400, upstream_errors: '[{"account_id":1,"upstream_status_code":429}]' }))
    const wrapper = shallowMount(UsageFailoverModal, { ...options, props: { show: true, log: first } })
    await flushPromises()
    expect(mocks.list).toHaveBeenCalledWith(expect.objectContaining({ request_id: 'request-1', api_key_id: 42, view: 'all' }))
    expect(wrapper.findAll('section')).toHaveLength(2)
    expect(wrapper.text()).toContain('admin.failover.recovered')
    expect(wrapper.text()).toContain('admin.failover.failed')
    expect(wrapper.text()).toContain('admin.failover.multipleRequests')
  })

  it('does not show an old response after a different usage row is selected', async () => {
    let resolveFirst!: (value: unknown) => void
    mocks.list.mockImplementationOnce(() => new Promise(resolve => { resolveFirst = resolve }))
    mocks.list.mockResolvedValueOnce({ items: [{ id: 2 }], total: 1 })
    mocks.detail.mockResolvedValue({ id: 2, request_id: 'new-request', status_code: 200 })
    const wrapper = shallowMount(UsageFailoverModal, { ...options, props: { show: true, log: first } })
    await wrapper.setProps({ log: { ...first, id: 2, request_id: 'local:request-2' } })
    await flushPromises()
    resolveFirst({ items: [{ id: 1 }], total: 1 })
    await flushPromises()
    expect(mocks.detail).toHaveBeenCalledTimes(1)
    expect(mocks.detail).toHaveBeenCalledWith(2)
    expect(wrapper.text()).toContain('new-request')
  })
})
