export default {
  failover: {
    title: 'Account failover and upstream attempts',
    view: 'View failover records',
    account: 'Account',
    proxy: 'Proxy',
    upstreamStatus: 'Upstream error status',
    classification: '429 classification and evidence',
    selectedAccount: 'Subsequently selected account #{id} (does not confirm upstream acceptance)',
    noSelection: 'No subsequent successful account selection recorded',
    result: 'Final request outcome',
    recovered: 'Recovered successfully',
    failed: 'Failed',
    duration: 'Total request duration',
    truncated: '{count} earlier attempts were omitted by log capacity limits',
    noRecords: 'No correlated records are available. The request may have had no upstream errors, or records may be historical, disabled, removed, or still pending.',
    loadFailed: 'Unable to load records. Check that operations monitoring is enabled and try again.',
    moreRecords: 'Showing the latest 20 correlated requests. Use operations logs to see more.',
    multipleRequests: 'Multiple log records match this correlation ID. They are shown separately, not combined into one failover sequence.',
    classes: { quota: 'Quota limit', transient: 'Explicit rate or concurrency limit', unknown: 'Unknown cause; non-quota retry limit applies' },
    decisions: { switch_account: 'Exclude this account and attempt failover', retry_same_account: 'Retry this account', exhausted: 'Stop retrying this request', canceled: 'Request canceled' }
  }
}
