export default {
  failover: {
    title: '换号与上游尝试记录',
    view: '查看换号记录',
    account: '账号',
    proxy: '代理',
    upstreamStatus: '上游错误状态',
    classification: '429 判定及依据',
    selectedAccount: '后续已选择账号 #{id}（不代表上游已接受请求）',
    noSelection: '未记录到后续选号成功',
    result: '最终请求结果',
    recovered: '已恢复成功',
    failed: '失败',
    duration: '请求总耗时',
    truncated: '更早的 {count} 次尝试因日志容量限制未保留',
    noRecords: '没有可用的关联记录。请求可能未发生上游错误，或属于历史记录、监控未启用、日志已清理或尚未写入。',
    loadFailed: '记录加载失败，请确认运维监控已启用后重试。',
    moreRecords: '仅显示最近 20 条关联请求，请在运维日志中继续查询。',
    multipleRequests: '此关联标识匹配到多个日志记录，以下分别展示，不合并为一次换号过程。',
    classes: { quota: '额度限制', transient: '明确的速率或并发限制', unknown: '原因未知，按非额度策略限制重试' },
    decisions: { switch_account: '排除当前账号，尝试换号', retry_same_account: '在当前账号重试', exhausted: '终止本次重试', canceled: '请求已取消' }
  }
}
