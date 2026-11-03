package service

import (
	"context"
	"io"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func TestSanitizeAnthropicBodyForBetaTokens_Safeguards(t *testing.T) {
	body := []byte(`{"model":"claude-sonnet-4-5","max_tokens":512,"safeguards":[{"type":"dangerous_tool_use","classifier_context":{"artifacts":[]}}],"messages":[{"role":"user","content":"Keep safeguards in this text."}],"tools":[{"name":"custom","input_schema":{"type":"object","properties":{"safeguards":{"type":"string"}}}}]}`)
	for _, tc := range []struct {
		name, beta string
		keep       bool
	}{
		{name: "no beta"},
		{name: "unrelated beta", beta: "oauth-2025-04-20"},
		{name: "matching beta", beta: xiuBetaDangerousToolUse, keep: true},
		{name: "multiple betas with whitespace", beta: "oauth-2025-04-20, " + xiuBetaDangerousToolUse + " ", keep: true},
		{name: "token prefix is insufficient", beta: xiuBetaDangerousToolUse + "-other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, changed := sanitizeAnthropicBodyForBetaTokens(body, tc.beta)
			require.Equal(t, !tc.keep, changed)
			require.Equal(t, tc.keep, gjson.GetBytes(out, "safeguards").Exists())
			for _, path := range []string{"model", "max_tokens", "messages", "tools"} {
				require.Equal(t, gjson.GetBytes(body, path).Raw, gjson.GetBytes(out, path).Raw, path)
			}
			if tc.keep {
				require.Equal(t, string(body), string(out))
			}
			again, changed := sanitizeAnthropicBodyForBetaTokens(out, tc.beta)
			require.False(t, changed)
			require.Equal(t, string(out), string(again))
		})
	}
}

func TestBuildOAuthRequests_SafeguardsFollowFinalBeta(t *testing.T) {
	for _, endpoint := range []string{"messages", "count_tokens"} {
		for _, tc := range []struct {
			name                          string
			mimic, withBeta, drop         bool
			keepMessages, keepCountTokens bool
		}{
			{name: "native missing beta"},
			{name: "native matching beta", withBeta: true, keepMessages: true, keepCountTokens: true},
			{name: "native policy drops beta", withBeta: true, drop: true},
			{name: "mimic missing beta", mimic: true},
			{name: "mimic client beta", mimic: true, withBeta: true, keepCountTokens: true},
			{name: "mimic policy drops beta", mimic: true, withBeta: true, drop: true},
		} {
			t.Run(endpoint+"/"+tc.name, func(t *testing.T) {
				svc, account := xiuBehaviorTestService()
				body, err := sjson.DeleteBytes(xiuSelectedTestBody(t, false), "messages.1.output_config")
				require.NoError(t, err)
				body, err = sjson.SetRawBytes(body, "safeguards", []byte(`[{"type":"dangerous_tool_use","classifier_context":{"artifacts":[]}}]`))
				require.NoError(t, err)
				c := xiuSelectedTestContext(7, 9)
				if tc.withBeta {
					c.Request.Header.Set("anthropic-beta", xiuBetaDangerousToolUse)
				}
				if tc.drop {
					c.Set(betaPolicyFilterSetKey, map[string]struct{}{xiuBetaDangerousToolUse: {}})
				}
				req, out := xiuBehaviorBuild(t, svc, account, c, body, endpoint, tc.mimic)
				keep := tc.keepMessages
				if endpoint == "count_tokens" {
					keep = tc.keepCountTokens
				}
				require.Equal(t, keep, containsBetaToken(getHeaderRaw(req.Header, "anthropic-beta"), xiuBetaDangerousToolUse))
				require.Equal(t, keep, gjson.GetBytes(out, "safeguards").Exists())
				if keep {
					require.Equal(t, gjson.GetBytes(body, "safeguards").Raw, gjson.GetBytes(out, "safeguards").Raw)
				}
				for _, path := range []string{"messages", "tools", "thinking", "output_config"} {
					require.Equal(t, gjson.GetBytes(body, path).Raw, gjson.GetBytes(out, path).Raw, path)
				}
				require.Equal(t, string(out), string(xiuSignCCH(out, xiuDefaultCLIProfile().Version)), "CCH must cover the sanitized body")
			})
		}
	}
}

func TestBuildAPIKeyPassthroughRequests_SafeguardsFollowHeaderOverride(t *testing.T) {
	for _, endpoint := range []string{"messages", "count_tokens"} {
		for _, tc := range []struct {
			name, incoming, override string
			keep                     bool
		}{
			{name: "missing beta"},
			{name: "matching beta", incoming: xiuBetaDangerousToolUse, keep: true},
			{name: "override removes beta", incoming: xiuBetaDangerousToolUse, override: "interleaved-thinking-2025-05-14"},
			{name: "override supplies beta", override: xiuBetaDangerousToolUse, keep: true},
		} {
			t.Run(endpoint+"/"+tc.name, func(t *testing.T) {
				svc := &GatewayService{cfg: &config.Config{}}
				account := newAnthropicAPIKeyAccountForTest()
				delete(account.Credentials, "base_url")
				if tc.override != "" {
					account.Credentials[credKeyHeaderOverrideEnabled] = true
					account.Credentials[credKeyHeaderOverrides] = map[string]any{"anthropic-beta": tc.override}
				}
				c := xiuSelectedTestContext(7, 9)
				if tc.incoming != "" {
					c.Request.Header.Set("anthropic-beta", tc.incoming)
				}
				body := []byte(`{"model":"claude-sonnet-4-5","max_tokens":512,"safeguards":[{"type":"dangerous_tool_use","classifier_context":{"artifacts":[]}}],"messages":[{"role":"user","content":"hello"}]}`)
				var req *http.Request
				var err error
				if endpoint == "messages" {
					req, _, err = svc.buildUpstreamRequestAnthropicAPIKeyPassthrough(context.Background(), c, account, body, "synthetic")
				} else {
					req, err = svc.buildCountTokensRequestAnthropicAPIKeyPassthrough(context.Background(), c, account, body, "synthetic")
				}
				require.NoError(t, err)
				defer req.Body.Close()
				out, err := io.ReadAll(req.Body)
				require.NoError(t, err)
				require.Equal(t, tc.keep, containsBetaToken(getHeaderRaw(req.Header, "anthropic-beta"), xiuBetaDangerousToolUse))
				require.Equal(t, tc.keep, gjson.GetBytes(out, "safeguards").Exists())
				require.Equal(t, gjson.GetBytes(body, "messages").Raw, gjson.GetBytes(out, "messages").Raw)
			})
		}
	}
}
