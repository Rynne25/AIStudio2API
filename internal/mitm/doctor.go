package mitm

import (
	"context"
	"crypto/sha1"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

const (
	doctorCheckTimeout = 3 * time.Second
	doctorUpstreamHost = "cloudcode-pa.googleapis.com"
)

// DoctorCheck describes one diagnostic probe in DoctorReport.
type DoctorCheck struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Status      string `json:"status"` // "ok", "warn", "error"
	Detail      string `json:"detail"`
	LatencyMs   int64  `json:"latencyMs,omitempty"`
	AutoFixable bool   `json:"autoFixable"`
}

// DoctorSummary counts check statuses across a DoctorReport.
type DoctorSummary struct {
	OK    int `json:"ok"`
	Warn  int `json:"warn"`
	Error int `json:"error"`
}

// DoctorReport summarizes the 5-step MITM bridge diagnostic checks.
type DoctorReport struct {
	OK        bool          `json:"ok"`
	CheckedAt string        `json:"checkedAt"`
	Checks    []DoctorCheck `json:"checks"`
	Summary   DoctorSummary `json:"summary"`
}

// RunDoctor executes the 5-step MITM diagnostics against the live Gateway state.
func (g *Gateway) RunDoctor(ctx context.Context) DoctorReport {
	g.mu.RLock()
	cfg := g.cfg
	dns := g.dns
	certs := g.certs
	hosts := g.hosts
	running := g.running
	addr := g.cfg.ListenAddr
	if g.listener != nil {
		addr = g.listener.Addr().String()
	}
	g.mu.RUnlock()

	return RunDoctorWithDeps(ctx, cfg, addr, dns, certs, hosts, running)
}

// RunDoctorWithDeps runs all 5 diagnostic checks with bounded <=3s timeouts per check.
func RunDoctorWithDeps(
	ctx context.Context,
	cfg Config,
	listenAddr string,
	dns *UpstreamDNS,
	certs *CertStore,
	hosts *HostsManager,
	running bool,
) DoctorReport {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg = cfg.WithDefaults()
	if listenAddr == "" {
		listenAddr = cfg.ListenAddr
	}
	if dns == nil {
		dns = NewUpstreamDNS(cfg.UpstreamDNS)
	}
	if hosts == nil {
		hosts = NewHostsManager(cfg.HostsPath)
	}

	checks := make([]DoctorCheck, 0, 5)
	checks = append(checks, checkListenPort(ctx, listenAddr, running))
	dnsCheck, resolvedIP := checkDirectDNS(ctx, dns, doctorUpstreamHost)
	checks = append(checks, dnsCheck)
	checks = append(checks, checkUpstreamTLS(ctx, doctorUpstreamHost, resolvedIP, cfg.InsecureUpstream))
	checks = append(checks, checkCATrust(ctx, certs))
	checks = append(checks, checkHostsIntegrity(hosts, running))

	var summary DoctorSummary
	for _, c := range checks {
		switch c.Status {
		case "ok":
			summary.OK++
		case "warn":
			summary.Warn++
		case "error":
			summary.Error++
		}
	}
	return DoctorReport{
		OK:        summary.Error == 0,
		CheckedAt: time.Now().UTC().Format(time.RFC3339),
		Checks:    checks,
		Summary:   summary,
	}
}

func checkListenPort(ctx context.Context, addr string, running bool) DoctorCheck {
	check := DoctorCheck{ID: "listenPort", Label: "Listen Port & Privilege"}
	if running {
		check.Status = "ok"
		check.Detail = fmt.Sprintf("MITM gateway listening on %s", addr)
		return check
	}
	cctx, cancel := context.WithTimeout(ctx, doctorCheckTimeout)
	defer cancel()
	var lc net.ListenConfig
	ln, err := lc.Listen(cctx, "tcp", addr)
	if err != nil {
		check.Status = "error"
		if isPermissionError(err) {
			check.Detail = fmt.Sprintf("Port %s requires elevated privileges: %v", addr, err)
		} else {
			check.Detail = fmt.Sprintf("Cannot bind %s: %v", addr, err)
		}
		return check
	}
	_ = ln.Close()
	check.Status = "warn"
	check.Detail = fmt.Sprintf("Gateway stopped; port %s is bindable", addr)
	check.AutoFixable = true
	return check
}

func checkDirectDNS(ctx context.Context, dns *UpstreamDNS, host string) (DoctorCheck, net.IP) {
	check := DoctorCheck{ID: "directDns", Label: "Direct Upstream DNS"}
	cctx, cancel := context.WithTimeout(ctx, doctorCheckTimeout)
	defer cancel()

	start := time.Now()
	ips, err := dns.Resolve(cctx, host)
	check.LatencyMs = time.Since(start).Milliseconds()
	if err != nil || len(ips) == 0 {
		check.Status = "error"
		check.Detail = fmt.Sprintf("Failed to resolve %s: %v", host, err)
		return check, nil
	}
	check.Status = "ok"
	check.Detail = fmt.Sprintf("Resolved %s -> %s (%dms)", host, ips[0].String(), check.LatencyMs)
	return check, ips[0]
}

func checkUpstreamTLS(ctx context.Context, host string, ip net.IP, insecure bool) DoctorCheck {
	check := DoctorCheck{ID: "upstreamTls", Label: "Upstream TLS Handshake"}
	if ip == nil {
		check.Status = "error"
		check.Detail = "Skipped TLS probe: DNS resolution failed"
		return check
	}
	cctx, cancel := context.WithTimeout(ctx, doctorCheckTimeout)
	defer cancel()

	start := time.Now()
	dialer := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: doctorCheckTimeout},
		Config: &tls.Config{
			ServerName:         host,
			NextProtos:         []string{"h2", "http/1.1"},
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: insecure, //nolint:gosec // mirrors gateway config
		},
	}
	conn, err := dialer.DialContext(cctx, "tcp", net.JoinHostPort(ip.String(), "443"))
	check.LatencyMs = time.Since(start).Milliseconds()
	if err != nil {
		check.Status = "error"
		check.Detail = fmt.Sprintf("TLS handshake to %s (%s) failed: %v", host, ip.String(), err)
		return check
	}
	state := conn.(*tls.Conn).ConnectionState()
	_ = conn.Close()
	alpn := state.NegotiatedProtocol
	if alpn == "" {
		alpn = "http/1.1"
	}
	check.Status = "ok"
	check.Detail = fmt.Sprintf("%s -> %s (%s, %dms)", host, ip.String(), alpn, check.LatencyMs)
	return check
}

func checkCATrust(ctx context.Context, certs *CertStore) DoctorCheck {
	check := DoctorCheck{ID: "caTrust", Label: "Root CA & OS Trust", AutoFixable: true}
	if certs == nil {
		check.Status = "error"
		check.Detail = "CertStore is not initialized"
		return check
	}
	cert := certs.CACert()
	if cert == nil {
		check.Status = "error"
		check.Detail = fmt.Sprintf("Missing or invalid Root CA at %s", certs.CACertPath())
		return check
	}
	if _, err := os.Stat(certs.CACertPath()); err != nil {
		check.Status = "error"
		check.Detail = fmt.Sprintf("Root CA file missing: %v", err)
		return check
	}
	if time.Now().After(cert.NotAfter) {
		check.Status = "error"
		check.Detail = "Root CA certificate has expired"
		return check
	}
	if runtime.GOOS != "windows" {
		check.Status = "warn"
		check.Detail = fmt.Sprintf("Root CA valid at %s (manual OS trust check on %s)", certs.CACertPath(), runtime.GOOS)
		return check
	}
	trusted, err := verifyWindowsCATrust(ctx, cert)
	if err != nil {
		check.Status = "warn"
		check.Detail = fmt.Sprintf("Root CA exists, trust store check inconclusive: %v", err)
		return check
	}
	if !trusted {
		check.Status = "error"
		check.Detail = fmt.Sprintf("Root CA not trusted in Windows Root store (%s)", certs.InstallCATrustHint())
		return check
	}
	check.Status = "ok"
	check.Detail = fmt.Sprintf("Root CA valid and trusted (%s)", certs.CACertPath())
	return check
}

func verifyWindowsCATrust(ctx context.Context, cert *x509.Certificate) (bool, error) {
	sum := sha1.Sum(cert.Raw) //nolint:gosec // Windows certutil matches SHA1 thumbprint
	thumb := fmt.Sprintf("%x", sum)

	cctx, cancel := context.WithTimeout(ctx, doctorCheckTimeout)
	defer cancel()
	for _, args := range [][]string{
		{"-verifystore", "-user", "Root", thumb},
		{"-verifystore", "Root", thumb},
	} {
		cmd := exec.CommandContext(cctx, "certutil", args...)
		hideCmdWindow(cmd)
		out, err := cmd.CombinedOutput()
		if err == nil && strings.Contains(strings.ToLower(string(out)), thumb) {
			return true, nil
		}
	}
	return false, nil
}

func checkHostsIntegrity(hosts *HostsManager, running bool) DoctorCheck {
	check := DoctorCheck{ID: "hostsIntegrity", Label: "Hosts File Integrity"}
	st, err := hosts.Status()
	if err != nil {
		check.Status = "error"
		check.Detail = fmt.Sprintf("Cannot read hosts file %s: %v", hosts.path, err)
		return check
	}
	hasEntries := st.ManagedActive || st.ExternalEntries
	switch {
	case running && st.ManagedActive && len(st.ActiveHosts) == len(InterceptedHosts):
		check.Status = "ok"
		check.Detail = fmt.Sprintf("All %d intercepted hosts active in %s", len(st.ActiveHosts), st.Path)
	case running && hasEntries:
		check.Status = "warn"
		check.Detail = fmt.Sprintf("Partial or external hosts routing active (%v)", st.ActiveHosts)
		check.AutoFixable = true
	case running && !hasEntries:
		check.Status = "error"
		check.Detail = "Gateway running but intercepted domains are missing from hosts file"
		check.AutoFixable = true
	case !running && hasEntries:
		check.Status = "error"
		check.Detail = fmt.Sprintf("Orphaned hosts entries while gateway is stopped (%v)", st.ActiveHosts)
		check.AutoFixable = true
	default:
		check.Status = "ok"
		check.Detail = "Hosts file clean (MITM off)"
	}
	return check
}
