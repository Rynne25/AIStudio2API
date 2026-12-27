package tokensaver

import (
	"encoding/json"
	"fmt"
	"math/bits"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func makeWrappedBody(v map[string]any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func makeToolTurn(callID, name, output string) map[string]any {
	return map[string]any{
		"role": "user",
		"parts": []any{
			map[string]any{
				"functionResponse": map[string]any{
					"id":   callID,
					"name": name,
					"response": map[string]any{
						"output": output,
					},
				},
			},
		},
	}
}

func makeCallTurn(callID, name string, args map[string]any) map[string]any {
	return map[string]any{
		"role": "model",
		"parts": []any{
			map[string]any{
				"functionCall": map[string]any{
					"id":   callID,
					"name": name,
					"args": args,
				},
			},
		},
	}
}

func testConfig(t *testing.T) Config {
	t.Helper()
	cfg := DefaultConfig()
	cfg.EventsPath = filepath.Join(t.TempDir(), "events.jsonl")
	return cfg
}

func TestConfigSaveLoadAtomic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "config.json")
	cfg := DefaultConfig()
	cfg.PonytailLevel = "ultra"
	cfg.ToolDedupMode = "recency"
	cfg.ShortCallSkipEnabled = true
	if err := SaveConfig(path, cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	got, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if got.PonytailLevel != "ultra" || got.ToolDedupMode != "recency" || !got.ShortCallSkipEnabled {
		t.Fatalf("unexpected loaded config: %+v", got)
	}
	missing, err := LoadConfig(filepath.Join(t.TempDir(), "nope.json"))
	if err != nil || !missing.Enabled || missing.ShortCallSkipEnabled {
		t.Fatalf("missing config should return defaults, got %+v err=%v", missing, err)
	}
}

func TestBypassAndDisabled(t *testing.T) {
	cfg := testConfig(t)
	p := NewPipeline(cfg)
	raw := makeWrappedBody(map[string]any{
		"contents": []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": "hello"}}}},
	})
	out, ev, err := p.ApplyGemini(raw, ApplyOptions{BypassHeader: "off"})
	if err != nil || string(out) != string(raw) || ev.EventID != "" {
		t.Fatalf("expected bypass noop, got err=%v ev=%+v", err, ev)
	}
	cfg.Enabled = false
	p.UpdateConfig(cfg)
	out, ev, err = p.ApplyGemini(raw, ApplyOptions{})
	if err != nil || string(out) != string(raw) || ev.EventID != "" {
		t.Fatalf("expected disabled noop, got err=%v ev=%+v", err, ev)
	}
}

func TestCompactPreservesThoughtSignatureAndQuantizesEpoch(t *testing.T) {
	cfg := testConfig(t)
	cfg.EpochThresholdTokens = 100
	cfg.KeepRecentTurns = 4
	cfg.KeepThoughtTurns = 2
	cfg.PonytailEnabled = false
	p := NewPipeline(cfg)

	longOut := strings.Repeat("log line with payload detail 0123456789\n", 80)
	contents := make([]any, 0, 16)
	contents = append(contents, map[string]any{
		"role": "model",
		"parts": []any{
			map[string]any{"thought": true, "text": "safe to drop thought " + strings.Repeat("x", 120)},
			map[string]any{"thought": true, "text": "signed thought", "thoughtSignature": "sig-camel"},
			map[string]any{"thought": true, "text": "signed snake", "thought_signature": "sig-snake"},
			map[string]any{"thought": true, "text": "thought with call", "functionCall": map[string]any{"name": "ping"}},
		},
	})
	for i := 1; i < 16; i++ {
		contents = append(contents, makeToolTurn(fmt.Sprintf("c%d", i), "exec", fmt.Sprintf("turn=%d\n%s", i, longOut)))
	}
	raw := makeWrappedBody(map[string]any{"request": map[string]any{"contents": contents}})
	out, ev, err := p.ApplyGemini(raw, ApplyOptions{Format: "gemini"})
	if err != nil {
		t.Fatalf("ApplyGemini: %v", err)
	}
	if ev.Compact.ThoughtPruned != 1 {
		t.Fatalf("expected exactly 1 pruned thought, got %d", ev.Compact.ThoughtPruned)
	}
	if ev.Compact.FoldedTurns == 0 {
		t.Fatalf("expected folded turns > 0")
	}
	s := string(out)
	for _, want := range []string{"sig-camel", "sig-snake", "thought with call", "[aistudio2api-epoch-compact:"} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %q in compacted output", want)
		}
	}
	// Hybrid cutoff for rawCutoff = 16 - 4 = 12 must quantize to 10 (turn 10 stays unfolded).
	var parsed map[string]any
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("unmarshal out: %v", err)
	}
	outContents := parsed["request"].(map[string]any)["contents"].([]any)
	turn9 := outContents[9].(map[string]any)["parts"].([]any)[0].(map[string]any)["functionResponse"].(map[string]any)["response"].(map[string]any)["output"].(string)
	turn10 := outContents[10].(map[string]any)["parts"].([]any)[0].(map[string]any)["functionResponse"].(map[string]any)["response"].(map[string]any)["output"].(string)
	if !strings.HasPrefix(turn9, "[aistudio2api-epoch-compact:") {
		t.Fatalf("turn 9 should be folded, got %.80q", turn9)
	}
	if strings.HasPrefix(turn10, "[aistudio2api-epoch-compact:") {
		t.Fatalf("turn 10 should remain unfolded by 10-turn quantization")
	}
}

func TestCompactMediaPrune(t *testing.T) {
	cfg := testConfig(t)
	cfg.MediaInlineLimitBytes = 1500
	cfg.MediaTargetBytes = 1300
	cfg.KeepRecentMediaTurns = 1
	cfg.PonytailEnabled = false
	p := NewPipeline(cfg)

	bigB64 := strings.Repeat("AAAA", 400) // 1200 raw bytes; total=2400 > 1500
	contents := []any{
		map[string]any{"role": "user", "parts": []any{map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": bigB64}}}},
		map[string]any{"role": "user", "parts": []any{map[string]any{"inline_data": map[string]any{"mime_type": "image/jpeg", "data": bigB64}}}},
	}
	raw := makeWrappedBody(map[string]any{"contents": contents})
	out, ev, err := p.ApplyGemini(raw, ApplyOptions{})
	if err != nil {
		t.Fatalf("ApplyGemini: %v", err)
	}
	if ev.Compact.PrunedMedia != 1 {
		t.Fatalf("expected 1 media pruned, got %d", ev.Compact.PrunedMedia)
	}
	if !strings.Contains(string(out), "[aistudio2api-media-compact: image/png") {
		t.Fatalf("expected old media replaced with marker")
	}
	if !strings.Contains(string(out), bigB64) {
		t.Fatalf("expected latest media preserved")
	}
}

func TestErrorResponseAndMarkerIdempotency(t *testing.T) {
	cfg := testConfig(t)
	cfg.EpochThresholdTokens = 10
	cfg.KeepRecentTurns = 0
	cfg.CompactStrategy = StrategyAgg
	cfg.PonytailEnabled = false
	p := NewPipeline(cfg)

	longOut := strings.Repeat("fatal failure detail line 0123456789\n", 80)
	markerOut := "[aistudio2api-epoch-compact: already folded]\n" + longOut
	contents := []any{
		map[string]any{
			"role": "user",
			"parts": []any{
				map[string]any{"functionResponse": map[string]any{"name": "cmd", "error": "boom", "response": map[string]any{"output": longOut}}},
				map[string]any{"functionResponse": map[string]any{"name": "cmd", "response": map[string]any{"is_error": true, "output": longOut}}},
				map[string]any{"functionResponse": map[string]any{"name": "cmd", "response": map[string]any{"status": "error", "output": longOut}}},
				map[string]any{"functionResponse": map[string]any{"name": "cmd", "response": map[string]any{"output": markerOut}}},
			},
		},
	}
	raw := makeWrappedBody(map[string]any{"contents": contents})
	out, ev, err := p.ApplyGemini(raw, ApplyOptions{})
	if err != nil {
		t.Fatalf("ApplyGemini: %v", err)
	}
	if ev.Compact.FoldedTurns != 0 || ev.RTK.Hits != 0 || ev.Dedup.Hits != 0 {
		t.Fatalf("error/marker tool responses must be skipped, got ev=%+v", ev)
	}
	if !strings.Contains(string(out), "fatal failure detail line 0123456789") {
		t.Fatalf("error output corrupted")
	}
}

func TestWrapperPrefixPreserved(t *testing.T) {
	cfg := testConfig(t)
	cfg.EpochThresholdTokens = 10
	cfg.KeepRecentTurns = 0
	cfg.CompactStrategy = StrategyAgg
	cfg.PonytailEnabled = false
	p := NewPipeline(cfg)

	prefix := "Created At: 2026-12-25T10:00:00Z\nCompleted At: 2026-12-25T10:00:01Z\n\n"
	body := strings.Repeat("line payload 0123456789abcdef\n", 90)
	raw := makeWrappedBody(map[string]any{
		"contents": []any{makeToolTurn("1", "exec", prefix+body)},
	})
	out, _, err := p.ApplyGemini(raw, ApplyOptions{})
	if err != nil {
		t.Fatalf("ApplyGemini: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	got := parsed["contents"].([]any)[0].(map[string]any)["parts"].([]any)[0].(map[string]any)["functionResponse"].(map[string]any)["response"].(map[string]any)["output"].(string)
	if !strings.HasPrefix(got, prefix+"[aistudio2api-epoch-compact:") {
		t.Fatalf("wrapper prefix not preserved: %.120q", got)
	}
}

func TestShortCallGatingAndAGCompact(t *testing.T) {
	cfg := testConfig(t)
	cfg.ShortCallSkipEnabled = true
	cfg.ShortCallMinChars = 1500
	p := NewPipeline(cfg)

	shortBody := makeWrappedBody(map[string]any{
		"contents": []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": "hi"}}}},
	})
	_, ev, err := p.ApplyGemini(shortBody, ApplyOptions{Model: "gemini-2.5-flash"})
	if err != nil || ev.ShortSkipReason != "short-no-tools" || ev.Ponytail.Active {
		t.Fatalf("expected short-no-tools skip without ponytail, got %+v", ev)
	}

	_, ev, err = p.ApplyGemini(shortBody, ApplyOptions{Model: "gemini-2.5-flash-lite"})
	if err != nil || ev.ShortSkipReason != "flash-lite" {
		t.Fatalf("expected flash-lite skip, got %+v", ev)
	}

	agBody := makeWrappedBody(map[string]any{
		"request": map[string]any{
			"generationConfig": map[string]any{
				"thinkingConfig": map[string]any{"thinkingLevel": "HIGH", "thinkingBudget": 8192},
			},
			"contents": []any{
				map[string]any{"role": "user", "parts": []any{map[string]any{"text": "Write a continuation summary. Wrap your response in <summary></summary> tags."}}},
			},
		},
	})
	out, ev, err := p.ApplyGemini(agBody, ApplyOptions{UserAgent: "antigravity/2.40.1", Format: "antigravity"})
	if err != nil {
		t.Fatalf("agCompact err: %v", err)
	}
	if ev.Ponytail.Active {
		t.Fatalf("ponytail must be suppressed during agCompact")
	}
	s := string(out)
	if !strings.Contains(s, `"thinkingLevel":"LOW"`) || !strings.Contains(s, `"thinkingBudget":1024`) {
		t.Fatalf("expected thinking downgrade, got %s", s)
	}
}

func TestRTKFilters(t *testing.T) {
	t.Run("git-log", func(t *testing.T) {
		var sb strings.Builder
		for i := range 60 {
			fmt.Fprintf(&sb, "commit %040x\nAuthor: Dev <d@e.com>\nDate: Mon Dec 25 2026\n\n    feat: step %d\n    extra body line\n    third line\n    fourth dropped line\n    Signed-off-by: Dev\n\n", i, i)
		}
		out := runRTKFilter(sb.String())
		if out == "" || strings.Contains(out, "Signed-off-by:") || strings.Contains(out, "fourth dropped line") || len(out) >= sb.Len() {
			t.Fatalf("unexpected git-log filter result len=%d/%d", len(out), sb.Len())
		}
	})

	t.Run("git-diff", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString("diff --git a/foo.go b/foo.go\nindex 111..222 100644\n--- a/foo.go\n+++ b/foo.go\n@@ -1,200 +1,200 @@\n")
		for i := range 10 {
			fmt.Fprintf(&sb, " context line %d\n", i)
		}
		for i := range 140 {
			fmt.Fprintf(&sb, "+added line %d\n-removed line %d\n", i, i)
		}
		out := runRTKFilter(sb.String())
		if !strings.Contains(out, "foo.go (+140 -140)") || !strings.Contains(out, "truncated") || !strings.Contains(out, "rtk git diff --no-compact") {
			t.Fatalf("unexpected git-diff output: %.250q", out)
		}
	})

	t.Run("go-test", func(t *testing.T) {
		var sb strings.Builder
		for i := range 30 {
			fmt.Fprintf(&sb, "=== RUN   TestPass%d\n--- PASS: TestPass%d (0.00s)\n", i, i)
		}
		sb.WriteString("=== RUN   TestBoom\n    boom_test.go:12: bad value\n    extra detail\n--- FAIL: TestBoom (0.01s)\nFAIL\tpkg/a\t0.100s\n")
		out := runRTKFilter(sb.String())
		if !strings.Contains(out, "30 passed, 1 failed") || !strings.Contains(out, "TestBoom") {
			t.Fatalf("unexpected go-test output: %q", out)
		}
	})

	t.Run("grep", func(t *testing.T) {
		var sb strings.Builder
		for i := range 25 {
			fmt.Fprintf(&sb, "D:/repo/file.go:%d:matching code snippet number %d\n", i+1, i)
		}
		out := runRTKFilter(sb.String())
		if !strings.Contains(out, "25 matches in 1 files:") || !strings.Contains(out, "+15 more") {
			t.Fatalf("unexpected grep output: %q", out)
		}
	})

	t.Run("ls", func(t *testing.T) {
		in := "total 64\n" +
			"drwxr-xr-x 2 root root 4096 Dec 25 10:00 node_modules\n" +
			"drwxr-xr-x 2 root root 4096 Dec 25 10:00 src\n" +
			strings.Repeat("-rw-r--r-- 1 root root 2048 Dec 25 10:00 main.go\n", 15)
		out := runRTKFilter(in)
		if out == "" || strings.Contains(out, "node_modules") || !strings.Contains(out, "src/") || !strings.Contains(out, "main.go  2.0KB") {
			t.Fatalf("unexpected ls output: %q", out)
		}
	})

	t.Run("dedup-log", func(t *testing.T) {
		in := "start server\n" + strings.Repeat("retrying connection timeout\n", 30) + "ready\n"
		out := runRTKFilter(in)
		if !strings.Contains(out, "retrying connection timeout [x30]") {
			t.Fatalf("unexpected dedup-log output: %q", out)
		}
	})

	t.Run("skip-json", func(t *testing.T) {
		rawJSON := `{"items":[` + strings.Repeat(`"abc",`, 120) + `"end"]}`
		if !isJSONLike(rawJSON) {
			t.Fatalf("expected JSON detection")
		}
		cfg := testConfig(t)
		cfg.RTKEnabled = false
		cfg.PonytailEnabled = false
		p := NewPipeline(cfg)
		body := makeWrappedBody(map[string]any{"contents": []any{makeToolTurn("1", "api", rawJSON)}})
		_, ev, err := p.ApplyGemini(body, ApplyOptions{})
		if err != nil || ev.RTK.Hits != 0 {
			t.Fatalf("valid JSON must skip RTK, got ev=%+v", ev)
		}
	})
}

func TestToolSchemaCompactAndUTCPHint(t *testing.T) {
	cfg := testConfig(t)
	cfg.PonytailEnabled = false
	p := NewPipeline(cfg)

	longUTCPDesc := "UTCP tool " + strings.Repeat("desc ", 110) // > 480 chars
	longNormalDesc := "Normal " + strings.Repeat("desc ", 80)   // > 240 chars
	longParamDesc := "Param " + strings.Repeat("detail ", 40)   // > 120 chars
	body := makeWrappedBody(map[string]any{
		"request": map[string]any{
			"contents": []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": "use tools"}}}},
			"tools": []any{
				map[string]any{
					"functionDeclarations": []any{
						map[string]any{
							"name":        "call_tool_chain",
							"description": longUTCPDesc,
							"parameters": map[string]any{
								"$schema": "https://json-schema.org/draft/2020-12/schema",
								"title":   "Root",
								"type":    "object",
								"properties": map[string]any{
									"code": map[string]any{
										"type":        "string",
										"description": longParamDesc,
										"examples":    []any{"a", "b"},
									},
								},
							},
						},
						map[string]any{
							"name":        "search_tools",
							"description": "find tools",
						},
						map[string]any{
							"name":        "regular_tool",
							"description": longNormalDesc,
						},
					},
				},
			},
		},
	})
	out, ev, err := p.ApplyGemini(body, ApplyOptions{})
	if err != nil {
		t.Fatalf("ApplyGemini: %v", err)
	}
	if !ev.ToolSchema.HasUtcpCodemode || ev.ToolSchema.Hits == 0 {
		t.Fatalf("expected UTCP schema compaction, got %+v", ev.ToolSchema)
	}
	s := string(out)
	if strings.Contains(s, `"$schema"`) || strings.Contains(s, `"examples"`) || strings.Contains(s, `"title"`) {
		t.Fatalf("schema metadata keys were not stripped")
	}
	if !strings.Contains(s, "[UTCP Code Mode]") {
		t.Fatalf("expected UTCP codemode hint injection")
	}
	var parsed map[string]any
	_ = json.Unmarshal(out, &parsed)
	decls := parsed["request"].(map[string]any)["tools"].([]any)[0].(map[string]any)["functionDeclarations"].([]any)
	utcpDesc := decls[0].(map[string]any)["description"].(string)
	regDesc := decls[2].(map[string]any)["description"].(string)
	paramDesc := decls[0].(map[string]any)["parameters"].(map[string]any)["properties"].(map[string]any)["code"].(map[string]any)["description"].(string)
	if len([]rune(utcpDesc)) > 480 || len([]rune(utcpDesc)) <= 240 {
		t.Fatalf("utcp description should cap at 480, got %d", len([]rune(utcpDesc)))
	}
	if len([]rune(regDesc)) > 240 {
		t.Fatalf("regular description should cap at 240, got %d", len([]rune(regDesc)))
	}
	if len([]rune(paramDesc)) > 120 {
		t.Fatalf("param description should cap at 120, got %d", len([]rune(paramDesc)))
	}
}

func TestDedupModesAndFileReadCorrelation(t *testing.T) {
	payload := strings.Repeat("func helper() { return 42 }\n", 40)

	t.Run("exact-cache-safe-vs-recency", func(t *testing.T) {
		for _, mode := range []string{DedupCacheSafe, DedupRecency} {
			cfg := testConfig(t)
			cfg.ToolDedupMode = mode
			cfg.RTKEnabled = false
			cfg.PonytailEnabled = false
			p := NewPipeline(cfg)
			body := makeWrappedBody(map[string]any{
				"contents": []any{
					makeToolTurn("1", "exec", payload),
					makeToolTurn("2", "exec", payload),
				},
			})
			out, ev, err := p.ApplyGemini(body, ApplyOptions{})
			if err != nil || ev.Dedup.Hits != 1 {
				t.Fatalf("mode=%s expected 1 dedup hit, got %+v err=%v", mode, ev.Dedup, err)
			}
			var parsed map[string]any
			_ = json.Unmarshal(out, &parsed)
			c0 := parsed["contents"].([]any)[0].(map[string]any)["parts"].([]any)[0].(map[string]any)["functionResponse"].(map[string]any)["response"].(map[string]any)["output"].(string)
			c1 := parsed["contents"].([]any)[1].(map[string]any)["parts"].([]any)[0].(map[string]any)["functionResponse"].(map[string]any)["response"].(map[string]any)["output"].(string)
			if mode == DedupCacheSafe {
				if strings.HasPrefix(c0, "[aistudio2api-dedup:") || !strings.Contains(c1, "identical to earlier tool_result #1") {
					t.Fatalf("cache-safe kept wrong anchor: c0=%.40q c1=%.80q", c0, c1)
				}
			} else {
				if !strings.Contains(c0, "identical to later tool_result #2") || strings.HasPrefix(c1, "[aistudio2api-dedup:") {
					t.Fatalf("recency kept wrong anchor: c0=%.80q c1=%.40q", c0, c1)
				}
			}
		}
	})

	t.Run("file-read-superseded-in-recency", func(t *testing.T) {
		cfg := testConfig(t)
		cfg.ToolDedupMode = DedupRecency
		cfg.RTKEnabled = false
		cfg.PonytailEnabled = false
		p := NewPipeline(cfg)
		body := makeWrappedBody(map[string]any{
			"contents": []any{
				makeCallTurn("id1", "read_file", map[string]any{"Path": `D:\repo\main.go`, "StartLine": 10, "EndLine": 40}),
				makeToolTurn("id1", "read_file", payload),
				makeCallTurn("id2", "read_file", map[string]any{"Path": `d:/repo/main.go`, "StartLine": 1, "EndLine": 100}),
				makeToolTurn("id2", "read_file", payload+"\n// updated line"),
			},
		})
		out, ev, err := p.ApplyGemini(body, ApplyOptions{})
		if err != nil || ev.Dedup.FileDedupHits != 1 {
			t.Fatalf("expected 1 file dedup hit, got %+v err=%v", ev.Dedup, err)
		}
		if !strings.Contains(string(out), "[aistudio2api-file-dedup: earlier read of d:/repo/main.go") {
			t.Fatalf("expected normalized file-dedup marker, got %.240q", string(out))
		}
	})

	t.Run("simhash-near-dup", func(t *testing.T) {
		var words []string
		for i := range 500 {
			words = append(words, fmt.Sprintf("token_%d", i))
		}
		a := strings.Join(words, " ")
		words2 := append([]string(nil), words...)
		words2[250] = "changed_alpha"
		b := strings.Join(words2, " ")
		if d := bits.OnesCount64(computeSimhash64(a) ^ computeSimhash64(b)); d > simhashMaxHamming {
			t.Fatalf("expected small simhash hamming for 1-word delta, got %d", d)
		}

		cfg := testConfig(t)
		cfg.RTKEnabled = false
		cfg.PonytailEnabled = false
		p := NewPipeline(cfg)
		body := makeWrappedBody(map[string]any{
			"contents": []any{
				makeToolTurn("1", "exec", a),
				makeToolTurn("2", "exec", b),
			},
		})
		out, ev, err := p.ApplyGemini(body, ApplyOptions{})
		if err != nil || ev.Dedup.SimhashHits != 1 {
			t.Fatalf("expected 1 simhash hit, got %+v err=%v", ev.Dedup, err)
		}
		if !strings.Contains(string(out), "[aistudio2api-dedup: near-duplicate") {
			t.Fatalf("expected near-duplicate marker")
		}
	})

	t.Run("file-read-anchor-invalidated-by-intervening-edit", func(t *testing.T) {
		var lines []string
		for i := range 60 {
			lines = append(lines, fmt.Sprintf("func line_%d() int { return %d }", i, i))
		}
		preEdit := strings.Join(lines, "\n")
		editedLines := append([]string(nil), lines...)
		editedLines[30] = "func line_30() int { return 999999 } // edited"
		postEdit := strings.Join(editedLines, "\n")

		cfg := testConfig(t)
		cfg.ToolDedupMode = DedupCacheSafe
		cfg.RTKEnabled = false
		cfg.PonytailEnabled = false
		p := NewPipeline(cfg)

		body := makeWrappedBody(map[string]any{
			"contents": []any{
				makeCallTurn("r1", "read_file", map[string]any{"Path": `D:\repo\app.go`}),
				makeToolTurn("r1", "read_file", preEdit),
				makeCallTurn("e1", "edit_file", map[string]any{"Path": `d:/repo/app.go`}),
				makeToolTurn("e1", "edit_file", "ok"),
				makeCallTurn("r2", "read_file", map[string]any{"Path": `D:\repo\app.go`}),
				makeToolTurn("r2", "read_file", postEdit),
				makeCallTurn("r3", "read_file", map[string]any{"Path": `D:\repo\app.go`}),
				makeToolTurn("r3", "read_file", postEdit+"\n// minor"),
			},
		})
		out, ev, err := p.ApplyGemini(body, ApplyOptions{})
		if err != nil {
			t.Fatalf("ApplyGemini err: %v", err)
		}
		var parsed map[string]any
		_ = json.Unmarshal(out, &parsed)
		contents := parsed["contents"].([]any)
		r2Out := contents[5].(map[string]any)["parts"].([]any)[0].(map[string]any)["functionResponse"].(map[string]any)["response"].(map[string]any)["output"].(string)
		r3Out := contents[7].(map[string]any)["parts"].([]any)[0].(map[string]any)["functionResponse"].(map[string]any)["response"].(map[string]any)["output"].(string)
		if r2Out != postEdit {
			t.Fatalf("post-edit read r2 must not be replaced by stale pre-edit stub, got %q", r2Out)
		}
		if !strings.Contains(r3Out, "[aistudio2api-file-dedup:") && !strings.Contains(r3Out, "[aistudio2api-dedup:") {
			t.Fatalf("expected subsequent read r3 after post-edit anchor to dedup, got %q (stats=%+v)", r3Out, ev.Dedup)
		}
	})
}

func TestPonytailSuppressionAndUsageTelemetryRotation(t *testing.T) {
	cfg := testConfig(t)
	p := NewPipeline(cfg)

	mediaBody := makeWrappedBody(map[string]any{
		"contents": []any{map[string]any{"role": "user", "parts": []any{map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": "AA=="}}}}},
	})
	_, ev, err := p.ApplyGemini(mediaBody, ApplyOptions{})
	if err != nil || ev.Ponytail.Active {
		t.Fatalf("ponytail must be suppressed when media exists")
	}

	textBody := makeWrappedBody(map[string]any{
		"contents": []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": "write go code"}}}},
	})
	out, ev, err := p.ApplyGemini(textBody, ApplyOptions{Model: "gemini-2.5-pro"})
	if err != nil || !ev.Ponytail.Active || !strings.Contains(string(out), "lazy senior developer") {
		t.Fatalf("expected ponytail injection, got ev=%+v", ev)
	}
	// Idempotent on second pass.
	out2, ev2, _ := p.ApplyGemini(out, ApplyOptions{Model: "gemini-2.5-pro"})
	if strings.Count(string(out2), "lazy senior developer") != 1 {
		t.Fatalf("ponytail prompt duplicated on rerun")
	}

	// Telemetry usagePatch and rotation.
	p.RecordUsage(ev.EventID, 400)
	stats := p.SnapshotStats()
	if stats.TotalOutputTokensSaved != 100 || stats.TotalRequests != 3 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	recent := p.RecentEvents(1)
	if len(recent) != 1 || recent[0].EventID != ev2.EventID {
		t.Fatalf("unexpected recent events: %+v", recent)
	}

	// Force >5 MiB file and verify rotate -> .1.
	if err := os.WriteFile(cfg.EventsPath, make([]byte, eventsMaxFileBytes+10), 0o644); err != nil {
		t.Fatalf("seed huge events file: %v", err)
	}
	appendJSONL(cfg.EventsPath, map[string]any{"ok": true})
	if _, err := os.Stat(cfg.EventsPath + ".1"); err != nil {
		t.Fatalf("expected rotated .1 file: %v", err)
	}
}

func TestRTKPanicRecoveryFailsOpen(t *testing.T) {
	orig := rtkFilters
	defer func() { rtkFilters = orig }()
	rtkFilters = []rtkFilter{{
		name:  "boom",
		match: func(_, _ string) bool { return true },
		apply: func(_ string) string { panic("boom") },
	}}
	if got := runRTKFilter(strings.Repeat("x", 600)); got != "" {
		t.Fatalf("expected empty fallback on panic, got %q", got)
	}
}
