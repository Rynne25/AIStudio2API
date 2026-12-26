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
	maxRequestBodyBytes  = 32 << 20 // 32 MiB: accommodates 1M-token prompts & inline images
	maxCatalogBodyBytes  = 64 << 20 // 64 MiB
	antigravityUAVersion = "2.40.1"
	keepaliveDelay       = 2800 * time.Millisecond
)

const thinkingKeepaliveSSE = "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"thought\":true,\"text\":\"\\u200b\"}]}}]}}\r\n\r\n"

var (
	uaVersionRe    = regexp.MustCompile(`(?i)(antigravity/(?:hub/)?)([0-9]+\.[0-9]+\.[0-9]+)`)
	usageMetaBytes = []byte(`"usageMetadata"`)
	sseErrorKey    = []byte(`"error"`)
	sseResponseKey = []byte(`"response"`)
	sseDataPrefix  = []byte("data:")
	sseDoneToken   = []byte("[DONE]")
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

// envelopeMeta holds top-level JSON slices so routing, unwrapping, and passthrough rewriting
// never recursively decode large contents/tools arrays.
type envelopeMeta struct {
	outer      map[string]json.RawMessage
	inner      map[string]json.RawMessage
	rawRequest json.RawMessage
	hasRequest bool
	model      string
	thinking   any
}

// scanTopLevelJSONObject parses only the top-level fields of a JSON object in a single pass,
// returning zero-copy raw value slices referencing data directly without recursively decoding
// large nested arrays/objects (such as contents or tools).
func scanTopLevelJSONObject(data []byte) (map[string]json.RawMessage, error) {
	n := len(data)
	i := skipJSONWS(data, 0)
	if i >= n {
		return nil, fmt.Errorf("unexpected end of JSON input")
	}
	if data[i] == 'n' && i+4 <= n && string(data[i:i+4]) == "null" {
		if skipJSONWS(data, i+4) == n {
			return nil, nil
		}
		return nil, fmt.Errorf("invalid trailing data after null")
	}
	if data[i] != '{' {
		return nil, fmt.Errorf("expected JSON object")
	}
	i = skipJSONWS(data, i+1)
	out := make(map[string]json.RawMessage, 8)
	if i < n && data[i] == '}' {
		if skipJSONWS(data, i+1) != n {
			return nil, fmt.Errorf("invalid trailing data after object")
		}
		return out, nil
	}
	for {
		if i >= n || data[i] != '"' {
			return nil, fmt.Errorf("expected object key string")
		}
		keyStart := i
		keyEnd, hasEscape, err := scanJSONString(data, i)
		if err != nil {
			return nil, err
		}
		var key string
		if !hasEscape {
			key = string(data[keyStart+1 : keyEnd-1])
		} else if err := json.Unmarshal(data[keyStart:keyEnd], &key); err != nil {
			return nil, err
		}
		i = skipJSONWS(data, keyEnd)
		if i >= n || data[i] != ':' {
			return nil, fmt.Errorf("expected ':' after object key")
		}
		valStart := skipJSONWS(data, i+1)
		valEnd, err := scanJSONValue(data, valStart)
		if err != nil {
			return nil, err
		}
		out[key] = data[valStart:valEnd]
		i = skipJSONWS(data, valEnd)
		if i >= n {
			return nil, fmt.Errorf("unexpected end of JSON object")
		}
		if data[i] == '}' {
			if skipJSONWS(data, i+1) != n {
				return nil, fmt.Errorf("invalid trailing data after object")
			}
			return out, nil
		}
		if data[i] != ',' {
			return nil, fmt.Errorf("expected ',' or '}' in object")
		}
		i = skipJSONWS(data, i+1)
	}
}

func skipJSONWS(data []byte, i int) int {
	for i < len(data) {
		switch data[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}

// scanJSONString starts at the opening '"' and returns the index immediately after the closing '"'.
func scanJSONString(data []byte, i int) (end int, hasEscape bool, err error) {
	n := len(data)
	i++ // skip opening '"'
	for i < n {
		c := data[i]
		if c == '"' {
			return i + 1, hasEscape, nil
		}
		if c == '\\' {
			hasEscape = true
			i += 2
			if i > n {
				return 0, true, fmt.Errorf("unterminated escape in string")
			}
			continue
		}
		if c < 0x20 {
			return 0, hasEscape, fmt.Errorf("invalid control character in string")
		}
		i++
	}
	return 0, hasEscape, fmt.Errorf("unterminated JSON string")
}

// scanJSONValue skips one JSON value starting at i and returns the index immediately after it.
func scanJSONValue(data []byte, i int) (int, error) {
	n := len(data)
	if i >= n {
		return 0, fmt.Errorf("unexpected end of JSON value")
	}
	switch data[i] {
	case '"':
		end, _, err := scanJSONString(data, i)
		return end, err
	case '{', '[':
		depth := 0
		for i < n {
			c := data[i]
			switch c {
			case '"':
				end, _, err := scanJSONString(data, i)
				if err != nil {
					return 0, err
				}
				i = end
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1, nil
				}
			}
			i++
		}
		return 0, fmt.Errorf("unterminated composite JSON value")
	case 't':
		if i+4 <= n && string(data[i:i+4]) == "true" {
			return i + 4, nil
		}
		return 0, fmt.Errorf("invalid literal")
	case 'f':
		if i+5 <= n && string(data[i:i+5]) == "false" {
			return i + 5, nil
		}
		return 0, fmt.Errorf("invalid literal")
	case 'n':
		if i+4 <= n && string(data[i:i+4]) == "null" {
			return i + 4, nil
		}
		return 0, fmt.Errorf("invalid literal")
	default:
		// Number token
		start := i
		for i < n {
			c := data[i]
			if (c >= '0' && c <= '9') || c == '-' || c == '+' || c == '.' || c == 'e' || c == 'E' {
				i++
				continue
			}
			break
		}
		if i == start {
			return 0, fmt.Errorf("invalid JSON token")
		}
		return i, nil
	}
}

func parseEnvelopeMeta(body []byte) (envelopeMeta, error) {
	var meta envelopeMeta
	outer, err := scanTopLevelJSONObject(body)
	if err != nil {
		return meta, fmt.Errorf("mitm: parse envelope JSON: %w", err)
	}
	meta.outer = outer
	if meta.outer == nil {
		return meta, nil
	}
	if rawModel, ok := meta.outer["model"]; ok {
		var m string
		if json.Unmarshal(rawModel, &m) == nil {
			meta.model = strings.TrimPrefix(strings.TrimSpace(m), "models/")
		}
	}
	if rawReq, ok := meta.outer["request"]; ok {
		trimmed := bytes.TrimSpace(rawReq)
		if len(trimmed) > 0 && trimmed[0] == '{' {
			if inner, err := scanTopLevelJSONObject(trimmed); err == nil && inner != nil {
				meta.inner = inner
				meta.rawRequest = trimmed
				meta.hasRequest = true
				if meta.model == "" {
					if rawModel, ok := inner["model"]; ok {
						var m string
						if json.Unmarshal(rawModel, &m) == nil {
							meta.model = strings.TrimPrefix(strings.TrimSpace(m), "models/")
						}
					}
				}
			}
		}
	}
	if meta.hasRequest {
		if v := extractThinkingLevelRaw(meta.inner); v != nil {
			meta.thinking = v
		}
	}
	if meta.thinking == nil {
		meta.thinking = extractThinkingLevelRaw(meta.outer)
	}
	return meta, nil
}

func extractThinkingLevelRaw(obj map[string]json.RawMessage) any {
	rawGC, ok := obj["generationConfig"]
	if !ok || len(rawGC) == 0 {
		return nil
	}
	var gc struct {
		ThinkingConfig *struct {
			ThinkingLevel any `json:"thinkingLevel"`
		} `json:"thinkingConfig"`
	}
	if json.Unmarshal(rawGC, &gc) != nil || gc.ThinkingConfig == nil {
		return nil
	}
	return gc.ThinkingConfig.ThinkingLevel
}

// assembleRawJSONObject serializes a map of already-validated JSON raw values with deterministic
// key ordering and zero re-scanning of large raw payloads (such as contents/tools).
func assembleRawJSONObject(obj map[string]json.RawMessage) ([]byte, error) {
	if len(obj) == 0 {
		return []byte("{}"), nil
	}
	keys := make([]string, 0, len(obj))
	total := 2
	for k, v := range obj {
		keys = append(keys, k)
		total += len(k) + len(v) + 6
	}
	sortStringsSmall(keys)
	out := make([]byte, 0, total)
	out = append(out, '{')
	for i, k := range keys {
		if i > 0 {
			out = append(out, ',')
		}
		if isSimpleASCIIKey(k) {
			out = append(out, '"')
			out = append(out, k...)
			out = append(out, '"', ':')
		} else {
			kb, err := json.Marshal(k)
			if err != nil {
				return nil, err
			}
			out = append(out, kb...)
			out = append(out, ':')
		}
		val := bytes.TrimSpace(obj[k])
		if len(val) == 0 {
			out = append(out, "null"...)
		} else {
			out = append(out, val...)
		}
	}
	out = append(out, '}')
	return out, nil
}

func isSimpleASCIIKey(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c >= 0x7f || c == '"' || c == '\\' {
			return false
		}
	}
	return true
}

func sortStringsSmall(a []string) {
	for i := 1; i < len(a); i++ {
		v := a[i]
		j := i - 1
		for j >= 0 && a[j] > v {
			a[j+1] = a[j]
			j--
		}
		a[j+1] = v
	}
}

// UnwrapEnvelope extracts the inner Gemini request JSON from an Antigravity envelope
// and applies normalized thinkingConfig overrides when resolved.
func UnwrapEnvelope(body []byte, res Resolution) ([]byte, error) {
	meta, err := parseEnvelopeMeta(body)
	if err != nil {
		return nil, err
	}
	return unwrapEnvelopeFromMeta(meta, body, res)
}

func unwrapEnvelopeFromMeta(meta envelopeMeta, origBody []byte, res Resolution) ([]byte, error) {
	target := meta.outer
	rawTarget := bytes.TrimSpace(origBody)
	if meta.hasRequest {
		target = meta.inner
		rawTarget = meta.rawRequest
	}
	if target == nil {
		return []byte("null"), nil
	}

	rawGC, hasGC := target["generationConfig"]
	// Fast path: no thinking override and no generationConfig to normalize -> zero re-marshal.
	if res.ThinkingBudget == nil && res.ThinkingLevel == "" && !hasGC {
		return rawTarget, nil
	}

	var gc map[string]any
	if hasGC {
		trimmedGC := bytes.TrimSpace(rawGC)
		if len(trimmedGC) > 0 && trimmedGC[0] == '{' {
			_ = json.Unmarshal(trimmedGC, &gc)
		}
	}

	changed := applyThinkingOverrideToGC(&gc, res)
	if !changed {
		return rawTarget, nil
	}
	encodedGC, err := json.Marshal(gc)
	if err != nil {
		return nil, err
	}
	target["generationConfig"] = encodedGC
	return assembleRawJSONObject(target)
}

func applyThinkingOverrideToGC(gcPtr *map[string]any, res Resolution) bool {
	gc := *gcPtr
	tc, _ := gc["thinkingConfig"].(map[string]any)

	ensure := func() {
		if gc == nil {
			gc = map[string]any{}
			*gcPtr = gc
		}
		if tc == nil {
			tc = map[string]any{}
			gc["thinkingConfig"] = tc
		}
	}

	if res.ThinkingBudget != nil {
		ensure()
		if *res.ThinkingBudget == -1 {
			if _, ok := tc["thinkingBudget"]; !ok {
				return false
			}
			delete(tc, "thinkingBudget")
			return true
		}
		tc["thinkingBudget"] = *res.ThinkingBudget
		delete(tc, "thinkingLevel")
		return true
	}

	if res.ThinkingLevel != "" {
		ensure()
		changed := false
		if cur, ok := tc["thinkingLevel"].(string); !ok || cur != res.ThinkingLevel {
			tc["thinkingLevel"] = res.ThinkingLevel
			changed = true
		}
		if _, ok := tc["thinkingBudget"]; ok {
			delete(tc, "thinkingBudget")
			changed = true
		}
		return changed
	}

	// Normalize any incoming thinkingConfig.thinkingLevel / thinkingBudget: -1 in place.
	if tc == nil {
		return false
	}
	changed := false
	if rawBudget, ok := tc["thinkingBudget"]; ok {
		if _, isNeg := isNegativeOne(rawBudget); isNeg {
			delete(tc, "thinkingBudget")
			changed = true
		}
	}
	if rawLevel, ok := tc["thinkingLevel"]; ok {
		level, budget, omit := NormalizeThinkingValue(rawLevel)
		switch {
		case omit:
			delete(tc, "thinkingLevel")
			changed = true
		case budget != nil:
			delete(tc, "thinkingLevel")
			tc["thinkingBudget"] = *budget
			changed = true
		case level != "":
			if cur, ok := rawLevel.(string); !ok || cur != level {
				tc["thinkingLevel"] = level
				changed = true
			}
		}
	}
	return changed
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
	outer, err := scanTopLevelJSONObject(body)
	if err != nil || outer == nil {
		return body
	}
	isNeon := strings.Contains(strings.ToLower(model), "neon")
	outerChanged := false

	if rawMeta, ok := outer["metadata"]; ok {
		var meta map[string]any
		if json.Unmarshal(rawMeta, &meta) == nil && meta != nil {
			if cur, _ := meta["ideVersion"].(string); cur != antigravityUAVersion {
				meta["ideVersion"] = antigravityUAVersion
				if encoded, err := json.Marshal(meta); err == nil {
					outer["metadata"] = encoded
					outerChanged = true
				}
			}
		}
	}

	if patchPassthroughThinkingRaw(outer, isNeon) {
		outerChanged = true
	}

	if rawReq, ok := outer["request"]; ok {
		trimmed := bytes.TrimSpace(rawReq)
		if len(trimmed) > 0 && trimmed[0] == '{' {
			if inner, err := scanTopLevelJSONObject(trimmed); err == nil && inner != nil {
				if patchPassthroughThinkingRaw(inner, isNeon) {
					if encodedInner, err := assembleRawJSONObject(inner); err == nil {
						outer["request"] = encodedInner
						outerChanged = true
					}
				}
			}
		}
	}

	if !outerChanged {
		return body
	}
	out, err := assembleRawJSONObject(outer)
	if err != nil {
		return body
	}
	return out
}

func patchPassthroughThinkingRaw(node map[string]json.RawMessage, isNeon bool) bool {
	rawGC, ok := node["generationConfig"]
	if !ok || len(rawGC) == 0 {
		return false
	}
	var gc map[string]any
	if json.Unmarshal(rawGC, &gc) != nil || gc == nil {
		return false
	}
	tc, ok := gc["thinkingConfig"].(map[string]any)
	if !ok {
		return false
	}
	rawLevel, ok := tc["thinkingLevel"]
	if !ok {
		return false
	}
	changed := false
	switch v := rawLevel.(type) {
	case string:
		switch v {
		case "MINIMAL":
			tc["thinkingLevel"] = "LOW"
			changed = true
		case "minimal":
			tc["thinkingLevel"] = "low"
			changed = true
		case "XHIGH":
			if !isNeon {
				tc["thinkingLevel"] = "HIGH"
				changed = true
			}
		case "xhigh":
			if !isNeon {
				tc["thinkingLevel"] = "high"
				changed = true
			}
		}
	case float64:
		if !isNeon && int(v) == 100 {
			tc["thinkingLevel"] = "high"
			changed = true
		}
	}
	if !changed {
		return false
	}
	encoded, err := json.Marshal(gc)
	if err != nil {
		return false
	}
	node["generationConfig"] = encoded
	return true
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
	statusCode        int
	wroteHeader       bool
	wroteStreamHeader bool
	buf              bytes.Buffer // non-stream buffer or incomplete SSE line buffer
	outBuf           bytes.Buffer // reusable SSE frame scratch buffer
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
		ew.wroteStreamHeader = true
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
		line := bytes.TrimRight(data[:idx], "\r")
		ew.emitSSELineLocked(line)
		ew.buf.Next(idx + 1)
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
			line := bytes.TrimRight(ew.buf.Bytes(), "\r")
			ew.emitSSELineLocked(line)
			ew.buf.Reset()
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
	if ew.wroteStreamHeader {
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
	ew.wroteStreamHeader = true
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

func (ew *EnvelopeWriter) emitSSELineLocked(line []byte) {
	if len(line) == 0 {
		return
	}
	if !bytes.HasPrefix(line, sseDataPrefix) {
		ew.outBuf.Reset()
		ew.outBuf.Grow(len(line) + 4)
		ew.outBuf.Write(line)
		ew.outBuf.WriteString("\r\n\r\n")
		_, _ = ew.w.Write(ew.outBuf.Bytes())
		return
	}
	payload := bytes.TrimSpace(line[len(sseDataPrefix):])
	if len(payload) == 0 {
		return
	}
	if bytes.Equal(payload, sseDoneToken) {
		_, _ = io.WriteString(ew.w, "data: [DONE]\r\n\r\n")
		return
	}
	wrap := ew.shouldWrapPayloadLocked(payload)
	ew.outBuf.Reset()
	if wrap {
		ew.outBuf.Grow(len(payload) + 23)
		ew.outBuf.WriteString(`data: {"response":`)
		ew.outBuf.Write(payload)
		ew.outBuf.WriteString("}\r\n\r\n")
	} else {
		ew.outBuf.Grow(len(payload) + 10)
		ew.outBuf.WriteString("data: ")
		ew.outBuf.Write(payload)
		ew.outBuf.WriteString("\r\n\r\n")
	}
	_, _ = ew.w.Write(ew.outBuf.Bytes())
	if ew.flusher != nil {
		ew.flusher.Flush()
	}
}

type envelopeUsageMeta struct {
	CandidatesTokenCount int `json:"candidatesTokenCount"`
}

type envelopeProbe struct {
	Error         json.RawMessage    `json:"error"`
	Response      json.RawMessage    `json:"response"`
	UsageMetadata *envelopeUsageMeta `json:"usageMetadata"`
}

func (ew *EnvelopeWriter) shouldWrapPayloadLocked(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	// Fast path for normal streaming chunks with no error/response/usageMetadata fields:
	// validate JSON without allocating any map or struct.
	if raw[0] == '{' &&
		!bytes.Contains(raw, sseErrorKey) &&
		!bytes.Contains(raw, sseResponseKey) &&
		!bytes.Contains(raw, usageMetaBytes) {
		if !json.Valid(raw) {
			return false
		}
		return ew.statusCode < 400
	}
	var probe envelopeProbe
	if err := json.Unmarshal(raw, &probe); err != nil {
		return false
	}
	if probe.UsageMetadata != nil && probe.UsageMetadata.CandidatesTokenCount > ew.completionTokens {
		ew.completionTokens = probe.UsageMetadata.CandidatesTokenCount
	} else if len(probe.Response) > 0 && bytes.Contains(probe.Response, usageMetaBytes) {
		var inner struct {
			UsageMetadata *envelopeUsageMeta `json:"usageMetadata"`
		}
		if json.Unmarshal(probe.Response, &inner) == nil && inner.UsageMetadata != nil && inner.UsageMetadata.CandidatesTokenCount > ew.completionTokens {
			ew.completionTokens = inner.UsageMetadata.CandidatesTokenCount
		}
	}
	// Keep error payloads and already-wrapped envelopes untouched.
	if len(probe.Error) > 0 || len(probe.Response) > 0 || ew.statusCode >= 400 {
		return false
	}
	return true
}

func (ew *EnvelopeWriter) wrapJSONPayloadLocked(raw []byte) []byte {
	if !ew.shouldWrapPayloadLocked(raw) {
		return raw
	}
	out := make([]byte, 0, len(raw)+13)
	out = append(out, `{"response":`...)
	out = append(out, raw...)
	out = append(out, '}')
	return out
}
