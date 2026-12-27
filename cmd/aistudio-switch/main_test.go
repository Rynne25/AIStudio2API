package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func startEchoServer(t *testing.T, tag string) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				buf := make([]byte, 256)
				n, err := conn.Read(buf)
				if err != nil {
					return
				}
				_, _ = conn.Write([]byte(tag + ":" + string(buf[:n])))
			}(c)
		}
	}()
	return ln.Addr().String(), func() { _ = ln.Close() }
}

func startHealthServer(t *testing.T, status int) (string, func()) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	addr := strings.TrimPrefix(srv.URL, "http://")
	return addr, srv.Close
}

func TestSwitcherZeroDowntimeAndDrain(t *testing.T) {
	aHTTP, stopA := startHealthServer(t, http.StatusOK)
	defer stopA()
	bHTTP, stopB := startHealthServer(t, http.StatusOK)
	defer stopB()
	aTLS, stopATLS := startEchoServer(t, "A")
	defer stopATLS()
	bTLS, stopBTLS := startEchoServer(t, "B")
	defer stopBTLS()

	sw, err := newSwitcher(aHTTP, aTLS, bHTTP, bTLS, slotA)
	if err != nil {
		t.Fatal(err)
	}

	tlsLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go sw.serveTCP(ctx, tlsLn, true)

	// Open an active connection to Slot A and hold it open across the switch.
	connA, err := net.DialTimeout("tcp", tlsLn.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer connA.Close()
	time.Sleep(50 * time.Millisecond)

	admin := httptest.NewServer(sw.adminHandler())
	defer admin.Close()

	// Switch to B while connA is still open on A.
	resp, err := http.Post(admin.URL+"/switch", "application/json", bytes.NewBufferString(`{"target":"b"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on switch, got %d", resp.StatusCode)
	}

	// Slot A must report active connection (not drained yet).
	drainResp, err := http.Get(admin.URL + "/drain?slot=a")
	if err != nil {
		t.Fatal(err)
	}
	var drain struct {
		TotalActive int64 `json:"totalActive"`
		Drained     bool  `json:"drained"`
	}
	if err := json.NewDecoder(drainResp.Body).Decode(&drain); err != nil {
		t.Fatal(err)
	}
	drainResp.Body.Close()
	if drain.TotalActive != 1 || drain.Drained {
		t.Fatalf("expected slot A active=1 drained=false, got %+v", drain)
	}

	// New connection must go to Slot B.
	connB, err := net.DialTimeout("tcp", tlsLn.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer connB.Close()
	_, _ = connB.Write([]byte("ping"))
	gotB, err := io.ReadAll(connB)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotB) != "B:ping" {
		t.Fatalf("expected B:ping on new connection, got %q", string(gotB))
	}

	// Existing connection on Slot A must still finish cleanly on A.
	_, _ = connA.Write([]byte("hello"))
	gotA, err := io.ReadAll(connA)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotA) != "A:hello" {
		t.Fatalf("expected A:hello on existing connection, got %q", string(gotA))
	}
	_ = connA.Close()

	deadline := time.Now().Add(1 * time.Second)
	for {
		drainResp2, err := http.Get(admin.URL + "/drain?slot=a")
		if err != nil {
			t.Fatal(err)
		}
		if err := json.NewDecoder(drainResp2.Body).Decode(&drain); err != nil {
			drainResp2.Body.Close()
			t.Fatal(err)
		}
		drainResp2.Body.Close()
		if drain.Drained || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !drain.Drained {
		t.Fatalf("expected slot A drained after connA closed, got %+v", drain)
	}
}

func TestSwitcherRefusesUnhealthyTarget(t *testing.T) {
	aHTTP, stopA := startHealthServer(t, http.StatusOK)
	defer stopA()
	bHTTP, stopB := startHealthServer(t, http.StatusServiceUnavailable)
	defer stopB()
	aTLS, stopATLS := startEchoServer(t, "A")
	defer stopATLS()
	bTLS, stopBTLS := startEchoServer(t, "B")
	defer stopBTLS()

	sw, err := newSwitcher(aHTTP, aTLS, bHTTP, bTLS, slotA)
	if err != nil {
		t.Fatal(err)
	}
	if err := sw.switchTo(context.Background(), slotB, false); err == nil {
		t.Fatal("expected error switching to unhealthy slot B")
	}
	if sw.activeSlot().id != slotA {
		t.Fatalf("expected active slot to remain a, got %s", sw.activeSlot().id)
	}
}

func TestAdminAutoUpdateToggleAndErrors(t *testing.T) {
	aHTTP, stopA := startHealthServer(t, http.StatusOK)
	defer stopA()
	bHTTP, stopB := startHealthServer(t, http.StatusOK)
	defer stopB()
	aTLS, stopATLS := startEchoServer(t, "A")
	defer stopATLS()
	bTLS, stopBTLS := startEchoServer(t, "B")
	defer stopBTLS()

	sw, err := newSwitcher(aHTTP, aTLS, bHTTP, bTLS, slotA)
	if err != nil {
		t.Fatal(err)
	}
	adminNoDeployer := httptest.NewServer(sw.adminHandler())
	defer adminNoDeployer.Close()

	// Without deployer configured, /auto-update and /deploy return 400.
	resp, err := http.Post(adminNoDeployer.URL+"/auto-update", "application/json", strings.NewReader(`{"enabled":false}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 without deployer, got %d", resp.StatusCode)
	}

	sw.deployer = newAutoDeployer(sw, t.TempDir(), "watch.exe")
	admin := httptest.NewServer(sw.adminHandler())
	defer admin.Close()

	// Invalid JSON returns 400.
	resp, err = http.Post(admin.URL+"/auto-update", "application/json", strings.NewReader(`{invalid`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid json, got %d", resp.StatusCode)
	}

	// Toggle false -> status reflects enabled=false.
	resp, err = http.Post(admin.URL+"/auto-update", "application/json", strings.NewReader(`{"enabled":false}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 toggling false, got %d", resp.StatusCode)
	}
	var snap statusSnapshot
	if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
		t.Fatal(err)
	}
	if snap.AutoDeploy == nil || snap.AutoDeploy.Enabled {
		t.Fatalf("expected autoDeploy.enabled=false, got %+v", snap.AutoDeploy)
	}

	// Toggle true -> status reflects enabled=true.
	resp2, err := http.Post(admin.URL+"/auto-update", "application/json", strings.NewReader(`{"enabled":true}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 toggling true, got %d", resp2.StatusCode)
	}
	if err := json.NewDecoder(resp2.Body).Decode(&snap); err != nil {
		t.Fatal(err)
	}
	if snap.AutoDeploy == nil || !snap.AutoDeploy.Enabled {
		t.Fatalf("expected autoDeploy.enabled=true, got %+v", snap.AutoDeploy)
	}
}

func TestAdminHardeningAndListenValidation(t *testing.T) {
	aHTTP, stopA := startHealthServer(t, http.StatusOK)
	defer stopA()
	bHTTP, stopB := startHealthServer(t, http.StatusOK)
	defer stopB()
	aTLS, stopATLS := startEchoServer(t, "A")
	defer stopATLS()
	bTLS, stopBTLS := startEchoServer(t, "B")
	defer stopBTLS()

	t.Setenv("AISTUDIO_SWITCH_ADMIN_TOKEN", "test-secret-token")
	sw, err := newSwitcher(aHTTP, aTLS, bHTTP, bTLS, slotA)
	if err != nil {
		t.Fatal(err)
	}
	admin := httptest.NewServer(sw.adminHandler())
	defer admin.Close()

	// Missing bearer token -> 401.
	resp, err := http.Get(admin.URL + "/status")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", resp.StatusCode)
	}

	// Cross-site Sec-Fetch-Site -> 403.
	req, _ := http.NewRequest(http.MethodGet, admin.URL+"/status", nil)
	req.Header.Set("Authorization", "Bearer test-secret-token")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-site Sec-Fetch-Site, got %d", resp.StatusCode)
	}

	// Mismatched Origin -> 403.
	req, _ = http.NewRequest(http.MethodGet, admin.URL+"/status", nil)
	req.Header.Set("Authorization", "Bearer test-secret-token")
	req.Header.Set("Origin", "https://evil.example")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for mismatched Origin, got %d", resp.StatusCode)
	}

	// POST without application/json Content-Type -> 415.
	req, _ = http.NewRequest(http.MethodPost, admin.URL+"/switch", strings.NewReader(`{"target":"b"}`))
	req.Header.Set("Authorization", "Bearer test-secret-token")
	req.Header.Set("Content-Type", "text/plain")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415 for non-json POST, got %d", resp.StatusCode)
	}

	// Valid token + matching Origin + application/json -> 200.
	req, _ = http.NewRequest(http.MethodPost, admin.URL+"/switch", strings.NewReader(`{"target":"b"}`))
	req.Header.Set("Authorization", "Bearer test-secret-token")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", admin.URL)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for authorized same-origin json POST, got %d", resp.StatusCode)
	}

	// validateAdminListen checks.
	if err := validateAdminListen("127.0.0.1:2049", ""); err != nil {
		t.Fatalf("expected loopback to be allowed without token, got %v", err)
	}
	if err := validateAdminListen("0.0.0.0:2049", ""); err == nil {
		t.Fatal("expected non-loopback without token to be refused")
	}
	if err := validateAdminListen("0.0.0.0:2049", "tok"); err != nil {
		t.Fatalf("expected non-loopback with token to be allowed, got %v", err)
	}
}

func TestWaitConnectionsTracksActiveProxy(t *testing.T) {
	aHTTP, stopA := startHealthServer(t, http.StatusOK)
	defer stopA()
	bHTTP, stopB := startHealthServer(t, http.StatusOK)
	defer stopB()
	aTLS, stopATLS := startEchoServer(t, "A")
	defer stopATLS()
	bTLS, stopBTLS := startEchoServer(t, "B")
	defer stopBTLS()

	sw, err := newSwitcher(aHTTP, aTLS, bHTTP, bTLS, slotA)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go sw.serveTCP(ctx, ln, true)

	conn, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)

	if sw.waitConnections(30 * time.Millisecond) {
		t.Fatal("expected waitConnections to return false while proxy conn is active")
	}
	_ = conn.Close()
	if !sw.waitConnections(500 * time.Millisecond) {
		t.Fatal("expected waitConnections to return true after proxy conn closed")
	}
}
