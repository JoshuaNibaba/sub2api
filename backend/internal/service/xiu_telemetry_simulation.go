package service

// Client-local telemetry uses an explicit conventional scenario. All simulation
// stays in side-channel events; it never inserts instructions into a model request.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/tidwall/gjson"
)

type xiuSimulationFacts struct {
	FreshPrompt       bool
	ToolCount         int
	MCPToolCount      int
	DeferredToolCount int
	ToolsChars        int
	SchemaSizes       string
	SchemaHash        string
	PromptIndex       int
	PromptLength      int
	Effort            string
	ProxyInUse        bool
	ProxyLoopback     bool
}

func xiuSimulationRequestFacts(body []byte) xiuSimulationFacts {
	f := xiuSimulationFacts{SchemaSizes: "{}"}
	prompt, index := xiuLastUserPrompt(body)
	f.PromptIndex, f.PromptLength = index, xiuJSLen(prompt)
	f.Effort = gjson.GetBytes(body, "output_config.effort").String()
	msgs := gjson.GetBytes(body, "messages").Array()
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Get("role").String() != "user" {
			continue
		}
		content := msgs[i].Get("content")
		f.FreshPrompt = content.Type == gjson.String
		content.ForEach(func(_, block gjson.Result) bool {
			if block.Get("type").String() != "tool_result" {
				f.FreshPrompt = true
			}
			return true
		})
		break
	}
	// Keys are protocol tool names, never argument values, paths, schema text or descriptions.
	sizes := map[string]int{}
	gjson.GetBytes(body, "tools").ForEach(func(_, tool gjson.Result) bool {
		name := tool.Get("name").String()
		if name == "" {
			return true
		}
		f.ToolCount++
		if _, _, ok := xiuSplitMCPName(name); ok {
			f.MCPToolCount++
		}
		if tool.Get("defer_loading").Bool() {
			f.DeferredToolCount++
		}
		size := xiuJSLen(tool.Raw)
		f.ToolsChars += size
		// Never transmit arbitrary downstream tool names in synthetic schema-size events.
		safeName := name
		if _, ok := xiuCanonicalCCTools[name]; !ok {
			safeName = "tool_" + xiuSHA256Prefix(name, 12)
		}
		sizes[safeName] = size
		return true
	})
	raw, _ := json.Marshal(sizes)
	f.SchemaSizes = string(raw)
	hash := sha256.Sum256(raw)
	f.SchemaHash = hex.EncodeToString(hash[:])[:12]
	return f
}

func xiuApplyActivityFacts(props map[string]any, in xiuTelemetryInput, id XiuIdentityProfile, cli XiuCLIProfile) {
	// Only replace keys already present in the selected event schema.
	replacements := map[string]any{
		"model": in.Model, "window_model": in.Model, "version": cli.Version, "current_version": cli.Version,
		"platform": id.Platform, "arch": id.Arch, "querySource": in.QuerySource, "query_source": in.QuerySource,
		"messagesLength": in.MessageCount, "prompt_length": in.Facts.PromptLength, "prompt_index": in.Facts.PromptIndex,
		"toolsCount": in.Facts.ToolCount, "toolsCharLength": in.Facts.ToolsChars,
		"toolSchemaCharLengths": in.Facts.SchemaSizes, "toolSchemasHash": in.Facts.SchemaHash,
		"deferredToolsCount": in.Facts.DeferredToolCount,
		"mcp_tools_count":    in.Facts.MCPToolCount, "non_mcp_tools_count": in.Facts.ToolCount - in.Facts.MCPToolCount,
		"proxy_in_use": in.Facts.ProxyInUse, "proxy_is_loopback": in.Facts.ProxyLoopback,
		"ms_since_startup": int64(in.UptimeSec * 1000),
	}
	if _, ok := props["window_tokens"]; ok {
		replacements["window_tokens"] = 200000
		if strings.Contains(in.Betas, "context-1m") {
			replacements["window_tokens"] = 1000000
		}
	}
	if id.Platform != "linux" {
		replacements["multiplexer"] = ""
		replacements["xtversion"] = ""
		replacements["linux_clipboard_tool"] = "none"
	}
	if in.Facts.Effort != "" {
		replacements["effort_level"] = in.Facts.Effort
	}
	for k, v := range replacements {
		if _, exists := props[k]; exists {
			props[k] = v
		}
	}
}

// Bound deduplication state per session; a tool loop/retry must not replay prompt
// submission or first-paint events. Rejections simply omit optional simulation.
var xiuSimulationClaimScript = redis.NewScript(`
if redis.call('HEXISTS',KEYS[1],ARGV[1])==1 then return 0 end
if redis.call('HLEN',KEYS[1])>=768 then return 0 end
redis.call('HSET',KEYS[1],ARGV[1],1);redis.call('EXPIRE',KEYS[1],7200);return 1`)

func xiuClaimSimulation(ctx context.Context, rdb *redis.Client, in xiuTelemetryInput, kind string) bool {
	if rdb == nil || in.SessionID == "" || in.PromptID == "" {
		return false
	}
	sum := sha256.Sum256([]byte(in.SessionID))
	prompt := sha256.Sum256([]byte(in.PromptID + "|" + kind))
	key := fmt.Sprintf("xiu:simulation:{%d}:%x", in.AccountID, sum[:16])
	n, err := xiuSimulationClaimScript.Run(ctx, rdb, []string{key}, hex.EncodeToString(prompt[:16])).Int()
	return err == nil && n == 1
}

func (s *GatewayService) xiuPromptActivityEvents(ctx context.Context, account *Account, in xiuTelemetryInput, id XiuIdentityProfile, cli XiuCLIProfile) []map[string]any {
	if !in.Simulate || !in.Facts.FreshPrompt || in.QuerySource != "repl_main_thread" || !xiuFeatureEnabled(account, "xiu_activity_enabled") {
		return nil
	}
	profile, ok := xiuLoadActivityProfile(cli.Name)
	if !ok || !xiuClaimSimulation(ctx, s.xiuRedis(), in, "prompt") {
		return nil
	}
	events := xiuBuildActivityEvents(profile.PerPrompt, in, id, cli)
	return append(events, xiuBuildActivityEvents(profile.Loose, in, id, cli)...)
}

func (s *GatewayService) xiuFilterSimulatedTurnEvents(ctx context.Context, in xiuTelemetryInput, events []map[string]any) []map[string]any {
	if !in.Simulate {
		return events
	}
	out := make([]map[string]any, 0, len(events))
	for _, ev := range events {
		data, _ := ev["event_data"].(map[string]any)
		kind, _ := data["event_name"].(string)
		if (kind == "tengu_turn_first_text" || kind == "tengu_turn_end") && !xiuClaimSimulation(ctx, s.xiuRedis(), in, kind) {
			continue
		}
		out = append(out, ev)
	}
	return out
}

func (s *GatewayService) xiuEnqueueStartupActivity(ctx context.Context, account *Account, cli XiuCLIProfile, id XiuIdentityProfile, deviceID, sessionID, modelID string, snapshots ...xiuIdentitySnapshot) {
	if !xiuFeatureEnabled(account, "xiu_telemetry_enabled") || !xiuFeatureEnabled(account, "xiu_simulation_enabled") || !xiuFeatureEnabled(account, "xiu_activity_enabled") {
		return
	}
	profile, ok := xiuLoadActivityProfile(cli.Name)
	rdb := s.xiuRedis()
	if !ok || rdb == nil {
		return
	}
	now := time.Now().UnixMilli()
	in := xiuTelemetryInput{AccountID: account.ID, DeviceID: deviceID, SessionID: sessionID,
		AccountUUID: account.GetExtraString("account_uuid"), OrgUUID: account.GetExtraString("org_uuid"),
		Model: modelID, Simulate: true, StartupSteps: xiuStartupObserver(ctx).snapshot(), QuerySource: "repl_main_thread", QueryAtMs: now, SuccessAtMs: now}
	if len(snapshots) > 0 {
		snap := snapshots[0]
		in.Facts = snap.Simulation
		in.HasLifecycle = snap.EpochMs > 0
		in.UptimeSec = snap.uptime(now)
		if in.HasLifecycle {
			in.QueryAtMs = snap.EpochMs
		}
	}
	events := append(xiuBuildActivityEvents(profile.Startup, in, id, cli), xiuBuildActivityEvents(profile.Update, in, id, cli)...)
	payloads := make([][]byte, 0, len(events))
	for _, ev := range events {
		if raw, err := json.Marshal(ev); err == nil {
			payloads = append(payloads, raw)
		}
	}
	if err := xiuTelEnqueue(ctx, rdb, account.ID, sessionID, payloads...); err != nil {
		slog.Warn("xiu.activity.startup_enqueue_failed", "account_id", account.ID, "error", err)
	}
	s.xiuEnsureTelemetryWorker()
}

// An unresolved bound proxy must never accidentally turn a side request into a
// direct request. Invalid URLs still fail in the existing upstream transport.
func xiuSideRequestProxyURL(account *Account) (string, error) {
	if account == nil {
		return "", fmt.Errorf("missing side request account")
	}
	if account.ProxyID != nil && account.Proxy == nil {
		return "", fmt.Errorf("bound account proxy is not loaded")
	}
	return resolveAccountProxyURL(account), nil
}

func xiuSimulationProxyFacts(account *Account) (bool, bool) {
	raw := resolveAccountProxyURL(account)
	u, err := url.Parse(raw)
	if err != nil || raw == "" {
		return false, false
	}
	host := strings.ToLower(u.Hostname())
	return true, host == "localhost" || host == "127.0.0.1" || host == "::1"
}
