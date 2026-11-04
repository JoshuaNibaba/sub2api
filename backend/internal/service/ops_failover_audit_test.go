package service

import (
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestFailoverDecisionEnrichesExistingEventAndSurvivesQueue(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	account := &Account{ID: 5, Name: "account-five", Platform: PlatformAnthropic}
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		AtUnixMs: 1000, AccountID: 5, UpstreamStatusCode: 429, UpstreamRequestID: "upstream-1",
		ProxyName: "direct/no_proxy", Message: "Too many requests per minute",
	})
	err := newGatewayFailoverError(&Account{ID: 5, Name: account.Name, Platform: PlatformAnthropic, Type: AccountTypeOAuth}, 429, nil, []byte(`{"error":{"message":"Too many requests per minute"}}`))
	RecordOpsFailoverDecision(c, account, err, "switch_account")
	RecordOpsFailoverSelection(c, 6)
	RecordOpsFailoverSelection(c, 7)
	value, _ := c.Get(OpsUpstreamErrorsKey)
	events := value.([]*OpsUpstreamErrorEvent)
	require.Len(t, events, 1, "annotation must not create a duplicate upstream error")
	require.EqualValues(t, 6, events[0].NextAccountID, "later selections cannot rewrite the attempt's first destination")
	entry := &OpsInsertErrorLogInput{UpstreamErrors: events}
	require.NoError(t, SanitizeOpsUpstreamErrorsForQueue(entry))
	require.NotNil(t, entry.UpstreamErrorsJSON)
	persisted, parseErr := ParseOpsUpstreamErrors(*entry.UpstreamErrorsJSON)
	require.NoError(t, parseErr)
	require.Len(t, persisted, 1)
	require.Equal(t, "upstream-1", persisted[0].UpstreamRequestID)
	require.Equal(t, "message:requests per minute", persisted[0].RateLimitEvidence)
	require.Equal(t, Anthropic429Transient, persisted[0].RateLimitClass)
	require.Equal(t, "switch_account", persisted[0].FailoverDecision)
	require.EqualValues(t, 6, persisted[0].NextAccountID)
	require.EqualValues(t, 1000, persisted[0].AtUnixMs)
}
