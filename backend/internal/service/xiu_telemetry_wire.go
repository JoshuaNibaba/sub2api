package service

import (
	"encoding/base64"
	"encoding/json"

	"github.com/tidwall/gjson"
)

// The v2 Redis queue outlives the application process. Old captures cannot be
// reconstructed from token totals, so omit their known-wrong fields instead of
// guessing. Also remove the old simulator's identifiable tool placeholders.
// Newly encoded process metrics and measured cache values are intact.
func xiuTelemetryNormalizeQueuedEvent(raw string) (string, bool) {
	process := gjson.Get(raw, "event_data.process")
	legacyProcess := process.Exists() && process.Type != gjson.String
	name := gjson.Get(raw, "event_data.event_name").String()
	tool := name == "tengu_tool_use_success" || name == "tengu_tool_use_error"
	if !legacyProcess && !tool {
		return raw, false
	}
	var event map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &event) != nil {
		return raw, false
	}
	var data map[string]json.RawMessage
	if json.Unmarshal(event["event_data"], &data) != nil || data == nil {
		return raw, false
	}
	changed := legacyProcess
	if legacyProcess {
		delete(data, "process")
	}
	if legacyProcess && name == "tengu_api_success" || tool {
		var encoded string
		if json.Unmarshal(data["additional_metadata"], &encoded) == nil {
			decoded, err := base64.StdEncoding.DecodeString(encoded)
			var props map[string]json.RawMessage
			if err == nil && json.Unmarshal(decoded, &props) == nil && props != nil {
				if legacyProcess && name == "tengu_api_success" {
					delete(props, "uncachedInputTokens")
					for _, key := range []string{"requestId", "clientRequestId"} {
						if string(props[key]) == `""` {
							delete(props, key)
						}
					}
				}
				if tool && xiuLegacyToolPlaceholders(props) {
					for _, key := range []string{"rssDeltaBytes", "heapUsedDeltaBytes", "externalDeltaBytes"} {
						delete(props, key)
					}
					var toolName string
					_ = json.Unmarshal(props["toolName"], &toolName)
					if !xiuToolDeclaredNoOutsideWork(toolName) || string(props["isMcp"]) != "false" {
						delete(props, "externalWallMs")
					}
					changed = true
				}
				if changed {
					if b, err := json.Marshal(props); err == nil {
						data["additional_metadata"], _ = json.Marshal(base64.StdEncoding.EncodeToString(b))
					}
				}
			}
		}
	}
	if !changed {
		return raw, false
	}
	b, err := json.Marshal(data)
	if err != nil {
		return raw, false
	}
	event["event_data"] = b
	b, err = json.Marshal(event)
	if err != nil {
		return raw, false
	}
	return string(b), true
}

// This queue holds proxy-generated events, not native-client telemetry uploads.
// Match the complete old simulator signature rather than delete all zero values.
// Its random permission/derived duration cannot be recovered from the payload;
// leave these expected timing fields intact for already-queued events.
func xiuLegacyToolPlaceholders(props map[string]json.RawMessage) bool {
	if string(props["renderer_mode"]) != `"fullscreen"` {
		return false
	}
	for _, key := range []string{"rssDeltaBytes", "heapUsedDeltaBytes", "externalDeltaBytes", "externalWallMs", "preToolHookDurationMs"} {
		if string(props[key]) != "0" {
			return false
		}
	}
	var duration, permission int64
	return json.Unmarshal(props["durationMs"], &duration) == nil && duration >= 1 && duration <= 300000 &&
		json.Unmarshal(props["permissionDurationMs"], &permission) == nil && permission >= 1 && permission <= 9
}
