package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestXiuTelemetryWireReconciliation(t *testing.T) {
	in := xiuTestInput()
	in.InputTokens, in.CacheRead, in.CacheCreate = 2, 22976, 7123
	in.CacheSplit = &xiuCacheSplit{Write5m: 0, Write1h: 7123}
	in.Attempt, in.DurationIncludingRetriesMs = 3, 9000
	for _, simulate := range []bool{false, true} {
		in.Simulate, in.HasLifecycle = simulate, true
		event := xiuBuildAPISuccessEvent(in, XiuIdentityProfile{Platform: "linux"}, xiuDefaultCLIProfile())
		raw, err := json.Marshal(event)
		require.NoError(t, err)
		data := gjson.GetBytes(raw, "event_data")
		require.False(t, data.Get("process").Exists(), "unmeasured CC process metrics must be omitted even in simulation mode")
		props, err := base64.StdEncoding.DecodeString(data.Get("additional_metadata").String())
		require.NoError(t, err)
		for key, want := range map[string]int64{"inputTokens": 2, "uncachedInputTokens": 7123, "cachedInputTokens": 22976, "cache_creation_5m_input_tokens": 0, "cache_creation_1h_input_tokens": 7123, "attempt": 3, "durationMsIncludingRetries": 9000} {
			require.True(t, gjson.GetBytes(props, key).Exists(), key)
			require.Equal(t, want, gjson.GetBytes(props, key).Int(), key)
		}
		require.Equal(t, in.PromptID, gjson.GetBytes(props, "cc_prompt_id").String())
		for _, key := range []string{"is_claubbit", "is_claude_code_remote", "is_local_agent_mode", "is_conductor", "is_claude_code_action"} {
			require.Equal(t, gjson.False, data.Get("env."+key).Type, key)
		}
		require.Equal(t, gjson.True, data.Get("env.is_claude_ai_auth").Type)
	}
	in.CacheSplit, in.RequestID, in.ClientReqID, in.PromptID = nil, "", "", ""
	props, err := xiuDecodeAdditionalMetadata(xiuBuildAPISuccessEvent(in, XiuIdentityProfile{}, xiuDefaultCLIProfile())["event_data"].(map[string]any))
	require.NoError(t, err)
	for _, key := range []string{"cache_creation_5m_input_tokens", "cache_creation_1h_input_tokens", "requestId", "clientRequestId", "cc_prompt_id"} {
		require.NotContains(t, props, key, "unknown optional fields cannot be fabricated")
	}
}

func TestXiuTelemetryProcessWireAndDatadogProjection(t *testing.T) {
	in := xiuTestInput()
	in.Process = &xiuTelemetryProcessMetrics{RSS: 4096, HeapTotal: 2048, HeapUsed: 1024, ArrayBuffers: 32, ConstrainedMemory: 8192}
	in.Process.CPUUsage.User, in.Process.CPUUsage.System = 1234, 567
	raw, err := json.Marshal(xiuBuildAPISuccessEvent(in, XiuIdentityProfile{}, xiuDefaultCLIProfile()))
	require.NoError(t, err)
	data := gjson.GetBytes(raw, "event_data")
	require.Equal(t, gjson.String, data.Get("process").Type)
	decoded, err := base64.StdEncoding.DecodeString(data.Get("process").String())
	require.NoError(t, err)
	require.EqualValues(t, 1234, gjson.GetBytes(decoded, "cpuUsage.user").Int())
	require.EqualValues(t, 567, gjson.GetBytes(decoded, "cpuUsage.system").Int())
	require.EqualValues(t, 32, gjson.GetBytes(decoded, "arrayBuffers").Int())
	line := xiuBuildDatadogLineFromEvent("tengu_api_success", data)
	projected, err := json.Marshal(line["process_metrics"])
	require.NoError(t, err)
	require.JSONEq(t, string(decoded), string(projected))
	require.Equal(t, in.RequestID, line["request_id"])
	require.Equal(t, in.ClientReqID, line["client_request_id"])
	require.EqualValues(t, in.InputTokens, line["input_tokens"])
}

func TestXiuTelemetryResponseIDHeaderCompatibility(t *testing.T) {
	for _, spelling := range []string{"request-id", "Request-Id", "REQUEST-ID", "x-request-id", "X-Request-Id"} {
		require.Equal(t, "upstream", xiuTelemetryResponseRequestID(http.Header{spelling: {" upstream "}}))
	}
	require.Equal(t, "official", xiuTelemetryResponseRequestID(http.Header{"Request-Id": {"official"}, "X-Request-Id": {"compat"}}))
	require.Empty(t, xiuTelemetryResponseRequestID(nil))
}

func TestXiuTelemetryLegacyPendingNormalization(t *testing.T) {
	props := base64.StdEncoding.EncodeToString([]byte(`{"inputTokens":2,"uncachedInputTokens":2,"requestId":"","clientRequestId":"client"}`))
	raw := `{"event_type":"ClaudeCodeInternalEvent","event_data":{"event_name":"tengu_api_success","process":{"cpuUsage":1.5},"additional_metadata":"` + props + `"}}`
	wire, changed := xiuTelemetryNormalizeQueuedEvent(raw)
	require.True(t, changed)
	require.False(t, gjson.Get(wire, "event_data.process").Exists())
	decoded, err := base64.StdEncoding.DecodeString(gjson.Get(wire, "event_data.additional_metadata").String())
	require.NoError(t, err)
	require.False(t, gjson.GetBytes(decoded, "uncachedInputTokens").Exists(), "cannot recover cache creation from old input token counts")
	require.False(t, gjson.GetBytes(decoded, "requestId").Exists())
	require.EqualValues(t, 2, gjson.GetBytes(decoded, "inputTokens").Int())
	require.Equal(t, "client", gjson.GetBytes(decoded, "clientRequestId").String())
	in := xiuTestInput()
	in.CacheCreate = 7123
	current, err := json.Marshal(xiuBuildAPISuccessEvent(in, XiuIdentityProfile{}, xiuDefaultCLIProfile()))
	require.NoError(t, err)
	unchanged, changed := xiuTelemetryNormalizeQueuedEvent(string(current))
	require.False(t, changed)
	require.Equal(t, string(current), unchanged)
}

func TestXiuTelemetryLegacyToolPlaceholderNormalization(t *testing.T) {
	for _, name := range []string{"tengu_tool_use_success", "tengu_tool_use_error", "tengu_api_success"} {
		props := map[string]any{
			"renderer_mode": "fullscreen", "durationMs": 500, "preToolHookDurationMs": 0, "permissionDurationMs": 5,
			"rssDeltaBytes": 0, "heapUsedDeltaBytes": 0, "externalDeltaBytes": 0, "externalWallMs": 0,
			"toolUseID": "tool", "messageID": "parent", "requestId": "request",
			"inputTokens": 0, "uncachedInputTokens": 99, "cachedInputTokens": 123,
		}
		wrap := func() string {
			encoded, err := json.Marshal(props)
			require.NoError(t, err)
			return `{"event_type":"ClaudeCodeInternalEvent","event_data":{"event_name":"` + name + `","event_id":"stable-id","additional_metadata":"` + base64.StdEncoding.EncodeToString(encoded) + `"}}`
		}
		raw := wrap()
		wire, changed := xiuTelemetryNormalizeQueuedEvent(raw)
		if name == "tengu_api_success" {
			require.False(t, changed, "tool cleanup must not remove actual API timing/usage or known zero values")
			require.Equal(t, raw, wire)
			continue
		}
		require.True(t, changed, "tool cleanup must work without the legacy process object")
		require.Equal(t, "stable-id", gjson.Get(wire, "event_data.event_id").String())
		decoded, err := base64.StdEncoding.DecodeString(gjson.Get(wire, "event_data.additional_metadata").String())
		require.NoError(t, err)
		var got map[string]any
		require.NoError(t, json.Unmarshal(decoded, &got))
		for _, key := range []string{"rssDeltaBytes", "heapUsedDeltaBytes", "externalDeltaBytes", "externalWallMs"} {
			require.NotContains(t, got, key)
		}
		for _, key := range []string{"durationMs", "preToolHookDurationMs", "permissionDurationMs", "toolUseID", "messageID", "requestId", "inputTokens", "uncachedInputTokens", "cachedInputTokens"} {
			want, err := json.Marshal(props[key])
			require.NoError(t, err)
			actual, err := json.Marshal(got[key])
			require.NoError(t, err)
			require.JSONEq(t, string(want), string(actual), key)
		}
		second, changed := xiuTelemetryNormalizeQueuedEvent(wire)
		require.False(t, changed)
		require.Equal(t, wire, second, "normalization is idempotent across retries")
		// A nonzero sample breaks the old simulator signature. Do not remove its
		// neighboring measured zeros merely because some values happen to be zero.
		props["rssDeltaBytes"] = 4096
		raw = wrap()
		wire, changed = xiuTelemetryNormalizeQueuedEvent(raw)
		require.False(t, changed)
		require.Equal(t, raw, wire)
		props["rssDeltaBytes"], props["toolName"], props["isMcp"] = 0, "Read", false
		wire, changed = xiuTelemetryNormalizeQueuedEvent(wrap())
		require.True(t, changed)
		decoded, err = base64.StdEncoding.DecodeString(gjson.Get(wire, "event_data.additional_metadata").String())
		require.NoError(t, err)
		require.True(t, gjson.GetBytes(decoded, "externalWallMs").Exists(), "preserve the verified local-tool zero")
		require.EqualValues(t, 0, gjson.GetBytes(decoded, "externalWallMs").Int())
		require.False(t, gjson.GetBytes(decoded, "rssDeltaBytes").Exists())
	}
	for _, raw := range []string{`{`, `{"event_data":{"event_name":"tengu_tool_use_success","additional_metadata":"invalid-base64"}}`} {
		wire, changed := xiuTelemetryNormalizeQueuedEvent(raw)
		require.False(t, changed)
		require.Equal(t, raw, wire)
	}
}

func TestXiuTelemetryAcceptedCount(t *testing.T) {
	for _, tc := range []struct {
		body string
		want xiuTelemetryReceipt
	}{
		{`{"accepted_count":2}`, xiuTelemetryReceipt{Accepted: 2, Known: true}},
		{`{"accepted_count":0}`, xiuTelemetryReceipt{Known: true}},
		{`{"accepted_count":2.0}`, xiuTelemetryReceipt{Accepted: 2, Known: true}},
		{`{"accepted_count":500}`, xiuTelemetryReceipt{Accepted: 3, Known: true}},
		{`{}`, xiuTelemetryReceipt{}},
		{`{"accepted_count":-1}`, xiuTelemetryReceipt{}},
		{`{"accepted_count":1.5}`, xiuTelemetryReceipt{}},
		{`{"accepted_count":"2"}`, xiuTelemetryReceipt{}},
		{`{"accepted_count":null}`, xiuTelemetryReceipt{}},
		{`{"accepted_count":2`, xiuTelemetryReceipt{}},
	} {
		require.Equal(t, tc.want, xiuTelemetryReceiptFromBody([]byte(tc.body), 3), tc.body)
	}
	for _, accepted := range []string{"0", "1", "2"} {
		t.Run("accepted_"+accepted, func(t *testing.T) {
			_, rdb := xiuTelTestRedis(t)
			a := xiuTelTestAccount("synthetic")
			a.Extra = map[string]any{"xiu_datadog_enabled": false}
			up := &xiuFakeTelUpstream{body: func(xiuSeenReq, int) string { return `{"accepted_count":` + accepted + `}` }}
			svc := &GatewayService{httpUpstream: up, cache: &xiuFakeGatewayCache{rdb: rdb}, accountRepo: &xiuFakeTelRepo{account: *a}}
			payload := []byte(`{"event_type":"ClaudeCodeInternalEvent","event_data":{"env":{"version":"2.1.301"}}}`)
			ctx := context.Background()
			require.NoError(t, xiuTelEnqueue(ctx, rdb, a.ID, "s", payload, payload))
			sender := &xiuHTTPTelemetrySender{s: svc}
			svc.xiuTelemetryFlushOne(ctx, sender, rdb, a.ID, "s")
			svc.xiuTelemetryFlushOne(ctx, sender, rdb, a.ID, "s")
			require.Len(t, up.seen(), 1, "partial batches cannot be replayed without rejected event IDs")
			require.Zero(t, rdb.LLen(ctx, xiuTelQueueKey(a.ID, "s")+":pending").Val())
			require.False(t, rdb.Exists(ctx, xiuTelRetryKey(a.ID, "s")).Val() > 0)
		})
	}
}

func TestXiuExplicitRequestClasses(t *testing.T) {
	for _, class := range []string{"main", "auxiliary", "subagent", "workflow", "compaction", "side_reply"} {
		c := xiuSelectedTestContext(1, 2)
		c.Request.Header.Set("X-Claude-Code-Request-Class", class)
		got := xiuStoreRequestClass(c, []byte(`{"messages":[]}`), "claude-sonnet-4-5")
		require.Equal(t, class, xiuRequestClassWire(got))
		require.Equal(t, got, xiuRequestClassFor(c, nil, ""))
		if class == "compaction" {
			require.Equal(t, "compact", xiuQuerySourceFromContext(c))
		}
	}
	c := xiuSelectedTestContext(1, 2)
	c.Request.Header.Set("X-Claude-Code-Request-Class", "unsupported")
	require.Equal(t, xiuClassMain, xiuStoreRequestClass(c, nil, "claude-sonnet-4-5"))
	require.NotContains(t, xiuDatadogWhitelist, "tengu_api_query")
	require.Equal(t, 27, xiuUserBucket(strings.Repeat("b", 64)))
}
