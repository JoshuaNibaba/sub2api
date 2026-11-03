//go:build unit

package handler

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	middleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/sjson"
)

type sessionRoutingCaptureCache struct {
	service.GatewayCache
	keys []string
}

func (c *sessionRoutingCaptureCache) GetSessionAccountID(_ context.Context, _ int64, key string) (int64, error) {
	c.keys = append(c.keys, key)
	return 0, service.ErrStickySessionNotFound
}

// Exercise both real handlers through sticky lookup. An empty account pool stops
// the request before forwarding, so the test never contacts an upstream.
func TestGatewayHandlersShareAuthenticatedSessionRouting(t *testing.T) {
	h, svc, cache, group := newSessionRoutingHandlerForTest(t)
	for _, metadata := range []string{"", "customer-123", service.FormatMetadataUserID("client", "account", "body-session", "2.1.100")} {
		body := []byte(`{"model":"claude-sonnet-4-5","max_tokens":256,"messages":[{"role":"user","content":"hello"}]}`)
		if metadata != "" {
			var err error
			body, err = sjson.SetBytes(body, "metadata.user_id", metadata)
			require.NoError(t, err)
		}
		for _, class := range []string{"main", "auxiliary"} {
			for _, principal := range [][2]int64{{7, 9}, {8, 9}, {7, 10}} {
				for _, header := range []string{"client-a", "client-b"} {
					parsed, err := service.ParseGatewayRequest(service.NewRequestBodyRef(body), service.PlatformAnthropic)
					require.NoError(t, err)
					parsed.SessionContext = &service.SessionContext{APIKeyID: principal[0], UserID: principal[1], SessionID: header, RequestClass: class}
					want := svc.GenerateSessionHash(parsed)
					for _, path := range []string{"/v1/messages", "/v1/messages/count_tokens"} {
						cache.keys = nil
						c := sessionRoutingHandlerContext(group, body, path, principal, header, class, "", "")
						if path == "/v1/messages" {
							h.Messages(c)
						} else {
							h.CountTokens(c)
						}
						require.NotEmpty(t, cache.keys, path)
						for _, got := range cache.keys {
							require.Equal(t, want, got, "%s metadata=%q class=%s principal=%v header=%s", path, metadata, class, principal, header)
						}
					}
				}
			}
		}
	}
}

func newSessionRoutingHandlerForTest(t *testing.T) (*GatewayHandler, *service.GatewayService, *sessionRoutingCaptureCache, *service.Group) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	group := &service.Group{ID: 9300, Hydrated: true, Platform: service.PlatformAnthropic, Status: service.StatusActive}
	cache := &sessionRoutingCaptureCache{}
	svc := service.NewGatewayService(
		nil, &fakeGroupRepo{group: group}, nil, nil, nil, nil, nil, cache, nil,
		service.NewSchedulerSnapshotService(&fakeSchedulerCache{}, nil, nil, nil, nil),
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
	)
	cfg := &config.Config{RunMode: config.RunModeSimple}
	billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	h := &GatewayHandler{
		gatewayService: svc, billingCacheService: billing, cfg: cfg, maxAccountSwitches: 1,
		concurrencyHelper: NewConcurrencyHelper(service.NewConcurrencyService(&fakeConcurrencyCache{}), SSEPingFormatClaude, 0),
	}
	return h, svc, cache, group
}

func sessionRoutingHandlerContext(group *service.Group, body []byte, path string, principal [2]int64, session, class, agent, parent string) *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), ctxkey.Group, group))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Header.Set("X-Claude-Code-Session-Id", session)
	c.Request.Header.Set("X-Claude-Code-Request-Class", class)
	c.Request.Header.Set("X-Claude-Code-Agent-Id", agent)
	c.Request.Header.Set("X-Claude-Code-Parent-Agent-Id", parent)
	key := &service.APIKey{ID: principal[0], UserID: principal[1], GroupID: &group.ID, Group: group, User: &service.User{ID: principal[1], Balance: 100}}
	c.Set(string(middleware.ContextKeyAPIKey), key)
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: key.UserID, Concurrency: 10})
	return c
}

func TestGatewayHandlersPreserveChildAgentRouting(t *testing.T) {
	h, svc, cache, group := newSessionRoutingHandlerForTest(t)
	body := []byte(`{"model":"claude-sonnet-4-5","max_tokens":256,"messages":[{"role":"user","content":"hello"}]}`)
	for _, class := range []string{"subagent", "workflow", "compaction"} {
		for _, path := range []string{"/v1/messages", "/v1/messages/count_tokens"} {
			cache.keys = nil
			parsed, err := service.ParseGatewayRequest(service.NewRequestBodyRef(body), service.PlatformAnthropic)
			require.NoError(t, err)
			parsed.SessionContext = &service.SessionContext{APIKeyID: 7, UserID: 9, SessionID: "session", RequestClass: class, AgentID: "child", ParentAgentID: "parent"}
			expected := []string{svc.GenerateSessionHash(parsed)}
			parentAgent := "parent"
			if class == "compaction" {
				parentAgent = "child"
			}
			for _, parentClass := range []string{"subagent", "workflow", "main"} {
				parsed.SessionContext.RequestClass, parsed.SessionContext.AgentID = parentClass, parentAgent
				if parentClass == "main" {
					parsed.SessionContext.AgentID = ""
				}
				expected = append(expected, svc.GenerateSessionHash(parsed))
			}
			c := sessionRoutingHandlerContext(group, body, path, [2]int64{7, 9}, "session", class, "child", "parent")
			if path == "/v1/messages" {
				h.Messages(c)
			} else {
				h.CountTokens(c)
			}
			for _, key := range expected {
				require.Contains(t, cache.keys, key, "%s %s", path, class)
			}
			for _, key := range cache.keys {
				require.Contains(t, expected, key, "%s %s", path, class)
			}
		}
	}
}
