package service

// 为什么：后台 worker 把各 (账号,session) 队列攒批发往 api.anthropic.com/api/event_logging/v2/batch。
// 铁律：遥测失败绝不影响网关主路径（独立 goroutine、内部 recover、不触发任何 failover/冷却）；
// 出站必须走账号自己的代理（推理走代理、遥测走 VPS 直连是致命矛盾）。send 抽成接口便于单测。
//
// 失败容错（401 刷 token、403 按号暂停、5xx 退避到上限丢批）见 xiu_telemetry_resilience.go。
// ⚠️ 诚实边界：真实出站 HTTP 这里无法在 CI 验证。

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	"github.com/redis/go-redis/v9"
	"github.com/tidwall/gjson"
)

const (
	xiuTelFlushInterval = time.Second // Scan independently due session batches.
	// 30s：遥测经账号 socks5h 代理跨境 POST 到 event_logging，10s 对代理握手+往返偏紧，
	// 线上观测到大量 context deadline exceeded（非拒绝、是超时）。放宽后仍有 5 次退避上限兜底。
	xiuTelSendTimeout   = 30 * time.Second
	xiuTelBatchEndpoint = "https://api.anthropic.com/api/event_logging/v2/batch"
)

// xiuTelemetrySender 发送一批事件 JSON（已是最终 envelope）。实现负责出站 HTTP。
type xiuTelemetrySender interface {
	Send(ctx context.Context, account *Account, batch []byte) (xiuTelemetryReceipt, error)
}

type xiuTelemetryReceipt struct {
	Accepted int
	Known    bool // accepted_count was explicitly reported, rather than assumed
}

// Runtime state belongs to this service instance, never a process-global once.
type xiuTelemetryRuntime struct {
	mu      sync.Mutex
	cancel  context.CancelFunc
	ctx     context.Context
	done    chan struct{}
	wg      sync.WaitGroup
	slots   chan struct{}
	stopped bool
}

func (s *GatewayService) xiuEnsureTelemetryWorker() {
	rt := &s.xiuTelemetryRuntime
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.stopped || rt.cancel != nil || s.xiuRedis() == nil {
		return
	}
	rt.ctx, rt.cancel = context.WithCancel(context.Background())
	rt.slots = make(chan struct{}, 64)
	rt.done = make(chan struct{})
	rt.wg.Add(1)
	go func() { defer rt.wg.Done(); s.xiuTelemetryLoop(rt.ctx, &xiuHTTPTelemetrySender{s: s}) }()
}

// Admission and WaitGroup.Add share the shutdown mutex. No tasks can start after
// shutdown begins; queued Redis batches remain recoverable by the next process.
func (s *GatewayService) xiuBackground(fn func(context.Context)) bool {
	s.xiuEnsureTelemetryWorker()
	rt := &s.xiuTelemetryRuntime
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.stopped || rt.cancel == nil {
		return false
	}
	select {
	case rt.slots <- struct{}{}:
	default:
		slog.Warn("xiu.background.capacity_reached")
		return false
	}
	rt.wg.Add(1)
	go func() {
		defer rt.wg.Done()
		defer func() {
			<-rt.slots
			if recover() != nil {
				slog.Warn("xiu.background.panic")
			}
		}()
		fn(rt.ctx)
	}()
	return true
}

func (s *GatewayService) StopXiuTelemetry(ctx context.Context) error {
	rt := &s.xiuTelemetryRuntime
	rt.mu.Lock()
	if !rt.stopped {
		rt.stopped = true
		if rt.cancel != nil {
			rt.cancel()
		} else {
			rt.done = make(chan struct{})
		}
		go func() { rt.wg.Wait(); close(rt.done) }()
	}
	done := rt.done
	rt.mu.Unlock()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *GatewayService) xiuTelemetryLoop(ctx context.Context, sender xiuTelemetrySender) {
	s.xiuTelemetryFlushAll(ctx, sender) // recover pending batches even without new traffic
	ticker := time.NewTicker(xiuTelFlushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.xiuTelemetryFlushAll(ctx, sender)
		}
	}
}

// xiuTelemetryFlushAll 扫活跃集，逐 (账号,session) 攒批发送。单次 recover，任何一条失败不影响其余。
func (s *GatewayService) xiuTelemetryFlushAll(ctx context.Context, sender xiuTelemetrySender) {
	defer func() {
		if r := recover(); r != nil {
			slog.Warn("xiu.telemetry.flush_panic", "recover", r)
		}
	}()
	rdb := s.xiuRedis()
	if rdb == nil {
		return
	}
	members, err := xiuTelActiveMembers(ctx, rdb)
	if err != nil {
		slog.Warn("xiu.telemetry.active_read_failed", "error", err)
		return
	}
	// Bounded concurrency prevents a slow account from blocking the whole scan.
	jobs := make(chan string)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for m := range jobs {
				func() {
					defer func() {
						if recover() != nil {
							slog.Warn("xiu.telemetry.session_panic")
						}
					}()
					accountID, session, ok := xiuParseActiveMember(m)
					if ok {
						s.xiuTelemetryFlushOneAfter(ctx, sender, rdb, accountID, session, xiuTelBatchDelay)
					}
				}()
			}
		}()
	}
	for _, m := range members {
		select {
		case jobs <- m:
		case <-ctx.Done():
			close(jobs)
			wg.Wait()
			return
		}
	}
	close(jobs)
	wg.Wait()
}

func (s *GatewayService) xiuTelemetryFlushOne(ctx context.Context, sender xiuTelemetrySender, rdb *redis.Client, accountID int64, session string) {
	s.xiuTelemetryFlushOneAfter(ctx, sender, rdb, accountID, session, 0)
}

func (s *GatewayService) xiuTelemetryFlushOneAfter(ctx context.Context, sender xiuTelemetrySender, rdb *redis.Client, accountID int64, session string, delay time.Duration) {
	if s.accountRepo == nil || ctx.Err() != nil {
		return
	}
	if xiuTelBackingOff(ctx, rdb, accountID, session) {
		return
	}
	claimed, err := xiuTelClaimAfter(ctx, rdb, accountID, session, delay)
	items := claimed.Items
	if err != nil || len(items) == 0 {
		return
	}
	// Release only our lease. Pending items survive retries, cancellation and crashes.
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = xiuTelFinish(releaseCtx, rdb, accountID, session, claimed, false)
	}()
	// Recheck after acquiring the lease; another worker may have just set backoff.
	if xiuTelBackingOff(ctx, rdb, accountID, session) {
		return
	}
	// 403 暂停期内攒下的事件直接丢：恢复后补发半小时前的旧事件，时间线比沉默更假。
	if xiuTelPaused(ctx, rdb, accountID) {
		s.xiuTelDropBatch(ctx, rdb, accountID, session, claimed, "paused")
		return
	}
	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil || account == nil {
		return
	}
	if !xiuFeatureEnabled(account, "xiu_telemetry_enabled") || (account.Status != "" && !account.IsActive()) || account.IsCustomBaseURLEnabled() {
		s.xiuTelDropBatch(ctx, rdb, accountID, session, claimed, "disabled")
		return
	}
	// Pending events survive deployment. Strip the old invalid process object
	// and its known-wrong cache token field before any surviving item is sent.
	normalized := 0
	for i, raw := range items {
		if wire, changed := xiuTelemetryNormalizeQueuedEvent(raw); changed {
			items[i] = wire
			normalized++
		}
		if xiuFeatureEnabled(account, "xiu_wire_order_enabled") {
			items[i] = xiuOrderTelemetryEvent(items[i])
		}
	}
	if normalized > 0 {
		slog.Info("xiu.telemetry.legacy_normalized", "account_id", accountID, "count", normalized)
	}
	// A configuration change can leave multiple versions in one queue. Never
	// stamp every event with the currently configured version. Partition by the
	// queued device/version, retaining a single bounded send timeout for the claim.
	groups := xiuTelemetryPartitions(items)
	sendCtx, cancel := context.WithTimeout(ctx, xiuTelSendTimeout)
	defer cancel()
	var sendErr error
	accepted, rejected, unconfirmed := 0, 0, 0
	for _, group := range groups {
		events := make([]json.RawMessage, 0, len(group))
		for _, it := range group {
			events = append(events, json.RawMessage(it))
		}
		batch, marshalErr := json.Marshal(map[string]any{"events": events})
		if marshalErr != nil {
			sendErr = &xiuTelHTTPError{Status: 400}
			break
		}
		var receipt xiuTelemetryReceipt
		receipt, sendErr = sender.Send(sendCtx, account, batch)
		if sendErr != nil {
			break
		}
		if !receipt.Known {
			unconfirmed += len(group)
			continue
		}
		accepted += receipt.Accepted
		rejected += len(group) - receipt.Accepted
		if receipt.Accepted < len(group) {
			// Only a total was returned, so rejected event IDs are unknown.
			// Finish this partition without replaying events already accepted.
			slog.Warn("xiu.telemetry.ingest_partial", "account_id", accountID,
				"count", len(group), "accepted_count", receipt.Accepted, "rejected_count", len(group)-receipt.Accepted)
		}
	}
	switch xiuTelOutcomeOf(sendErr) {
	case xiuTelRetry:
		n, exhausted := xiuTelRecordFailure(ctx, rdb, accountID, session)
		if exhausted {
			s.xiuTelDropBatch(ctx, rdb, accountID, session, claimed, "retry_exhausted")
			return
		}
		slog.Warn("xiu.telemetry.send_failed", "account_id", accountID, "session", session,
			"batch", len(items), "attempt", n, "backoff", xiuTelRetryBackoff(n).String(), "error", sendErr)
		return // 不 ack，退避后重试（at-least-once）
	case xiuTelDrop:
		slog.Warn("xiu.telemetry.send_rejected", "account_id", accountID, "session", session,
			"batch", len(items), "error", sendErr)
		s.xiuTelDropBatch(ctx, rdb, accountID, session, claimed, "rejected")
		return
	}
	xiuTelClearFailure(ctx, rdb, accountID, session)
	if err := xiuTelFinish(ctx, rdb, accountID, session, claimed, true); err != nil {
		slog.Warn("xiu.telemetry.ack_failed", "account_id", accountID, "error", err)
		return
	}
	// Optional secondary sink after primary ACK. Its failure does not replay the
	// primary batch. A verified operator-supplied intake key is required.
	s.xiuFlushDatadog(ctx, account, items)
	slog.Info("xiu.telemetry.flush", "account_id", accountID, "session", session, "count", len(items),
		"accepted_count", accepted, "rejected_count", rejected, "unconfirmed_count", unconfirmed)
}

// xiuHTTPTelemetrySender 真实出站：带 OAuth + x-service-name，经账号代理 POST。
type xiuHTTPTelemetrySender struct{ s *GatewayService }

func (h *xiuHTTPTelemetrySender) Send(ctx context.Context, account *Account, batch []byte) (xiuTelemetryReceipt, error) {
	token, _, err := h.s.GetAccessToken(ctx, account)
	if err != nil {
		return xiuTelemetryReceipt{}, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", xiuTelBatchEndpoint, bytes.NewReader(batch))
	if err != nil {
		return xiuTelemetryReceipt{}, err
	}
	xiuSetHeaderWire(req.Header, "authorization", "Bearer "+token)
	xiuSetHeaderWire(req.Header, "content-type", "application/json")
	xiuSetHeaderWire(req.Header, "x-service-name", "claude-code")
	xiuSetHeaderWire(req.Header, "anthropic-beta", claude.BetaOAuth)
	// 遥测走 axios，UA 是 claude-code/<ver>（无括号后缀），与推理 fetch 的 claude-cli/... 不同（源码 chunk-eha3vdmz.js:9）。
	xiuSetHeaderWire(req.Header, "user-agent", "claude-code/"+xiuTelemetryBatchVersion(batch, h.s.xiuCLIProfileFor(account)))

	// 传 nil 会落回 Go 原生握手：推理是 Bun JA3、遥测却是 Go JA3，同号两条连接指纹自相矛盾。
	// 真 CC 遥测走 axios，用同一套 axios 画像（与 Datadog / 启动链一致）。
	resp, err := h.s.xiuTelDo(ctx, account, req, "event_logging", xiuTLSTelemetryProfile())
	if err != nil {
		return xiuTelemetryReceipt{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return xiuTelemetryReceipt{}, &xiuTelHTTPError{Status: resp.StatusCode}
	}
	const responseLimit = 64 << 10
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, responseLimit+1))
	if readErr != nil || len(body) > responseLimit {
		// HTTP succeeded but ingestion is unconfirmed. Replaying a successful
		// POST on a response read failure can duplicate events.
		return xiuTelemetryReceipt{}, nil
	}
	return xiuTelemetryReceiptFromBody(body, int(gjson.GetBytes(batch, "events.#").Int())), nil
}

func xiuTelemetryReceiptFromBody(body []byte, total int) xiuTelemetryReceipt {
	if !json.Valid(body) {
		return xiuTelemetryReceipt{}
	}
	count := gjson.GetBytes(body, "accepted_count")
	if count.Type != gjson.Number || count.Num < 0 || math.Trunc(count.Num) != count.Num {
		return xiuTelemetryReceipt{}
	}
	accepted := total
	if count.Num < float64(total) {
		accepted = int(count.Num)
	}
	return xiuTelemetryReceipt{Accepted: accepted, Known: true}
}

// xiuTelDropBatch 丢掉队头这一批并清退避状态。丢批也必须留痕：对账出现空洞时要能查到是哪批、为什么。
func (s *GatewayService) xiuTelDropBatch(ctx context.Context, rdb *redis.Client, accountID int64, session string, claimed xiuTelBatch, reason string) {
	xiuTelClearFailure(ctx, rdb, accountID, session)
	if err := xiuTelFinish(ctx, rdb, accountID, session, claimed, true); err != nil {
		slog.Warn("xiu.telemetry.drop_failed", "account_id", accountID, "session", session, "error", err)
		return
	}
	slog.Warn("xiu.telemetry.batch_dropped", "account_id", accountID, "session", session, "count", len(claimed.Items), "reason", reason)
}

// xiuFlushDatadog 从本批 event_logging 事件里挑出白名单的，转成 Datadog 日志行发出去。
// 复用同一批原始事件而不是另存一份：两路上报的字段必须出自同一次观测。
func (s *GatewayService) xiuFlushDatadog(ctx context.Context, account *Account, items []string) {
	lines := make([]map[string]any, 0, len(items))
	for _, raw := range items {
		data := gjson.Get(raw, "event_data")
		name := data.Get("event_name").String()
		if _, ok := xiuDatadogWhitelist[name]; !ok {
			continue
		}
		model := data.Get("model").String()
		if !strings.Contains(strings.ToLower(model), "claude") {
			continue
		}
		line := xiuBuildDatadogLineFromEvent(name, data)
		if _, known := xiuLookupModelPrice(model); !known {
			line["model"] = "other"
			line["ddtags"] = xiuDatadogTagsFrom(name, line)
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return
	}
	sendCtx, cancel := context.WithTimeout(ctx, xiuTelSendTimeout)
	defer cancel()
	s.xiuSendDatadog(sendCtx, account, lines)
}

// Use the queued observation's version, not a possibly changed account profile.
func xiuTelemetryBatchVersion(batch []byte, fallback XiuCLIProfile) string {
	if v := gjson.GetBytes(batch, "events.0.event_data.env.version").String(); v != "" {
		if _, ok := xiuParseVersionTuple(v); ok {
			return v
		}
	}
	return xiuMimicCLIVersion(fallback)
}

func xiuTelemetryPartitions(items []string) [][]string {
	indexes := map[string]int{}
	groups := [][]string{}
	for _, raw := range items {
		version := gjson.Get(raw, "event_data.env.version").String()
		device := gjson.Get(raw, "event_data.device_id").String()
		key := version + "|" + device
		i, ok := indexes[key]
		// A pending claim can survive an upgrade from a larger batch limit.
		// Bound every outgoing partition, including those recovered claims.
		if !ok || len(groups[i]) >= xiuTelBatchMax {
			i = len(groups)
			indexes[key] = i
			groups = append(groups, nil)
		}
		groups[i] = append(groups[i], raw)
	}
	return groups
}
