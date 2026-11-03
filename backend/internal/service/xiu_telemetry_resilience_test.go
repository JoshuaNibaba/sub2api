package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

// ---- 假件 ----

type xiuSeenReq struct {
	method, path, auth, ua string
	body                   []byte
	headers                http.Header
}

// xiuFakeTelUpstream 记下每个出站请求；status 决定第 n 个请求（从 0 数）回什么码，nil 恒 200。
type xiuFakeTelUpstream struct {
	HTTPUpstream
	mu     sync.Mutex
	reqs   []xiuSeenReq
	status func(r xiuSeenReq, n int) int
	body   func(r xiuSeenReq, n int) string
}

func (f *xiuFakeTelUpstream) DoWithTLS(req *http.Request, _ string, _ int64, _ int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	seen := xiuSeenReq{
		method: req.Method, path: req.URL.Path,
		auth: getHeaderRaw(req.Header, "authorization"), ua: getHeaderRaw(req.Header, "user-agent"),
		headers: req.Header.Clone(),
	}
	if req.Body != nil {
		seen.body, _ = io.ReadAll(req.Body)
	}
	f.mu.Lock()
	n := len(f.reqs)
	f.reqs = append(f.reqs, seen)
	f.mu.Unlock()
	status := http.StatusOK
	if f.status != nil {
		status = f.status(seen, n)
	}
	body := "{}"
	if f.body != nil {
		body = f.body(seen, n)
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
}

func (f *xiuFakeTelUpstream) seen() []xiuSeenReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]xiuSeenReq(nil), f.reqs...)
}

// xiuFakeTelRepo 是最小账号仓：GetByID 返回快照，UpdateCredentials 落到内存（强刷路径会写）。
type xiuFakeTelRepo struct {
	AccountRepository
	mu      sync.Mutex
	account Account
	updates int
}

func (r *xiuFakeTelRepo) GetByID(_ context.Context, _ int64) (*Account, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	a := r.account
	a.Credentials = shallowCopyMap(r.account.Credentials)
	return &a, nil
}

func (r *xiuFakeTelRepo) UpdateCredentials(_ context.Context, _ int64, creds map[string]any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.account.Credentials = shallowCopyMap(creds)
	r.updates++
	return nil
}

// xiuFakeRefresher 只在「强刷窗口」下才认为需要刷新：普通取 token 的 3 分钟窗口不触发，
// 这样能区分「遥测 401 主动强刷」与「常规到期刷新」。
type xiuFakeRefresher struct{ calls int }

func (f *xiuFakeRefresher) CanRefresh(*Account) bool { return true }
func (f *xiuFakeRefresher) NeedsRefresh(_ *Account, window time.Duration) bool {
	return window > 24*time.Hour
}
func (f *xiuFakeRefresher) Refresh(_ context.Context, a *Account) (map[string]any, error) {
	f.calls++
	creds := shallowCopyMap(a.Credentials)
	creds["access_token"] = "tok-forced"
	return creds, nil
}
func (f *xiuFakeRefresher) CacheKey(a *Account) string { return ClaudeTokenCacheKey(a) }

// xiuFakeTelSender 是 FlushOne 用的假 sender：按预设返回错误并计数。
type xiuFakeTelSender struct {
	err   error
	calls int
}

func (f *xiuFakeTelSender) Send(context.Context, *Account, []byte) (xiuTelemetryReceipt, error) {
	f.calls++
	return xiuTelemetryReceipt{}, f.err
}

func xiuTelTestAccount(token string) *Account {
	return &Account{ID: 42, Platform: PlatformAnthropic, Type: AccountTypeOAuth, Status: StatusActive,
		Credentials: map[string]any{"access_token": token}}
}

func xiuTelTestRedis(t *testing.T) (*miniredis.Miniredis, *redis.Client) {
	mr := miniredis.RunT(t)
	return mr, redis.NewClient(&redis.Options{Addr: mr.Addr()})
}

// ---- 纯函数 ----

func TestXiuTelOutcomeOf(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want xiuTelOutcome
	}{
		{"成功", nil, xiuTelSent},
		{"网络错误可重试", errors.New("dial tcp: timeout"), xiuTelRetry},
		{"429 可重试", &xiuTelHTTPError{Status: 429}, xiuTelRetry},
		{"500 可重试", &xiuTelHTTPError{Status: 500}, xiuTelRetry},
		{"503 可重试", &xiuTelHTTPError{Status: 503}, xiuTelRetry},
		{"400 丢", &xiuTelHTTPError{Status: 400}, xiuTelDrop},
		{"401 刷后仍失败丢", &xiuTelHTTPError{Status: 401}, xiuTelDrop},
		{"403 丢（已暂停）", &xiuTelHTTPError{Status: 403}, xiuTelDrop},
		{"413 丢", &xiuTelHTTPError{Status: 413}, xiuTelDrop},
	}
	for _, c := range cases {
		require.Equal(t, c.want, xiuTelOutcomeOf(c.err), c.name)
	}
}

func TestXiuTelRetryBackoff(t *testing.T) {
	want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 5 * time.Minute, 5 * time.Minute}
	for i, w := range want {
		require.Equal(t, w, xiuTelRetryBackoff(int64(i+1)), "第 %d 次", i+1)
	}
	require.Equal(t, xiuTelRetryCap, xiuTelRetryBackoff(100), "封顶")
}

// ---- xiuTelDo：403 暂停 / 401 刷新 ----

func newXiuTelReq(t *testing.T, method, url, auth string, body []byte) *http.Request {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, url, rd)
	require.NoError(t, err)
	if auth != "" {
		setHeaderRaw(req.Header, "authorization", auth)
	}
	return req
}

func TestXiuTelPauseOnlyForAuthenticatedRequests(t *testing.T) {
	_, rdb := xiuTelTestRedis(t)
	up := &xiuFakeTelUpstream{status: func(xiuSeenReq, int) int { return http.StatusForbidden }}
	svc := &GatewayService{cache: &xiuFakeGatewayCache{rdb: rdb}, httpUpstream: up}
	acct := xiuTelTestAccount("tok")
	ctx := context.Background()

	// 不带认证的 mcp-registry 被 403：与号无关，不连坐。
	resp, err := svc.xiuTelDo(ctx, acct, newXiuTelReq(t, "GET", xiuAnthropicAPIBase+"/mcp-registry/v0/servers", "", nil), "/mcp-registry", nil)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.False(t, xiuTelPaused(ctx, rdb, acct.ID))

	// 带认证的被 403：按号暂停，TTL 30 分钟。
	resp, err = svc.xiuTelDo(ctx, acct, newXiuTelReq(t, "POST", xiuTelBatchEndpoint, "Bearer tok", []byte(`{}`)), "event_logging", nil)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.True(t, xiuTelPaused(ctx, rdb, acct.ID))
	ttl := rdb.TTL(ctx, xiuTelPauseKey(acct.ID)).Val()
	require.InDelta(t, xiuTelPauseTTL.Seconds(), ttl.Seconds(), 2)
}

// 别的路径已经刷过 token（DB 里已换）：直接用新 token 重发，不再强刷。
func TestXiuTelResilience401UsesAlreadyRotatedToken(t *testing.T) {
	repo := &xiuFakeTelRepo{account: *xiuTelTestAccount("tok-db-new")}
	up := &xiuFakeTelUpstream{status: func(_ xiuSeenReq, n int) int {
		if n == 0 {
			return http.StatusUnauthorized
		}
		return http.StatusOK
	}}
	svc := &GatewayService{httpUpstream: up, accountRepo: repo, claudeTokenProvider: &ClaudeTokenProvider{}}

	payload := []byte(`{"events":[1]}`)
	resp, err := svc.xiuTelDo(context.Background(), xiuTelTestAccount("tok-old"),
		newXiuTelReq(t, "POST", "https://api.anthropic.com/api/claude_code/settings", "Bearer tok-old", payload), "settings", nil)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	reqs := up.seen()
	require.Len(t, reqs, 2)
	require.Equal(t, "Bearer tok-old", reqs[0].auth)
	require.Equal(t, "Bearer tok-db-new", reqs[1].auth)
	require.Equal(t, payload, reqs[1].body, "重发必须带同一份 body")
	require.Zero(t, repo.updates, "DB 已换就不该再轮换 refresh_token")
}

// DB 里还是那枚失效 token：走上游刷新链路强刷一次，再用新 token 重发。
func TestXiuTelResilience401ForcesRefresh(t *testing.T) {
	repo := &xiuFakeTelRepo{account: *xiuTelTestAccount("tok-old")}
	refresher := &xiuFakeRefresher{}
	provider := &ClaudeTokenProvider{}
	provider.SetRefreshAPI(NewOAuthRefreshAPI(repo, nil), refresher)
	up := &xiuFakeTelUpstream{status: func(_ xiuSeenReq, n int) int {
		if n == 0 {
			return http.StatusUnauthorized
		}
		return http.StatusOK
	}}
	svc := &GatewayService{httpUpstream: up, accountRepo: repo, claudeTokenProvider: provider}

	resp, err := svc.xiuTelDo(context.Background(), xiuTelTestAccount("tok-old"),
		newXiuTelReq(t, "POST", "https://api.anthropic.com/api/claude_code/settings", "Bearer tok-old", []byte(`{}`)), "settings", nil)
	require.NoError(t, err)
	_ = resp.Body.Close()

	require.Equal(t, 1, refresher.calls)
	require.Equal(t, 1, repo.updates, "新凭据要落库")
	reqs := up.seen()
	require.Len(t, reqs, 2)
	require.Equal(t, "Bearer tok-forced", reqs[1].auth)
}

// 刷不出新 token（没有刷新链路）：不重发，返回 401 交给调用方丢批。
func TestXiuTelResilience401RefreshUnavailable(t *testing.T) {
	up := &xiuFakeTelUpstream{status: func(xiuSeenReq, int) int { return http.StatusUnauthorized }}
	svc := &GatewayService{httpUpstream: up}

	_, err := svc.xiuTelDo(context.Background(), xiuTelTestAccount("tok"),
		newXiuTelReq(t, "POST", "https://api.anthropic.com/api/claude_code/settings", "Bearer tok", []byte(`{}`)), "settings", nil)
	require.Equal(t, xiuTelDrop, xiuTelOutcomeOf(err))
	require.Len(t, up.seen(), 1)
}

func TestXiuEventLogging401AnonymousRecovery(t *testing.T) {
	for _, terminal := range []int{http.StatusOK, http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests} {
		t.Run(http.StatusText(terminal), func(t *testing.T) {
			_, rdb := xiuTelTestRedis(t)
			t.Cleanup(func() { _ = rdb.Close() })
			up := &xiuFakeTelUpstream{status: func(_ xiuSeenReq, n int) int {
				if n == 0 {
					return http.StatusUnauthorized
				}
				return terminal
			}}
			svc := &GatewayService{httpUpstream: up, cache: &xiuFakeGatewayCache{rdb: rdb}}
			payload := []byte(`{"events":[{"event_data":{"device_id":"same-device","session_id":"same-session","auth":{"account_uuid":"same-account"}}}]}`)
			req := newXiuTelReq(t, "POST", xiuTelBatchEndpoint, "Bearer synthetic-token", payload)
			req.Header["Authorization"] = []string{"Bearer synthetic-duplicate-casing"}
			req.Header.Set("x-api-key", "synthetic-key")
			req.Header.Set("anthropic-beta", "oauth-2025-04-20")
			req.Header.Set("User-Agent", "claude-code/2.1.302")
			req.Header.Set("x-service-name", "claude-code")
			resp, err := svc.xiuTelDo(context.Background(), xiuTelTestAccount("synthetic-token"), req, "event_logging", nil)
			require.NoError(t, err, "anonymous retry must not require a token refresher")
			_ = resp.Body.Close()
			require.Equal(t, terminal, resp.StatusCode)
			seen := up.seen()
			require.Len(t, seen, 2, "exactly one recovery attempt")
			require.Equal(t, payload, seen[0].body)
			require.Equal(t, payload, seen[1].body, "all payload identity must be unchanged")
			require.Equal(t, seen[0].ua, seen[1].ua)
			require.Equal(t, "claude-code", getHeaderRaw(seen[1].headers, "x-service-name"))
			for _, name := range []string{"authorization", "x-api-key", "anthropic-beta"} {
				require.Empty(t, getHeaderRaw(seen[1].headers, name), name)
			}
			require.False(t, xiuTelPaused(context.Background(), rdb, 42), "an unauthenticated rejection must not pause account telemetry")
			require.NotEmpty(t, getHeaderRaw(req.Header, "authorization"), "cloning must not mutate original request")
		})
	}
}

func TestXiuEventLoggingUnauthenticated401DoesNotLoop(t *testing.T) {
	up := &xiuFakeTelUpstream{status: func(xiuSeenReq, int) int { return http.StatusUnauthorized }}
	svc := &GatewayService{httpUpstream: up}
	resp, err := svc.xiuTelDo(context.Background(), xiuTelTestAccount("synthetic"), newXiuTelReq(t, "POST", xiuTelBatchEndpoint, "", []byte(`{}`)), "event_logging", nil)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Len(t, up.seen(), 1)
}

// ---- FlushOne：退避 / 丢批 / 暂停 ----

func newXiuFlushFixture(t *testing.T) (*GatewayService, *redis.Client, *miniredis.Miniredis) {
	mr, rdb := xiuTelTestRedis(t)
	repo := &xiuFakeTelRepo{account: *xiuTelTestAccount("tok")}
	svc := &GatewayService{cache: &xiuFakeGatewayCache{rdb: rdb}, accountRepo: repo}
	require.NoError(t, xiuTelEnqueue(context.Background(), rdb, 42, "s", []byte(`{"e":1}`), []byte(`{"e":2}`)))
	return svc, rdb, mr
}

func xiuQueueLen(rdb *redis.Client) int64 {
	return rdb.LLen(context.Background(), xiuTelQueueKey(42, "s")).Val() + rdb.LLen(context.Background(), xiuTelQueueKey(42, "s")+":pending").Val()
}

func TestXiuTelFlushSkipsDuringBackoff(t *testing.T) {
	svc, rdb, _ := newXiuFlushFixture(t)
	sender := &xiuFakeTelSender{err: errors.New("network down")}
	ctx := context.Background()

	svc.xiuTelemetryFlushOne(ctx, sender, rdb, 42, "s")
	require.Equal(t, 1, sender.calls)
	require.EqualValues(t, 2, xiuQueueLen(rdb), "可重试失败不 ack")

	svc.xiuTelemetryFlushOne(ctx, sender, rdb, 42, "s")
	require.Equal(t, 1, sender.calls, "退避窗口内不再发")
}

func TestXiuTelFlushDropsAfterMaxRetries(t *testing.T) {
	svc, rdb, mr := newXiuFlushFixture(t)
	sender := &xiuFakeTelSender{err: &xiuTelHTTPError{Status: 502}}
	ctx := context.Background()

	for i := 1; i < xiuTelRetryMax; i++ {
		svc.xiuTelemetryFlushOne(ctx, sender, rdb, 42, "s")
		require.EqualValues(t, 2, xiuQueueLen(rdb), "第 %d 次失败仍保留", i)
		mr.FastForward(xiuTelRetryCap + time.Second) // 跳过退避窗口
	}
	svc.xiuTelemetryFlushOne(ctx, sender, rdb, 42, "s")
	require.Equal(t, xiuTelRetryMax, sender.calls)
	require.EqualValues(t, 0, xiuQueueLen(rdb), "到上限丢批")
	require.False(t, mr.Exists(xiuTelRetryKey(42, "s")), "丢批后清计数")
}

func TestXiuTelFlushDropsRejectedBatch(t *testing.T) {
	svc, rdb, _ := newXiuFlushFixture(t)
	sender := &xiuFakeTelSender{err: &xiuTelHTTPError{Status: 400}}

	svc.xiuTelemetryFlushOne(context.Background(), sender, rdb, 42, "s")
	require.EqualValues(t, 0, xiuQueueLen(rdb), "4xx 重试也不会好，直接丢")
}

func TestXiuTelFlushDiscardsBacklogWhilePaused(t *testing.T) {
	svc, rdb, _ := newXiuFlushFixture(t)
	sender := &xiuFakeTelSender{}
	ctx := context.Background()
	svc.xiuTelPause(ctx, xiuTelTestAccount("tok"), "test")

	svc.xiuTelemetryFlushOne(ctx, sender, rdb, 42, "s")
	require.Zero(t, sender.calls, "暂停期不发")
	require.EqualValues(t, 0, xiuQueueLen(rdb), "暂停期积压直接丢，不在恢复后补发旧事件")
}

func TestXiuTelFlushSuccessClearsRetryState(t *testing.T) {
	svc, rdb, mr := newXiuFlushFixture(t)
	ctx := context.Background()
	failing := &xiuFakeTelSender{err: errors.New("x")}
	svc.xiuTelemetryFlushOne(ctx, failing, rdb, 42, "s")
	mr.FastForward(xiuTelRetryCap + time.Second)

	ok := &xiuFakeTelSender{}
	svc.xiuTelemetryFlushOne(ctx, ok, rdb, 42, "s")
	require.Equal(t, 1, ok.calls)
	require.EqualValues(t, 0, xiuQueueLen(rdb))
	require.False(t, mr.Exists(xiuTelRetryKey(42, "s")), "成功后清掉失败计数")
}

// ---- 启动链 ----

// 第一步就 403：写暂停键，后续步骤一个都不发；暂停期内再触发整条链直接跳过。
func TestXiuStartupChainAbortsOn403(t *testing.T) {
	_, rdb := xiuTelTestRedis(t)
	up := &xiuFakeTelUpstream{status: func(xiuSeenReq, int) int { return http.StatusForbidden }}
	svc := &GatewayService{cache: &xiuFakeGatewayCache{rdb: rdb}, httpUpstream: up}
	acct := xiuTelTestAccount("tok")
	ctx := context.Background()

	svc.xiuRunStartupChain(ctx, acct, "sess-403", "claude-sonnet-4-5")
	reqs := up.seen()
	require.Len(t, reqs, 1, "403 后中止")
	require.True(t, strings.HasSuffix(reqs[0].path, "/api/claude_code/settings"))
	require.True(t, xiuTelPaused(ctx, rdb, acct.ID))

	svc.xiuRunStartupChain(ctx, acct, "sess-403b", "claude-sonnet-4-5")
	require.Len(t, up.seen(), 1, "暂停期整条链跳过")
}
