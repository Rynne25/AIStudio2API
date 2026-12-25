package mitm

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	dnsCacheTTL     = 20 * time.Minute
	dnsQueryTimeout = 1500 * time.Millisecond
	dohServerIP     = "8.8.8.8:443"
	dohServerName   = "dns.google"
)

type dnsCacheEntry struct {
	ips       []net.IP
	expiresAt time.Time
}

// UpstreamDNS resolves public hostnames directly via non-loopback DNS servers so hosts file overrides never loop.
type UpstreamDNS struct {
	servers    []string
	mu         sync.RWMutex
	cache      map[string]dnsCacheEntry
	refreshing map[string]bool
	dohClient  *http.Client
	now        func() time.Time
}

// NewUpstreamDNS constructs a loopback-safe DNS resolver and DoH fallback client.
func NewUpstreamDNS(servers []string) *UpstreamDNS {
	filtered := make([]string, 0, len(servers))
	for _, s := range servers {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		host, port, err := net.SplitHostPort(s)
		if err != nil {
			host = s
			port = "53"
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			continue
		}
		filtered = append(filtered, net.JoinHostPort(host, port))
	}
	if len(filtered) == 0 {
		filtered = DefaultUpstreamDNS()
	}

	dohTransport := &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			d := &net.Dialer{Timeout: 3 * time.Second}
			return d.DialContext(ctx, network, dohServerIP)
		},
		TLSClientConfig: &tls.Config{ServerName: dohServerName, MinVersion: tls.VersionTLS12},
	}

	return &UpstreamDNS{
		servers:    filtered,
		cache:      make(map[string]dnsCacheEntry),
		refreshing: make(map[string]bool),
		dohClient:  &http.Client{Timeout: 4 * time.Second, Transport: dohTransport},
		now:        time.Now,
	}
}

// Resolve returns cached non-loopback IPs or queries upstream DNS servers, falling back to DoH.
func (d *UpstreamDNS) Resolve(ctx context.Context, host string) ([]net.IP, error) {
	host = normalizeHost(host)
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsLoopback() {
			return nil, fmt.Errorf("mitm: refusing loopback upstream IP %s", ip)
		}
		return []net.IP{ip}, nil
	}

	now := d.now()
	d.mu.RLock()
	entry, ok := d.cache[host]
	d.mu.RUnlock()
	if ok && len(entry.ips) > 0 {
		if now.Before(entry.expiresAt) {
			return entry.ips, nil
		}
		// Stale-while-revalidate in background.
		d.triggerRefresh(host)
		return entry.ips, nil
	}

	ips, err := d.lookupFresh(ctx, host)
	if err != nil {
		return nil, err
	}
	d.store(host, ips)
	return ips, nil
}

func (d *UpstreamDNS) triggerRefresh(host string) {
	d.mu.Lock()
	if d.refreshing[host] {
		d.mu.Unlock()
		return
	}
	d.refreshing[host] = true
	d.mu.Unlock()

	go func() {
		defer func() {
			d.mu.Lock()
			delete(d.refreshing, host)
			d.mu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if ips, err := d.lookupFresh(ctx, host); err == nil && len(ips) > 0 {
			d.store(host, ips)
		}
	}()
}

func (d *UpstreamDNS) store(host string, ips []net.IP) {
	d.mu.Lock()
	d.cache[host] = dnsCacheEntry{
		ips:       append([]net.IP(nil), ips...),
		expiresAt: d.now().Add(dnsCacheTTL),
	}
	d.mu.Unlock()
}

func (d *UpstreamDNS) lookupFresh(ctx context.Context, host string) ([]net.IP, error) {
	var lastErr error
	for _, server := range d.servers {
		resolver := &net.Resolver{
			PreferGo: true,
			Dial: func(qctx context.Context, network, _ string) (net.Conn, error) {
				nd := &net.Dialer{Timeout: dnsQueryTimeout}
				return nd.DialContext(qctx, network, server)
			},
		}
		qctx, cancel := context.WithTimeout(ctx, dnsQueryTimeout)
		addrs, err := resolver.LookupIP(qctx, "ip4", host)
		cancel()
		if err != nil {
			lastErr = err
			continue
		}
		if safe := filterNonLoopback(addrs); len(safe) > 0 {
			return safe, nil
		}
		lastErr = fmt.Errorf("mitm: DNS server %s returned only loopback addresses for %s", server, host)
	}

	ips, err := d.lookupDoH(ctx, host)
	if err == nil && len(ips) > 0 {
		return ips, nil
	}
	if err != nil {
		lastErr = err
	}
	return nil, fmt.Errorf("mitm: failed to resolve %s: %w", host, lastErr)
}

func (d *UpstreamDNS) lookupDoH(ctx context.Context, host string) ([]net.IP, error) {
	url := fmt.Sprintf("https://%s/resolve?name=%s&type=A", dohServerName, host)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := d.dohClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("mitm: DoH status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Answer []struct {
			Type int    `json:"type"`
			Data string `json:"data"`
		} `json:"Answer"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	var ips []net.IP
	for _, ans := range parsed.Answer {
		if ans.Type != 1 {
			continue
		}
		if ip := net.ParseIP(strings.TrimSpace(ans.Data)); ip != nil && !ip.IsLoopback() {
			ips = append(ips, ip)
		}
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("mitm: DoH returned no non-loopback A records for %s", host)
	}
	return ips, nil
}

func filterNonLoopback(ips []net.IP) []net.IP {
	out := make([]net.IP, 0, len(ips))
	for _, ip := range ips {
		if ip != nil && !ip.IsLoopback() && !ip.IsUnspecified() {
			out = append(out, ip)
		}
	}
	return out
}

// NewUpstreamTransport builds an HTTP/2-capable transport bypassing hosts redirection via d.
func (d *UpstreamDNS) NewUpstreamTransport(insecureSkipVerify bool) *http.Transport {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	return &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := d.Resolve(ctx, host)
			if err != nil {
				return nil, err
			}
			var lastErr error
			for _, ip := range ips {
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			return nil, lastErr
		},
		ForceAttemptHTTP2:   true,
		MaxIdleConns:        100,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: insecureSkipVerify, //nolint:gosec // controlled by explicit config flag
			NextProtos:         []string{"h2", "http/1.1"},
			MinVersion:         tls.VersionTLS12,
		},
	}
}
