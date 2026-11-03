package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type xiuFakeGatewayCache struct {
	GatewayCache
	rdb *redis.Client
}

func (f *xiuFakeGatewayCache) XiuRedis() *redis.Client { return f.rdb }

func xiuSelectedTestContext(keyID, userID int64) *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	c.Set("api_key", &APIKey{ID: keyID, UserID: userID})
	return c
}

func xiuSelectedTestAccount() *Account {
	return &Account{ID: 42, Platform: PlatformAnthropic, Type: AccountTypeOAuth,
		Credentials: map[string]any{"access_token": "synthetic-test-token"},
		Extra:       map[string]any{"xiu_startup_enabled": false, "xiu_telemetry_enabled": false}}
}

func xiuSelectedTestBody(t *testing.T, fork bool) []byte {
	t.Helper()
	last := "follow-up"
	if fork {
		last = "[SUGGESTION MODE: synthetic test]"
	}
	body, err := json.Marshal(map[string]any{
		"model": "claude-sonnet-4-5", "max_tokens": 512, "temperature": 0.37, "top_p": 0.8, "top_k": 7,
		"thinking":      map[string]any{"type": "enabled", "budget_tokens": 128},
		"output_config": map[string]any{"effort": "high"},
		"metadata":      map[string]any{"user_id": FormatMetadataUserID(strings.Repeat("a", 64), "account", "session", NewMetadataFormatMinVersion)},
		"tools":         []any{map[string]any{"name": "custom_read", "input_schema": map[string]any{"type": "object", "properties": map[string]any{"filePath": map[string]any{"type": "string"}}}}},
		"system": []any{
			map[string]any{"type": "text", "text": "x-anthropic-billing-header: cc_version=2.1.301.abc; cc_entrypoint=cli;"},
			map[string]any{"type": "text", "text": "Use only the actual client workspace.", "cache_control": map[string]any{"type": "ephemeral", "ttl": "5m"}},
		},
		"messages": []any{
			map[string]any{"role": "user", "content": "first"},
			map[string]any{"role": "assistant", "content": "first answer", "output_config": map[string]any{"effort": "high"}},
			map[string]any{"role": "user", "content": "second"},
			map[string]any{"role": "assistant", "content": "edited answer supplied by client"},
			map[string]any{"role": "user", "content": last},
		},
	})
	require.NoError(t, err)
	return body
}

// Exercise the real request builder, including final beta sanitation and CCH signing.
// This catches accidental inclusion of sampling, prompt, history, tool-schema or cache rewrites.
func TestXiuSelectedRequestPreservesClientSemantics(t *testing.T) {
	for _, fork := range []bool{false, true} {
		t.Run(map[bool]string{false: "main", true: "suggestion"}[fork], func(t *testing.T) {
			svc := &GatewayService{}
			body := xiuSelectedTestBody(t, fork)
			c := xiuSelectedTestContext(1, 1)
			req, out, err := svc.buildUpstreamRequest(context.Background(), c, xiuSelectedTestAccount(), body,
				"synthetic-token", "oauth", "claude-sonnet-4-5", false, true)
			require.NoError(t, err)
			for _, path := range []string{"messages", "tools", "thinking", "temperature", "top_p", "top_k", "output_config", "max_tokens", "system.1", "metadata"} {
				require.JSONEq(t, gjson.GetBytes(body, path).Raw, gjson.GetBytes(out, path).Raw, path)
			}
			for _, path := range []string{"thread", "diagnostics", "safeguards", "fallbacks"} {
				require.False(t, gjson.GetBytes(out, path).Exists(), path)
			}
			require.NotContains(t, string(out), "<total_tokens>")
			require.NotContains(t, string(out), "# Environment")
			billing := gjson.GetBytes(out, "system.0.text").String()
			require.Regexp(t, `cch=[0-9a-f]{5};`, billing)
			if !fork {
				require.Contains(t, billing, "cc_prompt_id=")
			}
			betas := req.Header.Get("anthropic-beta")
			for _, token := range []string{xiuBetaMessageThreads, xiuBetaDangerousToolUse, xiuBetaCacheDiagnosis, claude.BetaServerSideFallback, claude.BetaFallbackCreditLegacy} {
				require.False(t, containsBetaToken(betas, token), token)
			}
		})
	}
}

func TestXiuSelectedStateSeparatesAuthenticatedKeysAndUsers(t *testing.T) {
	a := xiuSelectedStateHash(xiuSelectedTestContext(1, 10), "same-session")
	b := xiuSelectedStateHash(xiuSelectedTestContext(2, 10), "same-session")
	c := xiuSelectedStateHash(xiuSelectedTestContext(1, 11), "same-session")
	require.NotEmpty(t, a)
	require.NotEqual(t, a, b)
	require.NotEqual(t, a, c)
	require.Empty(t, xiuSelectedStateHash(nil, "same-session"))
	require.Empty(t, xiuSelectedStateHash(xiuSelectedTestContext(0, 0), "same-session"))
}

func TestXiuSelectedBillingPreviousRequestIsolation(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	svc := &GatewayService{cache: &xiuFakeGatewayCache{rdb: rdb}}
	account := xiuSelectedTestAccount()
	body := xiuSelectedTestBody(t, false)
	c1 := xiuSelectedTestContext(1, 10)
	_ = svc.xiuApplySelectedBilling(context.Background(), c1, account, body, "same-session", "claude-sonnet-4-5", true)
	c1.Set(upstreamResponseModelObserverContextKey, &upstreamResponseModelObserver{xiuMessage: xiuObservedMessage{ID: "msg-a", StopReason: "end_turn"}})
	svc.xiuRecordFirstPartyTurn(c1, &http.Response{Header: http.Header{"X-Request-Id": {"request-a"}}}, ClaudeUsage{})
	other := svc.xiuApplySelectedBilling(context.Background(), xiuSelectedTestContext(2, 10), account, body, "same-session", "claude-sonnet-4-5", true)
	require.NotContains(t, string(other), "request-a")
	same := svc.xiuApplySelectedBilling(context.Background(), xiuSelectedTestContext(1, 10), account, body, "same-session", "claude-sonnet-4-5", true)
	require.NotContains(t, string(same), "cc_prev_req=request-a;", "text-only branch has no verifiable parent response identity")
	require.JSONEq(t, gjson.GetBytes(body, "messages").Raw, gjson.GetBytes(same, "messages").Raw)
	for _, key := range mr.Keys() {
		value, err := mr.Get(key)
		require.NoError(t, err)
		require.NotContains(t, value, "edited answer")
		require.NotContains(t, value, "follow-up")
	}
}

func TestXiuSelectedStartupBoundedWithoutSharedSessions(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	up := &xiuFakeTelUpstream{}
	svc := &GatewayService{cache: &xiuFakeGatewayCache{rdb: rdb}, httpUpstream: up}
	account := xiuSelectedTestAccount()
	account.Extra["xiu_startup_enabled"] = true
	svc.xiuStartupReplay(account, "independent-session-a", "claude-sonnet-4-5")
	svc.xiuStartupReplay(account, "independent-session-b", "claude-sonnet-4-5")
	require.Eventually(t, func() bool { return len(up.seen()) >= 5 }, 3*time.Second, 10*time.Millisecond)
	require.Len(t, up.seen(), 5)
	lease, err := mr.Get("xiu:selected:startup:42:manual")
	require.NoError(t, err)
	require.Equal(t, "1", lease)
	for _, key := range mr.Keys() {
		require.NotContains(t, key, "slots")
	}
}

func TestXiuSelectedTelemetryRequiresMatchingPreparedTurn(t *testing.T) {
	account := xiuSelectedTestAccount()
	account.Extra["xiu_telemetry_enabled"] = true
	c := xiuSelectedTestContext(1, 1)
	require.False(t, xiuTelemetryActive(c, account), "capture requires observations prepared from an actual request")
	c.Set(xiuFirstPartyCtxKey, &xiuFirstPartyTurn{accountID: account.ID})
	require.True(t, xiuTelemetryActive(c, account))
	account.Extra["xiu_telemetry_enabled"] = false
	require.False(t, xiuTelemetryActive(c, account))
	account.Extra["xiu_telemetry_enabled"] = true
	account.Extra["xiu_enabled"] = false
	require.False(t, xiuTelemetryActive(c, account))
}

func xiuJSONString(s string) string { b, _ := json.Marshal(s); return string(b) }

func TestXiuSelectedCCHNeverRewritesPromptMarkers(t *testing.T) {
	body := []byte(`{"messages":[{"role":"user","content":"literal cch=00000 must stay"}],"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.301.abc; cc_entrypoint=cli; cch=00000;"}]}`)
	out := xiuSignCCH(body, "2.1.301")
	require.Equal(t, gjson.GetBytes(body, "messages").Raw, gjson.GetBytes(out, "messages").Raw)
	require.NotEqual(t, gjson.GetBytes(body, "system.0.text").String(), gjson.GetBytes(out, "system.0.text").String())
	plain := []byte(`{"messages":[{"role":"user","content":"literal cch=00000 must stay"}]}`)
	require.Equal(t, string(plain), string(xiuSignCCH(plain, "2.1.301")))
}

func TestXiuSelectedOptOutRestoresOriginalBetaAndSkipsBilling(t *testing.T) {
	svc := &GatewayService{}
	account := xiuSelectedTestAccount()
	account.Extra["xiu_beta_enabled"] = false
	account.Extra["xiu_billing_enabled"] = false
	body := xiuSelectedTestBody(t, false)
	c := xiuSelectedTestContext(1, 1)
	req, out, err := svc.buildUpstreamRequest(context.Background(), c, account, body, "test-token", "oauth", "claude-sonnet-4-5", false, true)
	require.NoError(t, err)
	require.NotContains(t, gjson.GetBytes(out, "system.0.text").String(), "cch=")
	require.Empty(t, getHeaderRaw(req.Header, "x-claude-code-prompt-id"))
	require.False(t, containsBetaToken(getHeaderRaw(req.Header, "anthropic-beta"), claude.BetaInlineTools))
	require.True(t, containsBetaToken(getHeaderRaw(req.Header, "anthropic-beta"), claude.BetaOAuth))
}

func TestXiuSelectedDatadogOptOutDoesNotSend(t *testing.T) {
	up := &xiuFakeTelUpstream{}
	svc := &GatewayService{httpUpstream: up}
	account := xiuSelectedTestAccount()
	account.Extra["xiu_datadog_enabled"] = false
	svc.xiuSendDatadog(context.Background(), account, []map[string]any{{"message": "synthetic-test-event"}})
	require.Empty(t, up.seen())
}
