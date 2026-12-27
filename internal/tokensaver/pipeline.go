package tokensaver

import (
	"encoding/json"
	"math"
	"strings"
	"sync/atomic"
	"time"
)

// ApplyOptions carries per-request metadata for the pipeline.
type ApplyOptions struct {
	Provider     string
	Model        string
	Format       string
	UserAgent    string
	Stream       bool
	BypassHeader string
}

// Pipeline runs the 5-layer token-saver stack with live atomic config updates.
type Pipeline struct {
	cfg       atomic.Pointer[Config]
	telemetry *telemetry
}

func NewPipeline(cfg Config) *Pipeline {
	p := &Pipeline{telemetry: newTelemetry()}
	p.UpdateConfig(cfg)
	return p
}

func (p *Pipeline) GetConfig() Config {
	if cfg := p.cfg.Load(); cfg != nil {
		return *cfg
	}
	return DefaultConfig()
}

func (p *Pipeline) UpdateConfig(cfg Config) {
	norm := normalizeConfig(cfg)
	p.cfg.Store(&norm)
}

func (p *Pipeline) SnapshotStats() StatsSnapshot {
	return p.telemetry.snapshot()
}

func (p *Pipeline) RecentEvents(limit int) []Event {
	return p.telemetry.recent(limit)
}

// RecordUsage records completion tokens and emits a usagePatch line when Ponytail was active.
func (p *Pipeline) RecordUsage(eventID string, completionTokens int) {
	cfg := p.GetConfig()
	p.telemetry.recordUsage(eventID, completionTokens, cfg.EventsPath)
}

// ApplyGemini applies enabled layers to a wrapped or unwrapped Gemini request body.
// Any error or panic fails open and returns the original body unchanged.
func (p *Pipeline) ApplyGemini(body []byte, opts ApplyOptions) (out []byte, ev Event, err error) {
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
	var ok bool
	out, ev, ok = runGeminiDoc(body, doc, cfg, opts)
	if !ok {
		return body, Event{}, nil
	}
	p.telemetry.record(ev, cfg.EventsPath)
	return out, ev, nil
}

func runGeminiDoc(body []byte, doc map[string]any, cfg Config, opts ApplyOptions) ([]byte, Event, bool) {
	start := time.Now()
	contents, hasContents := geminiContents(doc)
	tokensBefore := estTokens(len(body))
	skipReason := ""
	if hasContents {
		skipReason = shortSkipReason(doc, contents, opts.Model, opts.Stream, cfg)
	}
	agCompact := hasContents && isAGCompact(contents, opts.UserAgent, opts.Format)
	gateFull := skipReason == "" || agCompact

	mutated := false
	var layers []string
	compactTriggered := false
	var compactStats CompactStats
	var rtkStats, jsonPruneStats, toonStats LayerStats
	var schemaStats ToolSchemaStats
	var dedupStats DedupStats
	var ponytailStats PonytailStats

	if agCompact {
		if applyAGCompactThinkingDowngrade(doc) {
			mutated = true
		}
	}

	// 1. COMPACT
	if hasContents && gateFull && (cfg.CompactEnabled || agCompact) {
		var changed bool
		compactStats, changed = applyCompact(contents, cfg, agCompact, tokensBefore)
		if changed {
			mutated = true
			compactTriggered = true
			layers = append(layers, "COMPACT")
		}
	}

	// 2. JSON_PRUNE (runs on functionResponse objects + JSON strings before TOON)
	if hasContents && cfg.JSONPruneEnabled {
		var changed bool
		jsonPruneStats, changed = applyJSONPrune(contents, cfg)
		if changed {
			mutated = true
			layers = append(layers, "JSON_PRUNE")
		}
	}

	// Share collected tool text refs across RTK, TOON, and DEDUP.
	var toolRefs []toolTextRef
	if hasContents && (cfg.RTKEnabled || cfg.ToonEnabled || cfg.ToolDedupEnabled) {
		toolRefs = collectToolTextRefs(contents)
	}

	// 3. RTK (runs even on short calls)
	if hasContents && cfg.RTKEnabled {
		var changed bool
		rtkStats, changed = applyRTKRefs(toolRefs)
		if changed {
			mutated = true
			layers = append(layers, "RTK")
		}
	}

	// 4. TOON (encodes uniform JSON object arrays into tabular format)
	if hasContents && cfg.ToonEnabled {
		var changed bool
		toonStats, changed = applyTOONRefs(toolRefs)
		if changed {
			mutated = true
			layers = append(layers, "TOON")
		}
	}

	// 5. TOOL_SCHEMA (runs even on short calls)
	if cfg.ToolSchemaCompactEnabled {
		var changed bool
		schemaStats, changed = applyToolSchemaCompact(doc)
		if changed {
			mutated = true
			layers = append(layers, "TOOL_SCHEMA")
		}
	}

	// 6. DEDUP
	if hasContents && cfg.ToolDedupEnabled {
		var changed bool
		fileDedup := cfg.CompactEnabled || cfg.ToolDedupEnabled
		dedupStats, changed = applyDedupRefs(contents, toolRefs, cfg.ToolDedupMode, fileDedup, compactTriggered)
		if changed {
			mutated = true
			layers = append(layers, "DEDUP")
		}
	} else {
		dedupStats.Mode = cfg.ToolDedupMode
	}

	// 7. PONYTAIL (suppressed on agCompact and media payloads)
	if gateFull && !agCompact && cfg.PonytailEnabled && cfg.PonytailLevel != "" && !bodyHasMedia(doc) {
		if applyPonytail(doc, cfg.PonytailLevel) {
			mutated = true
			ponytailStats = PonytailStats{Active: true, Level: cfg.PonytailLevel}
			layers = append(layers, "PONYTAIL:"+cfg.PonytailLevel)
		}
	}

	// Optional UTCP codemode hint
	if cfg.InjectCodemodeHint && schemaStats.HasUtcpCodemode && skipReason != "flash-lite" && skipReason != "classifier-title" {
		if applyCodemodeHint(doc) {
			mutated = true
			layers = append(layers, "CODEMODE_HINT")
		}
	}

	out := body
	if mutated {
		encoded, marshalErr := marshalNoEscape(doc)
		if marshalErr != nil {
			return nil, Event{}, false
		}
		out = encoded
	}

	bytesAfter := len(out)
	bytesSaved := compactStats.BytesSaved + jsonPruneStats.BytesSaved + rtkStats.BytesSaved + toonStats.BytesSaved + schemaStats.BytesSaved + dedupStats.BytesSaved
	bytesBefore := max(bytesAfter+bytesSaved, len(body))
	if schemaStats.BytesBefore > bytesBefore {
		bytesBefore = schemaStats.BytesBefore
	}
	tokensSaved := compactStats.TokensSaved + jsonPruneStats.TokensSaved + rtkStats.TokensSaved + toonStats.TokensSaved + schemaStats.TokensSaved + dedupStats.TokensSaved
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
		Format:          opts.Format,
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
		Compact:         compactStats,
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
