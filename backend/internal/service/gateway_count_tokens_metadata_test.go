package service

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestSanitizeCountTokensRequestBodyRemovesOnlyTopLevelMetadata(t *testing.T) {
	body := []byte(`{"model":"claude-sonnet-4-5","metadata":{"user_id":"identity"},"messages":[{"role":"user","content":"metadata is literal text"}],"tools":[{"name":"read","input_schema":{"type":"object","properties":{"metadata":{"type":"string"}}}}],"thinking":{"type":"enabled","budget_tokens":1024},"max_tokens":4096}`)
	got := sanitizeCountTokensRequestBody(body)
	require.False(t, gjson.GetBytes(got, "metadata").Exists())
	require.False(t, gjson.GetBytes(got, "max_tokens").Exists())
	require.Equal(t, gjson.GetBytes(body, "messages").Raw, gjson.GetBytes(got, "messages").Raw)
	require.Equal(t, gjson.GetBytes(body, "tools").Raw, gjson.GetBytes(got, "tools").Raw)
	require.Equal(t, gjson.GetBytes(body, "thinking").Raw, gjson.GetBytes(got, "thinking").Raw)
	require.True(t, gjson.GetBytes(got, "tools.0.input_schema.properties.metadata").Exists())
}

func TestCountTokensAuditAllowsIdentityInRequestSnapshot(t *testing.T) {
	gin.SetMode(gin.TestMode)
	req := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", nil)
	req.Header.Set("X-Client-Request-Id", "request")
	req.Header.Set("User-Agent", "claude-cli/2.1.302")
	req.Header.Set("X-Stainless-OS", "linux")
	req.Header.Set("X-Stainless-Arch", "x64")
	req.Header.Set("X-Stainless-Runtime-Version", "v20.0.0")
	req.Header.Set("X-Stainless-Package-Version", "0.1.0")
	snap := xiuIdentitySnapshot{CLI: xiuDefaultCLIProfile(), Identity: xiuSelectedTestAccount().XiuIdentityProfile(), DeviceID: "device"}
	issues := xiuRequestAuditIssues(req, []byte(`{"messages":[]}`), snap)
	require.NotContains(t, issues, "missing_metadata_identity")
}
