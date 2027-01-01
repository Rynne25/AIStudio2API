package aistudio

import "testing"

func TestClassifyDailyQuotaErrorText(t *testing.T) {
	cases := []struct {
		name      string
		errText   string
		wantKind  string
		wantLimit int64
	}{
		{
			name:      "free daily requests per user",
			errText:   "AI Studio GenerateContent 返回 HTTP 429、协议错误码 8: You exceeded your current quota\n* Quota exceeded for metric: generativelanguage.googleapis.com/generate_requests_per_model_per_user, limit: 50, model: gemini-helium, description: Generate content requests per user per day limit exceeded. See https://aistudio.google.com/docs/rate-limits.",
			wantKind:  "rpd",
			wantLimit: 50,
		},
		{
			name:      "daily input tokens per user",
			errText:   "AI Studio GenerateContent 返回 HTTP 429、协议错误码 8: You exceeded your current quota\n* Quota exceeded for metric: generativelanguage.googleapis.com/generate_content_tokens_per_model_per_user, model: gemini-3.8-flash, description: Generate content tokens per user per day limit exceeded. See https://aistudio.google.com/docs/rate-limits.",
			wantKind:  "tpd",
			wantLimit: 0,
		},
		{
			name:      "pro plan usage limit with reset",
			errText:   "AI Studio GenerateContent 返回 HTTP 429、协议错误码 8: You've reached your usage limit for this model (resets in 1 hour, 39 minutes). Retry with an alternative Gemini model or upgrade your Google AI plan for higher limits.",
			wantKind:  "tpd",
			wantLimit: 0,
		},
		{
			name:      "plan usage limit without reset duration",
			errText:   "AI Studio GenerateContent 返回 HTTP 429、协议错误码 8: You've reached your usage limit for this model.",
			wantKind:  "tpd",
			wantLimit: 0,
		},
		{
			name:      "search grounding per user limit is separate",
			errText:   "AI Studio GenerateContent 返回 HTTP 429、协议错误码 8: * Quota exceeded for metric: generativelanguage.googleapis.com/search_grounding_request_per_project_per_day_per_user, limit: 500, description: Search requests per user per day limit exceeded.",
			wantKind:  "other",
			wantLimit: 0,
		},
		{
			name:      "rpm short limit",
			errText:   "AI Studio GenerateContent 返回 HTTP 429、协议错误码 8: * Quota exceeded for metric: generativelanguage.googleapis.com/generate_requests_per_model_per_user, limit: 10, model: gemini-4-neon, description: Generate content requests per user per minute limit exceeded.",
			wantKind:  "other",
			wantLimit: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kind, limit := ClassifyDailyQuotaErrorText(tc.errText)
			if kind != tc.wantKind || limit != tc.wantLimit {
				t.Fatalf("ClassifyDailyQuotaErrorText() = (%q, %d), want (%q, %d)", kind, limit, tc.wantKind, tc.wantLimit)
			}
		})
	}
}
