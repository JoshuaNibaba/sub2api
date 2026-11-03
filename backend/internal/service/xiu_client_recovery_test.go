package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func TestXiuThinkingDisplayNegotiationAcrossBuilders(t *testing.T) {
	for _, endpoint := range []string{"messages", "count_tokens"} {
		for _, mimic := range []bool{false, true} {
			for _, display := range []string{"updates", "highlights", "omitted", "summarized", ""} {
				t.Run(endpoint+"/"+map[bool]string{false: "native", true: "mimic"}[mimic]+"/"+display, func(t *testing.T) {
					svc, account := xiuBehaviorTestService()
					body := xiuSelectedTestBody(t, false)
					var err error
					if display != "" {
						body, err = sjson.SetBytes(body, "thinking.display", display)
						require.NoError(t, err)
					}
					c := xiuSelectedTestContext(7, 9)
					c.Request.Header.Set("User-Agent", "claude-cli/2.1.302 (external, cli)")
					if display == "updates" {
						c.Request.Header.Set("anthropic-beta", xiuBetaThinkingDisplayUpdates)
					}
					req, out := xiuBehaviorBuild(t, svc, account, c, body, endpoint, mimic)
					require.Equal(t, display, gjson.GetBytes(out, "thinking.display").String())
					require.Equal(t, display == "updates", containsBetaToken(getHeaderRaw(req.Header, "anthropic-beta"), xiuBetaThinkingDisplayUpdates))
					require.Equal(t, string(out), string(xiuSignCCH(out, xiuDefaultCLIProfile().Version)))
					// Same client context after a downgrade must not resurrect updates.
					c.Request.Header.Del("anthropic-beta")
					downgraded, err := sjson.SetBytes(body, "thinking.display", "omitted")
					require.NoError(t, err)
					retry, retried := xiuBehaviorBuild(t, svc, account, c, downgraded, endpoint, mimic)
					require.Equal(t, "omitted", gjson.GetBytes(retried, "thinking.display").String())
					require.False(t, containsBetaToken(getHeaderRaw(retry.Header, "anthropic-beta"), xiuBetaThinkingDisplayUpdates))
				})
			}
		}
	}
}

func TestXiuThinkingDisplayPolicyAndMissingCompanion(t *testing.T) {
	for _, endpoint := range []string{"messages", "count_tokens"} {
		for _, mimic := range []bool{false, true} {
			svc, account := xiuBehaviorTestService()
			body, err := sjson.SetBytes(xiuSelectedTestBody(t, false), "thinking.display", "updates")
			require.NoError(t, err)
			c := xiuSelectedTestContext(7, 9)
			c.Request.Header.Set("anthropic-beta", xiuBetaThinkingDisplayUpdates)
			c.Set(betaPolicyFilterSetKey, map[string]struct{}{xiuBetaThinkingDisplayUpdates: {}})
			req, out := xiuBehaviorBuild(t, svc, account, c, body, endpoint, mimic)
			require.False(t, containsBetaToken(getHeaderRaw(req.Header, "anthropic-beta"), xiuBetaThinkingDisplayUpdates))
			require.False(t, gjson.GetBytes(out, "thinking.display").Exists())
			require.Equal(t, "enabled", gjson.GetBytes(out, "thinking.type").String())
			require.Equal(t, int64(128), gjson.GetBytes(out, "thinking.budget_tokens").Int())
			require.Equal(t, string(out), string(xiuSignCCH(out, xiuDefaultCLIProfile().Version)))
			// A native client's missing beta is not silently re-enabled by the gateway.
			c = xiuSelectedTestContext(7, 9)
			_, out = xiuBehaviorBuild(t, svc, account, c, body, endpoint, false)
			require.False(t, gjson.GetBytes(out, "thinking.display").Exists())
		}
	}
}

func TestXiuThinkingRecoveryUsesIncomingClientIdentity(t *testing.T) {
	for _, endpoint := range []string{"messages", "count_tokens"} {
		svc, account := xiuBehaviorTestService()
		c := xiuSelectedTestContext(7, 9)
		c.Request.Header.Set("User-Agent", "claude-cli/2.1.302 (external, cli)")
		c.Request.Header.Set("anthropic-beta", xiuBetaThinkingDisplayUpdates)
		body, err := sjson.SetBytes(xiuSelectedTestBody(t, false), "thinking.display", "updates")
		require.NoError(t, err)
		_, _ = xiuBehaviorBuild(t, svc, account, c, body, endpoint, false)
		require.True(t, xiuClientOwnsThinkingRecovery(c, 400, nil))
		body, err = sjson.SetBytes(body, "metadata.user_id", "not-claude-code-metadata")
		require.NoError(t, err)
		// Outgoing identity rewriting may create valid metadata. That cannot make
		// an incoming third-party request eligible for CC-owned recovery.
		_, _ = xiuBehaviorBuild(t, svc, account, c, body, endpoint, true)
		require.False(t, xiuClientOwnsThinkingRecovery(c, 400, nil))
	}
}

type xiuRecoveryUpstream struct {
	*anthropicHTTPUpstreamRecorder
	calls int
}

func (u *xiuRecoveryUpstream) DoWithTLS(req *http.Request, proxy string, id int64, concurrency int, profile *tlsfingerprint.Profile) (*http.Response, error) {
	u.calls++
	return u.anthropicHTTPUpstreamRecorder.DoWithTLS(req, proxy, id, concurrency, profile)
}

// Exercise the actual forwarding entry points. CC receives one original error
// and performs its own next request; no invisible retry, failover, or account
// capability latch is installed by this gateway.
func TestXiuClaudeCodeOwnsDisplayErrorRecovery(t *testing.T) {
	for _, endpoint := range []string{"messages", "count_tokens"} {
		for _, tc := range []struct {
			display, message string
			status           int
		}{
			{"updates", "thinking.adaptive.display: Input should be 'summarized', 'omitted', 'highlights'", 400},
			{"highlights", "thinking.enabled.display: Input should be 'summarized', 'omitted'", 400},
			{"updates", "This deployment does not accept this request", 422},
		} {
			t.Run(endpoint+"/"+tc.display+"/"+tc.message, func(t *testing.T) {
				recorder := &anthropicHTTPUpstreamRecorder{}
				upstream := &xiuRecoveryUpstream{anthropicHTTPUpstreamRecorder: recorder}
				svc := newForwardPartialUsageServiceForTest(recorder)
				svc.httpUpstream = upstream
				svc.cfg.Gateway.FailoverOn400 = true
				account := newAnthropicOAuthAccountForPartialUsageTest()
				account.Extra = map[string]any{"xiu_enabled": false}
				body, err := sjson.SetBytes([]byte(`{"model":"claude-sonnet-4-5","max_tokens":512,"messages":[{"role":"user","content":"hello"}],"thinking":{"type":"adaptive"}}`), "thinking.display", tc.display)
				require.NoError(t, err)
				body, err = sjson.SetBytes(body, "metadata.user_id", FormatMetadataUserID("client", "account", "session", "2.1.302"))
				require.NoError(t, err)
				errorBody, err := sjson.SetBytes([]byte(`{"type":"error","error":{"type":"invalid_request_error"},"request_id":"request-original"}`), "error.message", tc.message)
				require.NoError(t, err)
				upstream.resp = &http.Response{StatusCode: tc.status, Header: http.Header{"Request-Id": {"request-original"}, "Set-Cookie": {"private=omit"}}, Body: io.NopCloser(strings.NewReader(string(errorBody)))}
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/"+endpoint, nil)
				c.Request.Header.Set("User-Agent", "claude-cli/2.1.302 (external, cli)")
				c.Request.Header.Set("anthropic-beta", xiuBetaThinkingDisplayUpdates)
				parsed, err := ParseGatewayRequest(NewRequestBodyRef(body), PlatformAnthropic)
				require.NoError(t, err)
				if endpoint == "messages" {
					_, err = svc.Forward(context.Background(), c, account, parsed)
				} else {
					err = svc.ForwardCountTokens(context.Background(), c, account, parsed)
				}
				require.Error(t, err)
				var failover *UpstreamFailoverError
				require.NotErrorAs(t, err, &failover)
				require.Equal(t, 1, upstream.calls)
				require.Equal(t, tc.status, w.Code)
				require.Equal(t, string(errorBody), w.Body.String())
				require.Equal(t, "request-original", w.Header().Get("request-id"))
				require.Empty(t, w.Header().Get("Set-Cookie"))
			})
		}
	}
	// Other clients and statuses retain the existing gateway error handling.
	c := xiuSelectedTestContext(7, 9)
	xiuObserveThinkingDisplay(c, []byte(`{"thinking":{"display":"updates"}}`))
	require.False(t, xiuClientOwnsThinkingRecovery(c, 400, nil))
	c.Request.Header.Set("User-Agent", "claude-cli/2.1.302 (external, cli)")
	require.False(t, xiuClientOwnsThinkingRecovery(c, 429, nil))
}
