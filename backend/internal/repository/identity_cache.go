package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/redis/go-redis/v9"
)

const (
	fingerprintKeyPrefix   = "fingerprint:"
	fingerprintTTL         = 7 * 24 * time.Hour // 7天，配合每24小时懒续期可保持活跃账号永不过期
	maskedSessionKeyPrefix = "masked_session:"
	maskedSessionTTL       = 15 * time.Minute
)

// fingerprintKey generates the Redis key for account fingerprint cache.
func fingerprintKey(accountID int64) string {
	return fmt.Sprintf("%s%d", fingerprintKeyPrefix, accountID)
}

// maskedSessionKey generates the Redis key for masked session ID cache.
func maskedSessionKey(accountID int64) string {
	return fmt.Sprintf("%s%d", maskedSessionKeyPrefix, accountID)
}

type identityCache struct {
	rdb *redis.Client
}

func NewIdentityCache(rdb *redis.Client) service.IdentityCache {
	return &identityCache{rdb: rdb}
}

// The device anchor has no idle TTL. Expiry of the mutable fingerprint cache
// must not silently create a new device for the same account.
func fingerprintDeviceKey(accountID int64) string {
	return fmt.Sprintf("fingerprint_device:%d", accountID)
}

var identityResolveScript = redis.NewScript(`
local raw=redis.call('GET',KEYS[1]); local fp=nil
if raw then local ok,val=pcall(cjson.decode,raw); if ok and type(val)=='table' and type(val.ClientID)=='string' and val.ClientID~='' then fp=val end end
if not fp then fp=cjson.decode(ARGV[1]) end
local device=redis.call('GET',KEYS[2])
if not device then device=fp.ClientID; redis.call('SET',KEYS[2],device) end
fp.ClientID=device
local result=cjson.encode(fp)
if ARGV[3]=='write' then local incoming=cjson.decode(ARGV[1]);incoming.ClientID=device;result=cjson.encode(incoming) end
redis.call('SET',KEYS[1],result,'EX',ARGV[2])
return result`)

func (c *identityCache) GetFingerprint(ctx context.Context, accountID int64) (*service.Fingerprint, error) {
	raw, err := c.rdb.Get(ctx, fingerprintKey(accountID)).Bytes()
	if err != nil {
		return nil, err
	}
	var fp service.Fingerprint
	if err = json.Unmarshal(raw, &fp); err != nil {
		return nil, err
	}
	if fp.ClientID == "" {
		return nil, errors.New("fingerprint has no device ID")
	}
	// Seed the persistent anchor from an existing deployment's identity, not a new ID.
	return c.resolveFingerprint(ctx, accountID, &fp, "create")
}
func (c *identityCache) resolveFingerprint(ctx context.Context, accountID int64, fp *service.Fingerprint, mode string) (*service.Fingerprint, error) {
	if fp == nil || fp.ClientID == "" {
		return nil, errors.New("fingerprint has no device ID")
	}
	raw, err := json.Marshal(fp)
	if err != nil {
		return nil, err
	}
	out, err := identityResolveScript.Run(ctx, c.rdb, []string{fingerprintKey(accountID), fingerprintDeviceKey(accountID)}, raw, int64(fingerprintTTL/time.Second), mode).Text()
	if err != nil {
		return nil, err
	}
	var resolved service.Fingerprint
	if err = json.Unmarshal([]byte(out), &resolved); err != nil {
		return nil, err
	}
	return &resolved, nil
}

// Optional atomic initialization contract; test caches can keep the old interface.
func (c *identityCache) GetOrCreateFingerprint(ctx context.Context, accountID int64, fp *service.Fingerprint) (*service.Fingerprint, error) {
	return c.resolveFingerprint(ctx, accountID, fp, "create")
}
func (c *identityCache) SetFingerprint(ctx context.Context, accountID int64, fp *service.Fingerprint) error {
	_, err := c.resolveFingerprint(ctx, accountID, fp, "write")
	return err
}

func (c *identityCache) GetMaskedSessionID(ctx context.Context, accountID int64) (string, error) {
	key := maskedSessionKey(accountID)
	val, err := c.rdb.Get(ctx, key).Result()
	if err != nil {
		if err == redis.Nil {
			return "", nil
		}
		return "", err
	}
	return val, nil
}

func (c *identityCache) SetMaskedSessionID(ctx context.Context, accountID int64, sessionID string) error {
	key := maskedSessionKey(accountID)
	return c.rdb.Set(ctx, key, sessionID, maskedSessionTTL).Err()
}
