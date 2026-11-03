package service

// Synthetic client activity for the requested complete-telemetry approximation.
// Template events are a conventional scenario, never measurements of a real CC.
// Observed request counts, model, prompt lengths and schemas override defaults.

import (
	"crypto/sha256"
	"embed"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"strings"
)

//go:embed xiu_activity
var xiuActivityFS embed.FS

// xiuActivityEvent 是画像里的一条事件：事件名 + 原样 props（身份字段已剔除）。
type xiuActivityEvent struct {
	Event    string         `json:"event"`
	OffsetMs int64          `json:"offset_ms"`
	Props    map[string]any `json:"props"`
}

// xiuActivityProfile 是某个 CC 版本的客户端活动画像，按阶段分组。
type xiuActivityProfile struct {
	Startup   []xiuActivityEvent `json:"startup"`          // 启动窗口（抓包 0–10s）
	Update    []xiuActivityEvent `json:"update"`           // 版本/插件检查（10–20s）
	PerPrompt []xiuActivityEvent `json:"per_prompt"`       // 每个用户输入一族
	Loose     []xiuActivityEvent `json:"per_prompt_loose"` // 不挂在某个 prompt 上的零散几条
}

// xiuActivityJitterFields 是要按会话抖动的字段名。
// 为什么必须抖：画像继承自原补丁的单份会话样本，原样重放等于全池所有号报同一组毫秒数，
// 那本身就是比「事件少」更硬的聚合特征。
var xiuActivityJitterFields = map[string]struct{}{
	"duration_ms": {}, "durationMs": {}, "wait_ms": {}, "waitMs": {},
	"token_estimate": {}, "skill_content_chars": {}, "prompt_length": {},
	"attachment_size_bytes": {},
}

// xiuLoadActivityProfile 读某版本的活动画像。缺文件时返回 (nil, false) —— 宁可不发。
func xiuLoadActivityProfile(profileName string) (*xiuActivityProfile, bool) {
	raw, err := xiuActivityFS.ReadFile("xiu_activity/" + profileName + "/activity.json")
	if err != nil {
		return nil, false
	}
	var profile xiuActivityProfile
	if err := json.Unmarshal(raw, &profile); err != nil {
		slog.Warn("xiu.activity.parse_failed", "profile", profileName, "error", err)
		return nil, false
	}
	return &profile, true
}

// xiuJitterNumber 按种子把一个数值在 ±25% 内偏移，并保持非负整数语义。
// 同一 (种子, 字段, 原值) 必得同一结果：同一 prompt 重放两次不该出现两组数字。
func xiuJitterNumber(seed float64, field string, value float64) float64 {
	if value == 0 {
		return 0
	}
	digest := sha256.Sum256([]byte(fmt.Sprintf("%.17g|%s|%.17g", seed, field, value)))
	frac := float64(binary.BigEndian.Uint32(digest[:4])) / float64(^uint32(0))
	factor := 0.75 + frac*0.5 // 0.75..1.25
	out := math.Round(value * factor)
	if out < 1 {
		out = 1
	}
	return out
}

// xiuRenderActivityProps 把画像里的 props 渲染成本号本会话的值：
// 时长类字段抖动，cc_prompt_id 按需补上，其余原样。
func xiuRenderActivityProps(props map[string]any, seed float64, promptID string) map[string]any {
	out := make(map[string]any, len(props)+1)
	for k, v := range props {
		if _, jitter := xiuActivityJitterFields[k]; jitter {
			if n, ok := xiuAsFloat(v); ok {
				out[k] = int64(xiuJitterNumber(seed, k, n))
				continue
			}
		}
		out[k] = v
	}
	if promptID != "" && xiuActivityWantsPromptID(props) {
		out["cc_prompt_id"] = promptID
	}
	return out
}

// xiuActivityWantsPromptID 判断这条事件原本是否带 cc_prompt_id。
// 画像里该字段被剔除过，所以按「有 renderer_mode 的那些是 UI 侧事件、真 CC 都带 prompt id」判定。
func xiuActivityWantsPromptID(props map[string]any) bool {
	_, ok := props["renderer_mode"]
	return ok
}

func xiuAsFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

// xiuBuildActivityEvents 把一个阶段的画像渲染成可入队的事件 envelope。
func xiuBuildActivityEvents(
	stage []xiuActivityEvent, in xiuTelemetryInput, id XiuIdentityProfile, cli XiuCLIProfile,
) []map[string]any {
	if len(stage) == 0 {
		return nil
	}
	seed := xiuProcessSeed(in.AccountID, in.DeviceID+"|"+in.PromptID)
	out := make([]map[string]any, 0, len(stage))
	for _, ev := range stage {
		if !strings.HasPrefix(ev.Event, "tengu_") {
			continue // 画像只该有 tengu_* 事件；别的不认
		}
		// 事件时刻按画像里的相对偏移铺开，保持真实的先后与疏密。
		ts := in.QueryAtMs + ev.OffsetMs
		if in.SuccessAtMs > 0 && ts > in.SuccessAtMs {
			ts = in.SuccessAtMs
		}
		data := xiuBuildTelemetryEventData(ev.Event, ts, in, id, cli)
		props := xiuRenderActivityProps(ev.Props, seed, in.PromptID)
		xiuApplyActivityFacts(props, in, id, cli)
		xiuApplyStartupFacts(ev.Event, props, in.StartupSteps)
		out = append(out, xiuWrapTelemetryEvent(data, props))
	}
	return out
}
