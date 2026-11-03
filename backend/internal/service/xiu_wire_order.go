package service

// Orders are derived from the verified official Claude Code 2.1.302 source:
// chunk-2jyw98bz go/xl/yn/bn.toJSON and chunk-hqtnbrjd queryModel's Wp.
// Unknown versions retain their existing encoding; unknown fields survive.
import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"sort"
	"strings"

	"github.com/tidwall/gjson"
)

// Keep each original key token and value token. Decoding to map[string]any
// would lose integer precision, escaped strings and future protocol fields.
func xiuOrderJSONObject(raw []byte, order []string, child func(string, []byte) []byte) []byte {
	if !json.Valid(raw) || !gjson.ParseBytes(raw).IsObject() {
		return raw
	}
	type field struct {
		keyRaw, value []byte
		rank          int
	}
	ranks := make(map[string]int, len(order))
	for i, k := range order {
		if _, exists := ranks[k]; !exists {
			ranks[k] = i
		}
	}
	fields := make([]field, 0, len(order))
	gjson.ParseBytes(raw).ForEach(func(k, v gjson.Result) bool {
		rank, ok := ranks[k.String()]
		if !ok {
			rank = len(order)
		}
		value := []byte(v.Raw)
		if child != nil {
			value = child(k.String(), value)
		}
		fields = append(fields, field{[]byte(k.Raw), value, rank})
		return true
	})
	sort.SliceStable(fields, func(i, j int) bool { return fields[i].rank < fields[j].rank })
	var out bytes.Buffer
	out.Grow(len(raw))
	out.WriteByte('{')
	for i, f := range fields {
		if i > 0 {
			out.WriteByte(',')
		}
		// gjson exposes the original quoted token, so embedded quotes stay escaped.
		out.Write(f.keyRaw)
		out.WriteByte(':')
		out.Write(f.value)
	}
	out.WriteByte('}')
	return out.Bytes()
}

var xiuInferenceOrder302 = strings.Fields("model messages system tools tool_choice metadata max_tokens thinking temperature context_management safeguards output_config speed thread diagnostics stream")
var xiuEventDataOrder302 = strings.Fields("event_name client_timestamp model session_id user_type betas env entrypoint agent_sdk_version is_interactive client_type process additional_metadata auth server_timestamp event_id device_id swe_bench_run_id swe_bench_instance_id swe_bench_task_id email agent_id parent_session_id agent_type slack team_name skill_name plugin_name marketplace_name head_sha client_reported_auth event_metadata_vars mcp_server_name mcp_tool_name git_remote_url is_clean_tree_at_start changed_file_count_at_start untracked_file_count_at_start rh")
var xiuEnvOrder302 = strings.Fields("platform node_version terminal package_managers runtimes is_running_with_bun is_ci is_claubbit is_github_action is_claude_code_action is_claude_ai_auth version github_event_name github_actions_runner_environment github_actions_runner_os github_action_ref wsl_version github_actions_metadata arch is_claude_code_remote remote_environment_type claude_code_container_id claude_code_remote_session_id tags deployment_environment is_conductor version_base coworker_type build_time is_local_agent_mode linux_distro_id linux_distro_version linux_kernel vcs platform_raw shell")
var xiuAuthOrder302 = strings.Fields("account_id organization_uuid account_uuid")
var xiuClientReportedAuthOrder302 = strings.Fields("account_uuid organization_uuid")

// WC's common metadata is inserted before event-specific properties. Partial
// event orders come from the 302 source; unverified fields retain relative order.
var xiuCommonPropsOrder302 = strings.Fields("rh coach_mode observer_mode session_kind has_attacher renderer_mode remote_control_lane projects_session subscription_type parent_agent_id cc_prompt_id desktop_app_version")
var xiuEventPropsOrder302 = map[string][]string{
	"tengu_api_success":      strings.Fields("model is_low_priority dispatch tender_quilt_header arm_source preNormalizedModel betas thinkingPrefixMismatchBehavior echoWireToolInputs messageCount messageTokens inputTokens outputTokens cachedInputTokens uncachedInputTokens cache_creation_5m_input_tokens cache_creation_1h_input_tokens durationMs durationMsIncludingRetries attempt ttftMs firstContentMs queryOverheadMs buildAgeMins provider requestId clientRequestId user_message_uuid firstAttemptRequestId invokingRequestId invocationKind stop_reason effort_level turn_origin is_default_model default_model is_default_effort default_effort_level carried_effort_level carried_effort_outcome carried_effort_ended costUSD didFallBackToNonStreaming isNonInteractiveSession print isTTY querySource messageClientPlatform gateway queryChainId queryDepth permissionMode proactivityLevel globalCacheStrategy prompt_cache_ttl prompt_cache_ttl_reason prompt_cache_messages_ttl textContentLength thinkingContentLength narrationBlockCount toolUseContentLengths imageBlockCount imageTotalPixels imageTotalBytes documentBlockCount documentTotalBytes inputTextCharLength estimatedInputTokens systemCharLength systemPromptSource snapshotHash toolsCharLength toolsCount deferredToolsCount toolSchemasHash fastMode previousRequestId isPostCompaction _PROTO_skill_name timeSinceLastApiCallMs"),
	"tengu_api_error":        strings.Fields("model is_low_priority dispatch error status errorType effort_level messageCount messageTokens durationMs durationMsIncludingRetries attempt provider requestId invokingRequestId invocationKind clientRequestId user_message_uuid didFallBackToNonStreaming gateway fallback_disabled queryChainId queryDepth querySource messageClientPlatform fastMode previousRequestId _PROTO_skill_name"),
	"tengu_tool_use_success": strings.Fields("messageID toolUseID toolName isMcp durationMs detached durationMsAtAbort preToolHookDurationMs permissionDurationMs toolResultSizeBytes toolResultAttachmentBytes sidecarDroppedForSubagent sidecarSmallFormOfferedForSubagent toolInputSizeBytes fileExtension bashCommandFileExtensions filePathLen bashCommandLen bash_command_class bash_argv0 bash_subcommand has_pipe readHasLimit readHasOffset queryChainId queryDepth messageClientPlatform mcpServerType mcpServerBaseUrl requestId readOnlyHint"),
	"tengu_tool_use_error":   strings.Fields("error errorCode toolName toolNameHash toolUseID isMcp queryChainId queryDepth messageClientPlatform mcpServerType mcpServerBaseUrl serverType serverId requestId"),
}

func xiuOrderInferenceBody(body []byte, version string) []byte {
	if version != "2.1.302" {
		return body
	}
	return xiuOrderJSONObject(body, xiuInferenceOrder302, nil)
}

// Called after legacy queue normalization, using the event's captured version.
// Reorder objects only; all fields and values survive, including encoded props.
func xiuOrderTelemetryEvent(raw string) string {
	if gjson.Get(raw, "event_data.env.version").String() != "2.1.302" {
		return raw
	}
	if gjson.Get(raw, "event_type").String() != "ClaudeCodeInternalEvent" {
		return raw
	}
	return string(xiuOrderJSONObject([]byte(raw), []string{"event_type", "event_data"}, func(key string, value []byte) []byte {
		if key != "event_data" {
			return value
		}
		return xiuOrderJSONObject(value, xiuEventDataOrder302, func(key string, value []byte) []byte {
			if key == "additional_metadata" {
				var encoded string
				if json.Unmarshal(value, &encoded) == nil {
					if decoded, err := base64.StdEncoding.DecodeString(encoded); err == nil && json.Valid(decoded) && gjson.ParseBytes(decoded).IsObject() {
						order := append(append([]string{}, xiuCommonPropsOrder302...), xiuEventPropsOrder302[gjson.Get(raw, "event_data.event_name").String()]...)
						ordered := xiuOrderJSONObject(decoded, order, nil)
						if !bytes.Equal(decoded, ordered) {
							value, _ = json.Marshal(base64.StdEncoding.EncodeToString(ordered))
						}
					}
				}
				return value
			}
			switch key {
			case "env":
				return xiuOrderJSONObject(value, xiuEnvOrder302, nil)
			case "auth":
				return xiuOrderJSONObject(value, xiuAuthOrder302, nil)
			case "client_reported_auth":
				return xiuOrderJSONObject(value, xiuClientReportedAuthOrder302, nil)
			}
			return value
		})
	}))
}
