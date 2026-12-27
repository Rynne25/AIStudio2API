package tokensaver

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func buildUniformRowsJSON(n int) string {
	rows := make([]map[string]any, 0, n)
	for i := 0; i < n; i++ {
		rows = append(rows, map[string]any{
			"id":      i + 1,
			"service": fmt.Sprintf("svc-%02d", i+1),
			"state":   "healthy",
		})
	}
	b, _ := json.MarshalIndent(rows, "", "  ")
	return string(b)
}

func TestApplyJSONOpenAIChat(t *testing.T) {
	cfg := testConfig(t)
	p := NewPipeline(cfg)
	payload := buildUniformRowsJSON(35)

	raw := makeWrappedBody(map[string]any{
		"model": "gpt-4o",
		"messages": []any{
			map[string]any{"role": "system", "content": "You are helpful."},
			map[string]any{"role": "tool", "tool_call_id": "t1", "content": payload},
			map[string]any{"role": "tool", "tool_call_id": "t2", "content": payload},
		},
	})

	out, ev, err := p.ApplyOpenAI(raw, ApplyOptions{Model: "gpt-4o"})
	if err != nil {
		t.Fatalf("ApplyOpenAI: %v", err)
	}
	if ev.Format != FormatOpenAI {
		t.Fatalf("expected format=%s, got %s", FormatOpenAI, ev.Format)
	}
	if ev.Toon.Hits == 0 || ev.Dedup.Hits == 0 || !ev.Ponytail.Active {
		t.Fatalf("expected toon, dedup, and ponytail active, got ev=%+v", ev)
	}
	if !strings.Contains(string(out), "[TOON]") || !strings.Contains(string(out), "lazy senior developer") {
		t.Fatalf("expected compressed TOON and ponytail in output")
	}
}

func TestApplyJSONOpenAIResponses(t *testing.T) {
	cfg := testConfig(t)
	p := NewPipeline(cfg)
	payload := buildUniformRowsJSON(10)

	raw := makeWrappedBody(map[string]any{
		"model":        "gpt-5",
		"instructions": "Base instructions.",
		"input": []any{
			map[string]any{"type": "function_call_output", "call_id": "c1", "output": payload},
		},
	})

	out, ev, err := p.ApplyResponses(raw, ApplyOptions{Model: "gpt-5"})
	if err != nil {
		t.Fatalf("ApplyResponses: %v", err)
	}
	if ev.Format != FormatResponses || ev.Toon.Hits != 1 || !ev.Ponytail.Active {
		t.Fatalf("unexpected responses event: %+v", ev)
	}
	var parsed map[string]any
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	instr, _ := parsed["instructions"].(string)
	if !strings.Contains(instr, "Base instructions.") || !strings.Contains(instr, "lazy senior developer") {
		t.Fatalf("unexpected instructions: %q", instr)
	}
}

func TestApplyJSONAnthropicMessages(t *testing.T) {
	cfg := testConfig(t)
	p := NewPipeline(cfg)
	payload := buildUniformRowsJSON(10)

	raw := makeWrappedBody(map[string]any{
		"model":  "claude-sonnet-4",
		"system": "Be concise.",
		"messages": []any{
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{
						"type":        "tool_result",
						"tool_use_id": "u1",
						"content":     payload,
					},
					map[string]any{
						"type":        "tool_result",
						"tool_use_id": "u2",
						"is_error":    true,
						"content":     payload,
					},
				},
			},
		},
	})

	out, ev, err := p.ApplyJSON(raw, ApplyOptions{Model: "claude-sonnet-4"})
	if err != nil {
		t.Fatalf("ApplyJSON: %v", err)
	}
	if ev.Format != FormatAnthropic || ev.Toon.Hits != 1 || !ev.Ponytail.Active {
		t.Fatalf("unexpected anthropic event: %+v", ev)
	}
	var parsed map[string]any
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	blocks := parsed["messages"].([]any)[0].(map[string]any)["content"].([]any)
	nonErr := blocks[0].(map[string]any)["content"].(string)
	errBlock := blocks[1].(map[string]any)["content"].(string)
	if !strings.HasPrefix(nonErr, "[TOON]\n") {
		t.Fatalf("expected non-error tool_result compressed, got %.80q", nonErr)
	}
	if errBlock != payload {
		t.Fatalf("expected error tool_result untouched")
	}
}
