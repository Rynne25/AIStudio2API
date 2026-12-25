package mitm

import (
	"bytes"
	"compress/flate"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/gzip"
	"github.com/klauspost/compress/zstd"
	brrr "github.com/molecule-man/go-brrr"
)

const (
	maxRequestBodyBytes  = 8 << 20  // 8 MiB
	maxCatalogBodyBytes  = 64 << 20 // 64 MiB
	antigravityUAVersion = "2.40.1"
	keepaliveDelay       = 2800 * time.Millisecond
)

const thinkingKeepaliveSSE = "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"thought\":true,\"text\":\"\\u200b\"}]}}]}}\r\n\r\n"

var (
	uaVersionRe    = regexp.MustCompile(`(?i)(antigravity/(?:hub/)?)([0-9]+\.[0-9]+\.[0-9]+)`)
	hopByHopHeader = map[string]bool{
		"connection":          true,
		"keep-alive":          true,
		"proxy-authenticate":  true,
		"proxy-authorization": true,
		"proxy-connection":    true,
		"te":                  true,
		"trailer":             true,
		"transfer-encoding":   true,
		"upgrade":             true,
		"host":                true,
		"content-length":      true,
		"content-encoding":    true,
	}
)

// DecodeBody decompresses gzip (including magic bytes 0x1f 0x8b), br, zstd, and deflate payloads up to limit bytes.
func DecodeBody(raw []byte, contentEncoding string, limit int64) ([]byte, error) {
	if len(raw) == 0 {
		return raw, nil
	}
	enc := strings.ToLower(strings.TrimSpace(contentEncoding))
	if enc == "" && len(raw) >= 2 && raw[0] == 0x1f && raw[1] == 0x8b {
		enc = "gzip"
	}
	if enc == "" || enc == "identity" {
		if int64(len(raw)) > limit {
			return nil, fmt.Errorf("mitm: body exceeds %d bytes", limit)
		}
		return raw, nil
	}

	parts := strings.Split(enc, ",")
	data := raw
	for i := len(parts) - 1; i >= 0; i-- {
		step := strings.TrimSpace(parts[i])
		if step == "" || step == "identity" {
			continue
		}
		var (
			rc  io.ReadCloser
			err error
		)
		switch step {
		case "gzip", "x-gzip":
			rc, err = gzip.NewReader(bytes.NewReader(data))
		case "br":
			rc = io.NopCloser(brrr.NewReader(bytes.NewReader(data)))
		case "zstd":
			var dec *zstd.Decoder
			dec, err = zstd.NewReader(bytes.NewReader(data), zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(uint64(limit)))
			if err == nil {
				rc = dec.IOReadCloser()
			}
		case "deflate":
			rc = flate.NewReader(bytes.NewReader(data))
		default:
			return nil, fmt.Errorf("mitm: unsupported content-encoding %q", step)
		}
		if err != nil {
			return nil, fmt.Errorf("mitm: open %s decoder: %w", step, err)
		}
		decoded, readErr := io.ReadAll(io.LimitReader(rc, limit+1))
		_ = rc.Close()
		if readErr != nil {
			return nil, fmt.Errorf("mitm: decode %s body: %w", step, readErr)
		}
		if int64(len(decoded)) > limit {
			return nil, fmt.Errorf("mitm: decoded body exceeds %d bytes", limit)
		}
		data = decoded
	}
	return data, nil
}

// UnwrapEnvelope extracts the inner Gemini request JSON from an Antigravity envelope
// and applies normalized thinkingConfig overrides when resolved.
func UnwrapEnvelope(body []byte, res Resolution) ([]byte, error) {
	var outer map[string]any
	if err := json.Unmarshal(body, &outer); err != nil {
		return nil, fmt.Errorf("mitm: parse envelope JSON: %w", err)
	}
	inner, ok := outer["request"].(map[string]any)
	if !ok {
		inner = outer
	}
	applyThinkingOverride(inner, res)
	return json.Marshal(inner)
}

func applyThinkingOverride(inner map[string]any, res Resolution) {
	gc, _ := inner["generationConfig"].(map[string]any)
	tc, _ := gc["thinkingConfig"].(map[string]any)

	if res.ThinkingBudget != nil {
		gc, tc = ensureThinkingConfig(inner, gc, tc)
		if *res.ThinkingBudget == -1 {
			delete(tc, "thinkingBudget")
		} else {
			tc["thinkingBudget"] = *res.ThinkingBudget
			delete(tc, "thinkingLevel")
		}
		return
	}

	if res.ThinkingLevel != "" {
		gc, tc = ensureThinkingConfig(inner, gc, tc)
		tc["thinkingLevel"] = res.ThinkingLevel
		if b, ok := tc["thinkingBudget"]; ok {
			if _, isNeg := isNegativeOne(b); isNeg {
				delete(tc, "thinkingBudget")
			}
		}
		return
	}

	// Normalize any incoming thinkingConfig.thinkingLevel / thinkingBudget: -1 in place.
	if tc == nil {
		return
	}
	if rawBudget, ok := tc["thinkingBudget"]; ok {
		if _, isNeg := isNegativeOne(rawBudget); isNeg {
			delete(tc, "thinkingBudget")
		}
	}
	if rawLevel, ok := tc["thinkingLevel"]; ok {
		level, budget, omit := NormalizeThinkingValue(rawLevel)
		switch {
		case omit:
			delete(tc, "thinkingLevel")
		case budget != nil:
			delete(tc, "thinkingLevel")
			tc["thinkingBudget"] = *budget
		case level != "":
			tc["thinkingLevel"] = level
		}
	}
}

func ensureThinkingConfig(inner, gc, tc map[string]any) (map[string]any, map[string]any) {
	if gc == nil {
		gc = map[string]any{}
		inner["generationConfig"] = gc
	}
	if tc == nil {
		tc = map[string]any{}
		gc["thinkingConfig"] = tc
	}
	return gc, tc
}

func isNegativeOne(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, n == -1
	case int64:
		return int(n), n == -1
	case float64:
		return int(n), int(n) == -1 && n == -1
	default:
		return 0, false
	}
}

// RewritePassthroughHeaders strips hop-by-hop headers and updates Antigravity User-Agent version.
func RewritePassthroughHeaders(dst, src http.Header, stripAuth bool) {
	for k, vals := range src {
		lk := strings.ToLower(k)
		if hopByHopHeader[lk] {
			continue
		}
		if stripAuth && lk == "authorization" {
			continue
		}
		for _, v := range vals {
			if lk == "user-agent" {
				v = rewriteUserAgent(v)
			}
			dst.Add(k, v)
		}
	}
}

func rewriteUserAgent(ua string) string {
	if ua == "" {
		return ua
	}
	return uaVersionRe.ReplaceAllString(ua, "${1}"+antigravityUAVersion)
}

// RewritePassthroughHost maps cloudcode-pa.googleapis.com to daily-cloudcode-pa.googleapis.com.
func RewritePassthroughHost(host string) string {
	h := normalizeHost(host)
	if h == "cloudcode-pa.googleapis.com" {
		return "daily-cloudcode-pa.googleapis.com"
	}
	return h
}

// RewritePassthroughBody updates metadata.ideVersion to 2.40.1, normalizes MINIMAL -> LOW,
// and downgrades XHIGH/xhigh/100 -> HIGH/high except for neon models.
func RewritePassthroughBody(body []byte, model string) []byte {
	if len(body) == 0 {
		return body
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return body
	}
	if meta, ok := obj["metadata"].(map[string]any); ok {
		meta["ideVersion"] = antigravityUAVersion
	}
	isNeon := strings.Contains(strings.ToLower(model), "neon")
	rewriteThinkingConfig := func(node map[string]any) {
		gc, ok := node["generationConfig"].(map[string]any)
		if !ok {
			return
		}
		tc, ok := gc["thinkingConfig"].(map[string]any)
		if !ok {
			return
		}
		rawLevel, ok := tc["thinkingLevel"]
		if !ok {
			return
		}
		switch v := rawLevel.(type) {
		case string:
			switch v {
			case "MINIMAL":
				tc["thinkingLevel"] = "LOW"
			case "minimal":
				tc["thinkingLevel"] = "low"
			case "XHIGH":
				if !isNeon {
					tc["thinkingLevel"] = "HIGH"
				}
			case "xhigh":
				if !isNeon {
					tc["thinkingLevel"] = "high"
				}
			}
		case float64:
			if !isNeon && int(v) == 100 {
				tc["thinkingLevel"] = "high"
			}
		}
	}
	rewriteThinkingConfig(obj)
	if inner, ok := obj["request"].(map[string]any); ok {
		rewriteThinkingConfig(inner)
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return body
	}
	return out
}

// EnvelopeWriter wraps in-process Gemini JSON or SSE responses into Antigravity's {"response": ...} envelope.
// It also tracks usageMetadata.candidatesTokenCount from emitted JSON chunks.
type EnvelopeWriter struct {
	w                http.ResponseWriter
	flusher          http.Flusher
	stream           bool
	keepaliveEnabled bool
	keepaliveDelay   time.Duration

	mu               sync.Mutex
	header           http.Header
	statusCode       int
	wroteHeader      bool
	buf              bytes.Buffer // non-stream buffer or incomplete SSE line buffer
	sawFirstEvent    bool
	stopKeepalive    chan struct{}
	keepaliveStopped bool
	keepaliveDone    chan struct{}
	completionTokens int
}

// NewEnvelopeWriter wraps w for either non-streaming JSON or SSE streaming Antigravity responses.
func NewEnvelopeWriter(w http.ResponseWriter, stream bool, enableKeepalive bool) *EnvelopeWriter {
	flusher, _ := w.(http.Flusher)
	ew := &EnvelopeWriter{
		w:                w,
		flusher:          flusher,
		stream:           stream,
		keepaliveEnabled: stream && enableKeepalive,
		keepaliveDelay:   keepaliveDelay,
		header:           make(http.Header),
		statusCode:       http.StatusOK,
	}
	if ew.keepaliveEnabled {
		ew.startKeepalive()
	}
	return ew
}

func (ew *EnvelopeWriter) startKeepalive() {
	ew.stopKeepalive = make(chan struct{})
	ew.keepaliveDone = make(chan struct{})
	go func() {
		defer close(ew.keepaliveDone)
		timer := time.NewTimer(ew.keepaliveDelay)
		defer timer.Stop()
		select {
		case <-ew.stopKeepalive:
			return
		case <-timer.C:
			ew.mu.Lock()
			defer ew.mu.Unlock()
			if ew.sawFirstEvent {
				return
			}
			ew.writeStreamHeadersLocked()
			_, _ = io.WriteString(ew.w, thinkingKeepaliveSSE)
			if ew.flusher != nil {
				ew.flusher.Flush()
			}
		}
	}()
}

func (ew *EnvelopeWriter) cancelKeepalive() {
	ew.mu.Lock()
	already := ew.keepaliveStopped
	ew.keepaliveStopped = true
	ew.sawFirstEvent = true
	ch := ew.stopKeepalive
	done := ew.keepaliveDone
	ew.mu.Unlock()
	if !already && ch != nil {
		close(ch)
		<-done
	}
}

// Header returns the buffered response headers.
func (ew *EnvelopeWriter) Header() http.Header {
	return ew.header
}

// WriteHeader records the HTTP status code.
func (ew *EnvelopeWriter) WriteHeader(code int) {
	ew.mu.Lock()
	defer ew.mu.Unlock()
	if ew.wroteHeader {
		return
	}
	ew.statusCode = code
	ew.wroteHeader = true
}

// StatusCode returns the recorded status code.
func (ew *EnvelopeWriter) StatusCode() int {
	ew.mu.Lock()
	defer ew.mu.Unlock()
	return ew.statusCode
}

// CompletionTokens returns the maximum usageMetadata.candidatesTokenCount observed in emitted chunks.
func (ew *EnvelopeWriter) CompletionTokens() int {
	ew.mu.Lock()
	defer ew.mu.Unlock()
	return ew.completionTokens
}

// Write buffers non-stream bodies or transforms SSE data frames on the fly.
func (ew *EnvelopeWriter) Write(p []byte) (int, error) {
	if !ew.stream {
		ew.mu.Lock()
		defer ew.mu.Unlock()
		return ew.buf.Write(p)
	}

	ew.cancelKeepalive()
	ew.mu.Lock()
	defer ew.mu.Unlock()

	if ew.statusCode >= 400 {
		ew.copyHeadersLocked()
		ew.w.WriteHeader(ew.statusCode)
		// Subsequent writes stream error directly.
		ew.statusCode = 0
		return ew.w.Write(p)
	}
	if ew.statusCode == 0 {
		return ew.w.Write(p)
	}

	ew.writeStreamHeadersLocked()
	ew.buf.Write(p)
	for {
		data := ew.buf.Bytes()
		idx := bytes.IndexByte(data, '\n')
		if idx < 0 {
			break
		}
		line := string(bytes.TrimRight(data[:idx], "\r"))
		ew.buf.Next(idx + 1)
		ew.emitSSELineLocked(line)
	}
	return len(p), nil
}

// Flush forwards flushes to the underlying ResponseWriter when streaming.
func (ew *EnvelopeWriter) Flush() {
	ew.mu.Lock()
	defer ew.mu.Unlock()
	if ew.flusher != nil {
		ew.flusher.Flush()
	}
}

// Finish flushes any buffered non-stream payload or trailing SSE line and stops keepalive goroutines.
func (ew *EnvelopeWriter) Finish() error {
	ew.cancelKeepalive()
	ew.mu.Lock()
	defer ew.mu.Unlock()

	if ew.stream {
		if ew.buf.Len() > 0 {
			line := string(bytes.TrimRight(ew.buf.Bytes(), "\r"))
			ew.buf.Reset()
			ew.emitSSELineLocked(line)
		}
		if ew.flusher != nil {
			ew.flusher.Flush()
		}
		return nil
	}

	raw := bytes.TrimSpace(ew.buf.Bytes())
	ew.buf.Reset()
	out := ew.wrapJSONPayloadLocked(raw)

	ew.copyHeadersLocked()
	ew.header.Del("Content-Encoding")
	ew.w.Header().Del("Content-Encoding")
	if len(out) > 0 && ew.w.Header().Get("Content-Type") == "" {
		ew.w.Header().Set("Content-Type", "application/json")
	}
	ew.w.Header().Set("Content-Length", fmt.Sprintf("%d", len(out)))
	code := ew.statusCode
	if code == 0 {
		code = http.StatusOK
	}
	ew.w.WriteHeader(code)
	if len(out) == 0 {
		return nil
	}
	_, err := ew.w.Write(out)
	return err
}

func (ew *EnvelopeWriter) writeStreamHeadersLocked() {
	if ew.wroteHeader && ew.w.Header().Get("Content-Type") == "text/event-stream; charset=utf-8" {
		return
	}
	ew.copyHeadersLocked()
	ew.w.Header().Del("Content-Length")
	ew.w.Header().Del("Content-Encoding")
	ew.w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	ew.w.Header().Set("Cache-Control", "no-cache")
	ew.w.Header().Set("X-Accel-Buffering", "no")
	code := ew.statusCode
	if code == 0 {
		code = http.StatusOK
	}
	ew.w.WriteHeader(code)
	ew.wroteHeader = true
}

func (ew *EnvelopeWriter) copyHeadersLocked() {
	for k, vals := range ew.header {
		lk := strings.ToLower(k)
		if lk == "content-length" || lk == "content-encoding" {
			continue
		}
		ew.w.Header().Del(k)
		for _, v := range vals {
			ew.w.Header().Add(k, v)
		}
	}
}

func (ew *EnvelopeWriter) emitSSELineLocked(line string) {
	if line == "" {
		return
	}
	if !strings.HasPrefix(line, "data:") {
		_, _ = io.WriteString(ew.w, line+"\r\n\r\n")
		return
	}
	payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
	if payload == "" {
		return
	}
	if payload == "[DONE]" {
		_, _ = io.WriteString(ew.w, "data: [DONE]\r\n\r\n")
		return
	}
	wrapped := ew.wrapJSONPayloadLocked([]byte(payload))
	_, _ = io.WriteString(ew.w, "data: ")
	_, _ = ew.w.Write(wrapped)
	_, _ = io.WriteString(ew.w, "\r\n\r\n")
	if ew.flusher != nil {
		ew.flusher.Flush()
	}
}

func (ew *EnvelopeWriter) wrapJSONPayloadLocked(raw []byte) []byte {
	if len(raw) == 0 {
		return raw
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return raw
	}
	ew.recordUsageLocked(obj)
	// Keep error payloads and already-wrapped envelopes untouched.
	if _, hasErr := obj["error"]; hasErr {
		return raw
	}
	if _, hasResp := obj["response"]; hasResp {
		return raw
	}
	if ew.statusCode >= 400 {
		return raw
	}
	var buf bytes.Buffer
	buf.WriteString(`{"response":`)
	buf.Write(raw)
	buf.WriteByte('}')
	return buf.Bytes()
}

func (ew *EnvelopeWriter) recordUsageLocked(obj map[string]any) {
	target := obj
	if inner, ok := obj["response"].(map[string]any); ok {
		target = inner
	}
	usage, ok := target["usageMetadata"].(map[string]any)
	if !ok {
		return
	}
	if raw, ok := usage["candidatesTokenCount"].(float64); ok && int(raw) > ew.completionTokens {
		ew.completionTokens = int(raw)
	}
}
