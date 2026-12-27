package tokensaver

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStripAntigravityToolEnvelope(t *testing.T) {
	in := "Created At: 2026-12-26T10:00:00Z\nCompleted At: 2026-12-26T10:00:01Z\n\n{\"ok\":true}"
	prefix, body, stripped := stripAntigravityToolEnvelope(in)
	if !stripped {
		t.Fatalf("expected stripped=true")
	}
	if !strings.Contains(prefix, "Created At:") || !strings.Contains(prefix, "Completed At:") {
		t.Fatalf("unexpected prefix: %q", prefix)
	}
	if body != "{\"ok\":true}" {
		t.Fatalf("unexpected body: %q", body)
	}

	plain := "normal tool output"
	p2, b2, s2 := stripAntigravityToolEnvelope(plain)
	if s2 || p2 != "" || b2 != plain {
		t.Fatalf("expected unstripped plain text, got stripped=%v prefix=%q body=%q", s2, p2, b2)
	}
}

func TestJSONPruneObjectAndNestedStrings(t *testing.T) {
	cfg := testConfig(t)
	cfg.PonytailEnabled = false
	cfg.ToonEnabled = false
	p := NewPipeline(cfg)

	nestedPretty := "{\n  \"alpha\": 1,\n  \"empty\": \"\",\n  \"nilVal\": null,\n  \"emptyArr\": [],\n  \"emptyObj\": {},\n  \"padding\": \"" + strings.Repeat("a", 220) + "\"\n}"
	raw := makeWrappedBody(map[string]any{
		"contents": []any{
			map[string]any{
				"role": "user",
				"parts": []any{
					map[string]any{
						"functionResponse": map[string]any{
							"id":   "c1",
							"name": "inspect",
							"response": map[string]any{
								"keep":      "ok",
								"emptyStr":  "",
								"nullField": nil,
								"emptyList": []any{},
								"emptyMap":  map[string]any{},
								"nested":    nestedPretty,
								"pad":       strings.Repeat("x", 120),
							},
						},
					},
					map[string]any{
						"functionResponse": map[string]any{
							"id":   "c2",
							"name": "failing",
							"response": map[string]any{
								"is_error":  true,
								"emptyStr":  "",
								"nullField": nil,
								"pad":       strings.Repeat("y", 260),
							},
						},
					},
				},
			},
		},
	})

	out, ev, err := p.ApplyGemini(raw, ApplyOptions{Format: "gemini"})
	if err != nil {
		t.Fatalf("ApplyGemini: %v", err)
	}
	if ev.JSONPrune.Hits != 1 || ev.JSONPrune.BytesSaved <= 0 {
		t.Fatalf("expected JSONPrune hit=1 and BytesSaved>0, got %+v", ev.JSONPrune)
	}
	s := string(out)
	for _, removed := range []string{`"emptyStr"`, `"nullField"`, `"emptyList"`, `"emptyMap"`, `"emptyArr"`, `"emptyObj"`} {
		if strings.Contains(s, `"keep":"ok"`) && strings.Contains(s, removed) {
			// c2 (error response) must remain untouched, so check only c1's response.
			var parsed map[string]any
			if err := json.Unmarshal(out, &parsed); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			fr0 := parsed["contents"].([]any)[0].(map[string]any)["parts"].([]any)[0].(map[string]any)["functionResponse"].(map[string]any)["response"].(map[string]any)
			if _, exists := fr0[strings.Trim(removed, `"`)]; exists {
				t.Fatalf("expected %s pruned from non-error response", removed)
			}
		}
	}
	snap := p.SnapshotStats()
	if snap.ByLayer["JSON_PRUNE"].Hits != 1 {
		t.Fatalf("expected JSON_PRUNE aggregate hit=1, got %+v", snap.ByLayer["JSON_PRUNE"])
	}
}

func TestTOONEncodesUniformArrayWithEnvelope(t *testing.T) {
	cfg := testConfig(t)
	cfg.PonytailEnabled = false
	cfg.JSONPruneEnabled = false
	p := NewPipeline(cfg)

	rows := make([]map[string]any, 0, 12)
	for i := 0; i < 12; i++ {
		rows = append(rows, map[string]any{
			"id":     i + 1,
			"name":   fmt.Sprintf("user_%02d", i+1),
			"role":   "member",
			"active": true,
		})
	}
	jsonBytes, _ := json.MarshalIndent(rows, "", "  ")
	envelope := "Created At: 2026-12-26T10:00:00Z\nCompleted At: 2026-12-26T10:00:01Z\n"
	raw := makeWrappedBody(map[string]any{
		"contents": []any{
			makeToolTurn("t1", "list_users", envelope+string(jsonBytes)),
		},
	})

	out, ev, err := p.ApplyGemini(raw, ApplyOptions{Format: "gemini"})
	if err != nil {
		t.Fatalf("ApplyGemini: %v", err)
	}
	if ev.Toon.Hits != 1 || ev.Toon.BytesSaved <= 0 {
		t.Fatalf("expected Toon hit=1 and BytesSaved>0, got %+v", ev.Toon)
	}
	var parsed map[string]any
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	gotText := parsed["contents"].([]any)[0].(map[string]any)["parts"].([]any)[0].(map[string]any)["functionResponse"].(map[string]any)["response"].(map[string]any)["output"].(string)
	if !strings.HasPrefix(gotText, envelope+"[TOON]\n") {
		t.Fatalf("expected envelope + [TOON] prefix preserved, got %.120q", gotText)
	}
	if !strings.Contains(gotText, "[12]{active,id,name,role}:") {
		t.Fatalf("expected TOON tabular header, got %q", gotText)
	}
}

func TestPresets(t *testing.T) {
	all := Presets()
	if len(all) != 3 {
		t.Fatalf("expected 3 presets, got %d", len(all))
	}
	if safe, ok := PresetConfig("safe"); !ok || safe.PonytailEnabled || safe.ToolDedupMode != DedupCacheSafe {
		t.Fatalf("unexpected safe preset: ok=%v cfg=%+v", ok, safe)
	}
	if alias, ok := PresetConfig("lossless"); !ok || alias.PonytailEnabled {
		t.Fatalf("expected lossless alias for safe preset")
	}
	if bal, ok := PresetConfig("balanced"); !ok || !bal.PonytailEnabled || bal.PonytailLevel != "full" {
		t.Fatalf("unexpected balanced preset: ok=%v cfg=%+v", ok, bal)
	}
	if maxCfg, ok := PresetConfig("max"); !ok || maxCfg.PonytailLevel != "ultra" || maxCfg.ToolDedupMode != DedupRecency {
		t.Fatalf("unexpected max preset: ok=%v cfg=%+v", ok, maxCfg)
	}
	if _, ok := PresetConfig("unknown-preset"); ok {
		t.Fatalf("expected false for unknown preset")
	}
}

func TestSimulateDryRunDoesNotWriteDisk(t *testing.T) {
	eventsPath := filepath.Join(t.TempDir(), "should_not_exist.jsonl")
	cfg := DefaultConfig()
	cfg.EventsPath = eventsPath

	rows := make([]map[string]any, 0, 10)
	for i := 0; i < 10; i++ {
		rows = append(rows, map[string]any{"id": i, "status": "ok", "label": fmt.Sprintf("item-%d", i)})
	}
	b, _ := json.MarshalIndent(rows, "", "  ")
	raw := makeWrappedBody(map[string]any{
		"contents": []any{makeToolTurn("c1", "fetch", string(b))},
	})

	res, err := Simulate(raw, cfg, ApplyOptions{Format: "gemini"})
	if err != nil {
		t.Fatalf("Simulate: %v", err)
	}
	if res.BytesSaved <= 0 || res.TokensSaved <= 0 || res.SavedPct <= 0 {
		t.Fatalf("expected positive savings in SimulateResult, got %+v", res)
	}
	if res.Preview == "" || !strings.Contains(res.Preview, "[TOON]") {
		t.Fatalf("expected preview containing [TOON], got %q", res.Preview)
	}
	if _, statErr := os.Stat(eventsPath); !os.IsNotExist(statErr) {
		t.Fatalf("Simulate must not create telemetry file %s", eventsPath)
	}
	if _, err := Simulate([]byte("not-json"), cfg, ApplyOptions{}); err == nil {
		t.Fatalf("expected error on invalid JSON")
	}
}
