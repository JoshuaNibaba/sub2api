package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func TestForwardCountTokens_RejectingUpstreamAcceptsSanitizedMetadata(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, mode := range []string{"oauth", "apikey", "apikey passthrough"} {
		t.Run(mode, func(t *testing.T) {
			body := []byte(`{"model":"claude-sonnet-4-5","metadata":{"user_id":"customer"},"messages":[{"role":"user","content":"metadata must remain literal input text"}],"system":"count precisely","tools":[{"name":"read","input_schema":{"type":"object","properties":{"metadata":{"type":"string"}}}}],"thinking":{"type":"enabled","budget_tokens":1024},"max_tokens":4096}`)
			body, err := sjson.SetBytes(body, "metadata.user_id", FormatMetadataUserID("device", "account", "session", "2.1.302"))
			require.NoError(t, err)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "/v1/messages/count_tokens", r.URL.Path)
				sent, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				if gjson.GetBytes(sent, "metadata").Exists() {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"error":{"type":"invalid_request_error","message":"metadata: Extra inputs are not permitted"}}`)
					return
				}
				require.False(t, gjson.GetBytes(sent, "max_tokens").Exists())
				for _, path := range []string{"messages", "system", "tools", "thinking"} {
					require.JSONEq(t, gjson.GetBytes(body, path).Raw, gjson.GetBytes(sent, path).Raw, path)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"input_tokens":42}`)
			}))
			defer upstream.Close()
			svc := &GatewayService{
				cfg:          &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}},
				httpUpstream: &countTokensLocalUpstream{target: upstream.URL},
				settingService: NewSettingService(&gatewayTTLSettingRepo{data: map[string]string{}}, &config.Config{}),
			}
			account := &Account{ID: 14, Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "synthetic"}, Extra: map[string]any{"xiu_identity_enabled": false}}
			if mode == "oauth" {
				account.Type = AccountTypeOAuth
				account.Credentials = map[string]any{"access_token": "synthetic"}
			} else if mode == "apikey passthrough" {
				account.Extra["anthropic_passthrough"] = true
			}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", nil)
			c.Request.Header.Set("User-Agent", "claude-cli/2.1.302 (external, cli)")
			parsed, err := ParseGatewayRequest(NewRequestBodyRef(body), PlatformAnthropic)
			require.NoError(t, err)
			require.NoError(t, svc.ForwardCountTokens(context.Background(), c, account, parsed))
			require.Equal(t, http.StatusOK, rec.Code)
			require.JSONEq(t, `{"input_tokens":42}`, rec.Body.String())
		})
	}
}

type countTokensLocalUpstream struct {
	target string
}

func (u *countTokensLocalUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	local, err := http.NewRequestWithContext(req.Context(), req.Method, u.target+req.URL.RequestURI(), req.Body)
	if err != nil {
		return nil, err
	}
	local.Header = req.Header.Clone()
	return http.DefaultClient.Do(local)
}

func TestCountTokensMetadataRemovalPreservesMappedIdentity(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, mimic := range []bool{false, true} {
		for _, headerOnly := range []bool{false, true} {
			for _, keyID := range []int64{7, 8} {
				c := xiuSelectedTestContext(keyID, 9)
				c.Request.Header.Set("X-Claude-Code-Session-Id", "downstream-session")
				svc, account := xiuBehaviorTestService()
				body := xiuSelectedTestBody(t, false)
				body, err := sjson.DeleteBytes(body, "messages.1.output_config")
				require.NoError(t, err)
				if headerOnly {
					body, err = sjson.DeleteBytes(body, "metadata")
					require.NoError(t, err)
				}
				messages, messagesBody, err := svc.buildUpstreamRequest(context.Background(), c, account, body, "synthetic", "oauth", "claude-sonnet-4-5", false, mimic)
				require.NoError(t, err)
				count, wire, err := svc.buildCountTokensRequest(context.Background(), c, account, body, "synthetic", "oauth", "claude-sonnet-4-5", mimic)
				require.NoError(t, err)
				require.False(t, gjson.GetBytes(wire, "metadata").Exists())
				require.NotEmpty(t, getHeaderRaw(count.Header, "x-claude-code-session-id"))
				require.Equal(t, getHeaderRaw(messages.Header, "x-claude-code-session-id"), getHeaderRaw(count.Header, "x-claude-code-session-id"))
				messageSnap, ok := xiuSnapshot(messages)
				require.True(t, ok)
				countSnap, ok := xiuSnapshot(count)
				require.True(t, ok)
				require.Equal(t, messageSnap.DeviceID, countSnap.DeviceID)
				require.Equal(t, messageSnap.SessionID, countSnap.SessionID)
				require.Empty(t, xiuRequestAuditIssues(count, wire, countSnap))
				require.True(t, gjson.GetBytes(messagesBody, "metadata").Exists(), "Messages must retain its own identity metadata")
				require.Equal(t, wire, xiuSignCCH(wire, countSnap.CLI.Version), "CCH must sign the final sanitized body")
				actual, err := io.ReadAll(count.Body)
				require.NoError(t, err)
				require.Equal(t, wire, actual)
				require.EqualValues(t, len(actual), count.ContentLength)
				require.NotContains(t, string(actual), "downstream-session")
				for _, path := range []string{"messages", "tools", "thinking", "output_config"} {
					require.JSONEq(t, gjson.GetBytes(messagesBody, path).Raw, gjson.GetBytes(wire, path).Raw, path)
				}
				_ = messages.Body.Close()
				_ = count.Body.Close()
			}
		}
	}
}

// Keep this test on a local HTTP server while exercising the real builder.
func (u *countTokensLocalUpstream) DoWithTLS(req *http.Request, proxyURL string, id int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, id, concurrency)
}
