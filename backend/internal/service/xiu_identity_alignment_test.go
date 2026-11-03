package service

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func TestXiuNativeIdentitySameAPIKeyMultipleClients(t *testing.T) {
	_, rdb := xiuTelTestRedis(t)
	fp := defaultFingerprint()
	fp.ClientID = "stable-device"
	svc := &GatewayService{cache: &xiuFakeGatewayCache{rdb: rdb}, identityService: NewIdentityService(&stubIdentityCache{fingerprint: &fp})}
	t.Cleanup(func() { require.NoError(t, svc.StopXiuTelemetry(context.Background())) })
	a := xiuSelectedTestAccount()
	a.Extra["account_uuid"] = "upstream-account"
	a.Extra["session_id_masking_enabled"] = true
	body := xiuSelectedTestBody(t, false)
	sessions := map[string]string{}
	for _, client := range []string{"A", "B", "A"} {
		original, err := sjson.SetBytes(body, "metadata.user_id", FormatMetadataUserID("client-"+client, "client-account", client, NewMetadataFormatMinVersion))
		require.NoError(t, err)
		c := xiuSelectedTestContext(7, 9)
		c.Request.Header.Set("User-Agent", "claude-cli/2.1.170 (external, cli)")
		c.Request.Header.Set("X-Stainless-OS", "Windows")
		c.Request.Header.Set("X-Stainless-Arch", "x86")
		req, out, err := svc.buildUpstreamRequest(context.Background(), c, a, original, "synthetic", "oauth", "claude-sonnet-4-5", false, false)
		require.NoError(t, err)
		snap, ok := xiuSnapshot(req)
		require.True(t, ok)
		require.Equal(t, "stable-device", snap.DeviceID)
		require.Equal(t, xiuDefaultCLIProfile().Version, snap.CLI.Version)
		require.Empty(t, xiuRequestAuditIssues(req, out, snap))
		require.Equal(t, xiuDefaultCLIProfile().Version, xiuClientCCVersionFromBody(out))
		if prior, exists := sessions[client]; exists {
			require.Equal(t, prior, snap.SessionID)
		} else {
			sessions[client] = snap.SessionID
		}
		for _, field := range []string{"messages", "tools", "thinking", "system.1", "temperature", "top_p", "top_k", "output_config"} {
			require.JSONEq(t, gjson.GetBytes(original, field).Raw, gjson.GetBytes(out, field).Raw, field)
		}
	}
	require.NotEqual(t, sessions["A"], sessions["B"])
	// Same downstream session under a different API key is also isolated.
	c := xiuSelectedTestContext(8, 9)
	body, _ = sjson.SetBytes(body, "metadata.user_id", FormatMetadataUserID("client-A", "client-account", "A", NewMetadataFormatMinVersion))
	req, _, err := svc.buildUpstreamRequest(context.Background(), c, a, body, "synthetic", "oauth", "claude-sonnet-4-5", false, false)
	require.NoError(t, err)
	snap, _ := xiuSnapshot(req)
	require.NotEqual(t, sessions["A"], snap.SessionID)
}
func TestXiuRoutingStableAndAuxiliaryIsolated(t *testing.T) {
	svc := &GatewayService{}
	body := xiuSelectedTestBody(t, false)
	parsed, err := ParseGatewayRequest(NewRequestBodyRef(body), PlatformAnthropic)
	require.NoError(t, err)
	parsed.SessionContext = &SessionContext{APIKeyID: 7, UserID: 9}
	main := svc.GenerateSessionHash(parsed)
	next, _ := sjson.SetBytes(body, "messages.-1", map[string]any{"role": "user", "content": "next turn"})
	advanced, err := ParseGatewayRequest(NewRequestBodyRef(next), PlatformAnthropic)
	require.NoError(t, err)
	advanced.SessionContext = parsed.SessionContext
	require.Equal(t, main, svc.GenerateSessionHash(advanced))
	copySC := *parsed.SessionContext
	copySC.RequestClass = "auxiliary"
	advanced.SessionContext = &copySC
	require.NotEqual(t, main, svc.GenerateSessionHash(advanced))
	require.Contains(t, svc.GenerateSessionHash(advanced), "aux:")
	copySC.RequestClass = ""
	copySC.APIKeyID = 8
	require.NotEqual(t, main, svc.GenerateSessionHash(advanced))
}
func TestXiuSnapshotImmutableAndLifecycleSharedAcrossSessions(t *testing.T) {
	_, rdb := xiuTelTestRedis(t)
	svc := &GatewayService{cache: &xiuFakeGatewayCache{rdb: rdb}}
	a := xiuSelectedTestAccount()
	body := xiuSelectedTestBody(t, false)
	build := func(body []byte) *http.Request {
		req, err := http.NewRequest("POST", "https://api.anthropic.com/v1/messages", nil)
		require.NoError(t, err)
		xiuSetHeaderWire(req.Header, "user-agent", xiuInferenceUserAgent(xiuDefaultCLIProfile()))
		svc.xiuSnapshotRequest(context.Background(), a, req, body)
		return req
	}
	req := build(body)
	first, ok := xiuSnapshot(req)
	require.True(t, ok)
	require.Positive(t, first.EpochMs)
	other, _ := sjson.SetBytes(body, "metadata.user_id", FormatMetadataUserID(first.DeviceID, "account", "different-session", NewMetadataFormatMinVersion))
	second, _ := xiuSnapshot(build(other))
	require.Equal(t, first.EpochMs, second.EpochMs)
	require.Equal(t, first.Lifecycle, second.Lifecycle)
	require.LessOrEqual(t, first.uptime(time.Now().UnixMilli()), second.uptime(time.Now().Add(time.Second).UnixMilli()))
	a.Extra["xiu_identity_override"] = map[string]any{"platform": "win32"}
	still, _ := xiuSnapshot(req)
	require.Equal(t, first, still)
	in := xiuTestInput()
	in.HasLifecycle = true
	in.UptimeSec = 42
	event := xiuBuildTelemetryEventData("test", in.SuccessAtMs, in, first.Identity, first.CLI)
	require.NotContains(t, event, "process", "a gateway lifecycle is not measured client process data")
}
func TestXiuAuditIsReadOnlyAndContainsOnlyIssueCodes(t *testing.T) {
	svc := &GatewayService{}
	a := xiuSelectedTestAccount()
	c := xiuSelectedTestContext(1, 2)
	req, body, err := svc.buildUpstreamRequest(context.Background(), c, a, xiuSelectedTestBody(t, false), "secret-token", "oauth", "claude-sonnet-4-5", false, false)
	require.NoError(t, err)
	snap, _ := xiuSnapshot(req)
	before := req.Header.Clone()
	original := string(body)
	xiuSetHeaderWire(req.Header, "x-claude-code-session-id", "mismatch")
	issues := xiuRequestAuditIssues(req, body, snap)
	require.Contains(t, issues, "session_mismatch")
	require.NotContains(t, issues, "secret-token")
	require.Equal(t, original, string(body))
	deleteHeaderAllForms(req.Header, "x-claude-code-session-id")
	deleteHeaderAllForms(before, "x-claude-code-session-id")
	require.Equal(t, before, req.Header)
}

func TestXiuCountTokensUsesSameNativeIdentityAndSession(t *testing.T) {
	fp := defaultFingerprint()
	fp.ClientID = "device"
	svc := &GatewayService{identityService: NewIdentityService(&stubIdentityCache{fingerprint: &fp})}
	a := xiuSelectedTestAccount()
	a.Extra["account_uuid"] = "account"
	body := xiuSelectedTestBody(t, false)
	c := xiuSelectedTestContext(7, 9)
	messages, _, err := svc.buildUpstreamRequest(context.Background(), c, a, body, "synthetic", "oauth", "claude-sonnet-4-5", false, false)
	require.NoError(t, err)
	count, out, err := svc.buildCountTokensRequest(context.Background(), xiuSelectedTestContext(7, 9), a, body, "synthetic", "oauth", "claude-sonnet-4-5", false)
	require.NoError(t, err)
	messageSnap, _ := xiuSnapshot(messages)
	countSnap, _ := xiuSnapshot(count)
	require.Equal(t, messageSnap.DeviceID, countSnap.DeviceID)
	require.Equal(t, messageSnap.SessionID, countSnap.SessionID)
	require.Equal(t, messageSnap.CLI, countSnap.CLI)
	require.Equal(t, messageSnap.CLI.Version, xiuClientCCVersionFromBody(out))
}
func TestXiuHeaderOnlySessionIsMappedWithoutMergingClients(t *testing.T) {
	fp := defaultFingerprint()
	fp.ClientID = "device"
	svc := &GatewayService{identityService: NewIdentityService(&stubIdentityCache{fingerprint: &fp})}
	a := xiuSelectedTestAccount()
	a.Extra["account_uuid"] = "account"
	body := []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}]}`)
	sessions := []string{}
	for _, sid := range []string{"client-a", "client-b"} {
		c := xiuSelectedTestContext(7, 9)
		c.Request.Header.Set("X-Claude-Code-Session-Id", sid)
		req, out, err := svc.buildUpstreamRequest(context.Background(), c, a, body, "synthetic", "oauth", "claude-sonnet-4-5", false, false)
		require.NoError(t, err)
		snap, ok := xiuSnapshot(req)
		require.True(t, ok)
		require.Equal(t, "device", snap.DeviceID)
		require.Equal(t, snap.SessionID, xiuBodySessionID(out))
		sessions = append(sessions, snap.SessionID)
	}
	require.NotEqual(t, sessions[0], sessions[1])
}

type xiuFailingAtomicIdentityCache struct{ stubIdentityCache }

func (*xiuFailingAtomicIdentityCache) GetFingerprint(context.Context, int64) (*Fingerprint, error) {
	return nil, errors.New("redis unavailable")
}
func (*xiuFailingAtomicIdentityCache) GetOrCreateFingerprint(context.Context, int64, *Fingerprint) (*Fingerprint, error) {
	return nil, errors.New("redis unavailable")
}
func TestXiuAlignedIdentityDoesNotFallbackOnRedisFailure(t *testing.T) {
	svc := &GatewayService{identityService: NewIdentityService(&xiuFailingAtomicIdentityCache{})}
	a := xiuSelectedTestAccount()
	for _, endpoint := range []string{"messages", "count_tokens"} {
		c := xiuSelectedTestContext(7, 9)
		var req *http.Request
		var err error
		if endpoint == "messages" {
			req, _, err = svc.buildUpstreamRequest(context.Background(), c, a, xiuSelectedTestBody(t, false), "synthetic", "oauth", "claude-sonnet-4-5", false, false)
		} else {
			req, _, err = svc.buildCountTokensRequest(context.Background(), c, a, xiuSelectedTestBody(t, false), "synthetic", "oauth", "claude-sonnet-4-5", false)
		}
		require.ErrorContains(t, err, "stable account identity unavailable", endpoint)
		require.Nil(t, req)
	}
}

func TestXiuNativeExistingCCHResignedAfterMetadataRewrite(t *testing.T) {
	fp := defaultFingerprint()
	fp.ClientID = "device"
	svc := &GatewayService{identityService: NewIdentityService(&stubIdentityCache{fingerprint: &fp})}
	a := xiuSelectedTestAccount()
	a.Extra["account_uuid"] = "account"
	a.Extra["xiu_billing_enabled"] = false
	body := []byte(`{"messages":[{"role":"user","content":"literal cch=abcde; must stay"}],"model":"claude-sonnet-4-5","metadata":{"user_id":"` + FormatMetadataUserID("client", "account", "session", "2.1.100") + `"},"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.100; cc_entrypoint=cli; cch=abcde;"}]}`)
	for _, endpoint := range []string{"messages", "count_tokens"} {
		var out []byte
		var err error
		if endpoint == "messages" {
			_, out, err = svc.buildUpstreamRequest(context.Background(), xiuSelectedTestContext(7, 9), a, body, "synthetic", "oauth", "claude-sonnet-4-5", false, false)
		} else {
			_, out, err = svc.buildCountTokensRequest(context.Background(), xiuSelectedTestContext(7, 9), a, body, "synthetic", "oauth", "claude-sonnet-4-5", false)
		}
		require.NoError(t, err)
		require.Equal(t, "literal cch=abcde; must stay", gjson.GetBytes(out, "messages.0.content").String())
		billing := gjson.GetBytes(out, "system.0.text").String()
		require.NotContains(t, billing, "cch=abcde;")
		normalized, err := sjson.SetBytes(out, "system.0.text", xiuCCHBillingValueRe.ReplaceAllString(billing, "cch=00000;"))
		require.NoError(t, err)
		want, ok := xiuComputeCCHForVersion(normalized, xiuDefaultCLIProfile().Version)
		require.True(t, ok)
		require.Contains(t, billing, "cch="+want+";", endpoint)
	}
}
