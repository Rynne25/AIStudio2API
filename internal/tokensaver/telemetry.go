package tokensaver

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

const (
	eventsMaxFileBytes = 5 * 1024 * 1024
	eventsRingCap      = 500
)

type CompactStats struct {
	Hits          int `json:"hits"`
	ThoughtPruned int `json:"thoughtPruned"`
	FoldedTurns   int `json:"foldedTurns"`
	PrunedMedia   int `json:"prunedMedia"`
	TokensSaved   int `json:"tokensSaved"`
	BytesSaved    int `json:"bytesSaved"`
}

type LayerStats struct {
	Hits        int `json:"hits"`
	TokensSaved int `json:"tokensSaved"`
	BytesSaved  int `json:"bytesSaved"`
}

type ToolSchemaStats struct {
	Hits            int  `json:"hits"`
	TokensSaved     int  `json:"tokensSaved"`
	BytesSaved      int  `json:"bytesSaved"`
	BytesBefore     int  `json:"-"`
	BytesAfter      int  `json:"-"`
	HasUtcpCodemode bool `json:"hasUtcpCodemode"`
}

type DedupStats struct {
	Hits          int    `json:"hits"`
	SimhashHits   int    `json:"simhashHits"`
	FileDedupHits int    `json:"fileDedupHits"`
	Mode          string `json:"mode"`
	TokensSaved   int    `json:"tokensSaved"`
	BytesSaved    int    `json:"bytesSaved"`
}

type PonytailStats struct {
	Active bool   `json:"active"`
	Level  string `json:"level,omitempty"`
}

type Event struct {
	EventID         string          `json:"eventId"`
	Provider        string          `json:"provider"`
	Model           string          `json:"model"`
	Format          string          `json:"format"`
	ShortSkipReason string          `json:"shortSkipReason,omitempty"`
	TokensBeforeEst int             `json:"tokensBeforeEst"`
	TokensAfterEst  int             `json:"tokensAfterEst"`
	TokensSaved     int             `json:"tokensSaved"`
	BytesBefore     int             `json:"bytesBefore"`
	BytesAfter      int             `json:"bytesAfter"`
	BytesSaved      int             `json:"bytesSaved"`
	SavedPct        float64         `json:"savedPct"`
	CompressMs      int64           `json:"compressMs"`
	Layers          []string        `json:"layers"`
	Compact         CompactStats    `json:"compact"`
	RTK             LayerStats      `json:"rtk"`
	JSONPrune       LayerStats      `json:"jsonPrune"`
	Toon            LayerStats      `json:"toon"`
	ToolSchema      ToolSchemaStats `json:"toolSchema"`
	Dedup           DedupStats      `json:"dedup"`
	Ponytail        PonytailStats   `json:"ponytail"`
	Timestamp       string          `json:"ts"`
}

type UsagePatch struct {
	Op                  string `json:"op"`
	EventID             string `json:"eventId"`
	CompletionTokens    int    `json:"completionTokens"`
	OutputTokensSaved   int    `json:"outputTokensSaved"`
	PonytailOutputSaved int    `json:"ponytailOutputSaved"`
}

type LayerAggregate struct {
	Requests    int `json:"requests"`
	Hits        int `json:"hits"`
	TokensSaved int `json:"tokensSaved"`
	BytesSaved  int `json:"bytesSaved"`
}

type StatsSnapshot struct {
	TotalRequests          int                       `json:"totalRequests"`
	TotalTokensBefore      int64                     `json:"totalTokensBefore"`
	TotalTokensAfter       int64                     `json:"totalTokensAfter"`
	TotalTokensSaved       int64                     `json:"totalTokensSaved"`
	SavedPct               float64                   `json:"savedPct"`
	TotalOutputTokensSaved int64                     `json:"totalOutputTokensSaved"`
	ByLayer                map[string]LayerAggregate `json:"byLayer"`
}

type telemetry struct {
	mu                     sync.Mutex
	ring                   []Event
	head                   int
	count                  int
	ponytailByID           map[string]bool
	totalRequests          int
	totalTokensBefore      int64
	totalTokensAfter       int64
	totalTokensSaved       int64
	totalOutputTokensSaved int64
	byLayer                map[string]LayerAggregate
}

func newTelemetry() *telemetry {
	return &telemetry{
		ring:         make([]Event, eventsRingCap),
		ponytailByID: make(map[string]bool),
		byLayer: map[string]LayerAggregate{
			"COMPACT":     {},
			"RTK":         {},
			"JSON_PRUNE":  {},
			"TOON":        {},
			"TOOL_SCHEMA": {},
			"DEDUP":       {},
			"PONYTAIL":    {},
		},
	}
}

func newEventID() string {
	var b [3]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("ts_%d_%s", time.Now().UnixMilli(), hex.EncodeToString(b[:]))
}

func (t *telemetry) record(ev Event, eventsPath string) {
	t.mu.Lock()
	if t.count == eventsRingCap {
		old := t.ring[t.head]
		delete(t.ponytailByID, old.EventID)
	} else {
		t.count++
	}
	t.ring[t.head] = ev
	t.head = (t.head + 1) % eventsRingCap
	if ev.EventID != "" && ev.Ponytail.Active {
		t.ponytailByID[ev.EventID] = true
	}

	t.totalRequests++
	t.totalTokensBefore += int64(ev.TokensBeforeEst)
	t.totalTokensAfter += int64(ev.TokensAfterEst)
	t.totalTokensSaved += int64(ev.TokensSaved)
	t.addLayer("COMPACT", ev.Compact.Hits, ev.Compact.TokensSaved, ev.Compact.BytesSaved)
	t.addLayer("RTK", ev.RTK.Hits, ev.RTK.TokensSaved, ev.RTK.BytesSaved)
	t.addLayer("JSON_PRUNE", ev.JSONPrune.Hits, ev.JSONPrune.TokensSaved, ev.JSONPrune.BytesSaved)
	t.addLayer("TOON", ev.Toon.Hits, ev.Toon.TokensSaved, ev.Toon.BytesSaved)
	t.addLayer("TOOL_SCHEMA", ev.ToolSchema.Hits, ev.ToolSchema.TokensSaved, ev.ToolSchema.BytesSaved)
	t.addLayer("DEDUP", ev.Dedup.Hits, ev.Dedup.TokensSaved, ev.Dedup.BytesSaved)
	if ev.Ponytail.Active {
		agg := t.byLayer["PONYTAIL"]
		agg.Requests++
		agg.Hits++
		t.byLayer["PONYTAIL"] = agg
	}
	t.mu.Unlock()

	appendJSONL(eventsPath, ev)
}

func (t *telemetry) addLayer(name string, hits, tokensSaved, bytesSaved int) {
	if hits <= 0 && tokensSaved <= 0 && bytesSaved <= 0 {
		return
	}
	agg := t.byLayer[name]
	agg.Requests++
	agg.Hits += hits
	agg.TokensSaved += tokensSaved
	agg.BytesSaved += bytesSaved
	t.byLayer[name] = agg
}

func (t *telemetry) recordUsage(eventID string, completionTokens int, eventsPath string) {
	if completionTokens <= 0 || eventID == "" {
		return
	}
	t.mu.Lock()
	active := t.ponytailByID[eventID]
	saved := 0
	if active {
		saved = int(math.Round(0.25 * float64(completionTokens)))
		t.totalOutputTokensSaved += int64(saved)
	}
	t.mu.Unlock()

	if !active {
		return
	}
	patch := UsagePatch{
		Op:                  "usagePatch",
		EventID:             eventID,
		CompletionTokens:    completionTokens,
		OutputTokensSaved:   saved,
		PonytailOutputSaved: saved,
	}
	appendJSONL(eventsPath, patch)
}

func (t *telemetry) snapshot() StatsSnapshot {
	t.mu.Lock()
	defer t.mu.Unlock()
	byLayer := make(map[string]LayerAggregate, len(t.byLayer))
	for k, v := range t.byLayer {
		byLayer[k] = v
	}
	pct := 0.0
	if t.totalTokensBefore > 0 {
		pct = math.Round(float64(t.totalTokensSaved)/float64(t.totalTokensBefore)*1000) / 10
	}
	return StatsSnapshot{
		TotalRequests:          t.totalRequests,
		TotalTokensBefore:      t.totalTokensBefore,
		TotalTokensAfter:       t.totalTokensAfter,
		TotalTokensSaved:       t.totalTokensSaved,
		SavedPct:               pct,
		TotalOutputTokensSaved: t.totalOutputTokensSaved,
		ByLayer:                byLayer,
	}
}

func (t *telemetry) recent(limit int) []Event {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.count == 0 {
		return nil
	}
	if limit <= 0 || limit > t.count {
		limit = t.count
	}
	out := make([]Event, limit)
	for i := 0; i < limit; i++ {
		idx := (t.head - 1 - i + eventsRingCap) % eventsRingCap
		out[i] = t.ring[idx]
	}
	return out
}

var (
	eventsWriteMu            sync.Mutex
	lastTelemetryErrUnixNano atomic.Int64
)

func logTelemetryWriteError(path string, err error) {
	if err == nil {
		return
	}
	now := time.Now().UnixNano()
	prev := lastTelemetryErrUnixNano.Load()
	if now-prev < int64(30*time.Second) {
		return
	}
	if lastTelemetryErrUnixNano.CompareAndSwap(prev, now) {
		slog.Warn("tokensaver: failed to write telemetry jsonl", "path", path, "error", err)
	}
}

func appendJSONL(path string, v any) {
	if path == "" {
		return
	}
	line, err := json.Marshal(v)
	if err != nil {
		logTelemetryWriteError(path, err)
		return
	}
	line = append(line, '\n')

	eventsWriteMu.Lock()
	defer eventsWriteMu.Unlock()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		logTelemetryWriteError(path, err)
		return
	}
	if info, err := os.Stat(path); err == nil && info.Size()+int64(len(line)) > eventsMaxFileBytes {
		backup := path + ".1"
		_ = os.Remove(backup)
		if err := os.Rename(path, backup); err != nil {
			logTelemetryWriteError(path, err)
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		logTelemetryWriteError(path, err)
		return
	}
	if _, err := f.Write(line); err != nil {
		logTelemetryWriteError(path, err)
	}
	if err := f.Close(); err != nil {
		logTelemetryWriteError(path, err)
	}
}
