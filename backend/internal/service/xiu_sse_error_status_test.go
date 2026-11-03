package service

import (
	"github.com/stretchr/testify/require"
	"testing"
)

func TestXiuSSEErrorStatusKnownAndUnknown(t *testing.T) {
	for typ, want := range map[string]int{"invalid_request_error": 400, "authentication_error": 401, "billing_error": 402, "permission_error": 403, "not_found_error": 404, "request_too_large": 413, "rate_limit_error": 429, "api_error": 500, "overloaded_error": 529, "new_error": 502} {
		require.Equal(t, want, xiuSSEErrorStatus([]byte(`{"type":"error","error":{"type":"`+typ+`"}}`)), typ)
	}
	require.Equal(t, 502, xiuSSEErrorStatus([]byte(`not json`)))
}
