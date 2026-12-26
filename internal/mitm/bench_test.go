package mitm

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func buildBenchAntigravityPayload(turns, toolCount int) []byte {
	contents := make([]any, 0, turns*2)
	sampleText := strings.Repeat("func processRequest(ctx context.Context, payload []byte) error { return nil }\n", 35)
	for i := range turns {
		contents = append(contents,
			map[string]any{
				"role": "user",
				"parts": []any{
					map[string]any{"text": fmt.Sprintf("Turn %d user prompt:\n%s", i, sampleText)},
				},
			},
			map[string]any{
				"role": "model",
				"parts": []any{
					map[string]any{"text": fmt.Sprintf("Turn %d assistant analysis:\n%s", i, sampleText)},
				},
			},
		)
	}
	decls := make([]any, 0, toolCount)
	for i := range toolCount {
		decls = append(decls, map[string]any{
			"name":        fmt.Sprintf("tool_action_%d", i),
			"description": strings.Repeat("Execute workspace operation with structured inputs and outputs. ", 5),
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":    map[string]any{"type": "string", "description": "Absolute target path on disk"},
					"content": map[string]any{"type": "string", "description": "Payload body to write or inspect"},
				},
				"required": []string{"path"},
			},
		})
	}
	envelope := map[string]any{
		"model":   "MODEL_PLACEHOLDER_M906",
		"project": "projects/bench-project/locations/us-central1",
		"metadata": map[string]any{
			"ideVersion": "1.99.0",
			"platform":   "WINDOWS",
		},
		"request": map[string]any{
			"contents": contents,
			"tools": []any{
				map[string]any{"functionDeclarations": decls},
			},
			"generationConfig": map[string]any{
				"temperature":     0.2,
				"maxOutputTokens": 8192,
				"thinkingConfig": map[string]any{
					"thinkingLevel":  "XHIGH",
					"thinkingBudget": -1,
				},
			},
		},
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		panic(err)
	}
	return raw
}

func BenchmarkUnwrapEnvelope_LargePayload(b *testing.B) {
	raw := buildBenchAntigravityPayload(20, 20)
	res := Resolution{Model: "gemini-4-neon", ThinkingLevel: "xhigh"}
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out, err := UnwrapEnvelope(raw, res)
		if err != nil || len(out) == 0 {
			b.Fatalf("UnwrapEnvelope failed: err=%v len=%d", err, len(out))
		}
	}
}

func BenchmarkUnwrapEnvelope_NoThinkingOverride(b *testing.B) {
	raw := buildBenchAntigravityPayload(20, 20)
	// Strip thinkingConfig so unwrap is pure extraction.
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	delete(m["request"].(map[string]any)["generationConfig"].(map[string]any), "thinkingConfig")
	cleanRaw, _ := json.Marshal(m)

	res := Resolution{Model: "gemini-4-neon"}
	b.SetBytes(int64(len(cleanRaw)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out, err := UnwrapEnvelope(cleanRaw, res)
		if err != nil || len(out) == 0 {
			b.Fatalf("UnwrapEnvelope failed: err=%v len=%d", err, len(out))
		}
	}
}

func BenchmarkRewritePassthroughBody_LargePayload(b *testing.B) {
	raw := buildBenchAntigravityPayload(20, 20)
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out := RewritePassthroughBody(raw, "gemini-4-carbon")
		if len(out) == 0 {
			b.Fatal("empty rewrite output")
		}
	}
}

func BenchmarkGatewayHandleModelEndpoint_LocalLarge(b *testing.B) {
	raw := buildBenchAntigravityPayload(20, 20)
	resolver, err := NewModelResolver("")
	if err != nil {
		b.Fatal(err)
	}
	resolver.SetData(
		map[string]string{"gemini-4-argon-extra": "aistudio2api/gemini-4-neon(extra)"},
		[]CustomModel{{
			ID:             "9r-gemini-4-neon",
			DisplayName:    "Gemini 4 Neon",
			TargetModel:    "aistudio2api/gemini-4-neon",
			ThinkingLevels: []string{"low", "medium", "high", "xhigh"},
			Enabled:        true,
		}},
		nil,
		PlaceholderMap{"MODEL_PLACEHOLDER_M906": "9r-gemini-4-neon-xhigh"},
	)
	gw := &Gateway{
		cfg:      Config{Dir: ""},
		resolver: resolver,
		geminiHandler: func(w http.ResponseWriter, r *http.Request, model, method string) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]}}],"usageMetadata":{"candidatesTokenCount":12}}`))
		},
	}

	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent", bytes.NewReader(raw))
		req.Host = "daily-cloudcode-pa.googleapis.com"
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		gw.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("unexpected status %d", rec.Code)
		}
	}
}

func BenchmarkEnvelopeWriter_SSEStream200Chunks(b *testing.B) {
	chunks := make([][]byte, 200)
	for i := range chunks {
		text := fmt.Sprintf("Streaming token chunk #%d with typical assistant markdown output and code identifiers.", i)
		if i == len(chunks)-1 {
			chunks[i] = []byte(fmt.Sprintf("data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":%q}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":4000,\"candidatesTokenCount\":512}}\n\n", text))
		} else {
			chunks[i] = []byte(fmt.Sprintf("data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":%q}]}}]}\n\n", text))
		}
	}
	totalBytes := 0
	for _, c := range chunks {
		totalBytes += len(c)
	}

	b.SetBytes(int64(totalBytes))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		w := discardResponseWriter{header: make(http.Header)}
		ew := NewEnvelopeWriter(w, true, false)
		for _, c := range chunks {
			_, _ = ew.Write(c)
		}
		if err := ew.Finish(); err != nil {
			b.Fatal(err)
		}
		if ew.CompletionTokens() != 512 {
			b.Fatalf("expected 512 tokens, got %d", ew.CompletionTokens())
		}
	}
}

type discardResponseWriter struct {
	header http.Header
}

func (d discardResponseWriter) Header() http.Header         { return d.header }
func (d discardResponseWriter) WriteHeader(int)             {}
func (d discardResponseWriter) Write(p []byte) (int, error) { return len(p), nil }

func BenchmarkModelResolver_Resolve(b *testing.B) {
	r, err := NewModelResolver("")
	if err != nil {
		b.Fatal(err)
	}
	r.SetData(
		map[string]string{
			"gemini-4-argon-extra":     "aistudio2api/gemini-4-neon(extra)",
			"gemini-4-hydrogen-medium": "aistudio2api/gemini-4-hydrogen(medium)",
			"claude-opus-5-5":          "ag/claude-opus-5-5",
		},
		[]CustomModel{{
			ID:             "9r-gemini-4-neon",
			DisplayName:    "Gemini 4 Neon",
			TargetModel:    "aistudio2api/gemini-4-neon",
			ThinkingLevels: []string{"low", "medium", "high", "xhigh"},
			Enabled:        true,
		}},
		nil,
		PlaceholderMap{"MODEL_PLACEHOLDER_M906": "9r-gemini-4-neon-xhigh"},
	)

	inputs := []struct {
		model string
		level any
	}{
		{"models/MODEL_PLACEHOLDER_M906", nil},
		{"gemini-4-argon-xhigh", nil},
		{"gemini-default", nil},
		{"tab_flash_lite", nil},
		{"gemini-4-carbon", "HIGH"},
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		in := inputs[i%len(inputs)]
		_ = r.Resolve(in.model, in.level)
	}
}

func BenchmarkHostsManager_Status(b *testing.B) {
	dir := b.TempDir()
	hostsPath := filepath.Join(dir, "hosts")
	content := strings.Repeat("# comment line in hosts file\r\n", 40) +
		"127.0.0.1 localhost\r\n" +
		hostsMarkerStart + "\r\n" +
		"127.0.0.1 daily-cloudcode-pa.googleapis.com\r\n" +
		"::1 daily-cloudcode-pa.googleapis.com\r\n" +
		"127.0.0.1 cloudcode-pa.googleapis.com\r\n" +
		"::1 cloudcode-pa.googleapis.com\r\n" +
		hostsMarkerEnd + "\r\n"
	if err := os.WriteFile(hostsPath, []byte(content), 0o644); err != nil {
		b.Fatal(err)
	}
	hm := NewHostsManager(hostsPath)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		st, err := hm.Status()
		if err != nil || !st.ManagedActive {
			b.Fatalf("unexpected status: %+v err=%v", st, err)
		}
	}
}
