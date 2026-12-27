package api

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/tokensaver"
)

type stubPublicTokenSaver struct {
	enabled bool
	calls   int
	format  string
}

func (s *stubPublicTokenSaver) EnabledForPublicAPI() bool {
	return s.enabled
}

func (s *stubPublicTokenSaver) ApplyPublicJSON(body []byte, format, _ string, bypassHeader, _ string) ([]byte, bool) {
	if bypassHeader == "off" {
		return body, false
	}
	s.calls++
	s.format = format
	return []byte(`{"compressed":true}`), true
}

func TestTokenSaverMiddleware(t *testing.T) {
	ts := &stubPublicTokenSaver{enabled: true}
	var gotBody string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.WriteHeader(http.StatusOK)
	})
	handler := tokenSaverMiddleware(ts, next)

	t.Run("compresses supported POST JSON endpoints", func(t *testing.T) {
		cases := []struct {
			path   string
			format string
		}{
			{"/v1/chat/completions", tokensaver.FormatOpenAI},
			{"/v1/responses", tokensaver.FormatResponses},
			{"/v1/messages", tokensaver.FormatAnthropic},
			{"/v1beta/models/gemini-2.5-pro:generateContent", tokensaver.FormatGemini},
		}
		for _, tc := range cases {
			ts.calls = 0
			req := httptest.NewRequest(http.MethodPost, tc.path, bytes.NewBufferString(`{"hello":"world"}`))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if ts.calls != 1 || ts.format != tc.format {
				t.Fatalf("path %s: calls=%d format=%q", tc.path, ts.calls, ts.format)
			}
			if gotBody != `{"compressed":true}` {
				t.Fatalf("path %s: unexpected body %q", tc.path, gotBody)
			}
		}
	})

	t.Run("respects X-Token-Saver off bypass", func(t *testing.T) {
		ts.calls = 0
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"raw":1}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Token-Saver", "off")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if ts.calls != 0 || gotBody != `{"raw":1}` {
			t.Fatalf("expected bypass, calls=%d body=%q", ts.calls, gotBody)
		}
	})

	t.Run("skips multipart upload and disabled mode", func(t *testing.T) {
		ts.calls = 0
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`--boundary`))
		req.Header.Set("Content-Type", "multipart/form-data; boundary=boundary")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if ts.calls != 0 {
			t.Fatalf("expected multipart skipped, calls=%d", ts.calls)
		}

		ts.enabled = false
		req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"raw":2}`))
		req2.Header.Set("Content-Type", "application/json")
		rec2 := httptest.NewRecorder()
		handler.ServeHTTP(rec2, req2)
		if ts.calls != 0 || gotBody != `{"raw":2}` {
			t.Fatalf("expected disabled middleware to pass through, calls=%d", ts.calls)
		}
	})
}
