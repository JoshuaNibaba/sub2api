package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/tidwall/gjson"
)

const (
	xiuFirstPartyCtxKey = "xiu_selected_billing_turn"
)

// Only request references and tool statistics, never transcript storage or continuation.
type xiuConvAnchor struct {
	RequestID  string   `json:"request_id"`
	MessageID  string   `json:"message_id"`
	StopReason string   `json:"stop_reason"`
	ToolNames  []string `json:"tool_names"`
	ToolUseIDs []string `json:"tool_use_ids,omitempty"`
	EndedAtMs  int64    `json:"ended_at_ms"`
}

type xiuConvState struct {
	LastMain xiuConvAnchor `json:"last_main"`
}

type xiuFirstPartyTurn struct {
	accountID       int64
	sessionID       string
	stickyHash      string
	state           xiuConvState
	class           xiuRequestClass
	promptID        string
	billingPromptID string
	promptIndex     int
	toolUses        *xiuToolUseBatch
}

func xiuSelectedBillingKey(accountID int64, hash string) string {
	return fmt.Sprintf("xiu:selected:billing:{%d}:%s", accountID, hash)
}

func (s *GatewayService) xiuApplySelectedBilling(ctx context.Context, c *gin.Context, account *Account, body []byte, sticky, modelID string, mimic bool) []byte {
	if !xiuMimicIdentityActive(account, mimic) {
		return body
	}
	turn := s.xiuPrepareSelectedTurn(ctx, c, account, body, sticky, modelID)
	cli := s.xiuCLIProfileFor(account)
	if !xiuFeatureEnabled(account, "xiu_billing_enabled") || !cli.Billing.EmitFirstParty || !xiuCCHSupported(xiuMimicCLIVersion(cli)) {
		return body
	}
	out := xiuAugmentBillingInSystem(body, xiuFirstPartyBilling{
		CCH: xiuCCHPlaceholderValue, Class: turn.class, PrevRequestID: turn.state.LastMain.RequestID,
		PromptID: turn.promptID, PromptIndex: turn.promptIndex,
	})
	if turn.promptID != "" && strings.Contains(gjson.GetBytes(out, "system").Raw, "cc_prompt_id="+turn.promptID+";") {
		turn.billingPromptID = turn.promptID
	}
	return out
}

// Prepare observations independently from billing mutation. Passthrough requests
// can reuse request/tool accounting without enabling identity, beta or CCH rewriting.
func (s *GatewayService) xiuPrepareSelectedTurn(ctx context.Context, c *gin.Context, account *Account, body []byte, sticky, modelID string) *xiuFirstPartyTurn {
	observedAtMs := xiuNowMs()
	xiuTrackAttempt(c, account.ID, observedAtMs)
	class := xiuRequestClassFor(c, body, modelID)
	turn := &xiuFirstPartyTurn{accountID: account.ID, sessionID: xiuBodySessionID(body), class: class, stickyHash: xiuToolStateHash(c, sticky, class), promptID: xiuExplicitPromptID(c, body)}
	if c != nil {
		c.Set(xiuFirstPartyCtxKey, turn)
	}
	if turn.stickyHash != "" {
		if rdb := s.xiuRedis(); rdb != nil {
			if parent := xiuToolParentHash(xiuParentToolIDs(body)); parent != "" {
				if raw, err := rdb.HGet(ctx, xiuSelectedBillingKey(account.ID, turn.stickyHash)+":parents", parent).Bytes(); err == nil {
					_ = json.Unmarshal(raw, &turn.state)
				}
			}
		}
	}
	if class == xiuClassMain {
		// Preserve explicit IDs; derive only when absent. Repeated requests and tool
		// loops do not increment a shared mutable counter; branches remain client-owned.
		prompt, seq := xiuLastUserPrompt(body)
		if seq < 1 {
			seq = 1
		}
		turn.promptIndex = seq
		if turn.promptID == "" {
			turn.promptID = xiuDerivePromptID(turn.sessionID, prompt, seq)
		}
	}
	if xiuClassHasToolChain(class) {
		anchor := turn.state.LastMain
		// Preserve client measurements when available; never invent a duration header.
		if xiuFeatureEnabled(account, "xiu_telemetry_enabled") {
			turn.toolUses = xiuCollectToolUses(body, anchor)
			if turn.toolUses != nil {
				if c != nil && c.Request != nil {
					if entries, ok := xiuParseClientToolDurations(xiuSingleClientHeader(c.Request.Header, xiuClientToolDurationsHeader)); ok {
						xiuApplyClientToolDurations(turn.toolUses, anchor, entries)
					}
				}
				if xiuFeatureEnabled(account, "xiu_simulation_enabled") {
					turn.toolUses.Timing = xiuEstimateToolTiming(anchor.EndedAtMs, observedAtMs)
				}
			}
		}
	}
	return turn
}

func (s *GatewayService) xiuRecordFirstPartyTurn(c *gin.Context, resp *http.Response, _ ClaudeUsage) {
	defer func() {
		if r := recover(); r != nil {
			slog.Warn("xiu.billing.record_panic", "recover", r)
		}
	}()
	turn := xiuFirstPartyTurnFromContext(c)
	if turn == nil || turn.stickyHash == "" || resp == nil || !xiuClassHasToolChain(turn.class) {
		return
	}
	rdb := s.xiuRedis()
	if rdb == nil {
		return
	}
	observed := xiuObservedMessageFromContext(c)
	if observed.ID == "" || observed.StopReason == "" {
		return
	}
	st := xiuConvState{LastMain: xiuConvAnchor{
		RequestID: xiuTelemetryResponseRequestID(resp.Header), MessageID: observed.ID, StopReason: observed.StopReason,
		ToolNames: observed.ToolNames, ToolUseIDs: observed.ToolUseIDs, EndedAtMs: xiuNowMs(),
	}}
	raw, err := json.Marshal(st)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	parent := xiuToolParentHash(observed.ToolUseIDs)
	if parent == "" {
		return
	} // no reliable parent identifier for text-only branches
	if err := xiuStoreParentScript.Run(ctx, rdb, []string{xiuSelectedBillingKey(turn.accountID, turn.stickyHash) + ":parents"}, parent, raw, int64((2*time.Hour)/time.Second)).Err(); err != nil {
		slog.Warn("xiu.billing.record_failed", "account_id", turn.accountID, "error", err)
	}
}

func xiuFirstPartyTurnFromContext(c *gin.Context) *xiuFirstPartyTurn {
	if c == nil {
		return nil
	}
	v, _ := c.Get(xiuFirstPartyCtxKey)
	t, _ := v.(*xiuFirstPartyTurn)
	return t
}

func xiuObservedMessageFromContext(c *gin.Context) xiuObservedMessage {
	if c == nil {
		return xiuObservedMessage{}
	}
	v, _ := c.Get(upstreamResponseModelObserverContextKey)
	o, _ := v.(*upstreamResponseModelObserver)
	if o == nil {
		return xiuObservedMessage{}
	}
	return o.xiuMessage
}

// Bound per-session state and never let a late duplicate replace a parent.
var xiuStoreParentScript = redis.NewScript(`
if redis.call('HLEN',KEYS[1])>=256 and redis.call('HEXISTS',KEYS[1],ARGV[1])==0 then return 0 end
redis.call('HSETNX',KEYS[1],ARGV[1],ARGV[2]);redis.call('EXPIRE',KEYS[1],ARGV[3]);return 1`)

func xiuToolParentHash(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id == "" || seen[id] {
			return ""
		}
		seen[id] = true
	}
	ids = append([]string(nil), ids...)
	sort.Strings(ids)
	raw, _ := json.Marshal(ids)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
