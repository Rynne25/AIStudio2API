package mitm

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	keepaliveDelay       = 2800 * time.Millisecond
	thinkingKeepaliveSSE = "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"thought\":true,\"text\":\"\\u200b\"}]}}]}}\r\n\r\n"
)

var (
	usageMetaBytes = []byte(`"usageMetadata"`)
	sseErrorKey    = []byte(`"error"`)
	sseResponseKey = []byte(`"response"`)
	sseDataPrefix  = []byte("data:")
	sseDoneToken   = []byte("[DONE]")
)

type EnvelopeWriter struct {
	w                http.ResponseWriter
	flusher          http.Flusher
	stream           bool
	keepaliveEnabled bool
	keepaliveDelay   time.Duration

	mu                sync.Mutex
	header            http.Header
	statusCode        int
	wroteHeader       bool
	wroteStreamHeader bool
	buf               bytes.Buffer // non-stream buffer or incomplete SSE line buffer
	outBuf            bytes.Buffer // reusable SSE frame scratch buffer
	sawFirstEvent     bool
	stopKeepalive     chan struct{}
	keepaliveStopped  bool
	keepaliveDone     chan struct{}
	completionTokens  int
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

// Flush forwards flushes to the underlying ResponseWriter when streaming headers have been written.
func (ew *EnvelopeWriter) Flush() {
	ew.mu.Lock()
	defer ew.mu.Unlock()
	if ew.stream && !ew.wroteStreamHeader {
		return
	}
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
