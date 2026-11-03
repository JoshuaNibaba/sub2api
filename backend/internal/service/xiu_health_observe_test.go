//go:build unit

package service

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestXiuPoolSnapshotCountsUnavailableAndBoundProxy(t *testing.T) {
	future := time.Now().Add(time.Hour)
	id := int64(17)
	accounts := []Account{
		{Platform: PlatformAnthropic, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true},
		{Platform: PlatformAnthropic, Type: AccountTypeSetupToken, Status: StatusActive, Schedulable: true},
		{Platform: PlatformAnthropic, Type: AccountTypeOAuth, Status: StatusError, Schedulable: true},
		{Platform: PlatformAnthropic, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true, RateLimitResetAt: &future},
		{Platform: PlatformAnthropic, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true, ProxyID: &id},
		{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true},
		{Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true},
	}
	available, total := xiuCountAvailableOAuth(accounts)
	require.Equal(t, 2, available)
	require.Equal(t, 5, total)
}
func TestXiuPoolSnapshotThrottleIsPerServiceAndConcurrent(t *testing.T) {
	svc := &RateLimitService{}
	now := time.Now().UnixNano()
	var winners atomic.Int64
	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if svc.xiuClaimPoolHealthWindow(now) {
				winners.Add(1)
			}
		}()
	}
	wg.Wait()
	require.EqualValues(t, 1, winners.Load())
	require.False(t, svc.xiuClaimPoolHealthWindow(now+int64(time.Second)))
	require.True(t, svc.xiuClaimPoolHealthWindow(now+int64(time.Minute)))
	require.True(t, (&RateLimitService{}).xiuClaimPoolHealthWindow(now))
}

type healthObserverRepo struct {
	AccountRepository
	scans chan string
}

func (r *healthObserverRepo) ListAllWithFilters(_ context.Context, platform, accountType, status, search string, groupID int64, privacy string) ([]Account, error) {
	r.scans <- platform
	return nil, nil
}
func TestXiuPoolSnapshotUsesAllStatusesAndHonorsOptOut(t *testing.T) {
	repo := &healthObserverRepo{scans: make(chan string, 1)}
	svc := &RateLimitService{accountRepo: repo}
	account := &Account{ID: 42, Platform: PlatformAnthropic, Type: AccountTypeOAuth, Extra: map[string]any{"xiu_health_enabled": false}}
	svc.xiuCheckPoolHealth(context.Background(), account)
	require.Zero(t, svc.xiuPoolHealthLastCheck.Load())
	account.Extra["xiu_health_enabled"] = true
	svc.xiuCheckPoolHealth(context.Background(), account)
	select {
	case platform := <-repo.scans:
		require.Equal(t, PlatformAnthropic, platform)
	case <-time.After(time.Second):
		t.Fatal("observer never scanned")
	}
}
func TestXiuShapeFingerprintDoesNotDependOnContent(t *testing.T) {
	a := []byte(`{"messages":[{"role":"user","content":"private question"}],"model":"claude-sonnet-4-6","thinking":{"type":"enabled","budget_tokens":1000}}`)
	b := []byte(`{"thinking":{"type":"enabled","budget_tokens":2000},"model":"claude-opus-4-6","messages":[{"role":"user","content":"different private text"}]}`)
	require.Equal(t, xiuRequestShapeFingerprint(a), xiuRequestShapeFingerprint(b))
	require.NotEqual(t, xiuRequestShapeFingerprint(a), xiuRequestShapeFingerprint([]byte(`{"messages":[],"model":"m","thinking":null}`)))
}
