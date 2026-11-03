package service

import "github.com/tidwall/gjson"

// xiuObservedMessage 是响应里可观测的引用、结束原因与工具信息，由 upstreamResponseModelObserver 在流/整包上顺带记下。
type xiuObservedMessage struct {
	ID         string
	StopReason string
	SawText    bool // used only to trigger simulated client rendering telemetry
	ToolUseIDs []string
	ToolNames  []string // 响应里 tool_use 块的工具名，按出现顺序

	// 上游原始的缓存写入 TTL 拆分。usage 随后可能被 cache TTL override 归回 5m（计费口径），
	// 但遥测的 costUSD 必须按线上真实拆分算 —— 观察者跑在改写之前，所以在这里留一份。
	CacheSplit *xiuCacheSplit
}

// xiuCacheSplit 是 usage.cache_creation 的 5m / 1h 明细（原始值）。
type xiuCacheSplit struct {
	Write5m int
	Write1h int
}

// xiuReadCacheSplit 读 usage 对象里的 cache_creation 明细；没有明细对象返回 nil。
func xiuReadCacheSplit(usage gjson.Result) *xiuCacheSplit {
	cc := usage.Get("cache_creation")
	if !cc.Exists() {
		return nil
	}
	return &xiuCacheSplit{
		Write5m: int(cc.Get("ephemeral_5m_input_tokens").Int()),
		Write1h: int(cc.Get("ephemeral_1h_input_tokens").Int()),
	}
}

// xiuObserveMessage 从一条 SSE data 或非流式整包里提取 message.id / stop_reason。
// 每个 SSE 事件都会过一遍，用 gjson 只读 type 不整体解析，文本增量事件几乎零开销。
func xiuObserveMessage(prev xiuObservedMessage, payload []byte) xiuObservedMessage {
	switch gjson.GetBytes(payload, "type").String() {
	case "message_start":
		prev.ID = gjson.GetBytes(payload, "message.id").String()
		if split := xiuReadCacheSplit(gjson.GetBytes(payload, "message.usage")); split != nil {
			prev.CacheSplit = split
		}
	case "message_delta":
		if stop := gjson.GetBytes(payload, "delta.stop_reason").String(); stop != "" {
			prev.StopReason = stop
		}
		// message_delta 的 usage 是累计终值，带明细时以它为准。
		if split := xiuReadCacheSplit(gjson.GetBytes(payload, "usage")); split != nil {
			prev.CacheSplit = split
		}
	case "content_block_start":
		// 工具名只在这一帧出现（流式）。下一轮按精确 ID 与工具名核对父响应。
		switch blk := gjson.GetBytes(payload, "content_block"); blk.Get("type").String() {
		case "tool_use":
			if name := blk.Get("name").String(); name != "" {
				prev.ToolNames = append(prev.ToolNames, name)
				prev.ToolUseIDs = append(prev.ToolUseIDs, blk.Get("id").String())
			}
		case "text":
			prev.SawText = true
		}
	case "message": // 非流式整包
		prev.ID = gjson.GetBytes(payload, "id").String()
		prev.StopReason = gjson.GetBytes(payload, "stop_reason").String()
		prev.CacheSplit = xiuReadCacheSplit(gjson.GetBytes(payload, "usage"))
		gjson.GetBytes(payload, "content").ForEach(func(_, blk gjson.Result) bool {
			switch blk.Get("type").String() {
			case "tool_use":
				if name := blk.Get("name").String(); name != "" {
					prev.ToolNames = append(prev.ToolNames, name)
					prev.ToolUseIDs = append(prev.ToolUseIDs, blk.Get("id").String())
				}
			case "text":
				prev.SawText = true
			}
			return true
		})
	}
	return prev
}

// xiuObserveMessage 挂在观察者上。观察者可能是 nil（部分平台的流式路径不建观察者），
// 所以 nil 检查放在这里，别让上游那一行调用点承担。
func (o *upstreamResponseModelObserver) xiuObserveMessage(payload []byte) {
	if o == nil {
		return
	}
	o.xiuMessage = xiuObserveMessage(o.xiuMessage, payload)
}
