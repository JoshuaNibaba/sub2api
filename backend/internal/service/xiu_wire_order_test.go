package service

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"testing"
)

func TestXiuWireOrderPreservesRawValuesEscapedUnknownFieldsAndDuplicates(t *testing.T) {
	body := []byte(`{"stream":true,"x\"extra":900719925474099312345,"messages":[{"content":"\u4e2d\n<>&","role":"user"}],"model":"claude-sonnet-4-6","max_tokens":16000,"thinking":{"type":"enabled","budget_tokens":12000},"output_config":{"effort":"high"},"tools":[{"input_schema":{"type":"object"},"name":"custom"}]}`)
	out := xiuOrderInferenceBody(body, "2.1.302")
	require.True(t, json.Valid(out))
	require.JSONEq(t, string(body), string(out))
	require.Contains(t, string(out), `"x\"extra":900719925474099312345`)
	for _, key := range []string{"messages", "model", "max_tokens", "thinking", "output_config", "tools"} {
		require.Equal(t, gjson.GetBytes(body, key).Raw, gjson.GetBytes(out, key).Raw)
	}
	require.Equal(t, "model", firstJSONKey(out))
	require.Equal(t, body, xiuOrderInferenceBody(body, "2.1.301"))
	require.Equal(t, out, xiuOrderInferenceBody(out, "2.1.302"))
	duplicate := []byte(`{"stream":false,"model":"first","model":"last"}`)
	ordered := xiuOrderInferenceBody(duplicate, "2.1.302")
	require.Equal(t, `{"model":"first","model":"last","stream":false}`, string(ordered))
	invalid := []byte(`{"model":`)
	require.Equal(t, invalid, xiuOrderInferenceBody(invalid, "2.1.302"))
}
func firstJSONKey(body []byte) string {
	key := ""
	gjson.ParseBytes(body).ForEach(func(k, v gjson.Result) bool { key = k.String(); return false })
	return key
}

func TestXiuTelemetryOrderUsesCapturedVersionAndPreservesEncodedMetadata(t *testing.T) {
	raw := `{"event_data":{"device_id":"device","event_id":"id","additional_metadata":"eyJ4IjoxfQ==","env":{"version":"2.1.302","arch":"arm64","platform":"darwin"},"event_name":"tengu_api_success","auth":{"account_uuid":"a","account_id":900719925474099312345,"organization_uuid":"o"}},"event_type":"ClaudeCodeInternalEvent"}`
	out := xiuOrderTelemetryEvent(raw)
	require.JSONEq(t, raw, out)
	require.Equal(t, "event_type", firstJSONKey([]byte(out)))
	require.Equal(t, "event_name", firstJSONKey([]byte(gjson.Get(out, "event_data").Raw)))
	require.Equal(t, "platform", firstJSONKey([]byte(gjson.Get(out, "event_data.env").Raw)))
	require.Equal(t, "eyJ4IjoxfQ==", gjson.Get(out, "event_data.additional_metadata").String())
	require.Contains(t, out, `900719925474099312345`)
	legacy := `{"event_data":{"env":{"version":"2.1.301"}},"event_type":"ClaudeCodeInternalEvent"}`
	require.Equal(t, legacy, xiuOrderTelemetryEvent(legacy))
}

func TestXiuTelemetryMetadataOrderPreservesDecodedValues(t *testing.T) {
	props := []byte(`{"outputTokens":2,"x\"extra":900719925474099312345,"model":"claude-sonnet-4-6","renderer_mode":"fullscreen","cc_prompt_id":"prompt","inputTokens":1}`)
	raw := fmt.Sprintf(`{"event_type":"ClaudeCodeInternalEvent","event_data":{"event_name":"tengu_api_success","env":{"version":"2.1.302"},"additional_metadata":%q}}`, base64.StdEncoding.EncodeToString(props))
	out := xiuOrderTelemetryEvent(raw)
	decoded, err := base64.StdEncoding.DecodeString(gjson.Get(out, "event_data.additional_metadata").String())
	require.NoError(t, err)
	require.True(t, json.Valid(decoded))
	require.JSONEq(t, string(props), string(decoded))
	require.Equal(t, "renderer_mode", firstJSONKey(decoded))
	require.Contains(t, string(decoded), `"x\"extra":900719925474099312345`)
	require.Equal(t, out, xiuOrderTelemetryEvent(out))
}
