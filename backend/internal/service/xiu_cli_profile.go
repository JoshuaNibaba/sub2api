package service

// Account-selected CLI profiles keep version, SDK/runtime, beta and billing policy
// consistent across native/mimic inference, startup requests and telemetry.
// Settings support field-level overrides; profiles do not rewrite model instructions.

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	"golang.org/x/sync/singleflight"
)

const (
	xiuSettingKeyCLIProfiles = "xiu_cli_profiles" // JSON: {name: profile}
	xiuDefaultProfileName    = "cc-2.1.302"
	xiuLegacyProfileName     = "cc-2.1.301"
)

// XiuBillingPolicy 控制 system 首块的 billing attribution 文本。
// cc_version + cc_entrypoint 一定发。首方字段（cch / prev_req / prompt 四件套 + x-claude-code-prompt-id 头）
// 全有或全无，所以只有一个开关；形状见 xiu_billing_header.go，cch 算法见 xiu_cch.go。
// cc_version + cc_entrypoint 一定发（客户端识别与第一方判定依赖）。其余字段只知字段名不知确切算法，
// 默认关，待抓包 fixture 校准后再开，避免乱填被识别。
type XiuBillingPolicy struct {
	EmitFirstParty bool `json:"emit_first_party"` // 开了也要 xiuComputeCCH 算得出才真发
}

// XiuCLIProfile 是一份完整伪装画像。
type XiuCLIProfile struct {
	Name string `json:"name"`
	// Version 是抓包基线：stainless 版本、beta 表、body 形状、遥测形状、cch seed 都抓自这个 CC 版本。
	// mimic 路径上它**就是**线上版本号：UA / billing cc_version / 指纹 / cch / 遥测一律经 xiuMimicCLIVersion 取它，
	// 不跟运行期 claude.EffectiveCLIVersion() 漂——漂了就是「UA 说新版、body 是旧版形状」的自相矛盾。
	// 升版 = 重抓 fixtures + 改这份 profile，见 xiuCLIVersionDrift。
	Version                 string `json:"version"`
	StainlessPackageVersion string `json:"stainless_package_version"`
	StainlessRuntimeVersion string `json:"stainless_runtime_version"`
	DispatchID              string `json:"dispatch_id"`
	BuildTime               string `json:"build_time"` // 遥测 env/Datadog 的 build_time，随版本走
	// StructuredOutputsBeta 是该 CC 版本发的 structured-outputs token（日期随版本变）。
	// 既用于我方自己发，也用于放行客户端送来的同名 token —— 两处必须是同一个值，
	// 否则客户端送来的真 token 反而会被当成未知 beta 丢掉。
	StructuredOutputsBeta string `json:"structured_outputs_beta"`
	XApp                  string `json:"x_app"` // 恒 cli，见文件头

	// 四类请求各存一份**完整有序**列表，逐字对齐抓包的 anthropic-beta 头。
	// 为什么不做 core+追加：四类的顺序结构不同（main/fork 把 claude-code 排第一、
	// probe/title 把 redact-thinking 排第三且不发 claude-code），拼不出来；
	// 而 header 的字符串顺序本身就是可比对的指纹，不只是集合。
	BetaMain  []string `json:"beta_main"`  // flow_0019，20 个
	BetaTitle []string `json:"beta_title"` // flow_0018，14 个
	BetaProbe []string `json:"beta_probe"` // flow_0007，6 个
	BetaFork  []string `json:"beta_fork"`  // flow_0024，21 个

	Billing XiuBillingPolicy `json:"billing"`
}

// xiuDefaultProfiles 内置默认 profile 集。能做对的字段默认开；待 fixture 的默认关。
func xiuDefaultProfiles() map[string]XiuCLIProfile {
	legacy := XiuCLIProfile{
		Name:                    xiuLegacyProfileName,
		Version:                 "2.1.301",
		StainlessPackageVersion: "0.128.0",
		StainlessRuntimeVersion: "v26.3.0",
		DispatchID:              "v2d",
		BuildTime:               "2026-10-15T12:58:20Z", // 2.1.301 的 BUILD_TIME（抓包 Datadog 行确认）
		StructuredOutputsBeta:   xiuBetaStructuredOutputs,
		XApp:                    "cli",
		// ↓ 四类 beta 列表逐字取自 2.1.301 抓包（顺序即线上顺序，别重排）。
		BetaProbe: []string{
			claude.BetaOAuth, claude.BetaInterleavedThinking, claude.BetaRedactThinking,
			xiuBetaThinkingTokenCount, claude.BetaContextManagement, claude.BetaPromptCachingScope,
		},
		BetaTitle: []string{
			claude.BetaOAuth, claude.BetaInterleavedThinking, claude.BetaRedactThinking,
			xiuBetaThinkingTokenCount, claude.BetaContextManagement, claude.BetaPromptCachingScope,
			xiuBetaPerTurnControl, claude.BetaMidConversationToolChanges, claude.BetaInlineTools,
			xiuBetaAdvisorTool, xiuBetaMidConvSystemClearAt, claude.BetaEffort,
			xiuBetaStructuredOutputs, xiuBetaCacheDiagnosis,
		},
		BetaMain: []string{
			claude.BetaClaudeCode, claude.BetaOAuth, claude.BetaInterleavedThinking,
			xiuBetaThinkingTokenCount, claude.BetaContextManagement, claude.BetaPromptCachingScope,
			xiuBetaPerTurnControl, claude.BetaMidConversationToolChanges, claude.BetaInlineTools,
			xiuBetaAdvisorTool, xiuBetaAdvancedToolUse, xiuBetaMidConvSystemClearAt,
			claude.BetaEffort, xiuBetaDangerousToolUse, claude.BetaThinkingBindingControls,
			xiuBetaThinkingDisplayUpdates, xiuBetaAfkMode, claude.BetaExtendedCacheTTL,
			xiuBetaCacheDiagnosis, xiuBetaMessageThreads,
		},
		// fork = main 去掉 afk-mode，并在 effort 之后插入两个 fallback 相关的。
		BetaFork: []string{
			claude.BetaClaudeCode, claude.BetaOAuth, claude.BetaInterleavedThinking,
			xiuBetaThinkingTokenCount, claude.BetaContextManagement, claude.BetaPromptCachingScope,
			xiuBetaPerTurnControl, claude.BetaMidConversationToolChanges, claude.BetaInlineTools,
			xiuBetaAdvisorTool, xiuBetaAdvancedToolUse, xiuBetaMidConvSystemClearAt,
			claude.BetaEffort, claude.BetaServerSideFallback, claude.BetaFallbackCreditLegacy,
			xiuBetaDangerousToolUse, claude.BetaThinkingBindingControls, xiuBetaThinkingDisplayUpdates,
			claude.BetaExtendedCacheTTL, xiuBetaCacheDiagnosis, xiuBetaMessageThreads,
		},
		Billing: XiuBillingPolicy{EmitFirstParty: true},
	}
	// The verified 2.1.302 package retains SDK 0.128.0, Node compatibility
	// v26.3.0 and dispatch v2d. Supported beta capabilities retain the gateway's
	// existing filtering policy; a version upgrade does not enable experiments.
	latest := legacy
	latest.BetaMain = append([]string(nil), legacy.BetaMain...)
	latest.BetaTitle = append([]string(nil), legacy.BetaTitle...)
	latest.BetaProbe = append([]string(nil), legacy.BetaProbe...)
	latest.BetaFork = append([]string(nil), legacy.BetaFork...)
	latest.Name = xiuDefaultProfileName
	latest.Version = "2.1.302"
	latest.BuildTime = "2026-10-16T15:52:41Z"
	return map[string]XiuCLIProfile{
		xiuDefaultProfileName: latest,
		xiuLegacyProfileName:  legacy,
	}
}

// xiuProfileCacheTTL / xiuProfileDBTimeout 是 profile 的进程内缓存参数。
// 写法仿 setting_gateway_runtime.go 的 versionBounds：atomic.Value + singleflight + 短 TTL。
const (
	xiuProfileCacheTTL  = 30 * time.Second
	xiuProfileErrorTTL  = 5 * time.Second
	xiuProfileDBTimeout = 5 * time.Second
)

type xiuCachedProfiles struct {
	profiles  map[string]XiuCLIProfile
	expiresAt int64
}

var (
	xiuProfileCache atomic.Value // *xiuCachedProfiles
	xiuProfileSF    singleflight.Group
)

// xiuProfiles 返回内置默认 ⊕ setting `xiu_cli_profiles` 字段级覆盖后的 profile 集，带 30s 缓存。
// settingService 缺失（测试、或还没初始化完）时直接用内置默认，不让升版数据的缺失挡住伪装。
func (s *GatewayService) xiuProfiles() map[string]XiuCLIProfile {
	if s == nil || s.settingService == nil || s.settingService.settingRepo == nil {
		return xiuDefaultProfiles()
	}
	if cached, ok := xiuProfileCache.Load().(*xiuCachedProfiles); ok && time.Now().UnixNano() < cached.expiresAt {
		return cached.profiles
	}
	result, _, _ := xiuProfileSF.Do(xiuSettingKeyCLIProfiles, func() (any, error) {
		if cached, ok := xiuProfileCache.Load().(*xiuCachedProfiles); ok && time.Now().UnixNano() < cached.expiresAt {
			return cached.profiles, nil
		}
		dbCtx, cancel := context.WithTimeout(context.Background(), xiuProfileDBTimeout)
		defer cancel()

		merged := xiuDefaultProfiles()
		ttl := xiuProfileCacheTTL
		raw, err := s.settingService.settingRepo.GetValue(dbCtx, xiuSettingKeyCLIProfiles)
		switch {
		case errors.Is(err, ErrSettingNotFound):
			// 没配就是用内置默认，属常态，不告警、也不短 TTL（否则每 5s 重读刷屏，见 error_freeze 同款处理）
		case err != nil:
			slog.Warn("xiu.cli_profiles.read_failed", "error", err)
			ttl = xiuProfileErrorTTL // 真读失败才短 TTL，别把一次抖动缓存 30s
		case raw != "":
			merged = xiuMergeProfiles(merged, raw)
		}
		xiuProfileCache.Store(&xiuCachedProfiles{profiles: merged, expiresAt: time.Now().Add(ttl).UnixNano()})
		return merged, nil
	})
	if p, ok := result.(map[string]XiuCLIProfile); ok {
		return p
	}
	return xiuDefaultProfiles()
}

// xiuMergeProfiles 把 setting 的 {name:profile} 字段级合并到默认集之上。纯函数，便于测试。
func xiuMergeProfiles(base map[string]XiuCLIProfile, raw string) map[string]XiuCLIProfile {
	var override map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &override); err != nil {
		slog.Warn("xiu.cli_profiles.parse_failed", "error", err)
		return base
	}
	out := make(map[string]XiuCLIProfile, len(base)+len(override))
	for k, v := range base {
		out[k] = v
	}
	for name, rawProfile := range override {
		p := out[name] // 已有则在其上覆盖，没有则零值起
		if err := json.Unmarshal(rawProfile, &p); err != nil {
			slog.Warn("xiu.cli_profiles.profile_parse_failed", "name", name, "error", err)
			continue
		}
		p.Name = name
		out[name] = p
	}
	return out
}

// xiuCLIProfileFor 解析账号应使用的 profile：Extra.xiu_cli_profile 选名，缺省用默认名。
func (s *GatewayService) xiuCLIProfileFor(account *Account) XiuCLIProfile {
	profiles := s.xiuProfiles()
	name := xiuDefaultProfileName
	if account != nil {
		if n := account.GetExtraString("xiu_cli_profile"); n != "" {
			name = n
		}
	}
	if p, ok := profiles[name]; ok {
		return p
	}
	// 合并总以内置默认集为底，默认名必在。
	return profiles[xiuDefaultProfileName]
}

// xiuDefaultCLIProfile 返回内置默认 profile（测试与无账号兜底用）。
func xiuDefaultCLIProfile() XiuCLIProfile {
	return xiuDefaultProfiles()[xiuDefaultProfileName]
}

// xiuClientCCVersionFromBody 从 body 的 billing 块取客户端自报的 cc_version（真 CC 透传时的真实版本）。
// Restrict the existing version regex to the system billing field, never user content.
func xiuClientCCVersionFromBody(body []byte) string {
	return strings.TrimPrefix(ccVersionInBillingRe.FindString("cc_version="+xiuBillingField(body, "cc_version")), "cc_version=")
}

// betaForClass 返回某 class 的完整有序 beta 列表（逐字对齐抓包，调用方不得重排）。
func (p XiuCLIProfile) betaForClass(c xiuRequestClass) []string {
	switch c {
	case xiuClassAuxProbe:
		return xiuSelectedBetas(p.BetaProbe)
	case xiuClassAuxTitle:
		return xiuSelectedBetas(p.BetaTitle)
	case xiuClassAuxFork:
		return xiuSelectedBetas(p.BetaFork)
	default:
		return xiuSelectedBetas(p.BetaMain)
	}
}

// xiuMimicCLIVersion 是 mimic 路径向上游声明 CLI 版本的唯一来源（UA / billing cc_version / 指纹 / cch /
// 遥测 / 启动链）。为什么钉在 profile 而不跟运行期：伪装画像整套抓自 profile 版本，版本号与形状必须同源；
// 运行期版本只管非 mimic 路径（真 CC 透传）。profile 没填版本才退回运行期值，免得发出空版本。
func xiuMimicCLIVersion(cli XiuCLIProfile) string {
	if cli.Version != "" {
		return cli.Version
	}
	return claude.EffectiveCLIVersion()
}

// xiuMimicUserAgent 返回出站推理 UA。mimic 请求按账号 profile 钉版本；非 mimic 保持上游运行期 UA 不变。
// 调用方在同一请求内只取一次，出站头与 billing cc_version 共用（上游的一致性铁律）。
func (s *GatewayService) xiuMimicUserAgent(account *Account, mimicClaudeCode bool) string {
	if !xiuMimicIdentityActive(account, mimicClaudeCode) {
		return claude.DefaultUserAgent()
	}
	return xiuInferenceUserAgent(s.xiuCLIProfileFor(account))
}

// xiuInferenceUserAgent 是推理 fetch 的 UA 形状（启动链里不带认证的 mcp-registry 也用这套）。
func xiuInferenceUserAgent(cli XiuCLIProfile) string {
	return "claude-cli/" + xiuMimicCLIVersion(cli) + " (external, cli)"
}

var xiuVersionDriftLogged sync.Map // "基线|运行期" → struct{}：每种漂移只告警一次，免得每请求刷屏

// xiuCLIVersionDrift 报告运行期 CLI 版本是否已偏离 profile 的抓包基线，偏离时首次打 warn。
// 只是提示「有新版可升」：mimic 路径已经钉死在基线（xiuMimicCLIVersion），漂移不会造成头/体/遥测不一致，
// 所以调用方不得因此静默或降级。代价是线上版本落后于真 CC 最新版；新模型若要求新版 CC，得升 profile。
func xiuCLIVersionDrift(p XiuCLIProfile, runtimeVersion string) bool {
	if p.Version == "" || p.Version == runtimeVersion {
		return false
	}
	if _, seen := xiuVersionDriftLogged.LoadOrStore(p.Version+"|"+runtimeVersion, struct{}{}); !seen {
		slog.Warn("xiu.cli_profile.version_drift",
			"profile", p.Name, "baseline_version", p.Version, "runtime_version", runtimeVersion,
			"pinned_version", p.Version,
			"action", "mimic 已钉死在基线版本照常发；需要跟新版时重抓 fixtures 并更新 xiu_cli_profiles")
	}
	return true
}
