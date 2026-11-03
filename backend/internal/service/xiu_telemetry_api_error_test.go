package service

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

// errorType 按源码 Xue() 的判定顺序。
func TestXiuAPIErrorClassify(t *testing.T) {
	cases := []struct {
		status int
		body   string
		want   string
	}{
		{429, `{"error":{"type":"rate_limit_error"}}`, "rate_limit"},
		{429, `{"error":{"type":"overloaded_error"}}`, "rate_limit"}, // 429 先于 overloaded 判定
		{529, ``, "server_overload"},
		{503, `{"error":{"type":"overloaded_error"}}`, "server_overload"},
		{400, `{"error":{"type":"invalid_request_error","message":"prompt is too long: 210000 tokens > 200000 maximum"}}`, "prompt_too_long"},
		{401, ``, "auth_error"},
		{403, `{"error":{"type":"permission_error"}}`, "auth_error"},
		{404, `{"error":{"type":"not_found_error","message":"model: claude-x"}}`, "model_not_found"},
		{404, `{"error":{"type":"not_found_error","message":"no route"}}`, "client_error"},
		{500, ``, "server_error"},
		{400, `{"error":{"type":"invalid_request_error","message":"bad"}}`, "client_error"},
		{0, `{"type":"error","error":{"type":"api_error"}}`, "in_band_api_error"},
		{0, `{"type":"error","error":{"type":"overloaded_error"}}`, "server_overload"},
		{0, `{"type":"error","error":{"type":"Bad-Type"}}`, "unknown"}, // 不合 LJe 正则
		{0, ``, "unknown"},
		{302, ``, "unknown"},
	}
	for _, tc := range cases {
		if got := xiuClassifyAPIError(tc.status, []byte(tc.body)); got != tc.want {
			t.Errorf("status=%d body=%s → %s，期望 %s", tc.status, tc.body, got, tc.want)
		}
	}
}

func TestXiuAPIErrorFactOf(t *testing.T) {
	failover := &UpstreamFailoverError{StatusCode: 529, ResponseBody: []byte(`{"type":"error","error":{"type":"overloaded_error"}}`)}
	cases := []struct {
		name   string
		resp   *http.Response
		err    error
		ok     bool
		status int
		typ    string
	}{
		{"成功不发", &http.Response{StatusCode: 200}, nil, false, 0, ""},
		{"传输层错误不发", nil, errors.New("dial"), false, 0, ""},
		{"200 普通错误（客户端断开）不发", &http.Response{StatusCode: 200}, errors.New("client gone"), false, 0, ""},
		{"HTTP 失败", &http.Response{StatusCode: 500}, errors.New("upstream"), true, 500, "server_error"},
		{"HTTP failover 带体", &http.Response{StatusCode: 503}, &UpstreamFailoverError{StatusCode: 503, ResponseBody: []byte(`{"error":{"type":"overloaded_error"}}`)}, true, 503, "server_overload"},
		{"流内 error", &http.Response{StatusCode: 200}, failover, true, 0, "server_overload"},
		{"包装过的流内 error", &http.Response{StatusCode: 200}, errors.Join(errors.New("wrap"), &UpstreamFailoverError{ResponseBody: []byte(`{"error":{"type":"api_error"}}`)}), true, 0, "in_band_api_error"},
	}
	for _, tc := range cases {
		fact, ok := xiuAPIErrorFactOf(tc.resp, tc.err)
		if ok != tc.ok || fact.Status != tc.status || fact.ErrorType != tc.typ {
			t.Errorf("%s：ok=%v %+v", tc.name, ok, fact)
		}
	}
}

func TestXiuAPIErrorEventShape(t *testing.T) {
	in := xiuTestInput()
	in.SuccessAtMs = 5000
	fact := xiuAPIErrorFact{Status: 429, ErrorType: "rate_limit", Attempt: 3, AttemptAtMs: 4000, FirstAtMs: 1000}
	ev := xiuBuildAPIErrorEvent(in, fact, XiuIdentityProfile{Platform: "linux"}, xiuDefaultCLIProfile())
	data := ev["event_data"].(map[string]any)
	if data["event_name"] != "tengu_api_error" {
		t.Fatalf("event_name 错：%v", data["event_name"])
	}
	meta, _ := xiuDecodeAdditionalMetadata(data)
	want := map[string]any{
		"error": "API error: type=rate_limit status=429", "status": "429", "errorType": "rate_limit",
		"attempt": float64(3), "durationMs": float64(1000), "durationMsIncludingRetries": float64(4000),
		"provider": "firstParty", "requestId": "req_abc", "clientRequestId": "cli_xyz",
		"didFallBackToNonStreaming": false,
		"querySource":               "repl_main_thread", "model": "claude-sonnet-5-5", "cc_prompt_id": "p-1",
	}
	for k, v := range want {
		if meta[k] != v {
			t.Errorf("%s = %v，期望 %v", k, meta[k], v)
		}
	}
	// 源码里拿不到的不发。
	for _, k := range []string{"messageCount", "messageTokens", "user_message_uuid", "dispatch", "costUSD"} {
		if _, ok := meta[k]; ok {
			t.Errorf("不该带 %s", k)
		}
	}

	// in-band：status 字段整个不存在，error 串里记 none；空 id 不带。
	in.RequestID, in.ClientReqID, in.PromptID = "", "", ""
	ev = xiuBuildAPIErrorEvent(in, xiuAPIErrorFact{ErrorType: "in_band_api_error", Attempt: 1, AttemptAtMs: 6000, FirstAtMs: 6000},
		XiuIdentityProfile{}, xiuDefaultCLIProfile())
	meta, _ = xiuDecodeAdditionalMetadata(ev["event_data"].(map[string]any))
	if meta["error"] != "API error: type=in_band_api_error status=none" || meta["durationMs"] != float64(0) {
		t.Errorf("in-band 字段错：%v", meta)
	}
	for _, k := range []string{"status", "requestId", "clientRequestId", "cc_prompt_id"} {
		if _, ok := meta[k]; ok {
			t.Errorf("in-band / 空值不该带 %s", k)
		}
	}
}

// attempt：同号累加、保留首次时刻；换号重开。
func TestXiuAPIErrorAttemptTracking(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	if _, ok := xiuAttemptFromContext(c); ok {
		t.Fatal("初始不该有计数")
	}
	xiuTrackAttempt(c, 1, 100)
	xiuTrackAttempt(c, 1, 200)
	xiuTrackAttempt(c, 1, 300)
	if got, _ := xiuAttemptFromContext(c); got != (xiuAttemptTrack{AccountID: 1, Count: 3, FirstAtMs: 100, LastAtMs: 300}) {
		t.Errorf("同号应累加：%+v", got)
	}
	xiuTrackAttempt(c, 2, 400)
	if got, _ := xiuAttemptFromContext(c); got != (xiuAttemptTrack{AccountID: 2, Count: 1, FirstAtMs: 400, LastAtMs: 400}) {
		t.Errorf("换号应重开：%+v", got)
	}
	c.Set(xiuAttemptCtxKey, "坏值")
	if _, ok := xiuAttemptFromContext(c); ok {
		t.Error("类型不对应视为没有")
	}
	xiuTrackAttempt(nil, 1, 1) // 不 panic
	if _, ok := xiuAttemptFromContext(nil); ok {
		t.Error("nil ctx 没有计数")
	}
}

// 捕获点的提前返回：不是失败 / 非 mimic / 没有 Redis 都静默，且绝不 panic。
func TestXiuAPIErrorCaptureNoops(t *testing.T) {
	svc := &GatewayService{}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	oauth := &Account{ID: 5, Platform: PlatformAnthropic, Type: AccountTypeOAuth}
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	req.Header.Set("X-Claude-Code-Session-Id", "s")
	failed := &http.Response{StatusCode: 500, Request: req, Header: http.Header{}}
	start := time.Now()

	svc.xiuTelemetryCaptureError(c, oauth, &http.Response{StatusCode: 200}, nil, start, "m") // 成功
	svc.xiuTelemetryCaptureError(c, nil, failed, errors.New("x"), start, "m")                // 无账号
	svc.xiuTelemetryCaptureError(c, &Account{ID: 6, Platform: PlatformAnthropic, Type: AccountTypeAPIKey}, failed, errors.New("x"), start, "m")
	svc.xiuTelemetryCaptureError(c, oauth, &http.Response{StatusCode: 500}, errors.New("x"), start, "m") // 没有 Request
	svc.xiuTelemetryCaptureError(c, oauth, failed, errors.New("x"), start, "m")                          // 没有 Redis
}

func TestXiuAPIErrorNonNegative(t *testing.T) {
	if xiuNonNegative(-5) != 0 || xiuNonNegative(7) != 7 {
		t.Error("xiuNonNegative 错")
	}
}
