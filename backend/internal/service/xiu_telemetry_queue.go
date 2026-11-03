package service

// A batch is atomically moved to pending and leased to one sender. ACK checks
// ownership; producers never trim pending data. Delivery is at least once after
// an ambiguous network failure, not exactly once. Keys use a v2 namespace so an
// older worker cannot acknowledge a new worker's batch during a rolling update.
import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

const (
	xiuTelQueuePrefix   = "xiu:tel:v2:q:"
	xiuTelActiveSet     = "xiu:tel:v2:active"
	xiuTelQueueCap      = 2000
	xiuTelSessionCap    = 1024
	xiuTelQueueTTL      = time.Hour
	xiuTelLeaseTTL      = 2 * time.Minute
	xiuTelBatchMax      = 200
	xiuTelBatchDelay    = 10 * time.Second
	xiuTelEventMaxBytes = 64 * 1024
	xiuTelQueueMaxBytes = 256 * 1024
)

var errXiuTelCapacity = errors.New("telemetry capacity reached")
var errXiuTelLeaseLost = errors.New("telemetry batch lease lost")

func xiuTelQueueKey(accountID int64, session string) string {
	return fmt.Sprintf("%s{%d}:%s", xiuTelQueuePrefix, accountID, session)
}
func xiuTelActiveMember(accountID int64, session string) string {
	return strconv.FormatInt(accountID, 10) + "|" + session
}
func xiuParseActiveMember(m string) (int64, string, bool) {
	i := strings.IndexByte(m, '|')
	if i < 1 {
		return 0, "", false
	}
	id, err := strconv.ParseInt(m[:i], 10, 64)
	return id, m[i+1:], err == nil && id > 0 && len(m) > i+1
}
func xiuTelKeys(accountID int64, session string) []string {
	q := xiuTelQueueKey(accountID, session)
	return []string{q, q + ":pending", q + ":lease", xiuTelActiveSet, q + ":bytes", q + ":schedule"}
}

// Standalone Redis is the gateway's existing contract (*redis.Client). These
// multi-key scripts are not Redis Cluster scripts.
var xiuTelEnqueueScript = redis.NewScript(`
local now=tonumber(ARGV[1]); local ttl=tonumber(ARGV[2]); local member=ARGV[3]
redis.call('ZREMRANGEBYSCORE',KEYS[4],'-inf',now)
if not redis.call('ZSCORE',KEYS[4],member) and redis.call('ZCARD',KEYS[4])>=tonumber(ARGV[4]) then return 0 end
local count=redis.call('LLEN',KEYS[1])+redis.call('LLEN',KEYS[2])
if count+#ARGV-7>tonumber(ARGV[5]) then return 0 end
local size=tonumber(redis.call('GET',KEYS[5]) or '0'); local added=0
for i=8,#ARGV do added=added+string.len(ARGV[i]) end
if size+added>tonumber(ARGV[6]) then return 0 end
if redis.call('LLEN',KEYS[1])==0 then redis.call('HSET',KEYS[6],'first',now) end
for i=8,#ARGV do redis.call('RPUSH',KEYS[1],ARGV[i]) end
redis.call('PEXPIRE',KEYS[6],ttl)
redis.call('SET',KEYS[5],size+added,'PX',ttl)
redis.call('PEXPIRE',KEYS[1],ttl); redis.call('PEXPIRE',KEYS[2],ttl)
redis.call('ZADD',KEYS[4],now+ttl,member); redis.call('PEXPIRE',KEYS[4],ttl)
return 1`)

func xiuTelEnqueue(ctx context.Context, rdb *redis.Client, accountID int64, session string, events ...[]byte) error {
	if len(events) == 0 {
		return nil
	}
	if accountID <= 0 || session == "" || len(session) > 256 {
		return errors.New("invalid telemetry session")
	}
	args := []any{time.Now().UnixMilli(), xiuTelQueueTTL.Milliseconds(), xiuTelActiveMember(accountID, session), xiuTelSessionCap, xiuTelQueueCap, xiuTelQueueMaxBytes, 0}
	for _, ev := range events {
		if len(ev) > xiuTelEventMaxBytes {
			return errXiuTelCapacity
		}
		args = append(args, ev)
	}
	n, err := xiuTelEnqueueScript.Run(ctx, rdb, xiuTelKeys(accountID, session), args...).Int()
	if err == nil && n == 0 {
		return errXiuTelCapacity
	}
	return err
}

type xiuTelBatch struct {
	Token string
	Items []string
}

var xiuTelClaimScript = redis.NewScript(`
if redis.call('EXISTS',KEYS[3])==1 then return {} end
if redis.call('LLEN',KEYS[2])==0 then
 local queued=redis.call('LLEN',KEYS[1])
 local first=tonumber(redis.call('HGET',KEYS[6],'first') or '0')
 if queued>0 and queued<tonumber(ARGV[2]) and first>0 and tonumber(ARGV[6])-first<tonumber(ARGV[7]) then return {} end
 local items=redis.call('LRANGE',KEYS[1],0,tonumber(ARGV[2])-1)
 for _,v in ipairs(items) do redis.call('RPUSH',KEYS[2],v) end
 redis.call('LTRIM',KEYS[1],#items,-1)
 if redis.call('LLEN',KEYS[1])==0 then redis.call('HDEL',KEYS[6],'first') end
end
local items=redis.call('LRANGE',KEYS[2],0,-1)
if #items==0 then
 redis.call('DEL',KEYS[1],KEYS[2],KEYS[5],KEYS[6]); redis.call('ZREM',KEYS[4],ARGV[4]); return {}
end
redis.call('SET',KEYS[3],ARGV[1],'PX',ARGV[3])
redis.call('PEXPIRE',KEYS[2],ARGV[5]); redis.call('PEXPIRE',KEYS[5],ARGV[5]); redis.call('PEXPIRE',KEYS[6],ARGV[5])
redis.call('ZADD',KEYS[4],tonumber(ARGV[6])+tonumber(ARGV[5]),ARGV[4])
redis.call('PEXPIRE',KEYS[4],ARGV[5])
return items`)

// xiuTelClaim explicitly flushes a batch, e.g. for an immediate drain.
func xiuTelClaim(ctx context.Context, rdb *redis.Client, accountID int64, session string) (xiuTelBatch, error) {
	return xiuTelClaimAfter(ctx, rdb, accountID, session, 0)
}

// Due checks and queue-to-pending movement share the lease's atomic script.
// An existing pending claim is recovery/retry work and never waits a new delay.
func xiuTelClaimAfter(ctx context.Context, rdb *redis.Client, accountID int64, session string, delay time.Duration) (xiuTelBatch, error) {
	b := xiuTelBatch{Token: uuid.NewString()}
	items, err := xiuTelClaimScript.Run(ctx, rdb, xiuTelKeys(accountID, session), b.Token, xiuTelBatchMax, xiuTelLeaseTTL.Milliseconds(), xiuTelActiveMember(accountID, session), xiuTelQueueTTL.Milliseconds(), time.Now().UnixMilli(), delay.Milliseconds()).StringSlice()
	b.Items = items
	return b, err
}

var xiuTelFinishScript = redis.NewScript(`
if redis.call('GET',KEYS[3])~=ARGV[1] then return 0 end
if ARGV[2]=='ack' then
 local items=redis.call('LRANGE',KEYS[2],0,-1); local size=0
 for _,v in ipairs(items) do size=size+string.len(v) end
 redis.call('DEL',KEYS[2]); local remaining=math.max(0,tonumber(redis.call('GET',KEYS[5]) or '0')-size)
 redis.call('SET',KEYS[5],remaining,'PX',ARGV[4])
end
redis.call('DEL',KEYS[3])
if redis.call('LLEN',KEYS[1])+redis.call('LLEN',KEYS[2])==0 then
 redis.call('DEL',KEYS[1],KEYS[2],KEYS[5],KEYS[6]); redis.call('ZREM',KEYS[4],ARGV[3])
end
return 1`)

func xiuTelFinish(ctx context.Context, rdb *redis.Client, accountID int64, session string, b xiuTelBatch, ack bool) error {
	mode := "release"
	if ack {
		mode = "ack"
	}
	n, err := xiuTelFinishScript.Run(ctx, rdb, xiuTelKeys(accountID, session), b.Token, mode, xiuTelActiveMember(accountID, session), xiuTelQueueTTL.Milliseconds()).Int()
	if err == nil && n == 0 {
		return errXiuTelLeaseLost
	}
	return err
}

func xiuTelActiveMembers(ctx context.Context, rdb *redis.Client) ([]string, error) {
	if err := rdb.ZRemRangeByScore(ctx, xiuTelActiveSet, "-inf", strconv.FormatInt(time.Now().UnixMilli(), 10)).Err(); err != nil {
		return nil, err
	}
	return rdb.ZRange(ctx, xiuTelActiveSet, 0, xiuTelSessionCap-1).Result()
}
