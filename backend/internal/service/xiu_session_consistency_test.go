package service

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func TestXiuExplicitSessionMappingConsistency(t *testing.T) {
	fp := defaultFingerprint()
	fp.ClientID = "device"
	svc := &GatewayService{identityService: NewIdentityService(&stubIdentityCache{fingerprint: &fp})}
	account := xiuSelectedTestAccount()
	account.Extra["account_uuid"] = "account"

	for _, tc := range []struct {
		name     string
		metadata string
		session  string
	}{
		{name: "header only", session: "client-a"},
		{name: "generic metadata with header", metadata: "customer-123", session: "client-a"},
		{name: "metadata session takes precedence", metadata: FormatMetadataUserID("client", "account", "body-session", "2.1.100"), session: "body-session"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}]}`)
			if tc.metadata != "" {
				var err error
				body, err = sjson.SetBytes(body, "metadata.user_id", tc.metadata)
				require.NoError(t, err)
			}
			build := func(endpoint, header string, keyID, userID int64) string {
				t.Helper()
				c := xiuSelectedTestContext(keyID, userID)
				c.Request.Header.Set("X-Claude-Code-Session-Id", header)
				var req *http.Request
				var out []byte
				var err error
				if endpoint == "messages" {
					req, out, err = svc.buildUpstreamRequest(context.Background(), c, account, body, "synthetic", "oauth", "claude-sonnet-4-5", false, false)
				} else {
					req, out, err = svc.buildCountTokensRequest(context.Background(), c, account, body, "synthetic", "oauth", "claude-sonnet-4-5", false)
				}
				require.NoError(t, err)
				session := xiuBodySessionID(out)
				if endpoint == "count_tokens" {
					snapshot, ok := xiuSnapshot(req)
					require.True(t, ok)
					session = snapshot.SessionID
					require.False(t, gjson.GetBytes(out, "metadata").Exists())
				}
				require.NotEmpty(t, session)
				require.Equal(t, session, getHeaderRaw(req.Header, "x-claude-code-session-id"))
				return session
			}
			first := build("messages", "client-a", 7, 9)
			for _, endpoint := range []string{"messages", "count_tokens"} {
				require.Equal(t, first, build(endpoint, "client-a", 7, 9), endpoint)
				other := build(endpoint, "client-b", 7, 9)
				if tc.session == "body-session" {
					require.Equal(t, first, other, "metadata session must take precedence over the header")
				} else {
					require.NotEqual(t, first, other, "distinct explicit headers must remain isolated")
				}
				require.NotEqual(t, first, build(endpoint, "client-a", 8, 9), "API keys remain isolated")
				require.NotEqual(t, first, build(endpoint, "client-a", 7, 10), "users remain isolated")
			}
			// Preserve the existing v2 mapping for valid metadata/header sessions.
			scope := xiuSelectedStateHash(xiuSelectedTestContext(7, 9), tc.session)
			require.Equal(t, generateUUIDFromSeed("xiu-session-v2|device|"+scope), first)
		})
	}
}
