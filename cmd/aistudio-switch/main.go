package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type slotID string

const (
	slotA slotID = "a"
	slotB slotID = "b"
)

type slotState struct {
	id         slotID
	httpAddr   string
	tlsAddr    string
	httpActive atomic.Int64
	tlsActive  atomic.Int64
	totalConns atomic.Int64
	dialErrors atomic.Int64
}

type switcher struct {
	slots       map[slotID]*slotState
	active      atomic.Pointer[slotState]
	startedAt   time.Time
	mu          sync.RWMutex
	lastSwitch  time.Time
	httpClient  *http.Client
	deployer    *autoDeployer
	adminToken  string
	idleTimeout time.Duration
	acceptMu    sync.RWMutex
	connCount   atomic.Int64
	connWG      sync.WaitGroup
}

const defaultProxyIdleTimeout = 10 * time.Minute

func newSwitcher(aHTTP, aTLS, bHTTP, bTLS string, initial slotID) (*switcher, error) {
	if initial != slotA && initial != slotB {
		return nil, fmt.Errorf("invalid initial slot %q (must be a or b)", initial)
	}
	sa := &slotState{id: slotA, httpAddr: aHTTP, tlsAddr: aTLS}
	sb := &slotState{id: slotB, httpAddr: bHTTP, tlsAddr: bTLS}
	s := &switcher{
		slots:       map[slotID]*slotState{slotA: sa, slotB: sb},
		startedAt:   time.Now(),
		httpClient:  &http.Client{Timeout: 3 * time.Second},
		adminToken:  strings.TrimSpace(os.Getenv("AISTUDIO_SWITCH_ADMIN_TOKEN")),
		idleTimeout: defaultProxyIdleTimeout,
	}
	s.active.Store(s.slots[initial])
	return s, nil
}

func (s *switcher) activeSlot() *slotState {
	return s.active.Load()
}

func (s *switcher) probeSlot(ctx context.Context, st *slotState) error {
	healthURL := "http://" + st.httpAddr + "/health"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, healthURL, nil)
	if err != nil {
		return fmt.Errorf("build health request: %w", err)
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("health check %s failed: %w", healthURL, err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("health check %s returned HTTP %d", healthURL, resp.StatusCode)
	}

	dialer := net.Dialer{Timeout: 3 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", st.tlsAddr)
	if err != nil {
		return fmt.Errorf("tls port %s unreachable: %w", st.tlsAddr, err)
	}
	_ = conn.Close()
	return nil
}

func (s *switcher) switchTo(ctx context.Context, target slotID, skipHealth bool) error {
	st, ok := s.slots[target]
	if !ok {
		return fmt.Errorf("unknown slot %q", target)
	}
	if !skipHealth {
		if err := s.probeSlot(ctx, st); err != nil {
			return err
		}
	}
	s.active.Store(st)
	s.mu.Lock()
	s.lastSwitch = time.Now()
	s.mu.Unlock()
	slog.Info("switched active slot", "slot", string(st.id), "http", st.httpAddr, "tls", st.tlsAddr)
	return nil
}

type slotSnapshot struct {
	HTTPAddr   string `json:"httpAddr"`
	TLSAddr    string `json:"tlsAddr"`
	HTTPActive int64  `json:"httpActive"`
	TLSActive  int64  `json:"tlsActive"`
	TotalConns int64  `json:"totalConns"`
	DialErrors int64  `json:"dialErrors"`
}

type statusSnapshot struct {
	ActiveSlot string                  `json:"activeSlot"`
	StartedAt  string                  `json:"startedAt"`
	LastSwitch string                  `json:"lastSwitch,omitempty"`
	Slots      map[string]slotSnapshot `json:"slots"`
	AutoDeploy *autoDeploySnapshot     `json:"autoDeploy,omitempty"`
}

func (s *switcher) status() statusSnapshot {
	s.mu.RLock()
	ls := s.lastSwitch
	s.mu.RUnlock()
	snap := statusSnapshot{
		ActiveSlot: string(s.activeSlot().id),
		StartedAt:  s.startedAt.UTC().Format(time.RFC3339),
		Slots:      make(map[string]slotSnapshot, 2),
	}
	if !ls.IsZero() {
		snap.LastSwitch = ls.UTC().Format(time.RFC3339)
	}
	if s.deployer != nil {
		ds := s.deployer.snapshot()
		snap.AutoDeploy = &ds
	}
	for id, st := range s.slots {
		snap.Slots[string(id)] = slotSnapshot{
			HTTPAddr:   st.httpAddr,
			TLSAddr:    st.tlsAddr,
			HTTPActive: st.httpActive.Load(),
			TLSActive:  st.tlsActive.Load(),
			TotalConns: st.totalConns.Load(),
			DialErrors: st.dialErrors.Load(),
		}
	}
	return snap
}

func enableTCPKeepAlive(c net.Conn) {
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetKeepAlive(true)
		_ = tc.SetKeepAlivePeriod(30 * time.Second)
	}
}

func (s *switcher) proxyConn(client net.Conn, isTLS bool) {
	defer client.Close()
	enableTCPKeepAlive(client)
	st := s.activeSlot()
	target := st.httpAddr
	counter := &st.httpActive
	if isTLS {
		target = st.tlsAddr
		counter = &st.tlsActive
	}

	upstream, err := net.DialTimeout("tcp", target, 5*time.Second)
	if err != nil {
		st.dialErrors.Add(1)
		slog.Warn("upstream dial failed", "slot", string(st.id), "target", target, "error", err)
		return
	}
	defer upstream.Close()
	enableTCPKeepAlive(upstream)

	st.totalConns.Add(1)
	counter.Add(1)
	defer counter.Add(-1)

	pipeBidirectional(client, upstream, s.idleTimeout)
}

func pipeBidirectional(a, b net.Conn, idleTimeout time.Duration) {
	var wg sync.WaitGroup
	wg.Add(2)
	copyHalf := func(dst, src net.Conn) {
		defer wg.Done()
		buf := make([]byte, 32*1024)
		for {
			if idleTimeout > 0 {
				_ = src.SetReadDeadline(time.Now().Add(idleTimeout))
			}
			nr, rErr := src.Read(buf)
			if nr > 0 {
				if idleTimeout > 0 {
					_ = dst.SetWriteDeadline(time.Now().Add(idleTimeout))
				}
				nw, wErr := dst.Write(buf[:nr])
				if wErr != nil || nw != nr {
					break
				}
			}
			if rErr != nil {
				break
			}
		}
		if cw, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
	}
	go copyHalf(b, a)
	go copyHalf(a, b)
	wg.Wait()
}

func (s *switcher) waitConnections(timeout time.Duration) bool {
	if timeout <= 0 {
		return s.connCount.Load() == 0
	}
	deadline := time.Now().Add(timeout)
	for s.connCount.Load() > 0 {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
	s.acceptMu.Lock()
	defer s.acceptMu.Unlock()
	done := make(chan struct{})
	go func() {
		s.connWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(time.Until(deadline)):
		return false
	}
}

func (s *switcher) serveTCP(ctx context.Context, ln net.Listener, isTLS bool) {
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			slog.Warn("tcp accept error", "tls", isTLS, "error", err)
			time.Sleep(10 * time.Millisecond)
			continue
		}
		s.acceptMu.RLock()
		if ctx.Err() != nil {
			s.acceptMu.RUnlock()
			_ = conn.Close()
			return
		}
		s.connCount.Add(1)
		s.connWG.Add(1)
		s.acceptMu.RUnlock()
		go func(c net.Conn) {
			defer s.connCount.Add(-1)
			defer s.connWG.Done()
			s.proxyConn(c, isTLS)
		}(conn)
	}
}

func (s *switcher) adminHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"status":     "ok",
			"activeSlot": string(s.activeSlot().id),
		})
	})
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, s.status())
	})
	mux.HandleFunc("GET /drain", func(w http.ResponseWriter, r *http.Request) {
		id := slotID(strings.ToLower(strings.TrimSpace(r.URL.Query().Get("slot"))))
		st, ok := s.slots[id]
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "slot must be a or b"})
			return
		}
		ha := st.httpActive.Load()
		ta := st.tlsActive.Load()
		writeJSON(w, http.StatusOK, map[string]any{
			"slot":        string(id),
			"httpActive":  ha,
			"tlsActive":   ta,
			"totalActive": ha + ta,
			"drained":     (ha + ta) == 0,
		})
	})
	mux.HandleFunc("POST /switch", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Target     string `json:"target"`
			SkipHealth bool   `json:"skipHealth"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
		target := slotID(strings.ToLower(strings.TrimSpace(req.Target)))
		if err := s.switchTo(r.Context(), target, req.SkipHealth); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, s.status())
	})
	mux.HandleFunc("POST /deploy", func(w http.ResponseWriter, r *http.Request) {
		if s.deployer == nil || s.deployer.watchBinary == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "watch-binary not configured"})
			return
		}
		if err := s.deployer.Deploy(r.Context(), s.deployer.watchBinary, ""); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, s.status())
	})
	mux.HandleFunc("POST /auto-update", func(w http.ResponseWriter, r *http.Request) {
		if s.deployer == nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "auto-deployer not configured"})
			return
		}
		var req struct {
			Enabled bool `json:"enabled"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
		s.deployer.setEnabled(req.Enabled)
		slog.Info("auto-update toggled", "enabled", req.Enabled)
		writeJSON(w, http.StatusOK, s.status())
	})
	return s.hardenAdminHandler(mux)
}

func (s *switcher) hardenAdminHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); sfs != "" && sfs != "same-origin" && sfs != "none" {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "cross-origin request rejected"})
			return
		}
		if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
			u, err := url.Parse(origin)
			if err != nil || u.Host == "" || !strings.EqualFold(u.Host, r.Host) {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "origin mismatch"})
				return
			}
		}
		if s.adminToken != "" {
			auth := strings.TrimSpace(r.Header.Get("Authorization"))
			const prefix = "Bearer "
			if !strings.HasPrefix(auth, prefix) {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
				return
			}
			got := strings.TrimPrefix(auth, prefix)
			if subtle.ConstantTimeCompare([]byte(got), []byte(s.adminToken)) != 1 {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
				return
			}
		}
		if r.Method == http.MethodPost {
			mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if err != nil || mt != "application/json" {
				writeJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "Content-Type must be application/json"})
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func isLoopbackListenAddr(addr string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return false
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func validateAdminListen(addr, token string) error {
	if isLoopbackListenAddr(addr) {
		return nil
	}
	if strings.TrimSpace(token) == "" {
		return fmt.Errorf("refusing non-loopback -admin-listen %q without AISTUDIO_SWITCH_ADMIN_TOKEN", addr)
	}
	return nil
}

func setupLogger(logFile string) func() {
	if strings.TrimSpace(logFile) == "" {
		return func() {}
	}
	if err := os.MkdirAll(filepath.Dir(logFile), 0o755); err != nil {
		return func() {}
	}
	// Simple size cap (2 MiB) so background switcher logs never bloat disk.
	if info, err := os.Stat(logFile); err == nil && info.Size() > 2*1024*1024 {
		_ = os.Rename(logFile, logFile+".1")
	}
	f, err := os.OpenFile(logFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return func() {}
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(f, &slog.HandlerOptions{Level: slog.LevelInfo})))
	return func() { _ = f.Close() }
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func main() {
	httpListen := flag.String("http-listen", "127.0.0.1:2048", "front-end HTTP API/UI listen address")
	tlsListen := flag.String("tls-listen", ":443", "front-end TCP TLS passthrough listen address")
	adminListen := flag.String("admin-listen", "127.0.0.1:2049", "loopback admin control listen address")
	slotAHTTP := flag.String("slot-a-http", "127.0.0.1:2148", "slot A HTTP backend address")
	slotATLS := flag.String("slot-a-tls", "127.0.0.1:2443", "slot A MITM TLS backend address")
	slotBHTTP := flag.String("slot-b-http", "127.0.0.1:2149", "slot B HTTP backend address")
	slotBTLS := flag.String("slot-b-tls", "127.0.0.1:2444", "slot B MITM TLS backend address")
	initial := flag.String("initial-slot", "a", "initial active slot (a or b)")
	runtimeDir := flag.String("runtime-dir", "", "runtime directory containing aistudio2api-a/b.exe for auto-deploy")
	watchBinary := flag.String("watch-binary", "", "binary path to watch for automatic zero-downtime blue-green deploy")
	startInitial := flag.Bool("start-initial-slot", false, "start the initial slot backend if it is not already healthy")
	maxDrainWait := flag.Duration("max-drain-wait", defaultMaxDrainWait, "hard ceiling for draining an old slot before forcing stop")
	logFile := flag.String("log-file", "", "optional log file path (for -H windowsgui builds)")
	flag.Parse()

	closeLog := setupLogger(*logFile)
	defer closeLog()

	sw, err := newSwitcher(*slotAHTTP, *slotATLS, *slotBHTTP, *slotBTLS, slotID(strings.ToLower(*initial)))
	if err != nil {
		slog.Error("invalid switcher configuration", "error", err)
		os.Exit(1)
	}
	if err := validateAdminListen(*adminListen, sw.adminToken); err != nil {
		slog.Error("invalid admin listen configuration", "error", err)
		os.Exit(1)
	}
	if strings.TrimSpace(*runtimeDir) != "" && strings.TrimSpace(*watchBinary) != "" {
		sw.deployer = newAutoDeployer(sw, *runtimeDir, *watchBinary)
		if *maxDrainWait > 0 {
			sw.deployer.maxDrainWait = *maxDrainWait
		}
		sw.deployer.seedBaseline()
	}

	httpLn, err := net.Listen("tcp", *httpListen)
	if err != nil {
		slog.Error("listen http front-end failed", "addr", *httpListen, "error", err)
		os.Exit(1)
	}
	tlsLn, err := net.Listen("tcp", *tlsListen)
	if err != nil {
		_ = httpLn.Close()
		slog.Error("listen tls front-end failed", "addr", *tlsListen, "error", err)
		os.Exit(1)
	}
	adminLn, err := net.Listen("tcp", *adminListen)
	if err != nil {
		_ = httpLn.Close()
		_ = tlsLn.Close()
		slog.Error("listen admin failed", "addr", *adminListen, "error", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *startInitial && sw.deployer != nil {
		active := sw.activeSlot()
		probeCtx, probeCancel := context.WithTimeout(ctx, 2*time.Second)
		probeErr := sw.probeSlot(probeCtx, active)
		probeCancel()
		if probeErr != nil {
			if err := sw.deployer.StartManagedSlot(active.id); err != nil {
				slog.Error("start initial slot failed", "slot", string(active.id), "error", err)
			} else if err := sw.deployer.waitReady(ctx, active, 35*time.Second); err != nil {
				slog.Warn("initial slot readiness timed out", "slot", string(active.id), "error", err)
			}
		}
	}

	adminSrv := &http.Server{
		Handler:           sw.adminHandler(),
		ReadHeaderTimeout: 5 * time.Second,
	}

	go sw.serveTCP(ctx, httpLn, false)
	go sw.serveTCP(ctx, tlsLn, true)
	if sw.deployer != nil {
		go sw.deployer.runWatcher(ctx)
	}
	go func() {
		if err := adminSrv.Serve(adminLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("admin server error", "error", err)
			stop()
		}
	}()

	slog.Info("aistudio-switch ready",
		"http", httpLn.Addr().String(),
		"tls", tlsLn.Addr().String(),
		"admin", adminLn.Addr().String(),
		"activeSlot", string(sw.activeSlot().id),
	)

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = adminSrv.Shutdown(shutdownCtx)
	if !sw.waitConnections(10 * time.Second) {
		slog.Warn("timed out waiting for active proxy connections to close")
	}
}
