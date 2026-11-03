package service

// 遥测代发的成功捕获点。用于 Anthropic OAuth/SetupToken 请求，与客户端类型无关。
// 开关关闭或非 OAuth 时返回；
// 绝不阻塞主路径、绝不 panic（recover 兜底）、绝不返回 error。对账键取自「线上真正发出去的东西」：
// requestId=响应头 x-request-id，clientRequestId=请求头 x-client-request-id（resp.Request.Header，重试后最终那个）。

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
)

func (s *GatewayService) xiuTelemetryCapture(c *gin.Context, account *Account, resp *http.Response, usage ClaudeUsage, firstTokenMs *int, startTime time.Time, reqModel string) {
	defer func() {
		if r := recover(); r != nil {
			slog.Warn("xiu.telemetry.capture_panic", "recover", r)
		}
	}()

	if !xiuTelemetryActive(c, account) {
		return
	}
	if resp == nil || resp.Request == nil {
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
		return // 没有会话标识就不对账（避免编造）
	}

	now := time.Now().UnixMilli()
	var ttft int64
	if firstTokenMs != nil {
		ttft = int64(*firstTokenMs)
	}
	in := xiuTelemetryInput{
		Agent:        snap.Agent,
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
		InputTokens:  usage.InputTokens,
		OutputTokens: usage.OutputTokens,
		CacheRead:    usage.CacheReadInputTokens,
		CacheCreate:  usage.CacheCreationInputTokens,
		TTFTMs:       ttft,
		DurationMs:   time.Since(startTime).Milliseconds(),
		QueryAtMs:    startTime.UnixMilli(),
		SuccessAtMs:  now,
		UptimeSec:    snap.uptime(now),
	}
	observed := xiuObservedMessageFromContext(c)
	in.CacheSplit = observed.CacheSplit
	if track, ok := xiuAttemptFromContext(c); ok && track.AccountID == account.ID {
		in.Attempt = track.Count
		in.DurationIncludingRetriesMs = xiuNonNegative(now - track.FirstAtMs)
		in.DurationMs = xiuNonNegative(now - track.LastAtMs)
	}
	// 按 CC 计价现算；不认识的模型留 0，事件里省略该字段（见 xiu_telemetry_cost.go）。
	in.CostUSD, _ = xiuCostUSD(reqModel, xiuUsageWithWireCacheSplit(usage, xiuObservedMessageFromContext(c).CacheSplit))
	// 派生事件要用的几项：全部取自我方自己的决策与观测，没有编的。
	var toolUses *xiuToolUseBatch
	if turn := xiuFirstPartyTurnFromContext(c); turn != nil && turn.accountID == account.ID {
		toolUses = turn.toolUses
		in.PromptID = turn.billingPromptID
		if in.Simulate && in.PromptID == "" {
			in.PromptID = turn.promptID
		}
	}
	if observed.ID != "" {
		in.StopReason2 = observed.StopReason
		in.SawText = observed.SawText
		in.MessageID = observed.ID
	}

	id := snap.Identity
	cli := snap.CLI
	// The final wire snapshot is shared by inference, successful/error telemetry.

	s.xiuEnsureTelemetryWorker()

	s.xiuBackground(func(parent context.Context) {
		defer func() {
			if r := recover(); r != nil {
				slog.Warn("xiu.telemetry.enqueue_panic", "recover", r)
			}
		}()
		ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 3*time.Second)
		defer cancel()
		// device_id = 按号指纹 ClientID（与 metadata.user_id 的 device_id 同源）；Redis 缓存，便宜。
		// DeviceID is the immutable value that actually went upstream.
		// Tool completion belongs to the preceding execution, independently of
		// this API outcome. Its atomic dedup also covers failures followed by retries.
		xiuEnqueueCompletedTools(ctx, rdb, toolUses, in, id, cli)
		events := s.xiuPromptActivityEvents(ctx, account, in, id, cli)
		events = append(events, s.xiuFilterSimulatedTurnEvents(ctx, in, xiuBuildRequestEvents(in, id, cli))...)
		payloads := make([][]byte, 0, len(events))
		for _, ev := range events {
			if b, err := json.Marshal(ev); err == nil {
				payloads = append(payloads, b)
			}
		}
		if err := xiuTelEnqueue(ctx, rdb, account.ID, session, payloads...); err != nil {
			slog.Warn("xiu.telemetry.enqueue_failed", "account_id", account.ID, "error", err)
		}
	})
}

// xiuQuerySourceFromContext 由身份头阶段存下的 xiuRequestClass 还原 querySource；缺失按主线。
func xiuQuerySourceFromContext(c *gin.Context) string {
	class := xiuClassMain
	if c != nil {
		if v, ok := c.Get(xiuRequestClassKey); ok {
			class, _ = v.(xiuRequestClass)
		}
	}
	if c != nil && c.Request != nil && (class == xiuClassSubagent || class == xiuClassWorkflow) {
		// Invert only the cases proven by CC's Ejs(source, agentContext).
		// A teammate header or missing type does not identify an exact source.
		switch agentType := xiuContextValue(getHeaderRaw(c.Request.Header, "x-claude-code-agent-type")); agentType {
		case "", "teammate":
		case "custom":
			return "agent:custom"
		default:
			return "agent:builtin:" + agentType
		}
	}
	return xiuQuerySource(class)
}

func xiuQuerySource(class xiuRequestClass) string {
	switch class {
	case xiuClassAuxOther:
		return "unknown"
	case xiuClassAuxProbe:
		return "quota_check"
	case xiuClassAuxTitle:
		return "generate_session_title"
	case xiuClassAuxFork:
		return "prompt_suggestion"
	case xiuClassCompaction:
		return "compact"
	case xiuClassSubagent, xiuClassWorkflow, xiuClassSideReply:
		return "unknown" // class alone does not identify the exact querySource
	default:
		return "repl_main_thread"
	}
}

// xiuDeviceIDFor 取该号的 device_id（= 指纹 ClientID，与 metadata.user_id 的 device_id 同源）。
// 启动链的 GrowthBook body 与遥测事件都要它，两处必须是同一个值。
func (s *GatewayService) xiuDeviceIDFor(ctx context.Context, account *Account) string {
	if s.identityService == nil || account == nil {
		return ""
	}
	fp, err := s.identityService.GetOrCreateFingerprint(ctx, account.ID, nil)
	if err != nil || fp == nil {
		return ""
	}
	return fp.ClientID
}
