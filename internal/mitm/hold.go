package mitm

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"time"
)

const (
	// DefaultHoldOnRestartMs is the default brief hold window during transient backend restarts.
	DefaultHoldOnRestartMs = 4000
	defaultHoldPollMs      = 200
)

func resolveHoldDuration(holdMs int) time.Duration {
	if holdMs < 0 {
		return 0
	}
	if holdMs == 0 {
		return DefaultHoldOnRestartMs * time.Millisecond
	}
	return time.Duration(holdMs) * time.Millisecond
}

func isHoldRetryableStatus(code int) bool {
	return code == http.StatusServiceUnavailable || code == http.StatusBadGateway
}

// holdGate buffers pre-commit headers so transient 502/503 responses can be retried
// before committing headers to the client ResponseWriter.
type holdGate struct {
	w         http.ResponseWriter
	flusher   http.Flusher
	header    http.Header
	status    int
	buf       bytes.Buffer
	stream    bool
	committed bool
	held      bool
}

func newHoldGate(w http.ResponseWriter, stream bool) *holdGate {
	flusher, _ := w.(http.Flusher)
	return &holdGate{
		w:       w,
		flusher: flusher,
		header:  make(http.Header),
		status:  http.StatusOK,
		stream:  stream,
	}
}

func (h *holdGate) Header() http.Header { return h.header }

func (h *holdGate) WriteHeader(code int) {
	if h.committed || h.held {
		return
	}
	h.status = code
	if isHoldRetryableStatus(code) {
		h.held = true
		return
	}
	if h.stream {
		copyHeaderMap(h.w.Header(), h.header)
		h.w.WriteHeader(code)
		h.committed = true
	}
}

func (h *holdGate) Write(p []byte) (int, error) {
	if h.held {
		return h.buf.Write(p)
	}
	if h.stream {
		if !h.committed {
			h.WriteHeader(http.StatusOK)
		}
		return h.w.Write(p)
	}
	return h.buf.Write(p)
}

func (h *holdGate) Flush() {
	if h.held || !h.committed || !h.stream || h.flusher == nil {
		return
	}
	h.flusher.Flush()
}

func (h *holdGate) commitBuffered(dst http.ResponseWriter) {
	if h.committed {
		return
	}
	copyHeaderMap(dst.Header(), h.header)
	dst.WriteHeader(h.status)
	if h.buf.Len() > 0 {
		_, _ = dst.Write(h.buf.Bytes())
	}
	h.committed = true
}

func copyHeaderMap(dst, src http.Header) {
	for k, vals := range src {
		dst.Del(k)
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}

func waitHoldInterval(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func cloneLocalRequest(orig *http.Request, innerBody []byte) *http.Request {
	req := orig.Clone(orig.Context())
	req.Body = io.NopCloser(bytes.NewReader(innerBody))
	req.ContentLength = int64(len(innerBody))
	req.Header = orig.Header.Clone()
	req.Header.Del("Content-Encoding")
	req.Header.Set("Content-Type", "application/json")
	return req
}

// runWithHold retries attempt while it reports a transient 502/503 up to holdMax,
// polling every pollInterval and honoring ctx cancellation.
func runWithHold(
	ctx context.Context,
	holdMax time.Duration,
	pollInterval time.Duration,
	attempt func() (status int, commit func(), retryable bool),
) (finalStatus int, commitFn func()) {
	if pollInterval <= 0 {
		pollInterval = defaultHoldPollMs * time.Millisecond
	}
	deadline := time.Now().Add(holdMax)
	for {
		status, commit, retryable := attempt()
		if !retryable || holdMax <= 0 {
			return status, commit
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return status, commit
		}
		wait := pollInterval
		if remaining < wait {
			wait = remaining
		}
		if !waitHoldInterval(ctx, wait) {
			return status, commit
		}
	}
}
