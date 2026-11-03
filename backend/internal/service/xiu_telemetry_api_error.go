package service

// 为什么：真 CC 请求失败时发 tengu_api_error（chunk-hqtnbrjd.js:124116），我们以前只在成功处
// capture —— 上游日志里这个号有一串 4xx/5xx / 流内 error，遥测里却一条 api_error 都没有，对账可识破。
//
// 挂载点：gateway_forward.go Forward 内一行 defer（resp 声明之后），在函数返回时看「最终那个响应」：
//   - resp.StatusCode >= 400 且返回了 error                   → HTTP 失败
//   - resp 是 200 但返回 *UpstreamFailoverError                 → 流内 event:error（in-band）
//   - 其余（成功、传输层错误 resp 为 nil、流被客户端断开）不发：
//     传输层失败上游根本没见到请求、也没有 request-id 可对；客户端断开在 CC 里是 aborted，不走这条。
// 我方内部重试只在最后一次失败时发一条，对应 CC「重试耗尽后才发 api_error」；attempt 计入本号在本次下游
// 请求里的全部上游尝试（xiuTrackAttempt），换号重新计数。
//
// 字段照源码 + merged/api-error.from-source.json；拿不到的省略：
//   messageCount/messageTokens（与 api_success 同口径没发）、user_message_uuid、effort_level、
//   dispatch、mye() 那组 response_* 诊断、_p() 的 error_message_hash、queryChainId。
// 与成功侧使用相同的请求状态门控，不按客户端类型或推理模拟路径筛选。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// xiuAPIErrorFact 是一次失败里我方确实看得见的东西。
type xiuAPIErrorFact struct {
	Status    int    // 0 = in-band（流内 error，CC 侧 status 为 undefined）
	ErrorType string // Xue() 的分类
	Attempt   int    // 本号在本次下游请求里第几次发上游（含我方内部重试与同号重试）
	// 本次尝试 / 本号首次尝试的发出时刻 → durationMs / durationMsIncludingRetries
	AttemptAtMs int64
	FirstAtMs   int64
}

const xiuAttemptCtxKey = "xiu_upstream_attempt"

// xiuAttemptTrack 是本次下游请求在某个号上的上游尝试计数（值类型，每次换新值写回）。
// 换号即重开：CC 的 attempt 是同一身份下的重试序号，failover 到别的号对那个号来说是第一次。
type xiuAttemptTrack struct {
	AccountID int64
	Count     int
	FirstAtMs int64
	LastAtMs  int64
}

// xiuTrackAttempt 在每次真发上游前调用（xiuApplyFirstParty 入口）。
func xiuTrackAttempt(c *gin.Context, accountID int64, nowMs int64) {
	if c == nil {
		return
	}
	next := xiuAttemptTrack{AccountID: accountID, Count: 1, FirstAtMs: nowMs, LastAtMs: nowMs}
	if prev, ok := xiuAttemptFromContext(c); ok && prev.AccountID == accountID {
		next.Count = prev.Count + 1
		next.FirstAtMs = prev.FirstAtMs
	}
	c.Set(xiuAttemptCtxKey, next)
}

func xiuAttemptFromContext(c *gin.Context) (xiuAttemptTrack, bool) {
	if c == nil {
		return xiuAttemptTrack{}, false
	}
	v, ok := c.Get(xiuAttemptCtxKey)
	if !ok {
		return xiuAttemptTrack{}, false
	}
	t, ok := v.(xiuAttemptTrack)
	return t, ok
}

// xiuInBandTypePattern 即源码 LJe() 对 type 的校验：不合规的一律记 unknown。
var xiuInBandTypePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// xiuClassifyAPIError 照源码 Xue() 的判定顺序，只保留我方从状态码与错误体能判断的分支。
func xiuClassifyAPIError(status int, body []byte) string {
	errType := gjson.GetBytes(body, "error.type").String()
	msg := strings.ToLower(gjson.GetBytes(body, "error.message").String())
	switch {
	case status == 429:
		return "rate_limit"
	case status == 529 || errType == "overloaded_error":
		return "server_overload" // PW()：529 或消息里带 overloaded_error
	case strings.Contains(msg, "prompt is too long"):
		return "prompt_too_long"
	case status == 401 || status == 403:
		return "auth_error"
	case status == 404 && errType == "not_found_error" && strings.Contains(msg, "model:"):
		return "model_not_found"
	case status == 0:
		// in-band：SDK 的 APIError 没有 status 但有 type → in_band_<type>
		if errType != "" && xiuInBandTypePattern.MatchString(errType) {
			return "in_band_" + errType
		}
		return "unknown"
	case status >= 500:
		return "server_error"
	case status >= 400:
		return "client_error"
	}
	return "unknown"
}

// xiuAPIErrorFactOf 从 Forward 的最终 (resp, err) 判断要不要发、发什么。ok=false 即不发。
func xiuAPIErrorFactOf(resp *http.Response, err error) (xiuAPIErrorFact, bool) {
	if err == nil || resp == nil {
		return xiuAPIErrorFact{}, false
	}
	var streamError *sseStreamErrorEventError
	if errors.As(err, &streamError) {
		return xiuAPIErrorFact{Status: 0, ErrorType: xiuClassifyAPIError(0, []byte(streamError.RawData))}, true
	}
	var failover *UpstreamFailoverError
	isFailover := errors.As(err, &failover)
	var body []byte
	if isFailover {
		body = failover.ResponseBody
	}
	switch {
	case resp.StatusCode >= 400:
		return xiuAPIErrorFact{Status: resp.StatusCode, ErrorType: xiuClassifyAPIError(resp.StatusCode, body)}, true
	case isFailover:
		// 200 + 流内 error 帧：CC 那边 status 是 undefined，按 in-band 分类。
		return xiuAPIErrorFact{Status: 0, ErrorType: xiuClassifyAPIError(0, body)}, true
	}
	return xiuAPIErrorFact{}, false
}

// xiuBuildAPIErrorEvent 构造 tengu_api_error。
func xiuBuildAPIErrorEvent(in xiuTelemetryInput, fact xiuAPIErrorFact, id XiuIdentityProfile, cli XiuCLIProfile) map[string]any {
	statusText := "none"
	if fact.Status > 0 {
		statusText = strconv.Itoa(fact.Status)
	}
	props := map[string]any{
		"model": in.Model,
		// 源码 LJe()：固定格式，不带上游原文。
		"error":                      fmt.Sprintf("API error: type=%s status=%s", fact.ErrorType, statusText),
		"errorType":                  fact.ErrorType,
		"durationMs":                 xiuNonNegative(in.SuccessAtMs - fact.AttemptAtMs),
		"durationMsIncludingRetries": xiuNonNegative(in.SuccessAtMs - fact.FirstAtMs),
		"attempt":                    fact.Attempt,
		"provider":                   "firstParty",
		"didFallBackToNonStreaming":  false,
		"querySource":                in.QuerySource,
	}
	if in.Simulate {
		props["renderer_mode"] = "fullscreen"
		props["fallback_disabled"] = false
		props["fastMode"] = false
	}
	// 源码 u3()：status 以字符串上报，in-band 时整个字段不存在。
	if fact.Status > 0 {
		props["status"] = statusText
	}
	if in.PromptID != "" {
		props["cc_prompt_id"] = in.PromptID
	}
	// requestId / clientRequestId 源码都是 `|| void 0`：空就不带。
	if in.RequestID != "" {
		props["requestId"] = in.RequestID
	}
	if in.ClientReqID != "" {
		props["clientRequestId"] = in.ClientReqID
	}
	data := xiuBuildTelemetryEventData("tengu_api_error", in.SuccessAtMs, in, id, cli)
	return xiuWrapTelemetryEvent(data, props)
}

// xiuTelemetryCaptureError 是失败侧的捕获点，见文件头。err 是 Forward 的命名返回值。
func (s *GatewayService) xiuTelemetryCaptureError(c *gin.Context, account *Account, resp *http.Response, err error, startTime time.Time, reqModel string) {
	defer func() {
		if r := recover(); r != nil {
			slog.Warn("xiu.telemetry.capture_error_panic", "recover", r)
		}
	}()

	fact, ok := xiuAPIErrorFactOf(resp, err)
	if !ok || !xiuTelemetryActive(c, account) || resp.Request == nil {
		return
	}
	rdb := s.xiuRedis()
	if rdb == nil {
		return
	}
	snap, snapshotOK := xiuSnapshot(resp.Request)
	if !snapshotOK {
		return
	}
	rh := resp.Request.Header
	session := xiuTelemetrySessionID(c, resp.Request)
	if session == "" {
		return
	}
	// 版本漂移不静默：与成功侧同口径（版本已钉在 cli 基线，见 xiu_telemetry_capture.go）。
	cli := snap.CLI

	now := time.Now().UnixMilli()
	in := xiuTelemetryInput{
		AccountID:    account.ID,
		MessageCount: snap.MessageCount,
		Facts:        snap.Simulation,
		Simulate:     xiuFeatureEnabled(account, "xiu_simulation_enabled"),
		DeviceID:     snap.DeviceID,
		HasLifecycle: snap.EpochMs > 0,
		SessionID:    session,
		AccountUUID:  account.GetExtraString("account_uuid"),
		OrgUUID:      account.GetExtraString("org_uuid"),
		Model:        reqModel,
		RequestID:    xiuTelemetryResponseRequestID(resp.Header),
		ClientReqID:  getHeaderRaw(rh, "x-client-request-id"),
		Betas:        getHeaderRaw(rh, "anthropic-beta"),
		QuerySource:  xiuQuerySourceFromContext(c),
		Agent:        snap.Agent,
		DurationMs:   now - startTime.UnixMilli(),
		QueryAtMs:    startTime.UnixMilli(),
		SuccessAtMs:  now, // 失败时刻；字段名沿用成功侧
		UptimeSec:    snap.uptime(now),
	}
	var toolUses *xiuToolUseBatch
	if turn := xiuFirstPartyTurnFromContext(c); turn != nil && turn.accountID == account.ID {
		toolUses = turn.toolUses
		in.PromptID = turn.billingPromptID
		if in.Simulate && in.PromptID == "" {
			in.PromptID = turn.promptID
		}
	}
	// 尝试计数没记上（没走到 xiuApplyFirstParty）时按单次尝试、以 Forward 起点计时。
	fact.Attempt, fact.AttemptAtMs, fact.FirstAtMs = 1, in.QueryAtMs, in.QueryAtMs
	if track, ok := xiuAttemptFromContext(c); ok && track.AccountID == account.ID {
		fact.Attempt, fact.AttemptAtMs, fact.FirstAtMs = track.Count, track.LastAtMs, track.FirstAtMs
	}
	id := snap.Identity
	s.xiuEnsureTelemetryWorker()

	slog.Info("xiu.telemetry.api_error", "account_id", account.ID, "status", fact.Status,
		"error_type", fact.ErrorType, "request_id", in.RequestID)

	s.xiuBackground(func(parent context.Context) {
		defer func() {
			if r := recover(); r != nil {
				slog.Warn("xiu.telemetry.enqueue_error_panic", "recover", r)
			}
		}()
		ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 3*time.Second)
		defer cancel()
		// DeviceID is the immutable value that actually went upstream.
		xiuEnqueueCompletedTools(ctx, rdb, toolUses, in, id, cli)
		// CC 发请求前就记了 api_query，失败后再记 api_error —— 两条成对，只有 error 没有 query 反而怪。
		events := append(s.xiuPromptActivityEvents(ctx, account, in, id, cli), xiuBuildAPIQueryEvent(in, id, cli), xiuBuildAPIErrorEvent(in, fact, id, cli))
		payloads := make([][]byte, 0, len(events))
		for _, ev := range events {
			if b, err := json.Marshal(ev); err == nil {
				payloads = append(payloads, b)
			}
		}
		if err := xiuTelEnqueue(ctx, rdb, account.ID, session, payloads...); err != nil {
			slog.Warn("xiu.telemetry.enqueue_error_failed", "account_id", account.ID, "error", err)
		}
	})
}

func xiuNonNegative(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}
