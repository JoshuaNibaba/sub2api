package service

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// 为什么：对标 ccmax stream_diagnostics。流式转发只有「成功 / 失败 + usage」两态，
// 看不出一条流是正常 message_stop 收尾，还是中途被上游掐断 / 客户端跑路 / 超时。
// 按号聚合这些终态，才能把「某个号专出半截流」从噪声里分出来。
// 纯观测：不改转发行为，只在收尾处汇总转发循环里现成拿得到的量，结构化落一条日志。

// xiuStreamTerminalState 枚举一条流的收尾形态。显式穷举，禁用 bool 组合出隐形态。
type xiuStreamTerminalState string

const (
	xiuStreamTerminalMessageStop      xiuStreamTerminalState = "message_stop"
	xiuStreamTerminalUpstreamError    xiuStreamTerminalState = "upstream_error"
	xiuStreamTerminalClientDisconnect xiuStreamTerminalState = "client_disconnect"
	xiuStreamTerminalTimeout          xiuStreamTerminalState = "timeout"
	xiuStreamTerminalIncomplete       xiuStreamTerminalState = "incomplete"
)

// xiuStreamDiagnostics 在一条流的生命周期内累积可观测量。
// 字段只收转发循环里现成拿得到的；raw event 行字节、上游连接级指标等拿不到的不硬凑。
type xiuStreamDiagnostics struct {
	accountID         int64
	model             string
	startTime         time.Time
	bytesFromUpstream int  // 上游 SSE data 行累计字节（不含 event: / 空行等协议噪声）
	bytesToClient     int  // 实际 flush 给客户端的语义块字节（不含 keepalive ping）
	lastChunkMs       int  // 最后一次向客户端写出语义块的相对毫秒
	hasLastChunk      bool // 是否写出过语义块；区分 lastChunkMs 的「0 毫秒」与「从未写出」
	sawDone           bool
	sawMessageStop    bool
	timeoutObserved   bool
}

func newXiuStreamDiagnostics(account *Account, model string, startTime time.Time) *xiuStreamDiagnostics {
	d := &xiuStreamDiagnostics{model: model, startTime: startTime}
	if account != nil {
		d.accountID = account.ID
	}
	return d
}

// observeUpstreamEvent 记上游侧：累计 data 字节、标记是否见到 message_stop。
func (d *xiuStreamDiagnostics) observeUpstreamEvent(eventType, dataLine string) {
	if d == nil {
		return
	}
	d.bytesFromUpstream += len(dataLine)
	if eventType == "message_stop" {
		d.sawMessageStop = true
	}
}

// observeClientChunk 记下游侧：成功 flush 一个语义块后的字节与相对时刻。
func (d *xiuStreamDiagnostics) observeClientChunk(n int) {
	if d == nil {
		return
	}
	d.bytesToClient += n
	d.lastChunkMs = int(time.Since(d.startTime).Milliseconds())
	d.hasLastChunk = true
}

// xiuClassifyStreamTerminal 是纯函数：(收尾信号) → 终态枚举。
// 优先级：客户端断开 > 超时 > 上游错误 > 正常收尾 > 不完整。
// 客户端断开置顶，因为断开常连带上游读错误 / 超时，但根因是下游先走。
func xiuClassifyStreamTerminal(sawMessageStop bool, res *streamingResult, err error) xiuStreamTerminalState {
	if res != nil && res.clientDisconnect {
		return xiuStreamTerminalClientDisconnect
	}
	if err != nil && strings.Contains(err.Error(), "missing terminal event") {
		return xiuStreamTerminalIncomplete
	}
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "timeout") {
			return xiuStreamTerminalTimeout
		}
		return xiuStreamTerminalUpstreamError
	}
	if sawMessageStop {
		return xiuStreamTerminalMessageStop
	}
	return xiuStreamTerminalIncomplete
}

// emit 在流收尾处落一条结构化日志。who=account/model，what=terminal_state，when=耗时，result=字节/收尾信号。
func (d *xiuStreamDiagnostics) emit(res *streamingResult, err error) {
	if d == nil {
		return
	}
	if d.timeoutObserved {
		err = context.DeadlineExceeded
	}
	state := xiuClassifyStreamTerminal(d.sawMessageStop || d.sawDone, res, err)
	fields := []any{
		"account_id", d.accountID,
		"model", d.model,
		"terminal_state", string(state),
		"saw_message_stop", d.sawMessageStop,
		"saw_done", d.sawDone,
		"bytes_from_upstream", d.bytesFromUpstream,
		"bytes_to_client", d.bytesToClient,
		"duration_ms", int(time.Since(d.startTime).Milliseconds()),
	}
	if res != nil {
		fields = append(fields, "client_disconnect", res.clientDisconnect)
		if res.firstTokenMs != nil {
			fields = append(fields, "first_chunk_ms", *res.firstTokenMs)
		}
	}
	if d.hasLastChunk {
		fields = append(fields, "last_chunk_ms", d.lastChunkMs)
	}
	slog.Info("xiu.stream_diagnostics", fields...)
}

// Forward a bounded, sanitized message after output; no upstream body or headers
// are included in diagnostics. A partial stream is never retried by the gateway.
func writeAnthropicStreamError(c *gin.Context, body []byte) {
	typ := gjson.GetBytes(body, "error.type").String()
	if !xiuInBandTypePattern.MatchString(typ) {
		typ = "api_error"
	}
	message := sanitizeUpstreamErrorMessage(gjson.GetBytes(body, "error.message").String())
	if len(message) > 1024 {
		message = message[:1024]
	}
	payload, _ := json.Marshal(map[string]any{"type": "error", "error": map[string]string{"type": typ, "message": message}})
	_, _ = c.Writer.Write(append(append([]byte("event: error\ndata: "), payload...), []byte("\n\n")...))
	if f, ok := c.Writer.(http.Flusher); ok {
		f.Flush()
	}
}
