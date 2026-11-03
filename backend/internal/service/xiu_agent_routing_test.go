//go:build unit

package service

import (
	"context"
	"fmt"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/stretchr/testify/require"
)

// Exercise the real legacy and load-aware schedulers. Parent affinity must never
// bypass account eligibility or let a child's fallback replace the main route.
func TestXiuAgentParentAffinityHonorsSchedulerEligibility(t *testing.T) {
	for _, load := range []bool{false, true} {
		for _, force := range []bool{false, true} {
			for _, scenario := range []string{"available", "disabled", "wrong-group", "wrong-model", "excluded", "existing-child"} {
				t.Run(fmt.Sprintf("load=%t/force=%t/%s", load, force, scenario), func(t *testing.T) {
					group := &Group{ID: 17, Platform: PlatformAnthropic, Status: StatusActive, Hydrated: true}
					model := "claude-sonnet-4-5"
					repo := &mockAccountRepoForPlatform{accounts: []Account{
						{ID: 41, Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Priority: 0, Concurrency: 5, AccountGroups: []AccountGroup{{GroupID: group.ID}}, Credentials: map[string]any{"model_mapping": map[string]any{model: model}}},
						{ID: 42, Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Priority: 9, Concurrency: 5, AccountGroups: []AccountGroup{{GroupID: group.ID}}, Credentials: map[string]any{"model_mapping": map[string]any{model: model}}},
					}, accountsByID: map[int64]*Account{}}
					var excluded map[int64]struct{}
					switch scenario {
					case "disabled":
						repo.accounts[1].Schedulable = false
					case "wrong-group":
						repo.accounts[1].AccountGroups = []AccountGroup{{GroupID: 18}}
					case "wrong-model":
						repo.accounts[1].Credentials["model_mapping"] = map[string]any{"claude-haiku-4-5": "claude-haiku-4-5"}
					case "excluded":
						excluded = map[int64]struct{}{42: {}}
					}
					for i := range repo.accounts {
						repo.accountsByID[repo.accounts[i].ID] = &repo.accounts[i]
					}
					// This repository stub does not filter group membership. Match the
					// real group query's candidate pool, while GetByID can still expose
					// the stale parent binding for the legacy eligibility check.
					if scenario == "wrong-group" {
						repo.accounts = repo.accounts[:1]
					}
					cache := &xiuParentRoutingCache{bindings: map[string]int64{}}
					cfg := testConfig()
					cfg.Gateway.Scheduling.LoadBatchEnabled = load
					svc := &GatewayService{accountRepo: repo, groupRepo: &mockGroupRepoForGateway{groups: map[int64]*Group{17: group}}, cache: cache, cfg: cfg}
					if load {
						svc.concurrencyService = NewConcurrencyService(stubConcurrencyCache{})
					}
					parsed, err := ParseGatewayRequest(NewRequestBodyRef(xiuSelectedTestBody(t, false)), PlatformAnthropic)
					require.NoError(t, err)
					parsed.SessionContext = &SessionContext{APIKeyID: 7, UserID: 9, RequestClass: "main"}
					mainKey := svc.GenerateSessionHash(parsed)
					cache.bindings[fmt.Sprintf("17/%s", mainKey)] = 42
					parsed.SessionContext.RequestClass, parsed.SessionContext.AgentID = "subagent", "child-agent"
					childKey := svc.GenerateSessionHash(parsed)
					if scenario == "existing-child" {
						cache.bindings[fmt.Sprintf("17/%s", childKey)] = 41
					}
					ctx := svc.WithClaudeCodeParentRouting(context.Background(), &group.ID, parsed)
					if force {
						ctx = context.WithValue(ctx, ctxkey.ForcePlatform, PlatformAnthropic)
					}
					result, err := svc.SelectAccountWithLoadAwareness(ctx, &group.ID, childKey, model, excluded, "", 9)
					require.NoError(t, err)
					require.NotNil(t, result)
					if result.ReleaseFunc != nil {
						defer result.ReleaseFunc()
					}
					want := int64(41)
					if scenario == "available" {
						want = 42
					}
					require.Equal(t, want, result.Account.ID)
					require.NoError(t, svc.BindStickySessionAfterProfitAdmission(ctx, &group.ID, childKey, result.Account.ID))
					require.Equal(t, want, cache.bindings[fmt.Sprintf("17/%s", childKey)])
					require.Equal(t, int64(42), cache.bindings[fmt.Sprintf("17/%s", mainKey)])
				})
			}
		}
	}
}
