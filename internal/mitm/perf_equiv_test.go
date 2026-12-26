package mitm

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestScanTopLevelJSONObjectEdgeCases(t *testing.T) {
	valid := `{"model":"models/gemini-4-neon","escaped\"key":"val","request":{"contents":[{"parts":[{"text":"braces { [ } ] and \"quoted\" \\\\ backslash"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"XHIGH"}}},"count":42,"ok":true,"nil":null}`
	got, err := scanTopLevelJSONObject([]byte(valid))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if string(got["model"]) != `"models/gemini-4-neon"` {
		t.Fatalf("unexpected model: %s", got["model"])
	}
	if string(got[`escaped"key`]) != `"val"` {
		t.Fatalf("unexpected escaped key: %s", got[`escaped"key`])
	}
	if string(got["count"]) != "42" || string(got["ok"]) != "true" || string(got["nil"]) != "null" {
		t.Fatalf("unexpected primitive fields: %+v", got)
	}
	inner, err := scanTopLevelJSONObject(got["request"])
	if err != nil {
		t.Fatalf("inner scan failed: %v", err)
	}
	if _, ok := inner["contents"]; !ok {
		t.Fatal("missing contents in inner object")
	}

	if empty, err := scanTopLevelJSONObject([]byte("  { }  ")); err != nil || len(empty) != 0 {
		t.Fatalf("empty object failed: len=%d err=%v", len(empty), err)
	}
	if nullObj, err := scanTopLevelJSONObject([]byte(" null ")); err != nil || nullObj != nil {
		t.Fatalf("null object failed: %v err=%v", nullObj, err)
	}

	invalidCases := []string{
		"",
		"[]",
		`{"a":1} trailing`,
		`{"a":"unterminated`,
		`{"a":1`,
		`{"a" 1}`,
		`{"a": tru}`,
		`{"a": [1, 2}`,
	}
	for _, tc := range invalidCases {
		if _, err := scanTopLevelJSONObject([]byte(tc)); err == nil {
			t.Fatalf("expected error for invalid JSON %q", tc)
		}
	}
}

func TestEnvelopeWriterFastPathEdgeCases(t *testing.T) {
	rec := httptest.NewRecorder()
	ew := NewEnvelopeWriter(rec, true, false)
	// Normal chunk containing escaped "error" text inside a string value should still wrap cleanly.
	_, _ = ew.Write([]byte(`data: {"candidates":[{"content":{"parts":[{"text":"saw \"error\" and \"response\" in text"}]}}]}` + "\n\n"))
	// Already-wrapped chunk carrying nested usageMetadata should not double-wrap and should still record usage.
	_, _ = ew.Write([]byte(`data: {"response":{"candidates":[],"usageMetadata":{"candidatesTokenCount":99}}}` + "\n\n"))
	// Malformed JSON should pass through unwrapped.
	_, _ = ew.Write([]byte("data: {not-valid-json\n\n"))
	if err := ew.Finish(); err != nil {
		t.Fatal(err)
	}
	if ew.CompletionTokens() != 99 {
		t.Fatalf("expected 99 completion tokens, got %d", ew.CompletionTokens())
	}
	out := rec.Body.String()
	if !strings.Contains(out, `data: {"response":{"candidates":[{"content":{"parts":[{"text":"saw \"error\" and \"response\" in text"}]}}]}}`) {
		t.Fatalf("escaped text chunk was not wrapped: %s", out)
	}
	if strings.Contains(out, `{"response":{"response":`) {
		t.Fatalf("already-wrapped response was double-wrapped: %s", out)
	}
	if !strings.Contains(out, "data: {not-valid-json\r\n\r\n") {
		t.Fatalf("malformed chunk was mutated: %q", out)
	}
}

func TestHostsManagerStatusCacheInvalidationOnExternalEdit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hosts")
	if err := os.WriteFile(path, []byte("127.0.0.1 localhost\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	hm := NewHostsManager(path)
	st1, err := hm.Status()
	if err != nil || st1.ExternalEntries || len(st1.ActiveHosts) != 0 {
		t.Fatalf("unexpected initial status: %+v err=%v", st1, err)
	}
	// Mutating returned slice must not corrupt cached status.
	st1.ActiveHosts = append(st1.ActiveHosts, "mutated")
	st2, err := hm.Status()
	if err != nil || len(st2.ActiveHosts) != 0 {
		t.Fatalf("cached status corrupted by caller mutation: %+v", st2)
	}

	// Simulate external tool (9router) editing hosts file directly.
	if err := os.WriteFile(path, []byte("127.0.0.1 localhost\r\n127.0.0.1 daily-cloudcode-pa.googleapis.com\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(path, future, future)

	st3, err := hm.Status()
	if err != nil || !st3.ExternalEntries || len(st3.ActiveHosts) != 1 {
		t.Fatalf("expected cache invalidation on external edit, got %+v err=%v", st3, err)
	}
	// Verify valid JSON round-trip of UnwrapEnvelope with thinkingBudget=-1 omission.
	in := `{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingBudget":-1}}}}`
	unwrapped, err := UnwrapEnvelope([]byte(in), Resolution{})
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(unwrapped, &parsed); err != nil {
		t.Fatal(err)
	}
	tc := parsed["generationConfig"].(map[string]any)["thinkingConfig"].(map[string]any)
	if _, exists := tc["thinkingBudget"]; exists {
		t.Fatalf("expected thinkingBudget -1 omitted, got %+v", tc)
	}
}
