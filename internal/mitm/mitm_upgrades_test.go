package mitm

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/http2"
)

func TestUnifiedFailsafeIgnoresRuntimeShadowFile(t *testing.T) {
	dir := t.TempDir()
	// Legacy shadow file enables failsafe, but Gateway.cfg has FailsafeEnabled=false.
	if err := os.WriteFile(filepath.Join(dir, "failsafe-config.json"), []byte(`{"enabled":true,"fallbackOn429":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "aliases.json"), []byte(`{"antigravity":{"gemini-pro":"aistudio2api/gemini-2.5-pro"}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"from":"upstream"}`))
	}))
	defer upstream.Close()

	cfg := DefaultConfig()
	cfg.Dir = dir
	cfg.InsecureUpstream = true
	cfg.FailsafeEnabled = false
	cfg.FailsafeOn429 = false
	cfg.HoldOnRestartMs = -1

	gw, err := NewGateway(cfg, func(w http.ResponseWriter, _ *http.Request, _, _ string) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"local-404"}`))
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	gw.upstreamOverride = upstream.URL

	req := httptest.NewRequest(http.MethodPost, "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent", strings.NewReader(`{"model":"gemini-pro","request":{}}`))
	req.Host = "daily-cloudcode-pa.googleapis.com"
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected Gateway.cfg FailsafeEnabled=false to keep local 404 (not overridden by failsafe-config.json), got %d (%s)", rec.Code, rec.Body.String())
	}
}

func TestImport9RouterMigratesLegacyFailsafe(t *testing.T) {
	src := t.TempDir()
	dst := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "failsafe-config.json"), []byte(`{"enabled":true,"fallbackOn429":true}`), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultConfig()
	cfg.Dir = dst
	cfg.Import9RouterDir = src
	gw, err := NewGateway(cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := gw.Import9Router(true); err != nil {
		t.Fatalf("Import9Router: %v", err)
	}
	gw.mu.RLock()
	gotEnabled := gw.cfg.FailsafeEnabled
	got429 := gw.cfg.FailsafeOn429
	gw.mu.RUnlock()
	if !gotEnabled || !got429 {
		t.Fatalf("expected Import9Router to migrate legacy failsafe flags, got enabled=%v on429=%v", gotEnabled, got429)
	}
}

func TestHoldOnDisconnectRetriesAndSucceeds(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "aliases.json"), []byte(`{"antigravity":{"gemini-pro":"aistudio2api/gemini-2.5-pro"}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	var attempts atomic.Int32
	cfg := DefaultConfig()
	cfg.Dir = dir
	cfg.HoldOnRestartMs = 1500
	gw, err := NewGateway(cfg, func(w http.ResponseWriter, r *http.Request, _, _ string) {
		bodyBytes, _ := io.ReadAll(r.Body)
		if len(bodyBytes) == 0 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if attempts.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"restarting"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"recovered"}]}}]}`))
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent", strings.NewReader(`{"model":"gemini-pro","request":{"contents":[]}}`))
	req.Host = "daily-cloudcode-pa.googleapis.com"
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "recovered") {
		t.Fatalf("expected hold retry to succeed with 200, got code=%d body=%s", rec.Code, rec.Body.String())
	}
	if attempts.Load() != 3 {
		t.Fatalf("expected 3 attempts, got %d", attempts.Load())
	}
}

func TestHoldOnDisconnectHonorsContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var calls atomic.Int32
	go func() {
		time.Sleep(80 * time.Millisecond)
		cancel()
	}()
	status, _ := runWithHold(ctx, 2*time.Second, 50*time.Millisecond, func() (int, func(), bool) {
		calls.Add(1)
		return http.StatusServiceUnavailable, nil, true
	})
	if status != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 on canceled hold, got %d", status)
	}
	if calls.Load() > 4 {
		t.Fatalf("expected hold to stop promptly on context cancel, got %d calls", calls.Load())
	}
}

type mockRoundTripper func(*http.Request) (*http.Response, error)

func (m mockRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return m(r) }

func TestResilientUpstreamRoundTripperRetriesOnGoAwayAndEOF(t *testing.T) {
	var calls atomic.Int32
	var evicted atomic.Bool

	rt := &ResilientUpstreamRoundTripper{
		base: mockRoundTripper(func(r *http.Request) (*http.Response, error) {
			n := calls.Add(1)
			if n == 1 {
				return nil, http2.GoAwayError{LastStreamID: 1, ErrCode: http2.ErrCodeNo}
			}
			body, _ := io.ReadAll(r.Body)
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(string(body))),
			}, nil
		}),
		closeIdle: func() { evicted.Store(true) },
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://cloudcode-pa.googleapis.com/v1internal:generateContent", strings.NewReader(`{"hello":"world"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("expected retry to succeed, got err: %v", err)
	}
	defer resp.Body.Close()
	if !evicted.Load() {
		t.Fatalf("expected idle connections to be evicted before retry")
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 roundtrips, got %d", calls.Load())
	}
	gotBody, _ := io.ReadAll(resp.Body)
	if string(gotBody) != `{"hello":"world"}` {
		t.Fatalf("expected replayed body, got %q", string(gotBody))
	}
}

func TestHardenedUpstreamTransportConfig(t *testing.T) {
	dns := NewUpstreamDNS(nil)
	tr := NewHardenedUpstreamTransport(dns, false)
	if tr.MaxIdleConnsPerHost != h2MaxIdleConnsPerHost {
		t.Fatalf("expected MaxIdleConnsPerHost=%d, got %d", h2MaxIdleConnsPerHost, tr.MaxIdleConnsPerHost)
	}
	if !tr.ForceAttemptHTTP2 {
		t.Fatalf("expected ForceAttemptHTTP2=true")
	}
}

func TestIDEVersionOverride(t *testing.T) {
	if got := RewriteAntigravityUserAgent("antigravity/hub/1.0.0 darwin/arm64", "2.40.1"); got != "antigravity/hub/2.40.1 darwin/arm64" {
		t.Fatalf("unexpected hub UA rewrite: %q", got)
	}
	if got := RewriteAntigravityUserAgent("antigravity/1.9.0 win32/x64", "2.40.1"); got != "antigravity/2.40.1 win32/x64" {
		t.Fatalf("unexpected bare UA rewrite: %q", got)
	}
	if got := RewriteAntigravityUserAgent("curl/8.0.0", "2.40.1"); got != "curl/8.0.0" {
		t.Fatalf("non-antigravity UA must stay untouched, got %q", got)
	}

	body := []byte(`{"metadata":{"ideName":"antigravity","ideVersion":"1.2.0"},"request":{}}`)
	hDisabled := http.Header{"User-Agent": []string{"antigravity/1.2.0 darwin/arm64"}}
	outDisabled, appliedDisabled := ApplyAntigravityIDEVersionOverride(body, hDisabled, "/v1internal:generateContent", false, "2.40.1")
	if appliedDisabled || string(outDisabled) != string(body) || hDisabled.Get("User-Agent") != "antigravity/1.2.0 darwin/arm64" {
		t.Fatalf("expected no override when disabled")
	}

	// Catalog passthrough must remain untouched even when enabled.
	hCatalog := http.Header{"User-Agent": []string{"antigravity/1.2.0 darwin/arm64"}}
	outCatalog, appliedCatalog := ApplyAntigravityIDEVersionOverride(body, hCatalog, "/v1internal:fetchAvailableModels", true, "2.40.1")
	if appliedCatalog || string(outCatalog) != string(body) {
		t.Fatalf("expected catalog passthrough to remain untouched")
	}

	hGen := http.Header{"User-Agent": []string{"antigravity/1.2.0 darwin/arm64"}}
	outGen, appliedGen := ApplyAntigravityIDEVersionOverride(body, hGen, "/v1internal:streamGenerateContent", true, "2.40.1")
	if !appliedGen || !strings.Contains(string(outGen), `"ideVersion":"2.40.1"`) {
		t.Fatalf("expected generation metadata rewrite, got applied=%v body=%s", appliedGen, string(outGen))
	}
	if hGen.Get("User-Agent") != "antigravity/2.40.1 darwin/arm64" {
		t.Fatalf("expected UA rewrite, got %q", hGen.Get("User-Agent"))
	}
}

func TestRunDoctorWithDeps5Checks(t *testing.T) {
	dir := t.TempDir()
	certs, err := NewCertStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	hostsPath := filepath.Join(dir, "hosts")
	_ = os.WriteFile(hostsPath, []byte("127.0.0.1 localhost\r\n"), 0o644)

	cfg := DefaultConfig()
	cfg.Dir = dir
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.HostsPath = hostsPath

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()

	report := RunDoctorWithDeps(ctx, cfg, "127.0.0.1:0", NewUpstreamDNS(cfg.UpstreamDNS), certs, NewHostsManager(hostsPath), false)
	if len(report.Checks) != 5 {
		t.Fatalf("expected 5 doctor checks, got %d", len(report.Checks))
	}
	expectedIDs := []string{"listenPort", "directDns", "upstreamTls", "caTrust", "hostsIntegrity"}
	for i, id := range expectedIDs {
		if report.Checks[i].ID != id {
			t.Fatalf("check[%d]: expected id %q, got %q", i, id, report.Checks[i].ID)
		}
	}
	if report.CheckedAt == "" {
		t.Fatalf("expected CheckedAt timestamp")
	}
}

func TestHoldOnDisconnectSSEExhaustedReturnsError(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "aliases.json"), []byte(`{"antigravity":{"gemini-pro":"aistudio2api/gemini-2.5-pro"}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	var attempts atomic.Int32
	cfg := DefaultConfig()
	cfg.Dir = dir
	cfg.FailsafeEnabled = false
	cfg.HoldOnRestartMs = 150
	gw, err := NewGateway(cfg, func(w http.ResponseWriter, _ *http.Request, _, _ string) {
		attempts.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"code":503,"message":"still restarting"}}`))
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse", strings.NewReader(`{"model":"gemini-pro","request":{"contents":[]}}`))
	req.Host = "daily-cloudcode-pa.googleapis.com"
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 after SSE hold exhaustion, got code=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "still restarting") {
		t.Fatalf("expected error body to be preserved, got %q", rec.Body.String())
	}
	if attempts.Load() < 1 {
		t.Fatalf("expected at least 1 attempt, got %d", attempts.Load())
	}
}
