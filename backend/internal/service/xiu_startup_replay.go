package service

// 为什么：真 CC 每次进程启动都会打一串副请求（抓包 flow_0002~0013）：
//   GET  /api/claude_code/settings          UA claude-code/<ver>，带 OAuth + oauth beta
//   GET  /api/claude_code/policy_limits     同上
//   POST /api/eval/<growthbook-sdk-key>     GrowthBook 取实验分配，body 带 deviceID/sessionId/platform
//   GET  /api/claude_cli/bootstrap?entrypoint=cli&model=<model>
//   GET  /mcp-registry/v0/servers?...       UA claude-cli/...，**不带认证**，按响应 cursor 分页
// 触发点：Anthropic OAuth/SetupToken 推理请求完成构造后，与客户端类型无关。
// Redis 按账号共享虚拟生命周期最多执行一次；不合并不同对话的 session。
//
// 诚实边界：真 CC 还会打 GitHub 的 CHANGELOG、downloads.claude.ai 的版本/插件清单。
// 那几个不带账号身份（无认证、无 session），对「按号聚合」没有信息量，只会多暴露出口 IP，
// 所以刻意不发。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/tidwall/gjson"
)

// xiuAnthropicAPIBase 固定官方域名：启动链与遥测都不随账号的 base_url 走（真 CC 同此）。
const xiuAnthropicAPIBase = "https://api.anthropic.com"

const (
	// xiuGrowthBookSDKKey 是 CC 内置的 GrowthBook SDK key（抓包 URL 里那一段，非账号相关）。
	xiuGrowthBookSDKKey = "sdk-zAZezfDKGoZuXXKe"
	// xiuMCPRegistryVisibility 是抓包里的 visibility 过滤值（URL 编码后的逗号分隔）。
	xiuMCPRegistryVisibility = "commercial%2Cgsuite%2Centerprise%2Chealth"
	xiuMCPRegistryMaxPages   = 6 // 抓包是 4 页；留一点余量，防止上游翻页变多时打成死循环
	xiuStartupStepTimeout    = 10 * time.Second
)

// xiuStartupReplay 按账号身份重放一次启动链。开关关 / 非 OAuth 时直接返回。
// 绝不影响调用方：整体 recover + 每步独立超时，失败只打日志。
func (s *GatewayService) xiuStartupReplay(account *Account, sessionID, modelID string, snapshots ...xiuIdentitySnapshot) {
	if !xiuFeatureEnabled(account, "xiu_startup_enabled") || account.IsCustomBaseURLEnabled() {
		return
	}
	if sessionID == "" {
		return
	}
	s.xiuBackground(func(parent context.Context) {
		defer func() {
			if r := recover(); r != nil {
				slog.Warn("xiu.startup.replay_panic", "account_id", account.ID, "recover", r)
			}
		}()
		ctx, cancel := context.WithTimeout(parent, 60*time.Second)
		defer cancel()
		rdb := s.xiuRedis()
		if rdb == nil {
			return
		}
		// One attempt per shared lifecycle across workers; never merge conversation IDs.
		lifecycle := "manual"
		if len(snapshots) > 0 {
			if snapshots[0].Lifecycle == "" || snapshots[0].EpochMs <= 0 {
				return
			}
			lifecycle = snapshots[0].Lifecycle
		}
		ok, err := rdb.SetNX(ctx, fmt.Sprintf("xiu:selected:startup:%d:%s", account.ID, lifecycle), "1", 0).Result()
		if err != nil || !ok {
			return
		}
		if xiuFeatureEnabled(account, "xiu_telemetry_enabled") {
			s.xiuEnsureTelemetryWorker()
		}
		s.xiuRunStartupChain(ctx, account, sessionID, modelID, snapshots...)
	})
}

func (s *GatewayService) xiuRunStartupChain(ctx context.Context, account *Account, sessionID, modelID string, snapshots ...xiuIdentitySnapshot) {
	ctx = context.WithValue(ctx, xiuStartupObservationKey{}, &xiuStartupObservations{steps: make(map[string]xiuStartupStepObservation)})
	rdb := s.xiuRedis()
	// 403 暂停期内整条链不发：与遥测同一个暂停键，被拒的号两类副请求一起收声。
	if xiuTelPaused(ctx, rdb, account.ID) {
		slog.Info("xiu.startup.skipped_paused", "account_id", account.ID, "session", sessionID)
		return
	}
	token, _, err := s.GetAccessToken(ctx, account)
	if err != nil {
		slog.Warn("xiu.startup.token_failed", "account_id", account.ID, "error", err)
		return
	}
	cli := s.xiuCLIProfileFor(account)
	id := account.XiuIdentityProfile()
	deviceID := ""
	if len(snapshots) > 0 {
		cli = snapshots[0].CLI
		id = snapshots[0].Identity
		deviceID = snapshots[0].DeviceID
	} else {
		deviceID = s.xiuDeviceIDFor(ctx, account)
	}

	// 顺序照抓包：settings → policy_limits → eval → bootstrap → mcp-registry 分页。
	// 某步 403 会经 xiuTelDo 写暂停键，后续步骤随即中止：被拒后接着打满整条链只会多留一串 403。
	steps := []func(){
		func() { s.xiuStartupGet(ctx, account, cli, token, "/api/claude_code/settings") },
		func() { s.xiuStartupGet(ctx, account, cli, token, "/api/claude_code/policy_limits") },
		func() { s.xiuStartupEval(ctx, account, cli, token, id, deviceID, sessionID) },
		func() {
			s.xiuStartupGet(ctx, account, cli, token,
				"/api/claude_cli/bootstrap?entrypoint=cli&model="+url.QueryEscape(modelID))
		},
		func() { s.xiuStartupMCPRegistry(ctx, account, cli) },
	}
	for _, step := range steps {
		if ctx.Err() != nil {
			return
		}
		if s.accountRepo != nil {
			fresh, err := s.accountRepo.GetByID(ctx, account.ID)
			if err != nil || fresh == nil || !xiuFeatureEnabled(fresh, "xiu_startup_enabled") || (fresh.Status != "" && !fresh.IsActive()) || fresh.IsCustomBaseURLEnabled() {
				return
			}
			account = fresh
		}
		if xiuTelPaused(ctx, rdb, account.ID) {
			slog.Warn("xiu.startup.aborted_paused", "account_id", account.ID, "session", sessionID)
			return
		}
		// 上一步若 401 刷过 token，这里取到的就是新的（缓存已清，provider 按 _token_version 认新）；
		// 否则是缓存命中，几乎零成本。闭包捕获的是变量，后续步骤自动用上。
		if fresh, _, terr := s.GetAccessToken(ctx, account); terr == nil {
			token = fresh
		}
		step()
	}

	s.xiuEnqueueStartupActivity(ctx, account, cli, id, deviceID, sessionID, modelID, snapshots...)
	slog.Info("xiu.startup.replayed", "account_id", account.ID, "session", sessionID, "model", modelID)
}

// xiuStartupGet 发一个带 OAuth 的启动期 GET（UA claude-code/<ver>，走遥测那套 TLS 画像）。
func (s *GatewayService) xiuStartupGet(ctx context.Context, account *Account, cli XiuCLIProfile, token, path string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, xiuAnthropicAPIBase+path, nil)
	if err != nil {
		return
	}
	xiuSetHeaderWire(req.Header, "accept", "application/json, text/plain, */*")
	xiuSetHeaderWire(req.Header, "authorization", "Bearer "+token)
	xiuSetHeaderWire(req.Header, "anthropic-beta", claude.BetaOAuth)
	xiuSetHeaderWire(req.Header, "user-agent", xiuStartupUserAgent(cli))
	// 抓包里 settings / policy_limits 带这两个；bootstrap 不带，但多带不构成矛盾（都是 axios 默认）。
	xiuSetHeaderWire(req.Header, "cache-control", "no-cache")
	xiuSetHeaderWire(req.Header, "pragma", "no-cache")
	s.xiuStartupSend(ctx, account, req, path)
}

// xiuStartupEval 重放 GrowthBook 取实验分配。body 的身份字段与推理侧同源（同一个 deviceID / platform）。
func (s *GatewayService) xiuStartupEval(
	ctx context.Context, account *Account, cli XiuCLIProfile, token string,
	id XiuIdentityProfile, deviceID, sessionID string,
) {
	payload, err := json.Marshal(map[string]any{
		"attributes": map[string]any{
			"id":         deviceID,
			"sessionId":  sessionID,
			"deviceID":   deviceID,
			"platform":   id.Platform,
			"userType":   "external",
			"appVersion": xiuMimicCLIVersion(cli),
			"entrypoint": "cli",
		},
		"forcedVariations": map[string]any{},
		"forcedFeatures":   []any{},
		"url":              "",
	})
	if err != nil {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		xiuAnthropicAPIBase+"/api/eval/"+xiuGrowthBookSDKKey, bytes.NewReader(payload))
	if err != nil {
		return
	}
	xiuSetHeaderWire(req.Header, "authorization", "Bearer "+token)
	xiuSetHeaderWire(req.Header, "content-type", "application/json")
	xiuSetHeaderWire(req.Header, "user-agent", xiuStartupUserAgent(cli))
	xiuSetHeaderWire(req.Header, "anthropic-beta", claude.BetaOAuth)
	xiuSetHeaderWire(req.Header, "accept", "*/*")
	s.xiuStartupSend(ctx, account, req, "/api/eval")
}

// xiuStartupMCPRegistry 按响应里的 cursor 翻页（抓包 4 页）。这条**不带认证**，UA 是推理那套。
func (s *GatewayService) xiuStartupMCPRegistry(ctx context.Context, account *Account, cli XiuCLIProfile) {
	cursor := ""
	for page := 0; page < xiuMCPRegistryMaxPages; page++ {
		target := fmt.Sprintf("%s/mcp-registry/v0/servers?version=latest&limit=100&visibility=%s",
			xiuAnthropicAPIBase, xiuMCPRegistryVisibility)
		if cursor != "" {
			target += "&cursor=" + url.QueryEscape(cursor)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return
		}
		xiuSetHeaderWire(req.Header, "accept", "application/json, text/plain, */*")
		xiuSetHeaderWire(req.Header, "user-agent", xiuInferenceUserAgent(cli))
		body := s.xiuStartupSendRead(ctx, account, req, "/mcp-registry", xiuTLSInferenceProfile())
		cursor = strings.TrimSpace(gjson.GetBytes(body, "metadata.next_cursor").String())
		if cursor == "" {
			return
		}
	}
}

// xiuStartupUserAgent 是启动期那几个请求的 UA：claude-code/<ver>（无括号后缀），
// 与推理的 claude-cli/<ver> (external, cli) 不同（抓包确认，源码 chunk-eha3vdmz.js:9 同）。
func xiuStartupUserAgent(cli XiuCLIProfile) string {
	return "claude-code/" + xiuMimicCLIVersion(cli)
}

func (s *GatewayService) xiuStartupSend(ctx context.Context, account *Account, req *http.Request, label string) {
	s.xiuStartupSendRead(ctx, account, req, label, xiuTLSTelemetryProfile())
}

// xiuStartupSendRead 经账号代理发出去并读回 body（翻页要用）。失败只打日志。
func (s *GatewayService) xiuStartupSendRead(
	ctx context.Context, account *Account, req *http.Request, label string, tlsProfile *tlsfingerprint.Profile,
) []byte {
	started := time.Now()
	observation := xiuStartupStepObservation{}
	defer func() {
		observation.DurationMs = time.Since(started).Milliseconds()
		xiuStartupObserver(ctx).record(label, observation)
	}()
	sendCtx, cancel := context.WithTimeout(ctx, xiuStartupStepTimeout)
	defer cancel()
	req = req.WithContext(sendCtx)

	// 401 刷一次重发、403 按号暂停，与遥测同一套（xiu_telemetry_resilience.go）。
	resp, err := s.xiuTelDo(sendCtx, account, req, label, tlsProfile)
	if err != nil {
		slog.Warn("xiu.startup.step_failed", "account_id", account.ID, "step", label, "error", err)
		return nil
	}
	defer resp.Body.Close()
	observation.Status = resp.StatusCode
	observation.RequestIDPresent = resp.Header.Get("x-request-id") != ""
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		slog.Warn("xiu.startup.step_rejected", "account_id", account.ID, "step", label, "status", resp.StatusCode)
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil
	}
	observation.Success = true
	observation.BodyBytes = len(body)
	observation.URLCount = len(gjson.GetBytes(body, "servers").Array())
	return body
}
