package service

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func xiuBehaviorTestService() (*GatewayService, *Account) {
	fp := defaultFingerprint()
	fp.ClientID = strings.Repeat("b", 64)
	svc := &GatewayService{identityService: NewIdentityService(&stubIdentityCache{fingerprint: &fp})}
	account := xiuSelectedTestAccount()
	account.Extra["account_uuid"] = "upstream-account"
	return svc, account
}

func xiuBehaviorBuild(t *testing.T, svc *GatewayService, account *Account, c *gin.Context, body []byte, endpoint string, mimic bool) (*http.Request, []byte) {
	t.Helper()
	model := gjson.GetBytes(body, "model").String()
	var req *http.Request
	var out []byte
	var err error
	if endpoint == "messages" {
		req, out, err = svc.buildUpstreamRequest(context.Background(), c, account, body, "synthetic", "oauth", model, false, mimic)
	} else {
		req, out, err = svc.buildCountTokensRequest(context.Background(), c, account, body, "synthetic", "oauth", model, mimic)
	}
	require.NoError(t, err)
	return req, out
}

func TestXiuParentSessionMappingAndMetadataExtensions(t *testing.T) {
	svc, account := xiuBehaviorTestService()
	account.Extra["xiu_metadata_extension_allowlist"] = []any{"custom_context", "tk", "ti", "device_id", "account_uuid", "session_id", "parent_session_id"}
	body := xiuSelectedTestBody(t, false)
	body, err := sjson.DeleteBytes(body, "messages.1.output_config")
	require.NoError(t, err)
	build := func(t *testing.T, endpoint, session, parent string, keyID, userID int64) gjson.Result {
		t.Helper()
		uid, err := json.Marshal(map[string]any{
			"device_id": "downstream-device", "account_uuid": "downstream-account", "session_id": session,
			"parent_session_id": parent, "custom_context": map[string]any{"count": 9007199254740993, "enabled": true},
			"unreviewed_context": "omit", "ti": "private-context", "tk": "private-token",
		})
		require.NoError(t, err)
		input, err := sjson.SetBytes(body, "metadata.user_id", string(uid))
		require.NoError(t, err)
		req, out := xiuBehaviorBuild(t, svc, account, xiuSelectedTestContext(keyID, userID), input, endpoint, false)
		require.JSONEq(t, gjson.GetBytes(input, "messages").Raw, gjson.GetBytes(out, "messages").Raw)
		mapped := gjson.GetBytes(out, "metadata.user_id").String()
		if mapped == "" {
			snap, ok := xiuSnapshot(req)
			require.True(t, ok)
			mapped = snap.MappedMetadataUserID
		}
		return gjson.Parse(mapped)
	}
	for _, endpoint := range []string{"messages", "count_tokens"} {
		t.Run(endpoint, func(t *testing.T) {
			parent := build(t, endpoint, "parent-session", "", 7, 9)
			child := build(t, endpoint, "child-session", "parent-session", 7, 9)
			require.Equal(t, parent.Get("session_id").String(), child.Get("parent_session_id").String())
			require.NotEqual(t, parent.Get("session_id").String(), child.Get("session_id").String())
			require.Equal(t, strings.Repeat("b", 64), child.Get("device_id").String())
			require.Equal(t, "upstream-account", child.Get("account_uuid").String())
			require.Equal(t, `{"count":9007199254740993,"enabled":true}`, child.Get("custom_context").Raw)
			for _, field := range []string{"unreviewed_context", "ti", "tk"} {
				require.False(t, child.Get(field).Exists(), field)
			}
			require.False(t, parent.Get("parent_session_id").Exists(), "absent parents must not be invented")
			require.NotEqual(t, child.Get("parent_session_id").String(), build(t, endpoint, "child-session", "parent-session", 8, 9).Get("parent_session_id").String())
			require.NotEqual(t, child.Get("parent_session_id").String(), build(t, endpoint, "child-session", "parent-session", 7, 10).Get("parent_session_id").String())
		})
	}
	_, messages := xiuBehaviorBuild(t, svc, account, xiuSelectedTestContext(7, 9), body, "messages", false)
	countReq, count := xiuBehaviorBuild(t, svc, account, xiuSelectedTestContext(7, 9), body, "count_tokens", false)
	countSnap, ok := xiuSnapshot(countReq)
	require.True(t, ok)
	require.Equal(t, xiuBodySessionID(messages), countSnap.SessionID)
	require.False(t, gjson.GetBytes(count, "metadata").Exists())
}

func TestXiuMetadataExtensionPolicy(t *testing.T) {
	svc, account := xiuBehaviorTestService()
	body := xiuSelectedTestBody(t, false)
	for _, tc := range []struct {
		name      string
		parent    any
		allowlist any
		keepExtra bool
	}{
		{name: "default", parent: "parent-session"},
		{name: "null parent", parent: nil},
		{name: "non-string parent", parent: 42},
		{name: "oversize parent", parent: strings.Repeat("p", 257)},
		{name: "typed allowlist", parent: "parent-session", allowlist: []string{"custom.label"}, keepExtra: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account.Extra["xiu_metadata_extension_allowlist"] = tc.allowlist
			uid, err := json.Marshal(map[string]any{"device_id": "client", "account_uuid": "client-account", "session_id": "session",
				"parent_session_id": tc.parent, "custom.label": map[string]any{"enabled": true}})
			require.NoError(t, err)
			input, err := sjson.SetBytes(body, "metadata.user_id", string(uid))
			require.NoError(t, err)
			_, out := xiuBehaviorBuild(t, svc, account, xiuSelectedTestContext(7, 9), input, "messages", false)
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal([]byte(gjson.GetBytes(out, "metadata.user_id").String()), &fields))
			_, kept := fields["custom.label"]
			require.Equal(t, tc.keepExtra, kept)
			_, hasParent := fields["parent_session_id"]
			require.Equal(t, tc.parent == "parent-session", hasParent)
		})
	}
}

func TestXiuExplicitClassAgreesWithRouting(t *testing.T) {
	svc, account := xiuBehaviorTestService()
	ordinary := xiuSelectedTestBody(t, false)
	ordinary, err := sjson.SetBytes(ordinary, "model", "claude-haiku-4-5")
	require.NoError(t, err)
	ordinary, err = sjson.DeleteBytes(ordinary, "tools")
	require.NoError(t, err)
	structured, err := sjson.SetBytes(ordinary, "output_config.format", map[string]any{"type": "json_schema", "schema": map[string]any{"type": "object"}})
	require.NoError(t, err)
	route := func(t *testing.T, body []byte, class string) string {
		t.Helper()
		parsed, err := ParseGatewayRequest(NewRequestBodyRef(body), PlatformAnthropic)
		require.NoError(t, err)
		parsed.SessionContext = &SessionContext{APIKeyID: 7, UserID: 9, RequestClass: class}
		return svc.GenerateSessionHash(parsed)
	}
	main := route(t, ordinary, "main")
	routes := map[string]bool{}
	for _, class := range []string{"main", "subagent", "workflow", "compaction", "side_reply"} {
		t.Run(class, func(t *testing.T) {
			key := route(t, ordinary, class)
			require.Equal(t, key, route(t, structured, class), "explicit class must take precedence over schema heuristics")
			require.False(t, routes[key], "explicit classes must retain separate routing namespaces")
			routes[key] = true
			if class == "main" {
				require.Equal(t, main, key)
			} else {
				require.NotEqual(t, main, key)
			}
			for _, endpoint := range []string{"messages", "count_tokens"} {
				c := xiuSelectedTestContext(7, 9)
				c.Request.Header.Set("X-Claude-Code-Request-Class", class)
				require.Equal(t, class, xiuRequestClassWire(xiuRequestClassFor(c, structured, "claude-haiku-4-5")), "unprepared requests must also respect the header")
				req, _ := xiuBehaviorBuild(t, svc, account, c, structured, endpoint, false)
				require.Equal(t, class, getHeaderRaw(req.Header, "x-claude-code-request-class"))
			}
		})
	}
	require.NotEqual(t, main, route(t, ordinary, "auxiliary"))
	require.NotEqual(t, main, route(t, structured, ""), "missing headers retain schema heuristics")
	require.Equal(t, route(t, structured, ""), route(t, structured, "unsupported"))
}

func TestXiuExplicitPromptIDConsistency(t *testing.T) {
	for _, endpoint := range []string{"messages", "count_tokens"} {
		for _, mimic := range []bool{false, true} {
			mode := "native"
			if mimic {
				mode = "mimic"
			}
			for _, tc := range []struct {
				name, billing, header, want string
				billingDisabled             bool
			}{
				{name: "first explicit turn", header: "prompt-one", want: "prompt-one"},
				{name: "second explicit turn", header: "prompt-two", want: "prompt-two"},
				{name: "billing wins conflict", billing: "cc_prompt_id=billing-prompt;", header: "header-prompt", want: "billing-prompt"},
				{name: "existing cch", billing: "cch=abcde;", header: "explicit-prompt", want: "explicit-prompt"},
				{name: "billing disabled", header: "explicit-prompt", want: "explicit-prompt", billingDisabled: true},
			} {
				t.Run(endpoint+"/"+mode+"/"+tc.name, func(t *testing.T) {
					svc, account := xiuBehaviorTestService()
					account.Extra["xiu_billing_enabled"] = !tc.billingDisabled
					body := xiuSelectedTestBody(t, false)
					if tc.billing != "" {
						var err error
						body, err = sjson.SetBytes(body, "system.0.text", "x-anthropic-billing-header: cc_version=2.1.302; cc_entrypoint=cli; "+tc.billing)
						require.NoError(t, err)
					}
					c := xiuSelectedTestContext(7, 9)
					c.Request.Header.Set("X-Claude-Code-Prompt-Id", tc.header)
					req, out := xiuBehaviorBuild(t, svc, account, c, body, endpoint, mimic)
					require.Equal(t, tc.want, getHeaderRaw(req.Header, "x-claude-code-prompt-id"))
					if actual := xiuBillingField(out, "cc_prompt_id"); actual != "" {
						require.Equal(t, tc.want, actual)
					}
					if endpoint == "messages" && !tc.billingDisabled && tc.name != "existing cch" {
						require.Equal(t, tc.want, xiuBillingField(out, "cc_prompt_id"), "billing must use the selected explicit ID")
					}
					require.Equal(t, string(out), string(xiuSignCCH(out, xiuDefaultCLIProfile().Version)), "CCH must cover the final rewritten body")
					if endpoint == "messages" {
						turn := xiuFirstPartyTurnFromContext(c)
						require.NotNil(t, turn)
						require.Equal(t, tc.want, turn.promptID)
						require.Equal(t, tc.want, turn.billingPromptID, "telemetry must use the outbound ID")
					}
					require.NotContains(t, xiuRequestAuditIssues(req, out, mustXiuSnapshot(t, req)), "prompt_id_mismatch")
				})
			}
		}
	}
}

func TestXiuPromptContextAcrossRetryAndCountTokens(t *testing.T) {
	svc, account := xiuBehaviorTestService()
	c := xiuSelectedTestContext(7, 9)
	body := xiuSelectedTestBody(t, false)
	c.Request.Header.Set("X-Claude-Code-Prompt-Id", "original-turn")
	for range 2 {
		req, _ := xiuBehaviorBuild(t, svc, account, c, body, "messages", true)
		require.Equal(t, "original-turn", getHeaderRaw(req.Header, "x-claude-code-prompt-id"))
	}
	c.Request.Header.Set("X-Claude-Code-Prompt-Id", "next-turn")
	req, _ := xiuBehaviorBuild(t, svc, account, c, body, "count_tokens", true)
	require.Equal(t, "next-turn", getHeaderRaw(req.Header, "x-claude-code-prompt-id"), "count_tokens must not inherit a prepared Messages turn")
	c.Request.Header.Del("X-Claude-Code-Prompt-Id")
	req, _ = xiuBehaviorBuild(t, svc, account, c, body, "count_tokens", true)
	require.Empty(t, getHeaderRaw(req.Header, "x-claude-code-prompt-id"), "count_tokens must not synthesize a missing turn ID")
	c.Request.Header.Set("X-Claude-Code-Prompt-Id", "prompt; cc_prev_req=forged")
	_, out := xiuBehaviorBuild(t, svc, account, c, body, "messages", true)
	require.Empty(t, xiuBillingField(out, "cc_prev_req"), "untrusted header delimiters must not inject billing fields")
}

func mustXiuSnapshot(t *testing.T, req *http.Request) xiuIdentitySnapshot {
	t.Helper()
	snapshot, ok := xiuSnapshot(req)
	require.True(t, ok)
	return snapshot
}

func TestXiuToolEventPreservesExecutionID(t *testing.T) {
	for _, outcome := range []xiuToolOutcome{xiuToolSucceeded, xiuToolShellError} {
		for _, id := range []string{"observed-tool-id", ""} {
			batch := &xiuToolUseBatch{MessageID: "parent-message", RequestID: "parent-request",
				Facts: []xiuToolUseFact{{ToolName: "Bash", ToolUseID: id, Outcome: outcome}}}
			events := xiuBuildToolUseEvents(batch, xiuTestInput(), XiuIdentityProfile{}, xiuDefaultCLIProfile())
			require.Len(t, events, 1)
			_, props := xiuToolEventMeta(t, events[0])
			if id == "" {
				require.NotContains(t, props, "toolUseID")
			} else {
				require.Equal(t, id, props["toolUseID"])
			}
			require.Equal(t, "parent-message", props["messageID"])
			require.Equal(t, "parent-request", props["requestId"])
			require.Equal(t, xiuTestInput().PromptID, props["cc_prompt_id"])
		}
	}
}
