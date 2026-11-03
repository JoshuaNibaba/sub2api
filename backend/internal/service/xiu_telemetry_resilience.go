package service

// 为什么：遥测 / 启动链是「代账号对外发请求」，失败形态要像真 CC，也不能拖垮网关：
//   - 401：真 CC 遇到 401 会刷 token 再发。我们刷一次重发一次；先看 DB 里 token 是否已被别的路径换掉，
//     换了就直接用，免得为一条遥测白白轮换 refresh_token。
//   - 403：号对这类端点被拒（封禁 / 组织策略）。继续打只会在对面留下一串 403，按号暂停一段时间。
//   - 5xx / 429 / 网络错误：跨 flush 轮次指数退避，到次数上限丢弃该批 —— 不阻塞 worker 循环，也不无限堆积
//     （队列本身已有 xiuTelQueueCap 上限 + TTL，见 xiu_telemetry_queue.go）。
//   - 其余 4xx：批次本身有问题，重试也不会好，直接丢。
// 状态全在 Redis（多副本共享、带 TTL 自愈），进程内不留任何东西。

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/redis/go-redis/v9"
)

const (
	xiuTelPausePrefix     = "xiu:tel:pause:" // xiu:tel:pause:<accountID>，403 后按号暂停
	xiuTelRetryPrefix     = "xiu:tel:retry:" // 失败计数，xiu:tel:retry:{<accountID>}:<session>
	xiuTelWaitPrefix      = "xiu:tel:wait:"  // 退避窗口，存在即本轮跳过
	xiuTelPauseTTL        = 30 * time.Minute
	xiuTelRetryMax        = 5                // 第 5 次失败后丢批
	xiuTelRetryBase       = 30 * time.Second // Failure backoff is independent of the periodic export interval.
	xiuTelRetryCap        = 5 * time.Minute
	xiuTelRetryCounterTTL = time.Hour // 与队列 TTL 同量级：队列都过期了，计数也没意义
	// xiuTelForceRefreshWindow 远大于任何 token 寿命，让 RefreshIfNeeded 的「是否需要刷新」必然为真。
	xiuTelForceRefreshWindow = 10 * 365 * 24 * time.Hour
)

// xiuTelHTTPError 是遥测类请求被上游以 HTTP 状态拒绝；网络错误不包这一层。
type xiuTelHTTPError struct{ Status int }

func (e *xiuTelHTTPError) Error() string {
	return fmt.Sprintf("telemetry rejected: status %d", e.Status)
}

// xiuTelOutcome 是一次发送的处置，穷举三态（不用 bool 组合）。
type xiuTelOutcome int

const (
	xiuTelSent  xiuTelOutcome = iota // 成功：ack
	xiuTelRetry                      // 可重试：退避，到上限丢
	xiuTelDrop                       // 不可重试：直接丢
)

// xiuTelOutcomeOf 把发送错误映射成处置（纯函数）。
// A terminal 401 has exhausted its endpoint-specific recovery; 4xx other than
// 429 are not retried by the queue. Only authenticated 403 sets the shared pause.
func xiuTelOutcomeOf(err error) xiuTelOutcome {
	if err == nil {
		return xiuTelSent
	}
	var he *xiuTelHTTPError
	if errors.As(err, &he) {
		if he.Status == http.StatusTooManyRequests || he.Status >= 500 {
			return xiuTelRetry
		}
		return xiuTelDrop
	}
	return xiuTelRetry // 网络错误 / 超时 / 取 token 失败
}

// xiuTelRetryBackoff 第 n 次失败后的等待：一个 flush 周期起翻倍，封顶（纯函数）。
func xiuTelRetryBackoff(n int64) time.Duration {
	d := xiuTelRetryBase
	for i := int64(1); i < n && d < xiuTelRetryCap; i++ {
		d *= 2
	}
	if d > xiuTelRetryCap {
		d = xiuTelRetryCap
	}
	return d
}

func xiuTelPauseKey(accountID int64) string {
	return xiuTelPausePrefix + strconv.FormatInt(accountID, 10)
}

func xiuTelRetryKey(accountID int64, session string) string {
	return fmt.Sprintf("%s{%d}:%s", xiuTelRetryPrefix, accountID, session)
}

func xiuTelWaitKey(accountID int64, session string) string {
	return fmt.Sprintf("%s{%d}:%s", xiuTelWaitPrefix, accountID, session)
}

// xiuTelPaused 报告该号是否在 403 暂停期。Redis 读失败按「未暂停」处理：暂停只是减噪，不是安全闸。
func xiuTelPaused(ctx context.Context, rdb *redis.Client, accountID int64) bool {
	if rdb == nil {
		return false
	}
	n, err := rdb.Exists(ctx, xiuTelPauseKey(accountID)).Result()
	return err == nil && n > 0
}

// xiuTelPause 403 后按号暂停遥测与启动链。
func (s *GatewayService) xiuTelPause(ctx context.Context, account *Account, label string) {
	slog.Warn("xiu.telemetry.paused",
		"account_id", account.ID, "step", label, "status", http.StatusForbidden,
		"pause", xiuTelPauseTTL.String(), "action", "暂停该号遥测与启动链，到期自动恢复")
	if rdb := s.xiuRedis(); rdb != nil {
		if err := rdb.Set(ctx, xiuTelPauseKey(account.ID), time.Now().Unix(), xiuTelPauseTTL).Err(); err != nil {
			slog.Warn("xiu.telemetry.pause_write_failed", "account_id", account.ID, "error", err)
		}
	}
}

// xiuTelRecordFailure 记一次可重试失败：返回是否已到上限（该丢批）。未到上限则写退避窗口。
func xiuTelRecordFailure(ctx context.Context, rdb *redis.Client, accountID int64, session string) (int64, bool) {
	key := xiuTelRetryKey(accountID, session)
	n, err := rdb.Incr(ctx, key).Result()
	if err != nil {
		// 计数都记不了就别重试了：宁可丢一批，也不要在 Redis 抖动时无限重发。
		return 0, true
	}
	rdb.Expire(ctx, key, xiuTelRetryCounterTTL)
	if n >= xiuTelRetryMax {
		return n, true
	}
	rdb.Set(ctx, xiuTelWaitKey(accountID, session), n, xiuTelRetryBackoff(n))
	return n, false
}

// xiuTelClearFailure 发送成功或丢批后清掉退避状态。
func xiuTelClearFailure(ctx context.Context, rdb *redis.Client, accountID int64, session string) {
	rdb.Del(ctx, xiuTelRetryKey(accountID, session), xiuTelWaitKey(accountID, session))
}

// xiuTelBackingOff 报告该队列是否还在退避窗口内。
func xiuTelBackingOff(ctx context.Context, rdb *redis.Client, accountID int64, session string) bool {
	n, err := rdb.Exists(ctx, xiuTelWaitKey(accountID, session)).Result()
	return err == nil && n > 0
}

// 1P event logging retries 401 once without auth, as CC's ordinary exporter does.
// Other side endpoints retain their credential-refresh policy.
// 返回的 resp 由调用方关闭并自行判断其余状态码。
func (s *GatewayService) xiuTelDo(
	ctx context.Context, account *Account, req *http.Request, label string, tlsProfile *tlsfingerprint.Profile,
) (*http.Response, error) {
	req = req.WithContext(WithHTTPUpstreamRedirectsDisabled(req.Context()))
	proxyURL, proxyErr := xiuSideRequestProxyURL(account)
	if proxyErr != nil {
		return nil, proxyErr
	}
	resp, err := s.httpUpstream.DoWithTLS(req, proxyURL, account.ID, account.Concurrency, tlsProfile)
	if err != nil {
		return nil, err
	}
	stale := getHeaderRaw(req.Header, "authorization")
	authenticated := stale != "" || getHeaderRaw(req.Header, "x-api-key") != ""
	if resp.StatusCode == http.StatusUnauthorized && authenticated && label == "event_logging" && req.URL.String() == xiuTelBatchEndpoint {
		xiuStartupObserver(ctx).retried(label)
		_ = resp.Body.Close()
		retry, rerr := xiuTelAnonymousRetry(req)
		if rerr != nil {
			return nil, rerr
		}
		resp, err = s.httpUpstream.DoWithTLS(retry, proxyURL, account.ID, account.Concurrency, tlsProfile)
		if err != nil {
			return nil, err
		}
		authenticated = false
		slog.Info("xiu.telemetry.anonymous_retry", "account_id", account.ID, "step", label, "status", resp.StatusCode)
	} else if resp.StatusCode == http.StatusUnauthorized && stale != "" {
		xiuStartupObserver(ctx).retried(label)
		_ = resp.Body.Close()
		retry, rerr := s.xiuTelRetryWithFreshToken(ctx, account, req, stale, label)
		if rerr != nil {
			return nil, rerr
		}
		resp, err = s.httpUpstream.DoWithTLS(retry, proxyURL, account.ID, account.Concurrency, tlsProfile)
		if err != nil {
			return nil, err
		}
		slog.Info("xiu.telemetry.reauth_retry", "account_id", account.ID, "step", label, "status", resp.StatusCode)
	}
	// 只有带账号认证的请求被 403 才算「号被拒」；不带认证的（mcp-registry）403 与号无关，不连坐。
	if resp.StatusCode == http.StatusForbidden && authenticated {
		s.xiuTelPause(ctx, account, label)
	}
	return resp, nil
}

func xiuTelAnonymousRetry(req *http.Request) (*http.Request, error) {
	retry := req.Clone(req.Context())
	if req.Body != nil && req.Body != http.NoBody {
		if req.GetBody == nil {
			return nil, errors.New("telemetry retry body is not replayable")
		}
		body, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		retry.Body = body
	}
	for _, name := range []string{"authorization", "x-api-key", "anthropic-beta"} {
		deleteHeaderAllForms(retry.Header, name)
	}
	return retry, nil
}

// xiuTelRetryWithFreshToken 刷 token 并克隆出带新 token 的请求。body 靠 GetBody 重放（bytes.Reader 自带）。
func (s *GatewayService) xiuTelRetryWithFreshToken(
	ctx context.Context, account *Account, req *http.Request, staleAuth, label string,
) (*http.Request, error) {
	const bearer = "Bearer "
	stale := staleAuth
	if len(stale) > len(bearer) && stale[:len(bearer)] == bearer {
		stale = stale[len(bearer):]
	}
	token, err := s.xiuRefreshAccessToken(ctx, account, stale)
	if err != nil {
		slog.Warn("xiu.telemetry.reauth_failed", "account_id", account.ID, "step", label, "error", err)
		return nil, &xiuTelHTTPError{Status: http.StatusUnauthorized}
	}
	retry := req.Clone(req.Context())
	if req.GetBody != nil {
		body, berr := req.GetBody()
		if berr != nil {
			return nil, berr
		}
		retry.Body = body
	}
	setHeaderRaw(retry.Header, "authorization", bearer+token)
	return retry, nil
}

// xiuRefreshAccessToken 在遥测 401 后拿一个新 token。复用上游 Claude token 提供者的刷新链路
// （分布式锁 + DB 重读 + 竞争恢复），自己不碰 refresh_token。
func (s *GatewayService) xiuRefreshAccessToken(ctx context.Context, account *Account, staleToken string) (string, error) {
	p := s.claudeTokenProvider
	if p == nil || account.Platform != PlatformAnthropic || account.Type != AccountTypeOAuth {
		return "", errors.New("token refresh unavailable for this account")
	}
	// 先清缓存：401 说明缓存里那枚已经不能用，推理路径也不该再拿到它。
	if p.tokenCache != nil {
		if err := p.tokenCache.DeleteAccessToken(ctx, ClaudeTokenCacheKey(account)); err != nil {
			slog.Warn("xiu.telemetry.token_cache_delete_failed", "account_id", account.ID, "error", err)
		}
	}
	// 别的路径已经刷过：直接用 DB 里的新 token，不为遥测再轮换一次。
	if s.accountRepo != nil {
		if fresh, err := s.accountRepo.GetByID(ctx, account.ID); err == nil && fresh != nil {
			if tok := fresh.GetCredential("access_token"); tok != "" && tok != staleToken {
				return tok, nil
			}
		}
	}
	if p.refreshAPI == nil || p.executor == nil {
		return "", errors.New("oauth refresh api not configured")
	}
	result, err := p.refreshAPI.RefreshIfNeeded(ctx, account, p.executor, xiuTelForceRefreshWindow)
	if err != nil {
		return "", err
	}
	if result == nil || result.LockHeld || result.Account == nil {
		return "", errors.New("refresh lock held by another worker")
	}
	tok := result.Account.GetCredential("access_token")
	if tok == "" || tok == staleToken {
		return "", errors.New("access token not rotated")
	}
	slog.Info("xiu.telemetry.token_refreshed", "account_id", account.ID)
	return tok, nil
}
