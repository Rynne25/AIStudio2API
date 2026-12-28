package mitm

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"golang.org/x/net/http2"
)

const (
	h2ReadIdleTimeout            = 30 * time.Second
	h2PingTimeout                = 5 * time.Second
	h2MaxIdleConns               = 100
	h2MaxIdleConnsPerHost        = 16
	h2IdleConnTimeout            = 90 * time.Second
	h2TLSHandshakeTimeout        = 10 * time.Second
	h2ResponseHeaderTimeout      = 60 * time.Second
	h2ExpectContinueTimeout      = 1 * time.Second
	h2DialTimeout                = 10 * time.Second
	h2DialKeepAlive              = 30 * time.Second
	h2StrictMaxConcurrentStreams = true
)

// NewHardenedUpstreamTransport builds an HTTP/2-hardened transport bypassing hosts redirection via dns.
func NewHardenedUpstreamTransport(dns *UpstreamDNS, insecureSkipVerify bool) *http.Transport {
	dialer := &net.Dialer{Timeout: h2DialTimeout, KeepAlive: h2DialKeepAlive}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := dns.Resolve(ctx, host)
			if err != nil {
				return nil, err
			}
			var lastErr error
			for _, ip := range ips {
				conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if dialErr == nil {
					return conn, nil
				}
				lastErr = dialErr
			}
			return nil, lastErr
		},
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          h2MaxIdleConns,
		MaxIdleConnsPerHost:   h2MaxIdleConnsPerHost,
		IdleConnTimeout:       h2IdleConnTimeout,
		TLSHandshakeTimeout:   h2TLSHandshakeTimeout,
		ResponseHeaderTimeout: h2ResponseHeaderTimeout,
		ExpectContinueTimeout: h2ExpectContinueTimeout,
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: insecureSkipVerify, //nolint:gosec // controlled by explicit config flag
			NextProtos:         []string{"h2", "http/1.1"},
			MinVersion:         tls.VersionTLS12,
		},
	}
	if h2Tr, err := http2.ConfigureTransports(tr); err == nil && h2Tr != nil {
		h2Tr.ReadIdleTimeout = h2ReadIdleTimeout
		h2Tr.PingTimeout = h2PingTimeout
		h2Tr.StrictMaxConcurrentStreams = h2StrictMaxConcurrentStreams
		h2Tr.AllowHTTP = false
	}
	return tr
}

// NewUpstreamRoundTripper returns a resilient HTTP/2 RoundTripper that evicts stale
// connections and retries once on pre-header GOAWAY or EOF errors.
func NewUpstreamRoundTripper(dns *UpstreamDNS, insecureSkipVerify bool) http.RoundTripper {
	tr := NewHardenedUpstreamTransport(dns, insecureSkipVerify)
	return &ResilientUpstreamRoundTripper{
		base:      tr,
		closeIdle: tr.CloseIdleConnections,
	}
}

// ResilientUpstreamRoundTripper wraps an http.RoundTripper to evict stale pooled
// HTTP/2 sessions and retry idempotent/replayable requests on GOAWAY or EOF.
type ResilientUpstreamRoundTripper struct {
	base      http.RoundTripper
	closeIdle func()
}

// RoundTrip executes req and retries once after evicting idle connections on stale H2 GOAWAY/EOF.
func (rt *ResilientUpstreamRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := rt.base.RoundTrip(req)
	if err == nil || !isStaleH2Error(err) || !canRetryRequest(req) {
		return resp, err
	}
	if rt.closeIdle != nil {
		rt.closeIdle()
	}
	retryReq, cloneErr := cloneRetryRequest(req)
	if cloneErr != nil {
		return resp, err
	}
	return rt.base.RoundTrip(retryReq)
}

// CloseIdleConnections forwards idle connection eviction to the underlying transport.
func (rt *ResilientUpstreamRoundTripper) CloseIdleConnections() {
	if rt.closeIdle != nil {
		rt.closeIdle()
	}
}

func canRetryRequest(req *http.Request) bool {
	if req == nil || req.Context().Err() != nil {
		return false
	}
	if req.Body == nil || req.ContentLength == 0 {
		return true
	}
	return req.GetBody != nil
}

func cloneRetryRequest(req *http.Request) (*http.Request, error) {
	cloned := req.Clone(req.Context())
	if req.Body != nil && req.GetBody != nil {
		body, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		cloned.Body = body
	}
	return cloned, nil
}

func isStaleH2Error(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var goAway http2.GoAwayError
	if errors.As(err, &goAway) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "goaway") ||
		strings.Contains(msg, "http2: client conn is closed") ||
		strings.Contains(msg, "http2: server sent goaway") ||
		strings.Contains(msg, "connection reset by peer") ||
		strings.Contains(msg, "use of closed network connection")
}
