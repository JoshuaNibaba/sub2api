package service

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func xiuNativeTestAccount() *Account {
	a := xiuSelectedTestAccount()
	a.Extra["xiu_telemetry_enabled"] = true
	a.Extra["xiu_identity_enabled"] = false
	a.Extra["xiu_beta_enabled"] = false
	a.Extra["xiu_billing_enabled"] = false
	a.Extra["xiu_datadog_enabled"] = false
	return a
}

func TestXiuNativeTelemetryDoesNotChangeInference(t *testing.T) {
	svc := &GatewayService{}
	a := xiuNativeTestAccount()
	body := xiuSelectedTestBody(t, false)
	body, err := sjson.SetBytes(body, "system.0.text", "x-anthropic-billing-header: cc_version=2.1.301.abc; cc_entrypoint=cli; cc_prompt_id=actual-client-prompt;")
	require.NoError(t, err)
	c := xiuSelectedTestContext(1, 10)
	c.Request.Header.Set("User-Agent", claude.DefaultUserAgent())
	c.Request.Header.Set("anthropic-beta", claude.BetaOAuth)
	c.Request.Header.Set("X-Claude-Code-Prompt-Id", "unforwarded-client-header")
	before, beforeBody, err := svc.buildUpstreamRequest(context.Background(), c, a, body, "synthetic", "oauth", "claude-sonnet-4-5", false, false)
	require.NoError(t, err)
	require.True(t, xiuTelemetryActive(c, a), "native capture must work even with identity/beta/billing disabled")
	require.Equal(t, "unforwarded-client-header", xiuFirstPartyTurnFromContext(c).billingPromptID)
	require.Equal(t, "session", xiuTelemetrySessionID(c, before), "metadata session is sufficient without a session header")
	require.Empty(t, getHeaderRaw(before.Header, "X-Claude-Code-Session-Id"), "must not add headers for telemetry")
	a.Extra["xiu_telemetry_enabled"] = false
	a.Extra["xiu_enabled"] = false
	after, afterBody, err := svc.buildUpstreamRequest(context.Background(), c, a, body, "synthetic", "oauth", "claude-sonnet-4-5", false, false)
	require.NoError(t, err)
	require.Equal(t, beforeBody, afterBody)
	require.Equal(t, before.Header, after.Header)
	require.Nil(t, xiuFirstPartyTurnFromContext(c), "retry must not retain previously eligible capture state")
	require.False(t, xiuTelemetryActive(c, a))
}

func TestXiuTelemetryRequiresSupportedAccountAndSession(t *testing.T) {
	svc := &GatewayService{cfg: &config.Config{}}
	a := xiuNativeTestAccount()
	c := xiuSelectedTestContext(1, 10)
	_, _, err := svc.buildUpstreamRequest(context.Background(), c, a, []byte(`{"messages":[]}`), "synthetic", "oauth", "claude-sonnet-4-5", false, false)
	require.NoError(t, err)
	require.False(t, xiuTelemetryActive(c, a), "must not invent a shared session")
	a.Type = AccountTypeAPIKey
	_, _, err = svc.buildUpstreamRequest(context.Background(), c, a, xiuSelectedTestBody(t, false), "synthetic", "apikey", "claude-sonnet-4-5", false, false)
	require.NoError(t, err)
	require.False(t, xiuTelemetryActive(c, a))
	a.Type = AccountTypeOAuth
	a.Extra["xiu_enabled"] = false
	_, _, err = svc.buildUpstreamRequest(context.Background(), c, a, xiuSelectedTestBody(t, false), "synthetic", "oauth", "claude-sonnet-4-5", false, false)
	require.NoError(t, err)
	require.False(t, xiuTelemetryActive(c, a))
}

func TestXiuTelemetryIgnoresClientClassificationAndLegacyFlag(t *testing.T) {
	for _, mode := range []struct {
		name  string
		mimic bool
	}{{"native-cc", false}, {"third-party", true}} {
		for _, identity := range []bool{false, true} {
			for _, flag := range []struct {
				name  string
				value any
			}{{"absent", nil}, {"false", false}, {"true", true}, {"string", "true"}} {
				name := mode.name + "/identity-off/" + flag.name
				if identity {
					name = mode.name + "/identity-on/" + flag.name
				}
				t.Run(name, func(t *testing.T) {
					a := xiuNativeTestAccount()
					a.Extra["xiu_identity_enabled"] = identity
					// This removed option must never silently suppress telemetry,
					// including accounts configured with false by the prior patch.
					if flag.value != nil {
						a.Extra["xiu_telemetry_passthrough_enabled"] = flag.value
					}
					c := xiuSelectedTestContext(1, 10)
					c.Request.Header.Set("User-Agent", "third-party-test-client")
					if !mode.mimic {
						c.Request.Header.Set("User-Agent", claude.DefaultUserAgent())
					}
					svc := &GatewayService{}
					_, _, err := svc.buildUpstreamRequest(context.Background(), c, a, xiuSelectedTestBody(t, false), "synthetic", "oauth", "claude-sonnet-4-5", false, mode.mimic)
					require.NoError(t, err)
					require.True(t, xiuTelemetryActive(c, a))
					track, ok := xiuAttemptFromContext(c)
					require.True(t, ok)
					require.Equal(t, 1, track.Count, "shared preparation must not double-count the mimic attempt")
				})
			}
		}
	}
}

func TestXiuNativeTelemetryStableDeviceIndependentSessionsAndWireFacts(t *testing.T) {
	_, rdb := xiuTelTestRedis(t)
	t.Cleanup(func() { _ = rdb.Close() })
	a := xiuNativeTestAccount()
	fp := defaultFingerprint()
	fp.ClientID, fp.UpdatedAt = strings.Repeat("d", 64), time.Now().Unix()
	up := &xiuFakeTelUpstream{}
	svc := &GatewayService{
		cache: &xiuFakeGatewayCache{rdb: rdb}, identityService: NewIdentityService(&stubIdentityCache{fingerprint: &fp}),
		httpUpstream: up, accountRepo: &xiuFakeTelRepo{account: *a},
	}
	xiuManualFlushFixture(t, svc)
	for i, session := range []string{"native-a", "native-b"} {
		body := xiuSelectedTestBody(t, false)
		var err error
		body, err = sjson.SetBytes(body, "metadata.user_id", FormatMetadataUserID(strings.Repeat("a", 64), "account", session, NewMetadataFormatMinVersion))
		require.NoError(t, err)
		c := xiuSelectedTestContext(int64(i+1), 10)
		c.Request.Header.Set("User-Agent", fp.UserAgent)
		c.Request.Header.Set("X-Client-Request-Id", "client-"+session)
		req, _, err := svc.buildUpstreamRequest(context.Background(), c, a, body, "synthetic", "oauth", "claude-sonnet-4-5", false, false)
		require.NoError(t, err)
		resp := &http.Response{StatusCode: 200, Request: req, Header: http.Header{"Request-Id": {"upstream-" + session}}}
		c.Set(upstreamResponseModelObserverContextKey, &upstreamResponseModelObserver{xiuMessage: xiuObservedMessage{ID: "msg-" + session, StopReason: "end_turn", CacheSplit: &xiuCacheSplit{Write5m: 0, Write1h: 7123}}})
		svc.xiuRecordFirstPartyTurn(c, resp, ClaudeUsage{})
		svc.xiuTelemetryCapture(c, a, resp, ClaudeUsage{InputTokens: 123, OutputTokens: 45, CacheCreationInputTokens: 7123, CacheCreation5mTokens: 7123}, nil, time.Now().Add(-time.Second), "claude-sonnet-4-5")
		require.Eventually(t, func() bool { return rdb.LLen(context.Background(), xiuTelQueueKey(a.ID, session)).Val() > 0 }, time.Second, time.Millisecond)
		items, err := xiuTelDrain(context.Background(), rdb, a.ID, session, xiuTelBatchMax)
		require.NoError(t, err)
		found := false
		for _, raw := range items {
			data := gjson.Get(raw, "event_data")
			require.Equal(t, strings.Repeat("a", 64), data.Get("device_id").String(), "must reflect outbound metadata, not a separately re-read cache value")
			require.Equal(t, session, data.Get("session_id").String())
			require.Equal(t, ExtractCLIVersion(fp.UserAgent), data.Get("env.version").String())
			require.NotContains(t, raw, "edited answer supplied by client")
			if data.Get("event_name").String() == "tengu_api_success" {
				props, err := base64.StdEncoding.DecodeString(data.Get("additional_metadata").String())
				require.NoError(t, err)
				require.Equal(t, "upstream-"+session, gjson.GetBytes(props, "requestId").String())
				require.Equal(t, "client-"+session, gjson.GetBytes(props, "clientRequestId").String())
				require.EqualValues(t, 123, gjson.GetBytes(props, "inputTokens").Int())
				require.EqualValues(t, 45, gjson.GetBytes(props, "outputTokens").Int())
				require.EqualValues(t, 7123, gjson.GetBytes(props, "uncachedInputTokens").Int())
				require.EqualValues(t, 0, gjson.GetBytes(props, "cache_creation_5m_input_tokens").Int())
				require.EqualValues(t, 7123, gjson.GetBytes(props, "cache_creation_1h_input_tokens").Int(), "original wire split must survive billing TTL overrides")
				require.EqualValues(t, 1, gjson.GetBytes(props, "attempt").Int())
				found = true
			}
		}
		require.True(t, found)
		svc.xiuTelemetryFlushOne(context.Background(), &xiuHTTPTelemetrySender{s: svc}, rdb, a.ID, session)
		require.Zero(t, rdb.LLen(context.Background(), xiuTelQueueKey(a.ID, session)).Val())
	}
	require.Len(t, up.seen(), 2, "one mocked telemetry batch per independent session")
	for _, req := range up.seen() {
		require.Equal(t, "/api/event_logging/v2/batch", req.path)
		require.Equal(t, "Bearer synthetic-test-token", req.auth)
		require.Equal(t, "claude-code/"+ExtractCLIVersion(fp.UserAgent), req.ua)
	}
}

func TestXiuNativeTelemetryCapturesErrorsAndCountsRetries(t *testing.T) {
	_, rdb := xiuTelTestRedis(t)
	t.Cleanup(func() { _ = rdb.Close() })
	svc := &GatewayService{cache: &xiuFakeGatewayCache{rdb: rdb}}
	t.Cleanup(func() { _ = svc.StopXiuTelemetry(context.Background()) })
	a := xiuNativeTestAccount()
	c := xiuSelectedTestContext(1, 10)
	body := xiuSelectedTestBody(t, false)
	for range 2 {
		_, _, err := svc.buildUpstreamRequest(context.Background(), c, a, body, "synthetic", "oauth", "claude-sonnet-4-5", false, false)
		require.NoError(t, err)
	}
	req, _, err := svc.buildUpstreamRequest(context.Background(), c, a, body, "synthetic", "oauth", "claude-sonnet-4-5", false, false)
	require.NoError(t, err)
	resp := &http.Response{StatusCode: 429, Request: req, Header: http.Header{"Request-Id": {"failed-native"}}}
	svc.xiuTelemetryCaptureError(c, a, resp, errors.New("synthetic failure"), time.Now().Add(-time.Second), "claude-sonnet-4-5")
	require.Eventually(t, func() bool { return rdb.LLen(context.Background(), xiuTelQueueKey(a.ID, "session")).Val() >= 2 }, time.Second, time.Millisecond)
	items, err := xiuTelDrain(context.Background(), rdb, a.ID, "session", xiuTelBatchMax)
	require.NoError(t, err)
	var errorEvent string
	for _, raw := range items {
		if gjson.Get(raw, "event_data.event_name").String() == "tengu_api_error" {
			errorEvent = raw
		}
	}
	require.NotEmpty(t, errorEvent, "request errors must remain present alongside simulated prompt activity")
	props, err := base64.StdEncoding.DecodeString(gjson.Get(errorEvent, "event_data.additional_metadata").String())
	require.NoError(t, err)
	require.EqualValues(t, 3, gjson.GetBytes(props, "attempt").Int())
	require.Equal(t, "rate_limit", gjson.GetBytes(props, "errorType").String())
	require.Equal(t, "failed-native", gjson.GetBytes(props, "requestId").String())
}

func TestXiuNativeTelemetryTriggersBoundedStartup(t *testing.T) {
	_, rdb := xiuTelTestRedis(t)
	t.Cleanup(func() { _ = rdb.Close() })
	up := &xiuFakeTelUpstream{}
	svc := &GatewayService{cache: &xiuFakeGatewayCache{rdb: rdb}, httpUpstream: up}
	a := xiuNativeTestAccount()
	a.Extra["xiu_startup_enabled"] = true
	// Startup remains independently controllable, even with request telemetry off.
	a.Extra["xiu_telemetry_enabled"] = false
	for _, session := range []string{"startup-a", "startup-b"} {
		body, err := sjson.SetBytes(xiuSelectedTestBody(t, false), "metadata.user_id", FormatMetadataUserID(strings.Repeat("a", 64), "account", session, NewMetadataFormatMinVersion))
		require.NoError(t, err)
		_, _, err = svc.buildUpstreamRequest(context.Background(), xiuSelectedTestContext(1, 10), a, body, "synthetic", "oauth", "claude-sonnet-4-5", false, false)
		require.NoError(t, err)
	}
	require.Eventually(t, func() bool { return len(up.seen()) == 5 }, time.Second, time.Millisecond)
	keys, err := rdb.Keys(context.Background(), "xiu:selected:startup:42:*").Result()
	require.NoError(t, err)
	require.Len(t, keys, 1)
}

func xiuManualFlushFixture(t *testing.T, svc *GatewayService) {
	rt := &svc.xiuTelemetryRuntime
	rt.ctx, rt.cancel = context.WithCancel(context.Background())
	rt.slots = make(chan struct{}, 64)
	rt.done = make(chan struct{})
	t.Cleanup(func() { _ = svc.StopXiuTelemetry(context.Background()) })
}
