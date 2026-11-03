package repository

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestXiuIdentityAtomicAcrossServiceInstancesAndCacheExpiry(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	cache := NewIdentityCache(rdb)
	a := service.NewIdentityService(cache)
	b := service.NewIdentityService(cache)
	start := make(chan struct{})
	results := make(chan *service.Fingerprint, 32)
	errs := make(chan error, 32)
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			s := a
			if i%2 == 0 {
				s = b
			}
			fp, err := s.GetOrCreateFingerprint(context.Background(), 42, http.Header{"User-Agent": {"claude-cli/2.1.301 (external, cli)"}})
			if err != nil {
				errs <- err
			} else {
				results <- fp
			}
		}(i)
	}
	close(start)
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	device := ""
	count := 0
	for fp := range results {
		if device == "" {
			device = fp.ClientID
		}
		require.Equal(t, device, fp.ClientID)
		count++
	}
	require.Equal(t, 32, count)
	mr.FastForward(8 * 24 * time.Hour)
	fp, err := b.GetOrCreateFingerprint(context.Background(), 42, nil)
	require.NoError(t, err)
	require.Equal(t, device, fp.ClientID)
	// A concurrent stale fingerprint write cannot replace the persistent device.
	require.NoError(t, cache.SetFingerprint(context.Background(), 42, &service.Fingerprint{ClientID: strings.Repeat("b", 64)}))
	actual, err := cache.GetFingerprint(context.Background(), 42)
	require.NoError(t, err)
	require.Equal(t, device, actual.ClientID)
}
func TestXiuIdentityPreservesExistingDeviceAndHealsMalformedCache(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	cache := NewIdentityCache(rdb)
	require.NoError(t, mr.Set(fingerprintKey(42), `{"ClientID":"existing-device","UserAgent":"claude-cli/2.1.301 (external, cli)"}`))
	fp, err := cache.GetFingerprint(context.Background(), 42)
	require.NoError(t, err)
	require.Equal(t, "existing-device", fp.ClientID)
	require.NoError(t, mr.Set(fingerprintKey(42), `not json`))
	fp, err = service.NewIdentityService(cache).GetOrCreateFingerprint(context.Background(), 42, nil)
	require.NoError(t, err)
	require.Equal(t, "existing-device", fp.ClientID)
}
