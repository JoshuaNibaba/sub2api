package service

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestXiuReplaceBillingAttributionPreservesSemanticFields(t *testing.T) {
	body := []byte(`{"model":"claude-sonnet-4-5","system":[{"type":"text","text":"old system"},{"type":"text","text":"keep this","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"do the work"}],"tools":[{"name":"custom","input_schema":{"type":"object","properties":{"filePath":{"type":"string"}}}}],"thinking":{"type":"enabled","budget_tokens":2048},"temperature":0.2,"max_tokens":4096}`)
	out := xiuReplaceBillingAttribution(body, "x-anthropic-billing-header: cc_version=2.1.302.abc; cc_entrypoint=cli;")
	require.Equal(t, "do the work", gjson.GetBytes(out, "messages.0.content").String())
	require.JSONEq(t, gjson.GetBytes(body, "tools").Raw, gjson.GetBytes(out, "tools").Raw)
	require.JSONEq(t, gjson.GetBytes(body, "thinking").Raw, gjson.GetBytes(out, "thinking").Raw)
	require.Contains(t, gjson.GetBytes(out, "system.0.text").String(), "cc_version=2.1.302")
	require.Equal(t, "old system", gjson.GetBytes(out, "system.1.text").String())
	require.Equal(t, "keep this", gjson.GetBytes(out, "system.2.text").String())
	require.JSONEq(t, gjson.GetBytes(body, "system.1.cache_control").Raw, gjson.GetBytes(out, "system.2.cache_control").Raw)
	require.NotContains(t, string(out), "You are Claude Code")
}

func TestXiuReplaceBillingAttributionWrapsStringSystemWithoutChangingText(t *testing.T) {
	body := []byte(`{"system":"follow the user's instructions","messages":[],"tools":[],"thinking":{"type":"disabled"}}`)
	out := xiuReplaceBillingAttribution(body, "x-anthropic-billing-header: cc_version=2.1.302.abc; cc_entrypoint=cli;")
	require.Equal(t, "follow the user's instructions", gjson.GetBytes(out, "system.1.text").String())
	require.Equal(t, "disabled", gjson.GetBytes(out, "thinking.type").String())
	require.Contains(t, gjson.GetBytes(out, "system.0.text").String(), "cc_entrypoint=cli")
	var decoded any
	require.NoError(t, json.Unmarshal(out, &decoded))
}

func TestXiuSemanticMimicIsOptIn(t *testing.T) {
	a := &Account{Type: AccountTypeOAuth, Platform: PlatformAnthropic, Extra: map[string]any{}}
	require.False(t, xiuSemanticMimicEnabled(a))
	a.Extra[xiuSemanticMimicExtraKey] = true
	require.True(t, xiuSemanticMimicEnabled(a))
	a.Extra["xiu_identity_enabled"] = false
	require.False(t, xiuSemanticMimicEnabled(a))
}
