package tokensaver

import (
	"encoding/json"
	"math"
	"strings"
	"time"
)

const (
	FormatGemini    = "gemini"
	FormatOpenAI    = "openai"
	FormatResponses = "responses"
	FormatAnthropic = "anthropic"
)

// ApplyJSON applies TokenSaver to Gemini, OpenAI Chat, OpenAI Responses, or
// Anthropic Messages JSON request bodies based on opts.Format or payload shape.
// Any error or panic fails open and returns the original body unchanged.
func (p *Pipeline) ApplyJSON(body []byte, opts ApplyOptions) (out []byte, ev Event, err error) {
	cfg := p.GetConfig()
	if !cfg.Enabled || strings.EqualFold(strings.TrimSpace(opts.BypassHeader), "off") || len(body) == 0 {
		return body, Event{}, nil
	}

	defer func() {
		if r := recover(); r != nil {
			out = body
			ev = Event{}
			err = nil
		}
	}()

	var doc map[string]any
	if unmarshalErr := json.Unmarshal(body, &doc); unmarshalErr != nil || doc == nil {
		return body, Event{}, nil
	}
	format := detectPayloadFormat(doc, opts.Format)
	if opts.Format == "" {
		opts.Format = format
	}

	var ok bool
	if format == FormatGemini {
		out, ev, ok = runGeminiDoc(body, doc, cfg, opts)
	} else {
		out, ev, ok = runOtherFormatDoc(body, doc, format, cfg, opts)
	}
	if !ok {
		return body, Event{}, nil
	}
	p.telemetry.record(ev, cfg.EventsPath)
	return out, ev, nil
}

// ApplyOpenAI applies TokenSaver to an OpenAI Chat Completions JSON body.
func (p *Pipeline) ApplyOpenAI(body []byte, opts ApplyOptions) ([]byte, Event, error) {
	opts.Format = FormatOpenAI
	return p.ApplyJSON(body, opts)
}

// ApplyResponses applies TokenSaver to an OpenAI Responses API JSON body.
func (p *Pipeline) ApplyResponses(body []byte, opts ApplyOptions) ([]byte, Event, error) {
	opts.Format = FormatResponses
	return p.ApplyJSON(body, opts)
}

// ApplyAnthropic applies TokenSaver to an Anthropic Messages API JSON body.
func (p *Pipeline) ApplyAnthropic(body []byte, opts ApplyOptions) ([]byte, Event, error) {
	opts.Format = FormatAnthropic
	return p.ApplyJSON(body, opts)
}

func detectPayloadFormat(doc map[string]any, hint string) string {
	switch strings.ToLower(strings.TrimSpace(hint)) {
	case FormatGemini, "v1beta", "google":
		return FormatGemini
	case FormatOpenAI, "chat", "openai-chat", "completions":
		return FormatOpenAI
	case FormatResponses, "openai-responses":
		return FormatResponses
	case FormatAnthropic, "claude", "messages":
		return FormatAnthropic
	}
	if _, ok := geminiContents(doc); ok {
		return FormatGemini
	}
	if _, ok := doc["input"].([]any); ok {
		return FormatResponses
	}
	if msgs, ok := doc["messages"].([]any); ok {
		if _, hasAnthropic := doc["anthropic_version"]; hasAnthropic {
			return FormatAnthropic
		}
		if hasAnthropicToolResult(msgs) {
			return FormatAnthropic
		}
		return FormatOpenAI
	}
	return FormatGemini
}

func hasAnthropicToolResult(msgs []any) bool {
	for _, raw := range msgs {
		msg, ok := raw.(map[string]any)
		if !ok || msg == nil {
			continue
		}
		blocks, ok := msg["content"].([]any)
		if !ok {
			continue
		}
		for _, rawBlock := range blocks {
			if block, ok := rawBlock.(map[string]any); ok && block["type"] == "tool_result" {
				return true
			}
		}
	}
	return false
}

func runOtherFormatDoc(body []byte, doc map[string]any, format string, cfg Config, opts ApplyOptions) ([]byte, Event, bool) {
	start := time.Now()
	toolRefs := collectFormatToolRefs(doc, format)
	tokensBefore := estTokens(len(body))
	skipReason := ""
	if cfg.ShortCallSkipEnabled && len(toolRefs) == 0 && len(body) < cfg.ShortCallMinChars {
		skipReason = "short-no-tools"
	}
	gateFull := skipReason == ""

	mutated := false
	var layers []string
	var rtkStats, jsonPruneStats, toonStats LayerStats
	var schemaStats ToolSchemaStats
	dedupStats := DedupStats{Mode: cfg.ToolDedupMode}
	var ponytailStats PonytailStats

	if cfg.RTKEnabled && len(toolRefs) > 0 {
		if st, ok := applyRTKRefs(toolRefs); ok {
			rtkStats, mutated = st, true
			layers = append(layers, "RTK")
		}
	}
	if cfg.JSONPruneEnabled && len(toolRefs) > 0 {
		if st, ok := applyJSONPruneRefs(toolRefs); ok {
			jsonPruneStats, mutated = st, true
			layers = append(layers, "JSON_PRUNE")
		}
	}
	if cfg.ToonEnabled && len(toolRefs) > 0 {
		if st, ok := applyTOONRefs(toolRefs); ok {
			toonStats, mutated = st, true
			layers = append(layers, "TOON")
		}
	}
	if cfg.ToolSchemaCompactEnabled {
		if st, ok := applyToolSchemaCompact(doc); ok {
			schemaStats, mutated = st, true
			layers = append(layers, "TOOL_SCHEMA")
		}
	}
	if cfg.ToolDedupEnabled && len(toolRefs) > 1 {
		if st, ok := applyDedupRefs(nil, toolRefs, cfg.ToolDedupMode, false, false); ok {
			dedupStats, mutated = st, true
			layers = append(layers, "DEDUP")
		}
	}
	if gateFull && cfg.PonytailEnabled && cfg.PonytailLevel != "" && !bodyHasMedia(doc) {
		if prompt, ok := ponytailPrompts[cfg.PonytailLevel]; ok && appendFormatSystemText(doc, format, prompt) {
			mutated = true
			ponytailStats = PonytailStats{Active: true, Level: cfg.PonytailLevel}
			layers = append(layers, "PONYTAIL:"+cfg.PonytailLevel)
		}
	}
	if cfg.InjectCodemodeHint && schemaStats.HasUtcpCodemode {
		if appendFormatSystemText(doc, format, utcpCodemodeHint) {
			mutated = true
			layers = append(layers, "CODEMODE_HINT")
		}
	}

	out := body
	if mutated {
		encoded, err := marshalNoEscape(doc)
		if err != nil {
			return nil, Event{}, false
		}
		out = encoded
	}

	bytesAfter := len(out)
	bytesSaved := rtkStats.BytesSaved + jsonPruneStats.BytesSaved + toonStats.BytesSaved + schemaStats.BytesSaved + dedupStats.BytesSaved
	bytesBefore := max(bytesAfter+bytesSaved, len(body))
	tokensSaved := rtkStats.TokensSaved + jsonPruneStats.TokensSaved + toonStats.TokensSaved + schemaStats.TokensSaved + dedupStats.TokensSaved
	tokensAfter := estTokens(bytesAfter)
	tokensBeforeEst := max(tokensBefore, tokensAfter+tokensSaved)
	savedPct := 0.0
	if tokensBeforeEst > 0 {
		savedPct = math.Round(float64(tokensSaved)/float64(tokensBeforeEst)*1000) / 10
	}

	ev := Event{
		EventID:         newEventID(),
		Provider:        opts.Provider,
		Model:           opts.Model,
		Format:          format,
		ShortSkipReason: skipReason,
		TokensBeforeEst: tokensBeforeEst,
		TokensAfterEst:  tokensAfter,
		TokensSaved:     tokensSaved,
		BytesBefore:     bytesBefore,
		BytesAfter:      bytesAfter,
		BytesSaved:      bytesSaved,
		SavedPct:        savedPct,
		CompressMs:      time.Since(start).Milliseconds(),
		Layers:          layers,
		RTK:             rtkStats,
		JSONPrune:       jsonPruneStats,
		Toon:            toonStats,
		ToolSchema:      schemaStats,
		Dedup:           dedupStats,
		Ponytail:        ponytailStats,
		Timestamp:       time.Now().UTC().Format(time.RFC3339),
	}
	return out, ev, true
}
