package service

import "testing"

func TestXiuClassifyAuthFailure(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{
			name:   "verification_required 需二次验证",
			status: 403,
			body:   `{"type":"error","error":{"type":"permission_error","message":"please verify","details":{"error_code":"verification_required"}}}`,
			want:   xiuHealthVerificationRequired,
		},
		{
			name:   "verification_required 仅 403 认，401 不认",
			status: 401,
			body:   `{"error":{"type":"permission_error","details":{"error_code":"verification_required"}}}`,
			want:   xiuHealthTokenError, // 落到 401 兜底
		},
		{
			name:   "org 被禁用按 message",
			status: 403,
			body:   `{"error":{"type":"permission_error","message":"This organization has been disabled."}}`,
			want:   xiuHealthOrgNotAllowed,
		},
		{
			name:   "org 被禁用按 error.type",
			status: 403,
			body:   `{"error":{"type":"oauth_org_not_allowed","message":"x"}}`,
			want:   xiuHealthOrgNotAllowed,
		},
		{
			name:   "account on hold",
			status: 403,
			body:   `{"error":{"type":"permission_error","message":"Your account is on hold"}}`,
			want:   xiuHealthAccountOnHold,
		},
		{
			name:   "token 被吊销 401",
			status: 401,
			body:   `{"error":{"type":"authentication_error","message":"OAuth token has been revoked"}}`,
			want:   xiuHealthRevoked,
		},
		{
			name:   "泛化 401 归 token_error",
			status: 401,
			body:   `{"error":{"type":"authentication_error","message":"invalid bearer token"}}`,
			want:   xiuHealthTokenError,
		},
		{
			name:   "泛化 403 不猜，返回空",
			status: 403,
			body:   `{"error":{"type":"permission_error","message":"forbidden"}}`,
			want:   "",
		},
		{
			name:   "非 401/403 一律空（429 另有处置）",
			status: 429,
			body:   `{"error":{"type":"rate_limit_error","message":"slow down"}}`,
			want:   "",
		},
		{
			name:   "空 body 的 401 仍归 token_error",
			status: 401,
			body:   "",
			want:   xiuHealthTokenError,
		},
		{
			name:   "非法 JSON 的 403 不崩，返回空",
			status: 403,
			body:   "not-json<html>",
			want:   "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := xiuClassifyAuthFailure(tc.status, []byte(tc.body))
			if got != tc.want {
				t.Fatalf("status=%d body=%q: got %q, want %q", tc.status, tc.body, got, tc.want)
			}
		})
	}
}
