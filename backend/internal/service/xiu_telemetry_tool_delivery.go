package service

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// Enqueue and record completion atomically. A full queue or a Redis failure must
// not consume a claim, otherwise a later successful API retry would lose the
// tool permanently. The bounded sorted set expires each claim independently.
var xiuTelEnqueueToolScript = redis.NewScript(`
local now=tonumber(ARGV[1]); local ttl=tonumber(ARGV[2]); local member=ARGV[3]
redis.call('ZREMRANGEBYSCORE',KEYS[7],'-inf',now)
if redis.call('ZSCORE',KEYS[7],ARGV[7]) then return 2 end
if redis.call('ZCARD',KEYS[7])>=tonumber(ARGV[10]) then return 0 end
redis.call('ZREMRANGEBYSCORE',KEYS[4],'-inf',now)
if not redis.call('ZSCORE',KEYS[4],member) and redis.call('ZCARD',KEYS[4])>=tonumber(ARGV[4]) then return 0 end
if redis.call('LLEN',KEYS[1])+redis.call('LLEN',KEYS[2])+1>tonumber(ARGV[5]) then return 0 end
local size=tonumber(redis.call('GET',KEYS[5]) or '0'); local added=string.len(ARGV[8])
if size+added>tonumber(ARGV[6]) then return 0 end
if redis.call('LLEN',KEYS[1])==0 then redis.call('HSET',KEYS[6],'first',now) end
redis.call('PEXPIRE',KEYS[6],ttl)
redis.call('RPUSH',KEYS[1],ARGV[8])
redis.call('SET',KEYS[5],size+added,'PX',ttl)
redis.call('PEXPIRE',KEYS[1],ttl); redis.call('PEXPIRE',KEYS[2],ttl)
redis.call('ZADD',KEYS[4],now+ttl,member); redis.call('PEXPIRE',KEYS[4],ttl)
redis.call('ZADD',KEYS[7],now+tonumber(ARGV[9]),ARGV[7]); redis.call('PEXPIRE',KEYS[7],ARGV[9])
return 1`)

// A received tool_result is already a completion fact. Capture after the final
// outbound identity snapshot, before inference can fail without any response.
// Success/error capture remains a deduplicated fallback if this enqueue fails.
func (s *GatewayService) xiuCapturePreparedTools(c *gin.Context, account *Account, req *http.Request, turn *xiuFirstPartyTurn, snap xiuIdentitySnapshot, model string) {
	if turn.toolUses == nil || !xiuTelemetryActive(c, account) {
		return
	}
	rdb := s.xiuRedis()
	if rdb == nil {
		return
	}
	now := time.Now().UnixMilli()
	in := xiuTelemetryInput{
		AccountID: account.ID, SessionID: turn.sessionID, DeviceID: snap.DeviceID,
		AccountUUID: account.GetExtraString("account_uuid"), OrgUUID: account.GetExtraString("org_uuid"),
		Agent: snap.Agent, Model: model, Betas: getHeaderRaw(req.Header, "anthropic-beta"),
		Simulate: xiuFeatureEnabled(account, "xiu_simulation_enabled"), PromptID: turn.billingPromptID,
		QueryAtMs: now, SuccessAtMs: now,
	}
	if in.Simulate && in.PromptID == "" {
		in.PromptID = turn.promptID
	}
	batch := turn.toolUses
	s.xiuBackground(func(parent context.Context) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 3*time.Second)
		defer cancel()
		xiuEnqueueCompletedTools(ctx, rdb, batch, in, snap.Identity, snap.CLI)
	})
}

func xiuTelEnqueueTool(ctx context.Context, rdb *redis.Client, in xiuTelemetryInput, claim string, event []byte) error {
	if in.AccountID <= 0 || in.SessionID == "" || len(in.SessionID) > 256 || claim == "" {
		return errors.New("invalid tool telemetry identity")
	}
	if len(event) > xiuTelEventMaxBytes {
		return errXiuTelCapacity
	}
	keys := append(xiuTelKeys(in.AccountID, in.SessionID), xiuTelQueueKey(in.AccountID, in.SessionID)+":tools")
	n, err := xiuTelEnqueueToolScript.Run(ctx, rdb, keys,
		time.Now().UnixMilli(), xiuTelQueueTTL.Milliseconds(), xiuTelActiveMember(in.AccountID, in.SessionID),
		xiuTelSessionCap, xiuTelQueueCap, xiuTelQueueMaxBytes, claim, event,
		(2 * time.Hour).Milliseconds(), xiuTelQueueCap*4).Int()
	if err == nil && n == 0 {
		return errXiuTelCapacity
	}
	return err
}

// Both inference success and failure report already completed tools. Only local
// dedup state is new: outbound device/session/agent/tool-use IDs stay unchanged.
func xiuEnqueueCompletedTools(ctx context.Context, rdb *redis.Client, batch *xiuToolUseBatch, in xiuTelemetryInput, id XiuIdentityProfile, cli XiuCLIProfile) {
	if batch == nil {
		return
	}
	for _, fact := range batch.Facts {
		if fact.ToolUseID == "" {
			continue
		}
		one := *batch
		one.Facts = []xiuToolUseFact{fact}
		// JSON tuple encoding avoids delimiter collisions. The account/session
		// already namespace the Redis key; agents and parent messages remain distinct.
		identity, _ := json.Marshal([]string{in.Agent.ID, batch.MessageID, batch.RequestID, fact.ToolUseID})
		claim := xiuSHA256Prefix(string(identity), 64)
		for _, event := range xiuBuildToolUseEvents(&one, in, id, cli) {
			payload, err := json.Marshal(event)
			if err == nil {
				err = xiuTelEnqueueTool(ctx, rdb, in, claim, payload)
			}
			if err != nil {
				slog.Warn("xiu.telemetry.tool_enqueue_failed", "account_id", in.AccountID, "error", err)
				return
			}
		}
	}
}
