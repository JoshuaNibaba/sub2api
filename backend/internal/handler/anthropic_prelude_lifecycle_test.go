package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"

	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestOpsErrorLoggerMiddleware_RestoresWriterAfterAnthropicPrelude(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name        string
		status      int
		terminal429 bool
	}{
		{name: "streaming success", status: http.StatusOK},
		{name: "no account before output", status: http.StatusServiceUnavailable},
		{name: "local concurrency limit", status: http.StatusTooManyRequests},
		{name: "bounded upstream 429", status: http.StatusBadRequest, terminal429: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := gin.New()
			r.Use(middleware2.Recovery(), middleware2.RequestLogger(), middleware2.Logger())
			r.Use(func(c *gin.Context) {
				original := c.Writer
				c.Next()
				require.Same(t, original, c.Writer, "inner wrappers must not retain a released capture writer")
				require.Equal(t, tc.status, c.Writer.Status())
				require.Positive(t, c.Writer.Size())
				require.True(t, c.Writer.Written())
				require.Equal(t, "preserved", c.Writer.Header().Get("X-Response-Test"))
			})
			r.Use(OpsErrorLoggerMiddleware(nil))
			r.POST("/v1/messages", func(c *gin.Context) {
				c.Writer = &anthropicPreludeWriter{ResponseWriter: c.Writer}
				c.Header("X-Response-Test", "preserved")
				_, err := c.Writer.WriteString("event: ping\ndata: {\"type\":\"ping\"}\n\n")
				require.NoError(t, err)
				c.Writer.Flush()
				require.False(t, c.Writer.Written())
				if tc.terminal429 {
					(&GatewayHandler{}).handleFailoverExhausted(c, &service.UpstreamFailoverError{
						StatusCode:           http.StatusTooManyRequests,
						Anthropic429Class:    service.Anthropic429Unknown,
						Anthropic429Terminal: true,
					}, service.PlatformAnthropic, true)
					return
				}
				if tc.status == http.StatusOK {
					c.Header("Content-Type", "text/event-stream")
					_, err = c.Writer.WriteString(partialMessageStartSSE)
					require.NoError(t, err)
					c.Writer.Flush()
					return
				}
				(&GatewayHandler{}).handleStreamingAwareError(c, tc.status, "api_error", "synthetic failure", true)
			})
			// Repeated requests also exercise the capture-state pool after release.
			for i := 0; i < 3; i++ {
				rec := httptest.NewRecorder()
				r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", nil))
				require.Equal(t, tc.status, rec.Code)
				require.NotContains(t, rec.Body.String(), "event: ping")
				if tc.status == http.StatusOK {
					require.Equal(t, partialMessageStartSSE, rec.Body.String())
				} else {
					require.Contains(t, rec.Header().Get("Content-Type"), "application/json")
				}
				if tc.terminal429 {
					require.Equal(t, "false", rec.Header().Get("x-should-retry"))
					require.Contains(t, rec.Body.String(), "upstream_non_quota_429")
				}
			}
		})
	}
}
