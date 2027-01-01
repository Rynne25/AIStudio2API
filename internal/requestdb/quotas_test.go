package requestdb

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

func TestStoreQuotasIncludesPlanUsageLimitEmpiricalTokens(t *testing.T) {
	path := filepath.Join(t.TempDir(), "requests.db")
	logs := func(level, message string, attrs ...any) { t.Errorf("%s %s %v", level, message, attrs) }
	store, err := Open(path, logs)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	loc, err := time.LoadLocation(pacificQuotaTZ)
	if err != nil {
		t.Fatal(err)
	}
	hitTime := time.Date(2026, 12, 31, 22, 20, 0, 0, loc)
	okTime := hitTime.Add(-30 * time.Minute)
	nextDayHit := time.Date(2027, 1, 1, 0, 30, 0, 0, loc)

	records := []Row{
		{
			ID:          "pro-ok-1",
			Time:        okTime,
			Protocol:    "openai",
			Path:        "/v1/chat/completions",
			Model:       "gemini-helium",
			Account:     "pro@example.com",
			Status:      200,
			State:       "completed",
			InputTokens: 8400000,
		},
		{
			ID:          "free-fallback-after-pro-limit",
			Time:        hitTime,
			Protocol:    "openai",
			Path:        "/v1/chat/completions",
			Model:       "gemini-helium",
			Account:     "free@example.com",
			Status:      200,
			State:       "completed",
			InputTokens: 120000,
			Attempts: []api.RequestAttempt{
				{
					Account: "pro@example.com",
					Tier:    "Pro",
					Model:   "gemini-helium",
					Error:   "AI Studio GenerateContent 返回 HTTP 429、协议错误码 8: You've reached your usage limit for this model (resets in 1 hour, 39 minutes).",
				},
			},
		},
		{
			ID:       "free-rpd-hit",
			Time:     hitTime.Add(time.Minute),
			Protocol: "openai",
			Path:     "/v1/chat/completions",
			Model:    "gemini-helium",
			Account:  "free@example.com",
			Status:   429,
			State:    "failed",
			Error:    "Quota exceeded for metric: generativelanguage.googleapis.com/generate_requests_per_model_per_user, limit: 50, model: gemini-helium, description: Generate content requests per user per day limit exceeded.",
			Attempts: []api.RequestAttempt{
				{
					Account: "free@example.com",
					Tier:    "Free",
					Model:   "gemini-helium",
					Error:   "AI Studio GenerateContent 返回 HTTP 429、协议错误码 8: Quota exceeded for metric: generativelanguage.googleapis.com/generate_requests_per_model_per_user, limit: 50, model: gemini-helium, description: Generate content requests per user per day limit exceeded.",
				},
			},
		},
		{
			ID:       "pro-hit-without-usage",
			Time:     nextDayHit,
			Protocol: "openai",
			Path:     "/v1/chat/completions",
			Model:    "gemini-helium",
			Account:  "zero@example.com",
			Status:   429,
			State:    "failed",
			Error:    "AI Studio GenerateContent 返回 HTTP 429、协议错误码 8: You've reached your usage limit for this model (resets in 2 hours).",
			Attempts: []api.RequestAttempt{
				{
					Account: "zero@example.com",
					Tier:    "Pro",
					Model:   "gemini-helium",
					Error:   "AI Studio GenerateContent 返回 HTTP 429、协议错误码 8: You've reached your usage limit for this model (resets in 2 hours).",
				},
			},
		},
	}
	for _, rec := range records {
		store.Record(rec)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(path, logs)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	report, err := store.Quotas(context.Background(), nextDayHit.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Limits) != 2 {
		t.Fatalf("Limits len=%d want 2: %+v", len(report.Limits), report.Limits)
	}

	var gotPro, gotFree *api.QuotaLimit
	for i := range report.Limits {
		item := &report.Limits[i]
		switch item.Account {
		case "pro@example.com":
			gotPro = item
		case "free@example.com":
			gotFree = item
		case "zero@example.com":
			t.Fatalf("unexpected limit entry for zero-token day: %+v", *item)
		}
	}
	if gotPro == nil || gotPro.Tier != "Pro" || gotPro.InputTokens != 8400000 || gotPro.Requests != 0 {
		t.Fatalf("gotPro=%+v want Tier=Pro InputTokens=8400000 Requests=0", gotPro)
	}
	if gotFree == nil || gotFree.Tier != "Free" || gotFree.Requests != 50 || gotFree.InputTokens != 0 {
		t.Fatalf("gotFree=%+v want Tier=Free Requests=50 InputTokens=0", gotFree)
	}
	if len(report.Models) != 1 || report.Models[0].TPDDays != 1 {
		t.Fatalf("Models=%+v want 1 model with TPDDays=1", report.Models)
	}
}
