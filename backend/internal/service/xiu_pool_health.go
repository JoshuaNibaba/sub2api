package service

// Read-only, throttled pool snapshot after upstream errors; never changes scheduling.

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"time"
)

const (
	// 阈值 setting：可用号数低于此值即告警。未配 / 非法时用内置默认。
	xiuSettingKeyAvailableAccountsMin = "xiu_available_accounts_min"
	xiuAvailableAccountsMinDefault    = 5

	// 节流：两次真实统计的最小间隔；读 setting 的 DB 超时。
	xiuPoolHealthMinInterval = 60 * time.Second
	xiuPoolHealthDBTimeout   = 5 * time.Second
)

// A per-service CAS bounds the asynchronous observer to one scan per minute.
func (s *RateLimitService) xiuClaimPoolHealthWindow(now int64) bool {
	last := s.xiuPoolHealthLastCheck.Load()
	if now-last < int64(xiuPoolHealthMinInterval) {
		return false
	}
	return s.xiuPoolHealthLastCheck.CompareAndSwap(last, now)
}

// xiuCountAvailableOAuth 统计给定账号列表里 Anthropic OAuth 的可用数 / 总数。纯函数。
// available 复用 account.IsSchedulable()，与调度器同源。
func xiuCountAvailableOAuth(accounts []Account) (available, total int) {
	for i := range accounts {
		acc := &accounts[i]
		if !acc.IsAnthropic() || !acc.IsOAuth() {
			continue
		}
		total++
		if _, err := guardedAccountProxyURL(acc); acc.IsSchedulable() && err == nil {
			available++
		}
	}
	return available, total
}

// xiuAvailableAccountsMin 读阈值 setting；缺失 / 非法 / 读失败一律回落内置默认（告警不能因配置缺失而静默）。
func (s *RateLimitService) xiuAvailableAccountsMin(ctx context.Context) int {
	if s == nil || s.settingService == nil || s.settingService.settingRepo == nil {
		return xiuAvailableAccountsMinDefault
	}
	raw, err := s.settingService.settingRepo.GetValue(ctx, xiuSettingKeyAvailableAccountsMin)
	if err != nil {
		return xiuAvailableAccountsMinDefault
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < 0 {
		return xiuAvailableAccountsMinDefault
	}
	return n
}

// xiuCheckPoolHealth：账号错误处置汇聚点旁的只读快照入口。仅对 Anthropic OAuth 号触发，节流后扫库统计。
// nil 安全；只记日志、不改状态。
func (s *RateLimitService) xiuCheckPoolHealth(_ context.Context, account *Account) {
	if s == nil || s.accountRepo == nil || !xiuFeatureEnabled(account, "xiu_health_enabled") {
		return
	}

	// 节流：抢占本窗口；抢不到说明刚统计过，直接返回。
	if !s.xiuClaimPoolHealthWindow(time.Now().UnixNano()) {
		return
	}

	// 异步 + recover：这是错误路径旁的只读快照，绝不能阻塞或 panic 掉网关对该错误的处置。
	// 扫库（ListAllWithFilters）可能慢、也可能被实现成会 panic 的桩，都只影响这次快照本身。
	go func() {
		defer func() {
			if r := recover(); r != nil {
				slog.Warn("xiu.pool_health.panic", "reason", "observer_panic")
			}
		}()
		// 脱离请求 ctx：错误常伴随客户端断开，跟着取消就漏了这次快照。
		dbCtx, cancel := context.WithTimeout(context.Background(), xiuPoolHealthDBTimeout)
		defer cancel()

		accounts, err := s.accountRepo.ListAllWithFilters(dbCtx, PlatformAnthropic, "", "", "", 0, "")
		if err != nil {
			slog.Warn("xiu.pool_health.list_failed", "platform", PlatformAnthropic, "error", err)
			return
		}
		available, total := xiuCountAvailableOAuth(accounts)
		threshold := s.xiuAvailableAccountsMin(dbCtx)

		slog.Info("xiu.pool_availability", "pool", "anthropic_oauth", "available", available, "total", total)
		if available < threshold {
			slog.Warn("xiu.pool_low",
				"pool", "anthropic_oauth",
				"available", available,
				"total", total,
				"threshold", threshold,
			)
		}
	}()
}
