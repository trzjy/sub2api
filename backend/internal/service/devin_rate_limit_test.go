//go:build unit

package service

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIsDevinUpstreamRateLimited(t *testing.T) {
	devinAccount := &Account{ID: 992, Platform: PlatformDevin}
	rateLimitPayload := []byte(`{"error":{"code":"resource_exhausted","message":"You are hitting the free model rate limit. Please wait or upgrade."}}`)

	tests := []struct {
		name    string
		account *Account
		body    []byte
		want    bool
	}{
		{
			name:    "devin resource_exhausted free model rate limit",
			account: devinAccount,
			body:    rateLimitPayload,
			want:    true,
		},
		{
			name:    "devin failed_precondition quota exhausted",
			account: devinAccount,
			body:    []byte(`{"error":{"code":"failed_precondition","message":"Your daily usage quota has been exhausted."}}`),
			want:    false,
		},
		{
			name:    "non-devin platform",
			account: &Account{ID: 1, Platform: PlatformOpenAI},
			body:    rateLimitPayload,
			want:    false,
		},
		{
			name:    "non-json body",
			account: devinAccount,
			body:    []byte(`not-json-at-all`),
			want:    false,
		},
		{
			name:    "message without rate limit",
			account: devinAccount,
			body:    []byte(`{"error":{"code":"resource_exhausted","message":"some other upstream failure"}}`),
			want:    false,
		},
		{
			name:    "case insensitive code and message",
			account: devinAccount,
			body:    []byte(`{"error":{"code":"RESOURCE_EXHAUSTED","message":"FREE MODEL RATE LIMIT reached"}}`),
			want:    true,
		},
		{
			name:    "nil account",
			account: nil,
			body:    rateLimitPayload,
			want:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, isDevinUpstreamRateLimited(tt.account, tt.body))
		})
	}
}

func TestHandleOpenAIAccountUpstreamErrorDevinRateLimit(t *testing.T) {
	repo := &devinQuotaRepoStub{}
	svc := &OpenAIGatewayService{accountRepo: repo}
	account := &Account{ID: 992, Platform: PlatformDevin}
	body := []byte(`{"error":{"code":"resource_exhausted","message":"You are hitting the free model rate limit."}}`)

	got := svc.handleOpenAIAccountUpstreamError(context.Background(), account, http.StatusOK, nil, body)

	require.True(t, got, "devin rate limit must return true so the handler fails over to the next account")
	require.Empty(t, repo.calls, "rate limit is request-scoped: must not park the account or trigger any cooldown")
}
