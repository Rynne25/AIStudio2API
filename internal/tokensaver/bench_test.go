package tokensaver

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func buildBenchToolSchemas(toolCount int, verbose bool) []any {
	decls := make([]any, 0, toolCount)
	for i := range toolCount {
		desc := fmt.Sprintf("Tool %d performs workspace operations.", i)
		paramDesc := "Target file path."
		if verbose {
			desc = fmt.Sprintf("Tool %d: %s", i, strings.Repeat("Performs detailed   workspace\n\toperations with validation and telemetry. ", 8))
			paramDesc = strings.Repeat("Absolute   path\nwith detailed formatting instructions and examples. ", 4)
		}
		params := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":    map[string]any{"type": "string", "description": paramDesc},
				"content": map[string]any{"type": "string", "description": paramDesc},
				"mode":    map[string]any{"type": "string", "description": paramDesc},
			},
			"required": []any{"path"},
		}
		if verbose {
			params["$schema"] = "https://json-schema.org/draft/2020-12/schema"
			params["title"] = fmt.Sprintf("ToolArgs%d", i)
			params["examples"] = []any{map[string]any{"path": "/tmp/a.go"}}
		}
		decls = append(decls, map[string]any{
			"name":        fmt.Sprintf("workspace_tool_%d", i),
			"description": desc,
			"parameters":  params,
		})
	}
	return []any{map[string]any{"functionDeclarations": decls}}
}

func buildBenchAgentRequest() []byte {
	contents := make([]any, 0, 32)
	var words []string
	for i := range 350 {
		words = append(words, fmt.Sprintf("identifier_token_%d", i))
	}
	baseToolOut := strings.Join(words, " ")
	nearDupOut := strings.Replace(baseToolOut, "identifier_token_120", "changed_token_alpha", 1)

	for i := range 14 {
		out := fmt.Sprintf("turn=%d %s", i, baseToolOut)
		if i == 5 {
			out = baseToolOut
		} else if i == 9 {
			out = nearDupOut
		}
		contents = append(contents,
			makeCallTurn(fmt.Sprintf("call_%d", i), "read_file", map[string]any{
				"Path":      fmt.Sprintf(`D:\repo\pkg\file_%d.go`, i%4),
				"StartLine": 1,
				"EndLine":   120,
			}),
			makeToolTurn(fmt.Sprintf("call_%d", i), "read_file", out),
		)
	}
	raw, err := json.Marshal(map[string]any{
		"request": map[string]any{
			"contents": contents,
			"tools":    buildBenchToolSchemas(30, true),
		},
	})
	if err != nil {
		panic(err)
	}
	return raw
}

func BenchmarkApplyGemini_RealisticAgent(b *testing.B) {
	cfg := DefaultConfig()
	cfg.EventsPath = "" // isolate CPU/alloc cost from disk I/O
	p := NewPipeline(cfg)
	raw := buildBenchAgentRequest()
	opts := ApplyOptions{Provider: "antigravity", Model: "gemini-2.5-pro", Format: "gemini", Stream: true}

	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out, _, err := p.ApplyGemini(raw, opts)
		if err != nil || len(out) == 0 {
			b.Fatalf("ApplyGemini failed: err=%v", err)
		}
	}
}

func BenchmarkToolSchemaCompact_Verbose(b *testing.B) {
	raw, _ := json.Marshal(map[string]any{
		"request": map[string]any{
			"tools": buildBenchToolSchemas(30, true),
		},
	})
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var doc map[string]any
		_ = json.Unmarshal(raw, &doc)
		stats, changed := applyToolSchemaCompact(doc)
		if !changed || stats.Hits == 0 {
			b.Fatalf("expected compaction, got %+v", stats)
		}
	}
}

func BenchmarkToolSchemaCompact_AlreadyCompact(b *testing.B) {
	doc := map[string]any{
		"request": map[string]any{
			"tools": buildBenchToolSchemas(30, false),
		},
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, changed := applyToolSchemaCompact(doc)
		if changed {
			b.Fatal("expected already compact schema to remain unchanged")
		}
	}
}

func BenchmarkComputeSimhash64_12KB(b *testing.B) {
	var sb strings.Builder
	for i := range 800 {
		fmt.Fprintf(&sb, "func handlerStep%d(ctx context.Context, req *Request) error { return nil }\n", i)
	}
	text := sb.String()
	b.SetBytes(int64(len(text)))
	b.ReportAllocs()
	b.ResetTimer()
	var sink uint64
	for i := 0; i < b.N; i++ {
		sink ^= computeSimhash64(text)
	}
	if sink == 123456789 {
		b.Log(sink)
	}
}
