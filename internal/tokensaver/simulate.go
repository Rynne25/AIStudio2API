package tokensaver

import (
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"
)

const simulatePreviewMaxRunes = 2000

// SimulateResult holds the dry-run output of running TokenSaver without
// mutating live telemetry counters or writing to disk.
type SimulateResult struct {
	BytesBefore     int             `json:"bytesBefore"`
	BytesAfter      int             `json:"bytesAfter"`
	BytesSaved      int             `json:"bytesSaved"`
	TokensBeforeEst int             `json:"tokensBeforeEst"`
	TokensAfterEst  int             `json:"tokensAfterEst"`
	TokensSaved     int             `json:"tokensSaved"`
	SavedPct        float64         `json:"savedPct"`
	CompressMs      int64           `json:"compressMs"`
	ShortSkipReason string          `json:"shortSkipReason,omitempty"`
	Layers          []string        `json:"layers"`
	Compact         CompactStats    `json:"compact"`
	RTK             LayerStats      `json:"rtk"`
	JSONPrune       LayerStats      `json:"jsonPrune"`
	Toon            LayerStats      `json:"toon"`
	ToolSchema      ToolSchemaStats `json:"toolSchema"`
	Dedup           DedupStats      `json:"dedup"`
	Ponytail        PonytailStats   `json:"ponytail"`
	Preview         string          `json:"preview"`
}

// Simulate runs TokenSaver on body using cfg in dry-run mode without mutating
// live telemetry counters or writing events to disk.
func Simulate(body []byte, cfg Config, opts ApplyOptions) (SimulateResult, error) {
	if len(strings.TrimSpace(string(body))) == 0 {
		return SimulateResult{}, errors.New("tokensaver simulate: empty request body")
	}
	var probe map[string]any
	if err := json.Unmarshal(body, &probe); err != nil || probe == nil {
		return SimulateResult{}, errors.New("tokensaver simulate: invalid JSON object")
	}

	normCfg := normalizeConfig(cfg)
	if !normCfg.Enabled || strings.EqualFold(strings.TrimSpace(opts.BypassHeader), "off") {
		toks := estTokens(len(body))
		return SimulateResult{
			BytesBefore:     len(body),
			BytesAfter:      len(body),
			TokensBeforeEst: toks,
			TokensAfterEst:  toks,
			Layers:          []string{},
			Dedup:           DedupStats{Mode: normCfg.ToolDedupMode},
			Preview:         buildSimulatePreview(body),
		}, nil
	}

	out, ev, ok := runPipelineDryRun(body, normCfg, opts)
	if !ok {
		return SimulateResult{}, errors.New("tokensaver simulate: failed to process payload")
	}
	layers := ev.Layers
	if layers == nil {
		layers = []string{}
	}
	return SimulateResult{
		BytesBefore:     ev.BytesBefore,
		BytesAfter:      ev.BytesAfter,
		BytesSaved:      ev.BytesSaved,
		TokensBeforeEst: ev.TokensBeforeEst,
		TokensAfterEst:  ev.TokensAfterEst,
		TokensSaved:     ev.TokensSaved,
		SavedPct:        ev.SavedPct,
		CompressMs:      ev.CompressMs,
		ShortSkipReason: ev.ShortSkipReason,
		Layers:          layers,
		Compact:         ev.Compact,
		RTK:             ev.RTK,
		JSONPrune:       ev.JSONPrune,
		Toon:            ev.Toon,
		ToolSchema:      ev.ToolSchema,
		Dedup:           ev.Dedup,
		Ponytail:        ev.Ponytail,
		Preview:         buildSimulatePreview(out),
	}, nil
}

func runPipelineDryRun(body []byte, cfg Config, opts ApplyOptions) ([]byte, Event, bool) {
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil || doc == nil {
		return nil, Event{}, false
	}
	format := detectPayloadFormat(doc, opts.Format)
	if format == FormatGemini {
		return runGeminiDoc(body, doc, cfg, opts)
	}
	return runOtherFormatDoc(body, doc, format, cfg, opts)
}

func buildSimulatePreview(out []byte) string {
	s := string(out)
	if utf8.RuneCountInString(s) <= simulatePreviewMaxRunes {
		return s
	}
	return truncateRunes(s, simulatePreviewMaxRunes, "...")
}
