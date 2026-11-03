package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestXiuClientToolDurationsParsing(t *testing.T) {
	entries, ok := xiuParseClientToolDurations("Read=0;Bash=840;mcp__a%3Bb%3D%2B__%E5%B7%A5%E5%85%B7=12;literal+plus=3")
	require.True(t, ok)
	require.Equal(t, []xiuClientToolDuration{{"Read", 0}, {"Bash", 840}, {"mcp__a;b=+__工具", 12}, {"literal+plus", 3}}, entries)
	for _, value := range []string{"", "Read=-1", "Read=+1", "Read=1.2", "Read=NaN", "Read=Infinity", "Read=1e3", "Read=", "=1", "Read=1;", "Read=1=2", "Read=9223372036854775808", "Read%ZZ=1", "Read%0A=1", "%FF=1", "Read=1\r\nBash=2", "Read =1", strings.Repeat("a", 4096) + "=1", strings.Repeat("Read=1;", 32) + "Bash=2"} {
		_, ok := xiuParseClientToolDurations(value)
		require.False(t, ok, value)
	}
	_, ok = xiuParseClientToolDurations(strings.Repeat("Read=1;", 31) + "Bash=2")
	require.True(t, ok)
	_, ok = xiuParseClientToolDurations(strings.Repeat("a", 4094) + "=1")
	require.True(t, ok, "official 4096-byte boundary")
}

func TestXiuClientToolDurationsUniqueAssociation(t *testing.T) {
	for _, tc := range []struct {
		name, header string
		parents      []string
		wantRead     bool
	}{
		{"unique reordered", "Bash=840;Read=12", []string{"Read", "Bash"}, true},
		{"partial header", "Read=12", []string{"Read", "Bash"}, true},
		{"duplicate parent", "Read=12", []string{"Read", "Read"}, false},
		{"duplicate header", "Read=12;Read=34", []string{"Read"}, false},
		{"unrelated header", "Bash=12", []string{"Read"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entries, ok := xiuParseClientToolDurations(tc.header)
			require.True(t, ok)
			batch := &xiuToolUseBatch{Facts: []xiuToolUseFact{{ToolName: "Read", ToolUseID: "read", Outcome: xiuToolSucceeded}}}
			xiuApplyClientToolDurations(batch, xiuConvAnchor{ToolNames: tc.parents}, entries)
			require.Equal(t, tc.wantRead, batch.Facts[0].ClientDurationMs != nil)
			if tc.wantRead {
				require.EqualValues(t, 12, *batch.Facts[0].ClientDurationMs)
			}
		})
	}
	entries, _ := xiuParseClientToolDurations("Read=12")
	batch := &xiuToolUseBatch{Facts: []xiuToolUseFact{{ToolName: "Read", Outcome: xiuToolInputInvalid}}}
	xiuApplyClientToolDurations(batch, xiuConvAnchor{ToolNames: []string{"Read"}}, entries)
	require.Nil(t, batch.Facts[0].ClientDurationMs, "a validation error did not execute")
}

func TestXiuClientToolDurationsSelectedTurnAndMetrics(t *testing.T) {
	_, rdb := xiuTelTestRedis(t)
	t.Cleanup(func() { _ = rdb.Close() })
	svc := &GatewayService{cache: &xiuFakeGatewayCache{rdb: rdb}}
	a := xiuSelectedTestAccount()
	a.Extra["xiu_telemetry_enabled"], a.Extra["xiu_simulation_enabled"] = true, true
	body := []byte(`{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"read","name":"Read","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"read","content":"done"}]}]}`)
	for _, ms := range []int64{0, 12, 8000} {
		c := xiuSelectedTestContext(7, 9)
		c.Request.Header.Set(xiuClientToolDurationsHeader, fmt.Sprintf("Read=%d", ms))
		anchor := xiuConvAnchor{MessageID: "parent", RequestID: "req_parent", ToolNames: []string{"Read"}, ToolUseIDs: []string{"read"}, EndedAtMs: time.Now().Add(-5 * time.Second).UnixMilli()}
		raw, err := json.Marshal(xiuConvState{LastMain: anchor})
		require.NoError(t, err)
		key := xiuSelectedBillingKey(a.ID, xiuToolStateHash(c, "session", xiuClassMain)) + ":parents"
		require.NoError(t, rdb.HSet(context.Background(), key, xiuToolParentHash([]string{"read"}), raw).Err())
		turn := svc.xiuPrepareSelectedTurn(context.Background(), c, a, body, "session", "claude-sonnet-4-5")
		require.NotNil(t, turn.toolUses)
		require.Equal(t, ms, *turn.toolUses.Facts[0].ClientDurationMs)
		in := xiuTestInput()
		for _, simulate := range []bool{false, true} {
			in.Simulate = simulate
			events := xiuBuildToolUseEvents(turn.toolUses, in, XiuIdentityProfile{}, xiuDefaultCLIProfile())
			require.Len(t, events, 1)
			_, props := xiuToolEventMeta(t, events[0])
			require.EqualValues(t, ms, props["durationMs"], "client measurement must win even for zero or stream overlap")
			require.Equal(t, "read", props["toolUseID"])
			if !simulate {
				require.NotContains(t, props, "preToolHookDurationMs")
				require.NotContains(t, props, "permissionDurationMs")
			}
		}
	}
}

func TestXiuRequestStateHeadersPreserveSingleIdentity(t *testing.T) {
	status := map[string]string{
		"anthropic-usage-limit":  "extended",
		"x-cc-context-compacted": "auto", "x-claude-code-context-compacted": "auto",
		"x-cc-compaction-request": "auto", "x-claude-code-compaction": "auto",
		"x-cc-fallback-from-model": "claude-sonnet-4-5", "x-cc-fallback-category": "overload", "x-cc-fallback-trigger": "synthetic-trigger",
		"x-anthropic-additional-protection": "true", xiuClientToolDurationsHeader: "Read=12;Bash=840",
	}
	for _, endpoint := range []string{"messages", "count_tokens"} {
		for _, mimic := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/mimic=%v", endpoint, mimic), func(t *testing.T) {
				svc, a := xiuBehaviorTestService()
				body := xiuSelectedTestBody(t, false)
				baseline, baseBody := xiuBehaviorBuild(t, svc, a, xiuSelectedTestContext(7, 9), body, endpoint, mimic)
				for _, app := range []string{"synthetic-app-a", "synthetic-app-b"} {
					c := xiuSelectedTestContext(7, 9)
					for name, value := range status {
						c.Request.Header.Set(name, value)
					}
					c.Request.Header.Set("x-client-app", app)
					c.Request.Header.Set("x-cc-original-request-id", "req_unknown_account")
					req, out := xiuBehaviorBuild(t, svc, a, c, body, endpoint, mimic)
					for name, value := range status {
						require.Equal(t, value, getHeaderRaw(req.Header, name), name)
					}
					for _, name := range []string{"user-agent", "x-stainless-os", "x-stainless-arch", "x-stainless-runtime-version", "x-claude-code-session-id", "x-app"} {
						require.Equal(t, getHeaderRaw(baseline.Header, name), getHeaderRaw(req.Header, name), name)
					}
					require.Empty(t, getHeaderRaw(req.Header, "x-client-app"))
					require.Empty(t, getHeaderRaw(req.Header, "x-cc-original-request-id"))
					require.Equal(t, gjson.GetBytes(baseBody, "metadata.user_id").String(), gjson.GetBytes(out, "metadata.user_id").String())
				}
				for _, name := range xiuRequestStatusHeaders {
					require.Empty(t, getHeaderRaw(baseline.Header, name), "absent condition must not be invented")
				}
			})
		}
	}
}

func TestXiuRequestStateHeadersRejectAmbiguity(t *testing.T) {
	svc, a := xiuBehaviorTestService()
	c := xiuSelectedTestContext(7, 9)
	c.Request.Header["Anthropic-Usage-Limit"] = []string{"slow"}
	c.Request.Header["anthropic-usage-limit"] = []string{"extended"}
	c.Request.Header.Set("x-anthropic-additional-protection", "false")
	c.Request.Header.Set("x-cc-compaction-request", "unsafe\r\nvalue")
	c.Request.Header.Set(xiuClientToolDurationsHeader, "Read=-1")
	req, _ := xiuBehaviorBuild(t, svc, a, c, xiuSelectedTestBody(t, false), "messages", true)
	for _, name := range xiuRequestStatusHeaders {
		require.Empty(t, getHeaderRaw(req.Header, name), name)
	}
}
