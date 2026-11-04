package admin

import (
	"context"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type opsCorrelationRepo struct {
	service.OpsRepository
	filter *service.OpsErrorLogFilter
}

func (r *opsCorrelationRepo) ListErrorLogs(_ context.Context, filter *service.OpsErrorLogFilter) (*service.OpsErrorLogList, error) {
	r.filter = filter
	return &service.OpsErrorLogList{Errors: []*service.OpsErrorLog{}, Page: 1, PageSize: 20}, nil
}

func TestUpstreamLogsExactUsageCorrelationIncludesRecovered429(t *testing.T) {
	repo := &opsCorrelationRepo{}
	svc := service.NewOpsService(repo, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	router := gin.New()
	router.GET("/logs", NewOpsHandler(svc).ListUpstreamErrors)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest("GET", "/logs?view=all&request_id=local-request&client_request_id=client-request&api_key_id=42", nil))
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.NotNil(t, repo.filter)
	require.Equal(t, "local-request", repo.filter.RequestID)
	require.Equal(t, "client-request", repo.filter.ClientRequestID)
	require.EqualValues(t, 42, *repo.filter.APIKeyID)
	require.True(t, repo.filter.IncludeRecoveredUpstream)
	require.Equal(t, "all", repo.filter.View)
	for _, query := range []string{"api_key_id=-1", "request_id=" + strings.Repeat("x", 65), "client_request_id=" + url.QueryEscape("id\nother")} {
		rec = httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest("GET", "/logs?"+query, nil))
		require.Equal(t, 400, rec.Code)
	}
}
