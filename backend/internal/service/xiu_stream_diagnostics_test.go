package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"
)

func TestXiuClassifyStreamTerminal(t *testing.T) {
	cases := []struct {
		name           string
		sawMessageStop bool
		res            *streamingResult
		err            error
		want           xiuStreamTerminalState
	}{
		{"正常收尾", true, &streamingResult{}, nil, xiuStreamTerminalMessageStop},
		{"无 message_stop 无错误即不完整", false, &streamingResult{}, nil, xiuStreamTerminalIncomplete},
		{"上游读错误", false, &streamingResult{}, errors.New("stream read error: boom"), xiuStreamTerminalUpstreamError},
		{"超时字样归 timeout", false, &streamingResult{}, errors.New("stream data interval timeout"), xiuStreamTerminalTimeout},
		{"deadline 归 timeout", false, &streamingResult{}, fmt.Errorf("wrap: %w", context.DeadlineExceeded), xiuStreamTerminalTimeout},
		{"客户端断开置顶于上游错误", false, &streamingResult{clientDisconnect: true}, errors.New("stream read error"), xiuStreamTerminalClientDisconnect},
		{"客户端断开置顶于超时", false, &streamingResult{clientDisconnect: true}, errors.New("timeout"), xiuStreamTerminalClientDisconnect},
		{"res 为 nil 的错误", false, nil, errors.New("boom"), xiuStreamTerminalUpstreamError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := xiuClassifyStreamTerminal(tc.sawMessageStop, tc.res, tc.err); got != tc.want {
				t.Fatalf("want %q got %q", tc.want, got)
			}
		})
	}
}

func TestXiuStreamDiagnosticsObserveAccumulates(t *testing.T) {
	d := newXiuStreamDiagnostics(&Account{ID: 7}, "claude-x", time.Now())
	d.observeUpstreamEvent("message_start", "12345") // 5 字节
	d.observeUpstreamEvent("message_stop", "ok")     // 2 字节 + 标记
	d.observeClientChunk(10)
	d.observeClientChunk(5)

	if d.bytesFromUpstream != 7 {
		t.Fatalf("bytesFromUpstream want 7 got %d", d.bytesFromUpstream)
	}
	if d.bytesToClient != 15 {
		t.Fatalf("bytesToClient want 15 got %d", d.bytesToClient)
	}
	if !d.sawMessageStop {
		t.Fatal("sawMessageStop should be true")
	}
	if !d.hasLastChunk {
		t.Fatal("hasLastChunk should be true after a client chunk")
	}
}

func TestXiuStreamDiagnosticsNilSafe(t *testing.T) {
	var d *xiuStreamDiagnostics
	// 不应 panic
	d.observeUpstreamEvent("message_stop", "x")
	d.observeClientChunk(1)
	d.emit(nil, nil)
}

func TestXiuStreamDiagnosticsEmitFields(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	defer slog.SetDefault(prev)

	d := newXiuStreamDiagnostics(&Account{ID: 42}, "claude-y", time.Now().Add(-50*time.Millisecond))
	d.observeUpstreamEvent("message_stop", "data")
	d.observeClientChunk(12)
	ftm := 11
	d.emit(&streamingResult{firstTokenMs: &ftm}, nil)

	var rec map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatalf("log not json: %v (%s)", err, buf.String())
	}
	if rec["msg"] != "xiu.stream_diagnostics" {
		t.Fatalf("msg = %v", rec["msg"])
	}
	if rec["terminal_state"] != string(xiuStreamTerminalMessageStop) {
		t.Fatalf("terminal_state = %v", rec["terminal_state"])
	}
	if rec["saw_message_stop"] != true {
		t.Fatalf("saw_message_stop = %v", rec["saw_message_stop"])
	}
	if rec["first_chunk_ms"].(float64) != 11 {
		t.Fatalf("first_chunk_ms = %v", rec["first_chunk_ms"])
	}
	if _, ok := rec["last_chunk_ms"]; !ok {
		t.Fatal("last_chunk_ms missing")
	}
}
