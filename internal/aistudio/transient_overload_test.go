package aistudio

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestIsTransientOverloadError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"503", &RPCError{StatusCode: http.StatusServiceUnavailable, Message: "high demand"}, true},
		{"529", &RPCError{StatusCode: 529, Message: "overloaded"}, true},
		{"502", &RPCError{StatusCode: http.StatusBadGateway, Message: "bad gateway"}, true},
		{"504", &RPCError{StatusCode: http.StatusGatewayTimeout, Message: "timeout"}, true},
		{"grpc14", &RPCError{StatusCode: http.StatusInternalServerError, Code: 14, Message: "UNAVAILABLE"}, true},
		{"429", &RPCError{StatusCode: http.StatusTooManyRequests, Message: "quota"}, false},
		{"401", &RPCError{StatusCode: http.StatusUnauthorized, Message: "unauth"}, false},
	}
	for _, tc := range cases {
		if got := isTransientOverloadError(tc.err); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestPinnedTransientOverloadRetriesWithoutCooldownPoisoning(t *testing.T) {
	model := Model{
		ID:           "gemini-4-hydrogen",
		Methods:      []string{"generateContent"},
		Capabilities: map[string]bool{"chat_model": true},
	}
	accounts := []*Account{
		{ID: "pinned@example.com", Config: AccountConfig{Label: "p", Enabled: true}, State: AccountReady, Models: []Model{model}},
	}
	pool := NewAccountPool(accounts, 1)
	svc := &PooledService{pool: pool}
	sel := AccountSelection{
		ModelID:   model.ID,
		Method:    "generateContent",
		AccountID: "pinned@example.com",
	}

	calls := 0
	res, err := withAccountAttempts(context.Background(), svc, sel, model.ID, func(ctx context.Context, accountID string) (string, error) {
		calls++
		if calls == 1 {
			return "", &RPCError{
				Method:     "GenerateContent",
				StatusCode: http.StatusServiceUnavailable,
				Message:    "This model is currently experiencing high demand.",
				RetryDelay: 10 * time.Millisecond,
			}
		}
		return "ok", nil
	})
	if err != nil {
		t.Fatalf("expected retry to succeed, got err: %v", err)
	}
	if res != "ok" || calls != 2 {
		t.Fatalf("got res=%q calls=%d, want res=ok calls=2", res, calls)
	}
	if until := pool.AccountCooldownUntil("pinned@example.com", model.ID); !until.IsZero() {
		t.Fatalf("expected pinned account not to be cooled down on 503, got cooldown until %v", until)
	}
}
