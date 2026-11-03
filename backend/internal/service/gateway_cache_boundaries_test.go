package service

import (
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"testing"
)

func validCacheSlots(body []byte) int {
	_, m, t, s := collectCacheControlPaths(body)
	return len(m) + len(t) + len(s) + automaticCacheControlExtraCount(body)
}

func TestCacheAutomaticLimitAndOverlappingTarget(t *testing.T) {
	for _, body := range []string{
		`{"cache_control":{"type":"ephemeral"},"system":[{"type":"text","text":"s","cache_control":{"type":"ephemeral"}}],"tools":[{"name":"t","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":[{"type":"text","text":"a","cache_control":{"type":"ephemeral"}},{"type":"text","text":"b","cache_control":{"type":"ephemeral"}},{"type":"text","text":"last"}]}]}`,
		`{"cache_control":{"type":"ephemeral"},"tools":[{"name":"a","cache_control":{"type":"ephemeral"}},{"name":"b","cache_control":{"type":"ephemeral"}},{"name":"c","cache_control":{"type":"ephemeral"}},{"name":"d","cache_control":{"type":"ephemeral"}},{"name":"e","cache_control":{"type":"ephemeral"}}]}`,
	} {
		require.Greater(t, validCacheSlots([]byte(body)), 4)
		out := enforceCacheControlLimit([]byte(body))
		require.Equal(t, 4, validCacheSlots(out))
		require.JSONEq(t, gjson.Get(body, "cache_control").Raw, gjson.GetBytes(out, "cache_control").Raw)
		require.Equal(t, string(out), string(enforceCacheControlLimit(out)))
	}
	same := []byte(`{"cache_control":{"type":"ephemeral","ttl":"5m"},"messages":[{"role":"user","content":[{"type":"text","text":"a","cache_control":{"type":"ephemeral"}}]}]}`)
	require.Zero(t, automaticCacheControlExtraCount(same))
	require.Equal(t, 1, validCacheSlots(same))
}

func TestConvertedCachePreservesGenerationAndClientPolicy(t *testing.T) {
	body := []byte(`{"model":"claude-sonnet-4-6","thinking":{"type":"enabled","budget_tokens":12000},"output_config":{"effort":"high"},"max_tokens":16000,"temperature":0.7,"tools":[{"name":"Read","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"question"},{"role":"assistant","content":[{"type":"text","text":"answer"},{"type":"thinking","thinking":"reason","signature":"opaque"},{"type":"redacted_thinking","data":"opaque"}]}]}`)
	out := applyConvertedAnthropicCacheBreakpoints(body, "claude-sonnet-4-6", nil)
	require.True(t, gjson.GetBytes(out, "messages.1.content.0.cache_control").Exists())
	for _, path := range []string{"thinking", "output_config", "max_tokens", "temperature", "tools", "messages.1.content.1", "messages.1.content.2"} {
		require.Equal(t, gjson.GetBytes(body, path).Raw, gjson.GetBytes(out, path).Raw, path)
	}
	require.Equal(t, out, applyConvertedAnthropicCacheBreakpoints(out, "claude-sonnet-4-6", nil))
	require.Equal(t, body, applyConvertedAnthropicCacheBreakpoints(body, "gpt-5", nil))
	require.Equal(t, body, applyConvertedAnthropicCacheBreakpoints(body, "claude-sonnet-4-6", &Account{Extra: map[string]any{"anthropic_converted_cache_enabled": false}}))
	for _, policy := range []string{
		`{"cache_control":{"type":"ephemeral","ttl":"1h"},"messages":[{"role":"user","content":"q"}]}`,
		`{"messages":[{"role":"user","content":[{"type":"text","text":"q","cache_control":{"type":"ephemeral","ttl":"1h"}}]}]}`,
		`{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"x"},{"type":"redacted_thinking","data":"x"}]}]}`,
		`{"messages":[{"role":"user","content":"  "}]}`,
	} {
		require.Equal(t, []byte(policy), applyConvertedAnthropicCacheBreakpoints([]byte(policy), "claude-sonnet-4-6", nil))
	}
}

func TestCacheRemovesOnlyInvalidThinkingMarkers(t *testing.T) {
	body := []byte(`{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"reason","signature":"signed","cache_control":{"type":"ephemeral"}},{"type":"redacted_thinking","data":"cipher","cache_control":{"type":"ephemeral"}}]}]}`)
	out := enforceCacheControlLimit(body)
	require.False(t, gjson.GetBytes(out, "messages.0.content.0.cache_control").Exists())
	require.False(t, gjson.GetBytes(out, "messages.0.content.1.cache_control").Exists())
	require.Equal(t, "signed", gjson.GetBytes(out, "messages.0.content.0.signature").String())
	require.Equal(t, "cipher", gjson.GetBytes(out, "messages.0.content.1.data").String())
}
