package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestAnthropicUnknown429SharesNonQuotaBudget(t *testing.T) {
	for _, classes := range [][]service.Anthropic429Class{
		{service.Anthropic429Transient, service.Anthropic429Unknown},
		{service.Anthropic429Unknown, service.Anthropic429Transient},
		{service.Anthropic429Unknown, service.Anthropic429Quota, service.Anthropic429Transient},
		{service.Anthropic429Transient, service.Anthropic429Quota, service.Anthropic429Unknown},
	} {
		t.Run(fmt.Sprint(classes), func(t *testing.T) {
			fs := NewFailoverState(10, false)
			for i, class := range classes {
				err := bounded429(class)
				err.RetryableOnSameAccount = false
				want := FailoverContinue
				last := i == len(classes)-1
				if last {
					want = FailoverExhausted
				}
				require.Equal(t, want, fs.HandleFailoverError(context.Background(), nil, int64(i+1), service.PlatformAnthropic, 10, err))
				require.Equal(t, last, err.Anthropic429Terminal)
				if last {
					rec := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(rec)
					(&GatewayHandler{}).handleFailoverExhausted(c, err, service.PlatformAnthropic, false)
					require.Equal(t, http.StatusBadRequest, rec.Code)
				}
			}
			require.Empty(t, fs.SameAccountRetryCount)
			require.Len(t, fs.anthropicNonQuota429Accounts, 2, "quota errors must not consume the bounded budget")
		})
	}
}

func TestFailoverAuditSeparatesDecisionFromSelection(t *testing.T) {
	fs := NewFailoverState(10, false)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/messages", nil)
	account := &service.Account{ID: 1, Name: "first", Platform: service.PlatformAnthropic}
	err := bounded429(service.Anthropic429Transient)
	err.Anthropic429Evidence = "message:requests per minute"
	require.Equal(t, FailoverContinue, fs.HandleFailoverErrorWithOps(c.Request.Context(), c, nil, account, 0, err))
	value, _ := c.Get(service.OpsUpstreamErrorsKey)
	events := value.([]*service.OpsUpstreamErrorEvent)
	require.Len(t, events, 1)
	require.Equal(t, "switch_account", events[0].FailoverDecision)
	require.Equal(t, "message:requests per minute", events[0].RateLimitEvidence)
	require.Zero(t, events[0].NextAccountID, "a decision is not a successful selection")
	setOpsSelectedAccount(c, 2, service.PlatformAnthropic)
	require.EqualValues(t, 2, events[0].NextAccountID)
	account = &service.Account{ID: 2, Name: "second", Platform: service.PlatformAnthropic}
	unknown := bounded429(service.Anthropic429Unknown)
	unknown.Anthropic429Evidence = "insufficient_evidence"
	require.Equal(t, FailoverExhausted, fs.HandleFailoverErrorWithOps(c.Request.Context(), c, nil, account, 0, unknown))
	value, _ = c.Get(service.OpsUpstreamErrorsKey)
	events = value.([]*service.OpsUpstreamErrorEvent)
	require.Len(t, events, 2)
	require.Equal(t, "exhausted", events[1].FailoverDecision)
	require.Equal(t, service.Anthropic429Unknown, events[1].RateLimitClass)
	require.Equal(t, "insufficient_evidence", events[1].RateLimitEvidence)
	setOpsSelectedAccount(c, 3)
	require.Zero(t, events[1].NextAccountID, "a terminal decision must never acquire a destination")
}
