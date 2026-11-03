package service

import "testing"

// 流式与非流式两条路径都要采到工具名，供下一轮核对。
func TestXiuObserveMessageCollectsToolNames(t *testing.T) {
	var obs xiuObservedMessage
	obs = xiuObserveMessage(obs, []byte(`{"type":"content_block_start","content_block":{"type":"tool_use","id":"read-id","name":"Read"}}`))
	obs = xiuObserveMessage(obs, []byte(`{"type":"content_block_start","content_block":{"type":"text","text":"hi"}}`))
	obs = xiuObserveMessage(obs, []byte(`{"type":"content_block_start","content_block":{"type":"tool_use","id":"bash-id","name":"Bash"}}`))
	if len(obs.ToolNames) != 2 || obs.ToolNames[0] != "Read" || obs.ToolNames[1] != "Bash" {
		t.Errorf("流式工具名采集错：%v", obs.ToolNames)
	}

	if len(obs.ToolUseIDs) != 2 || obs.ToolUseIDs[0] != "read-id" || obs.ToolUseIDs[1] != "bash-id" {
		t.Fatalf("tool ID/name pairing lost: %+v", obs)
	}
	var whole xiuObservedMessage
	whole = xiuObserveMessage(whole, []byte(`{"type":"message","id":"msg_1","stop_reason":"tool_use","content":[{"type":"tool_use","name":"Edit"}]}`))
	if len(whole.ToolNames) != 1 || whole.ToolNames[0] != "Edit" {
		t.Errorf("非流式工具名采集错：%v", whole.ToolNames)
	}
}

// 观察者跑在 cache TTL override 改写之前：原始 5m/1h 拆分要留住，供 costUSD 用。
func TestXiuConversationObserveCacheSplit(t *testing.T) {
	var m xiuObservedMessage
	m = xiuObserveMessage(m, []byte(`{"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":3}}}`))
	if m.CacheSplit != nil {
		t.Fatalf("没有明细对象不该造拆分：%+v", m.CacheSplit)
	}
	m = xiuObserveMessage(m, []byte(`{"type":"message_start","message":{"id":"msg_1","usage":{"cache_creation":{"ephemeral_5m_input_tokens":10,"ephemeral_1h_input_tokens":90}}}}`))
	if m.CacheSplit == nil || *m.CacheSplit != (xiuCacheSplit{Write5m: 10, Write1h: 90}) {
		t.Fatalf("message_start 应记拆分：%+v", m.CacheSplit)
	}
	// message_delta 的 usage 是累计终值，带明细时覆盖。
	m = xiuObserveMessage(m, []byte(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":120}}}`))
	if *m.CacheSplit != (xiuCacheSplit{Write1h: 120}) || m.StopReason != "end_turn" {
		t.Errorf("message_delta 应覆盖：%+v %s", m.CacheSplit, m.StopReason)
	}
	// message_delta 不带明细时保留之前的值。
	m = xiuObserveMessage(m, []byte(`{"type":"message_delta","delta":{},"usage":{"output_tokens":5}}`))
	if m.CacheSplit == nil || m.CacheSplit.Write1h != 120 {
		t.Errorf("无明细的 delta 不该清掉拆分：%+v", m.CacheSplit)
	}
	// 非流式整包。
	full := xiuObserveMessage(xiuObservedMessage{}, []byte(`{"type":"message","id":"msg_2","stop_reason":"end_turn","content":[],"usage":{"cache_creation":{"ephemeral_5m_input_tokens":7,"ephemeral_1h_input_tokens":3}}}`))
	if full.CacheSplit == nil || *full.CacheSplit != (xiuCacheSplit{Write5m: 7, Write1h: 3}) {
		t.Errorf("整包应记拆分：%+v", full.CacheSplit)
	}
	none := xiuObserveMessage(xiuObservedMessage{}, []byte(`{"type":"message","id":"msg_3","usage":{}}`))
	if none.CacheSplit != nil {
		t.Error("整包没有明细应为 nil")
	}
}
