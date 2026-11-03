package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestXiuSimulationResponseFactsTakePrecedence(t *testing.T) {
	in := xiuTestInput()
	in.Simulate = true
	in.SawText = true
	in.MessageID = "message-observed"
	in.Facts = xiuSimulationRequestFacts([]byte(`{"tools":[{"name":"mcp__example__lookup"}]}`))
	for _, stop := range []string{"tool_use", "end_turn", "max_tokens", "", "pause_turn"} {
		t.Run("stop-"+stop, func(t *testing.T) {
			in.StopReason2 = stop
			events := xiuBuildRequestEvents(in, XiuIdentityProfile{}, xiuDefaultCLIProfile())
			foundEnd := false
			for _, ev := range events {
				data := ev["event_data"].(map[string]any)
				meta, err := xiuDecodeAdditionalMetadata(data)
				require.NoError(t, err)
				switch data["event_name"] {
				case "tengu_turn_end":
					foundEnd = true
				case "tengu_turn_first_text":
					require.Equal(t, "message-observed", meta["first_text_assistant_message_id"])
				case "tengu_api_success":
					want := stop
					if want == "" {
						want = "end_turn"
					}
					require.Equal(t, want, meta["stop_reason"])
				case "tengu_api_query":
					require.Equal(t, float64(4), meta["messagesLength"])
				case "tengu_tool_search_mode_decision":
					require.Equal(t, float64(1), meta["mcpToolCount"])
				}
			}
			require.Equal(t, stop != "tool_use" && stop != "pause_turn", foundEnd)
		})
	}
	in.Simulate = false
	in.StopReason2 = ""
	events := xiuBuildRequestEvents(in, XiuIdentityProfile{}, xiuDefaultCLIProfile())
	require.Len(t, events, 2)
	meta, err := xiuDecodeAdditionalMetadata(events[1]["event_data"].(map[string]any))
	require.NoError(t, err)
	require.NotContains(t, meta, "stop_reason")
}

func TestXiuSimulationPromptAndPaintDeduplicatedAcrossToolLoop(t *testing.T) {
	_, rdb := xiuTelTestRedis(t)
	svc := &GatewayService{cache: &xiuFakeGatewayCache{rdb: rdb}}
	a := xiuSelectedTestAccount()
	a.Extra["xiu_activity_enabled"] = true
	in := xiuTestInput()
	in.Simulate = true
	in.SawText = true
	in.Facts.FreshPrompt = true
	ctx := context.Background()
	id := XiuIdentityProfile{}
	cli := xiuDefaultCLIProfile()
	require.NotEmpty(t, svc.xiuPromptActivityEvents(ctx, a, in, id, cli))
	require.Empty(t, svc.xiuPromptActivityEvents(ctx, a, in, id, cli))
	first := svc.xiuFilterSimulatedTurnEvents(ctx, in, xiuBuildRequestEvents(in, id, cli))
	second := svc.xiuFilterSimulatedTurnEvents(ctx, in, xiuBuildRequestEvents(in, id, cli))
	require.Len(t, first, 5)
	require.Len(t, second, 3)
	in.PromptID = "next-prompt"
	in.Facts.FreshPrompt = false
	require.Empty(t, svc.xiuPromptActivityEvents(ctx, a, in, id, cli), "pure tool continuation cannot submit a prompt")
	in.Facts.FreshPrompt = true
	require.NotEmpty(t, svc.xiuPromptActivityEvents(ctx, a, in, id, cli))
	for i := 0; i < 800; i++ {
		in.PromptID = string(rune(i + 1000))
		xiuClaimSimulation(ctx, rdb, in, "test")
	}
	for _, key := range rdb.Keys(ctx, "xiu:simulation:*").Val() {
		require.LessOrEqual(t, rdb.HLen(ctx, key).Val(), int64(768))
	}
}

func TestXiuSimulationFactsOverrideTemplateAndProtectToolNames(t *testing.T) {
	body := []byte(`{"messages":[{"role":"user","content":"hello"}],"tools":[{"name":"private_customer_tool","input_schema":{"type":"object"}},{"name":"mcp__private__lookup","input_schema":{}}],"output_config":{"effort":"high"}}`)
	in := xiuTestInput()
	in.Facts = xiuSimulationRequestFacts(body)
	in.MessageCount = 1
	require.NotContains(t, in.Facts.SchemaSizes, "private")
	require.Equal(t, 2, in.Facts.ToolCount)
	require.Equal(t, 1, in.Facts.MCPToolCount)
	require.Equal(t, 5, in.Facts.PromptLength)
	props := map[string]any{"model": "wrong", "messagesLength": 99, "prompt_length": 99, "toolsCount": 99, "toolSchemaCharLengths": "wrong", "effort_level": "medium"}
	xiuApplyActivityFacts(props, in, XiuIdentityProfile{}, xiuDefaultCLIProfile())
	require.Equal(t, in.Model, props["model"])
	require.Equal(t, 1, props["messagesLength"])
	require.Equal(t, 5, props["prompt_length"])
	require.Equal(t, "high", props["effort_level"])
	raw, err := xiuActivityFS.ReadFile("xiu_activity/" + xiuDefaultProfileName + "/activity.json")
	require.NoError(t, err)
	for _, stage := range []string{"startup", "update", "per_prompt", "per_prompt_loose"} {
		for _, entry := range gjson.GetBytes(raw, stage).Array() {
			for _, key := range []string{"session_id", "device_id", "account_uuid", "organization_uuid", "cc_prompt_id", "plugin_id_hash", "plugin_id_hash_previous", "plugin_name_redacted", "plugin_name_previous"} {
				require.False(t, entry.Get("props."+key).Exists())
			}
			require.NotEqual(t, "tengu_skill_loaded", entry.Get("event").String())
			require.NotEqual(t, "tengu_plugin_enabled_for_session", entry.Get("event").String())
		}
	}
}

func TestXiuSimulationLifecycleSharedMetricsAndQueueBudget(t *testing.T) {
	in := xiuTestInput()
	in.Simulate = true
	in.HasLifecycle = true
	in.UptimeSec = 45
	id := XiuIdentityProfile{Platform: "linux", Arch: "x64", Shell: "bash"}
	cli := xiuDefaultCLIProfile()
	first := xiuBuildTelemetryEventData("test", in.SuccessAtMs, in, id, cli)
	in.SessionID = "another-session"
	second := xiuBuildTelemetryEventData("test", in.SuccessAtMs, in, id, cli)
	require.NotContains(t, first, "process", "simulation cannot measure the client process")
	require.NotContains(t, second, "process")
	p, ok := xiuLoadActivityProfile(cli.Name)
	require.True(t, ok)
	events := append(xiuBuildActivityEvents(p.Startup, in, id, cli), xiuBuildActivityEvents(p.Update, in, id, cli)...)
	events = append(events, xiuBuildActivityEvents(p.PerPrompt, in, id, cli)...)
	events = append(events, xiuBuildRequestEvents(in, id, cli)...)
	_, rdb := xiuTelTestRedis(t)
	payloads := [][]byte{}
	for _, ev := range events {
		raw, err := json.Marshal(ev)
		require.NoError(t, err)
		payloads = append(payloads, raw)
		ts, err := time.Parse(time.RFC3339Nano, ev["event_data"].(map[string]any)["client_timestamp"].(string))
		require.NoError(t, err)
		require.LessOrEqual(t, ts.UnixMilli(), in.SuccessAtMs)
	}
	require.NoError(t, xiuTelEnqueue(context.Background(), rdb, in.AccountID, in.SessionID, payloads...), "one startup/prompt must fit the queue budget")
}

func TestXiuToolUsesRequireExactObservedIDNamePair(t *testing.T) {
	body := []byte(xiuToolLoopBody)
	anchor := xiuToolLoopAnchor()
	anchor.ToolUseIDs = []string{"t2", "t1", "t3"}
	b := xiuCollectToolUses(body, anchor)
	require.NotNil(t, b)
	require.Len(t, b.Facts, 1)
	require.Equal(t, "t3", b.Facts[0].ToolUseID)
	anchor.ToolUseIDs = nil
	require.Nil(t, xiuCollectToolUses(body, anchor))
	require.Empty(t, xiuToolParentHash([]string{"id", ""}))
	require.Empty(t, xiuToolParentHash([]string{"id", "id"}))
}

type xiuProxyRecorder struct {
	HTTPUpstream
	proxies []string
	paths   []string
	t       *testing.T
}

func (r *xiuProxyRecorder) DoWithTLS(req *http.Request, proxy string, _ int64, _ int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	require.True(r.t, HTTPUpstreamRedirectsDisabled(req.Context()))
	r.proxies = append(r.proxies, proxy)
	r.paths = append(r.paths, req.URL.Path)
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}")), Request: req}, nil
}
func TestXiuSideRequestsUseBoundProxyAndRejectUnresolvedBinding(t *testing.T) {
	r := &xiuProxyRecorder{t: t}
	svc := &GatewayService{httpUpstream: r}
	a := xiuSelectedTestAccount()
	a.Credentials = map[string]any{"access_token": "fake-test-token"}
	proxyID := int64(8)
	a.ProxyID = &proxyID
	a.Proxy = &Proxy{ID: proxyID, Protocol: "https", Host: "bound-proxy.example", Port: 443, Username: "fake-user", Password: "fake-pass"}
	a.Extra["xiu_datadog_enabled"] = true
	a.Extra["xiu_datadog_api_key"] = "verified-test-key-123456"
	ctx := context.Background()
	_, err := (&xiuHTTPTelemetrySender{s: svc}).Send(ctx, a, []byte(`{"events":[]}`))
	require.NoError(t, err)
	svc.xiuStartupGet(ctx, a, xiuDefaultCLIProfile(), "fake-test-token", "/api/claude_code/settings")
	svc.xiuStartupMCPRegistry(ctx, a, xiuDefaultCLIProfile())
	svc.xiuSendDatadog(ctx, a, []map[string]any{{"message": "test"}})
	require.Len(t, r.proxies, 4)
	for _, proxy := range r.proxies {
		require.Equal(t, a.Proxy.URL(), proxy)
	}
	a.Proxy = nil
	_, err = (&xiuHTTPTelemetrySender{s: svc}).Send(ctx, a, []byte(`{"events":[]}`))
	require.Error(t, err)
	svc.xiuStartupGet(ctx, a, xiuDefaultCLIProfile(), "fake-test-token", "/api/claude_code/settings")
	svc.xiuSendDatadog(ctx, a, []map[string]any{{"message": "test"}})
	require.Len(t, r.proxies, 4, "unresolved binding must never dial directly")
}

func TestXiuBillingVersionAuditOnlyUsesSystemBilling(t *testing.T) {
	body := []byte(`{"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.301.abc; cc_entrypoint=cli;"}],"messages":[{"role":"user","content":"cc_version=9.9.9; cch=00000"}]}`)
	require.Equal(t, "2.1.301", xiuClientCCVersionFromBody(body))
	require.Equal(t, "cli", xiuBillingField(body, "cc_entrypoint"))
	require.Empty(t, xiuClientCCVersionFromBody([]byte(`{"messages":[{"role":"user","content":"cc_version=9.9.9"}]}`)))
}
func TestXiuSimulationJitterIsBoundedAndVaries(t *testing.T) {
	seen := map[float64]bool{}
	for i := int64(1); i <= 40; i++ {
		seed := xiuProcessSeed(i, "device")
		got := xiuJitterNumber(seed, "attachment_compute_duration", 100)
		require.GreaterOrEqual(t, got, float64(75))
		require.LessOrEqual(t, got, float64(125))
		require.Equal(t, got, xiuJitterNumber(seed, "attachment_compute_duration", 100))
		seen[got] = true
	}
	require.Greater(t, len(seen), 10, "long field names must not collapse jitter to a constant")
	require.Zero(t, xiuJitterNumber(0.5, "durationMs", 0))
}

func TestXiuSimulationStartupFailureOverridesSuccessTemplate(t *testing.T) {
	for _, status := range []int{503, 302} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			_, rdb := xiuTelTestRedis(t)
			up := &xiuFakeTelUpstream{status: func(r xiuSeenReq, _ int) int {
				if r.path == "/api/claude_code/settings" {
					return status
				}
				return 200
			}}
			svc := &GatewayService{cache: &xiuFakeGatewayCache{rdb: rdb}, httpUpstream: up}
			xiuManualFlushFixture(t, svc)
			a := xiuSelectedTestAccount()
			a.Extra["xiu_telemetry_enabled"] = true
			svc.xiuRunStartupChain(context.Background(), a, "startup-session", "claude-sonnet-4-5")
			items, err := xiuTelDrain(context.Background(), rdb, a.ID, "startup-session", xiuTelBatchMax)
			require.NoError(t, err)
			found := false
			for _, raw := range items {
				data := gjson.Get(raw, "event_data")
				if data.Get("event_name").String() != "tengu_remote_settings_fetch" {
					continue
				}
				decoded, err := base64.StdEncoding.DecodeString(data.Get("additional_metadata").String())
				require.NoError(t, err)
				require.False(t, gjson.GetBytes(decoded, "success").Bool())
				require.Equal(t, fmt.Sprintf("http_%d", status), gjson.GetBytes(decoded, "outcome_reason").String())
				found = true
			}
			require.True(t, found)
		})
	}
}
