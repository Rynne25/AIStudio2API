package mitm

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCertStoreCreateReloadAndLeafSAN(t *testing.T) {
	dir := t.TempDir()
	cs, err := NewCertStore(dir)
	if err != nil {
		t.Fatalf("NewCertStore: %v", err)
	}
	if cs.CACert() == nil || !cs.CACert().IsCA {
		t.Fatalf("expected valid CA cert")
	}
	if !strings.Contains(cs.InstallCATrustHint(), "certutil -addstore -f Root") {
		t.Fatalf("unexpected trust hint: %s", cs.InstallCATrustHint())
	}

	// Verify reload preserves the exact same CA cert.
	serialBefore := cs.CACert().SerialNumber.String()
	cs2, err := NewCertStore(dir)
	if err != nil {
		t.Fatalf("reload NewCertStore: %v", err)
	}
	if cs2.CACert().SerialNumber.String() != serialBefore {
		t.Fatalf("reloaded CA serial changed: %s != %s", cs2.CACert().SerialNumber, serialBefore)
	}

	// Verify leaf cert SAN and caching.
	hello := &tls.ClientHelloInfo{ServerName: "daily-cloudcode-pa.googleapis.com"}
	leaf1, err := cs2.GetCertificate(hello)
	if err != nil {
		t.Fatalf("GetCertificate: %v", err)
	}
	leaf2, err := cs2.GetCertificate(hello)
	if err != nil {
		t.Fatalf("GetCertificate cached: %v", err)
	}
	if leaf1 != leaf2 {
		t.Fatalf("expected cached leaf pointer to match")
	}
	wantDNS := []string{"daily-cloudcode-pa.googleapis.com", "*.daily-cloudcode-pa.googleapis.com"}
	if len(leaf1.Leaf.DNSNames) != 2 || leaf1.Leaf.DNSNames[0] != wantDNS[0] || leaf1.Leaf.DNSNames[1] != wantDNS[1] {
		t.Fatalf("unexpected SANs: %v", leaf1.Leaf.DNSNames)
	}

	pool := x509.NewCertPool()
	pool.AddCert(cs2.CACert())
	if _, err := leaf1.Leaf.Verify(x509.VerifyOptions{
		DNSName: "daily-cloudcode-pa.googleapis.com",
		Roots:   pool,
	}); err != nil {
		t.Fatalf("leaf failed verification against CA: %v", err)
	}

	// Verify external PKCS#8 CA PEM reload (e.g. openssl/9router generated).
	extDir := t.TempDir()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(42),
		Subject:               pkix.Name{CommonName: "Mock 9Router Root CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(365 * 24 * time.Hour),
		BasicConstraintsValid: true,
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extDir, "rootCA.crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extDir, "rootCA.key"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}), 0o600); err != nil {
		t.Fatal(err)
	}
	extCS, err := NewCertStore(extDir)
	if err != nil {
		t.Fatalf("load PKCS#8 CA: %v", err)
	}
	if extCS.CACert().SerialNumber.Int64() != 42 {
		t.Fatalf("expected external CA serial 42, got %s", extCS.CACert().SerialNumber)
	}
}

func TestModelResolver(t *testing.T) {
	r, err := NewModelResolver("")
	if err != nil {
		t.Fatal(err)
	}
	r.SetData(
		map[string]string{
			"gemini-4-argon-extra":     "aistudio2api/gemini-4-neon(extra)",
			"gemini-4-hydrogen-med":    "ag/gemini-4-hydrogen-medium",
			"gemini-4-hydrogen-medium": "aistudio2api/gemini-4-hydrogen(medium)",
			"claude-opus-5-5":          "ag/claude-opus-5-5",
		},
		[]CustomModel{
			{
				ID:             "9r-gemini-4-neon",
				DisplayName:    "Gemini 4 Neon",
				TargetModel:    "aistudio2api/gemini-4-neon",
				ThinkingLevels: []string{"low", "medium", "high", "xhigh"},
				Enabled:        true,
			},
		},
		nil,
		PlaceholderMap{
			"MODEL_PLACEHOLDER_M906": "9r-gemini-4-neon-xhigh",
		},
	)

	// Placeholder -> custom model -> normalized xhigh.
	res := r.Resolve("models/MODEL_PLACEHOLDER_M906", nil)
	if !res.IsLocal || res.Model != "gemini-4-neon" || res.ThinkingLevel != "xhigh" {
		t.Fatalf("placeholder resolution mismatch: %+v", res)
	}

	// Alias with -xhigh <-> -extra swap and (extra) -> xhigh normalization.
	res = r.Resolve("gemini-4-argon-xhigh", nil)
	if !res.IsLocal || res.Model != "gemini-4-neon" || res.ThinkingLevel != "xhigh" {
		t.Fatalf("extra swap mismatch: %+v", res)
	}

	// Thinking level 100 -> xhigh.
	res = r.Resolve("gemini-4-argon", 100)
	if !res.IsLocal || res.Model != "gemini-4-neon" || res.ThinkingLevel != "xhigh" {
		t.Fatalf("level 100 normalization mismatch: %+v", res)
	}

	// Synonym gemini-default -> gemini-4-hydrogen-medium.
	res = r.Resolve("gemini-default", nil)
	if !res.IsLocal || res.Model != "gemini-4-hydrogen" || res.ThinkingLevel != "medium" {
		t.Fatalf("synonym resolution mismatch: %+v", res)
	}

	// tab_* bypass.
	res = r.Resolve("tab_flash_lite", nil)
	if res.IsLocal || res.MappedTarget != "" {
		t.Fatalf("expected tab_* bypass, got %+v", res)
	}

	// Unmapped / non-local passthrough.
	res = r.Resolve("claude-opus-5-5", nil)
	if res.IsLocal {
		t.Fatalf("expected claude passthrough, got %+v", res)
	}
	res = r.Resolve("gemini-4-carbon", nil)
	if res.IsLocal {
		t.Fatalf("expected carbon passthrough, got %+v", res)
	}

	// thinkingBudget -1 omits budget.
	if _, budget, omit := NormalizeThinkingValue(-1); !omit || budget != nil {
		t.Fatalf("expected -1 to omit budget, got budget=%v omit=%v", budget, omit)
	}
}

func TestCatalogMutation(t *testing.T) {
	dir := t.TempDir()
	r, err := NewModelResolver(dir)
	if err != nil {
		t.Fatal(err)
	}
	r.SetData(
		nil,
		[]CustomModel{
			{
				ID:             "9r-neon",
				DisplayName:    "Gemini 4 Neon",
				TargetModel:    "aistudio2api/gemini-4-neon",
				TagTitle:       "AIStudio",
				SupportsImages: true,
				ThinkingLevels: []string{"low", "xhigh"},
				Enabled:        true,
			},
			{
				ID:          "9r-disabled",
				DisplayName: "Hidden Custom",
				TargetModel: "aistudio2api/disabled",
				Enabled:     false,
			},
		},
		[]string{"legacy-model"},
		PlaceholderMap{},
	)

	input := `{
		"models": {
			"existing": {
				"displayName": "Gemini 4 Neon (Low)",
				"model": "MODEL_PLACEHOLDER_M900",
				"modelOrAlias": {"model": "MODEL_PLACEHOLDER_M900"},
				"supportedMimeTypes": {"text/plain": true, "image/png": true}
			},
			"legacy-model-low": {"displayName": "Legacy Low"},
			"legacy-model-high": {"displayName": "Legacy High"}
		},
		"groupedModels": {
			"legacy-model": {"displayName": "Legacy"}
		},
		"agentModelSorts": [
			{"displayName": "Default", "groups": [{"modelIds": ["existing", "legacy-model-low"]}]}
		]
	}`

	out, err := r.MutateCatalog([]byte(input))
	if err != nil {
		t.Fatalf("MutateCatalog: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	models := got["models"].(map[string]any)
	if _, exists := models["legacy-model-low"]; exists {
		t.Fatalf("expected hidden legacy-model-low removed")
	}
	if _, exists := models["9r-disabled"]; exists {
		t.Fatalf("expected disabled custom model omitted")
	}
	low := models["9r-neon-low"].(map[string]any)
	if low["model"] != "MODEL_PLACEHOLDER_M901" {
		t.Fatalf("expected placeholder M901 (skipping occupied M900), got %v", low["model"])
	}
	if low["displayName"] != "Gemini 4 Neon (Low) [AIStudio]" {
		t.Fatalf("expected collision suffix, got %v", low["displayName"])
	}
	xhigh := models["9r-neon-xhigh"].(map[string]any)
	if int(xhigh["thinkingLevel"].(float64)) != 100 || xhigh["model"] != "MODEL_PLACEHOLDER_M902" {
		t.Fatalf("unexpected xhigh entry: %+v", xhigh)
	}
	grouped := got["groupedModels"].(map[string]any)
	if _, exists := grouped["legacy-model"]; exists {
		t.Fatalf("expected hidden grouped model removed")
	}
	if _, exists := grouped["9r-neon"]; !exists {
		t.Fatalf("expected 9r-neon grouped entry")
	}
	sorts := got["agentModelSorts"].([]any)
	firstGroup := sorts[0].(map[string]any)["groups"].([]any)[0].(map[string]any)["modelIds"].([]any)
	if len(firstGroup) != 3 || firstGroup[1] != "9r-neon-low" || firstGroup[2] != "9r-neon-xhigh" {
		t.Fatalf("unexpected agentModelSorts modelIds: %v", firstGroup)
	}

	// Verify placeholder-map.json was persisted atomically.
	var saved PlaceholderMap
	if err := LoadJSONFile(filepath.Join(dir, placeholderFileName), &saved); err != nil {
		t.Fatalf("load persisted placeholder map: %v", err)
	}
	if saved["MODEL_PLACEHOLDER_M901"] != "9r-neon-low" || saved["MODEL_PLACEHOLDER_M902"] != "9r-neon-xhigh" {
		t.Fatalf("unexpected persisted placeholder map: %v", saved)
	}
}

func TestHostsManager(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hosts")
	initial := "127.0.0.1 localhost\r\n10.0.0.5 internal.example\r\n"
	if err := os.WriteFile(path, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	hm := NewHostsManager(path)
	st, err := hm.Apply(false)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !st.ManagedActive || st.ExternalEntries || len(st.ActiveHosts) != len(InterceptedHosts) {
		t.Fatalf("unexpected hosts status: %+v", st)
	}
	// Idempotent apply.
	if _, err := hm.Apply(false); err != nil {
		t.Fatalf("second Apply: %v", err)
	}
	data, _ := os.ReadFile(path)
	if strings.Count(string(data), hostsMarkerStart) != 1 {
		t.Fatalf("expected single marker block, got:\n%s", data)
	}
	if !strings.Contains(string(data), "\r\n") {
		t.Fatalf("expected CRLF line endings")
	}

	// Remove keeps unrelated lines intact.
	if err := hm.Remove(); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	after, _ := os.ReadFile(path)
	if strings.Contains(string(after), hostsMarkerStart) || !strings.Contains(string(after), "internal.example") {
		t.Fatalf("unexpected hosts after remove:\n%s", after)
	}

	// Coexist with bare 9router entries when takeOver=false.
	bare9Router := initial + "127.0.0.1 daily-cloudcode-pa.googleapis.com\r\n"
	if err := os.WriteFile(path, []byte(bare9Router), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err = hm.Apply(false)
	if err != nil {
		t.Fatalf("Apply coexist: %v", err)
	}
	if !st.ExternalEntries || st.ManagedActive {
		t.Fatalf("expected external coexistence without clobbering, got %+v", st)
	}
	coexist, _ := os.ReadFile(path)
	if string(coexist) != bare9Router {
		t.Fatalf("expected bare 9router hosts untouched, got:\n%s", coexist)
	}

	// Empty marker block (stripped entries) must NOT count as ManagedActive,
	// must be repaired by Apply, and must be cleaned up by Remove.
	emptyBlock := initial + hostsMarkerStart + "\r\n" + hostsMarkerEnd + "\r\n"
	if err := os.WriteFile(path, []byte(emptyBlock), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err = hm.Status()
	if err != nil {
		t.Fatalf("Status empty block: %v", err)
	}
	if st.ManagedActive || len(st.ActiveHosts) != 0 {
		t.Fatalf("expected empty marker block inactive, got %+v", st)
	}
	st, err = hm.Apply(false)
	if err != nil {
		t.Fatalf("Apply empty block: %v", err)
	}
	if !st.ManagedActive || len(st.ActiveHosts) != len(InterceptedHosts) {
		t.Fatalf("expected Apply to repair empty marker block, got %+v", st)
	}
	if err := os.WriteFile(path, []byte(emptyBlock), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := hm.Remove(); err != nil {
		t.Fatalf("Remove empty block: %v", err)
	}
	cleaned, _ := os.ReadFile(path)
	if strings.Contains(string(cleaned), hostsMarkerStart) || strings.Contains(string(cleaned), hostsMarkerEnd) {
		t.Fatalf("expected Remove to strip empty markers, got:\n%s", cleaned)
	}
}

func TestEnvelopeAndPassthroughRewrite(t *testing.T) {
	// Gzip decode by magic bytes without Content-Encoding header.
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte(`{"model":"gemini-4-neon","request":{"contents":[],"generationConfig":{"thinkingConfig":{"thinkingLevel":100,"thinkingBudget":-1}}}}`))
	_ = zw.Close()

	decoded, err := DecodeBody(gz.Bytes(), "", maxRequestBodyBytes)
	if err != nil {
		t.Fatalf("DecodeBody gzip magic: %v", err)
	}
	unwrapped, err := UnwrapEnvelope(decoded, Resolution{Model: "gemini-4-neon", ThinkingLevel: "xhigh"})
	if err != nil {
		t.Fatalf("UnwrapEnvelope: %v", err)
	}
	var inner map[string]any
	if err := json.Unmarshal(unwrapped, &inner); err != nil {
		t.Fatal(err)
	}
	tc := inner["generationConfig"].(map[string]any)["thinkingConfig"].(map[string]any)
	if tc["thinkingLevel"] != "xhigh" {
		t.Fatalf("expected xhigh thinkingLevel, got %v", tc["thinkingLevel"])
	}
	if _, hasBudget := tc["thinkingBudget"]; hasBudget {
		t.Fatalf("expected -1 thinkingBudget to be omitted")
	}

	// Non-stream response wrap.
	rec := httptest.NewRecorder()
	ew := NewEnvelopeWriter(rec, false, false)
	_, _ = ew.Write([]byte(`{"candidates":[],"usageMetadata":{"candidatesTokenCount":42}}`))
	if err := ew.Finish(); err != nil {
		t.Fatal(err)
	}
	if ew.CompletionTokens() != 42 {
		t.Fatalf("expected 42 completion tokens, got %d", ew.CompletionTokens())
	}
	if !strings.HasPrefix(rec.Body.String(), `{"response":`) {
		t.Fatalf("expected wrapped JSON response, got %s", rec.Body.String())
	}

	// SSE stream wrap + error passthrough.
	sseRec := httptest.NewRecorder()
	sew := NewEnvelopeWriter(sseRec, true, false)
	_, _ = sew.Write([]byte("data: {\"candidates\":[],\"usageMetadata\":{\"candidatesTokenCount\":7}}\n\n"))
	_, _ = sew.Write([]byte("data: {\"error\":{\"code\":429,\"message\":\"quota\"}}\n\n"))
	if err := sew.Finish(); err != nil {
		t.Fatal(err)
	}
	out := sseRec.Body.String()
	if !strings.Contains(out, `data: {"response":{"candidates":[`) {
		t.Fatalf("expected wrapped SSE chunk, got %q", out)
	}
	if !strings.Contains(out, `data: {"error":{"code":429,"message":"quota"}}`) {
		t.Fatalf("expected unwrapped SSE error, got %q", out)
	}

	// SSE early thinking keepalive.
	kaRec := httptest.NewRecorder()
	kaEW := &EnvelopeWriter{
		w:                kaRec,
		flusher:          kaRec,
		stream:           true,
		keepaliveEnabled: true,
		keepaliveDelay:   15 * time.Millisecond,
		header:           make(http.Header),
		statusCode:       http.StatusOK,
	}
	kaEW.startKeepalive()
	time.Sleep(45 * time.Millisecond)
	if err := kaEW.Finish(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(kaRec.Body.String(), `"thought":true`) {
		t.Fatalf("expected keepalive thought chunk, got %q", kaRec.Body.String())
	}

	// Passthrough MINIMAL/XHIGH rewrite with neon exception.
	in := `{"metadata":{"ideVersion":"1.0.0"},"request":{"generationConfig":{"thinkingConfig":{"thinkingLevel":"XHIGH"}}}}`
	rewrittenCarbon := RewritePassthroughBody([]byte(in), "gemini-4-carbon")
	if !strings.Contains(string(rewrittenCarbon), `"ideVersion":"2.40.1"`) || !strings.Contains(string(rewrittenCarbon), `"thinkingLevel":"HIGH"`) {
		t.Fatalf("unexpected carbon rewrite: %s", rewrittenCarbon)
	}
	rewrittenNeon := RewritePassthroughBody([]byte(in), "gemini-4-neon")
	if !strings.Contains(string(rewrittenNeon), `"thinkingLevel":"XHIGH"`) {
		t.Fatalf("expected neon to preserve XHIGH, got %s", rewrittenNeon)
	}
	minIn := `{"request":{"generationConfig":{"thinkingConfig":{"thinkingLevel":"MINIMAL"}}}}`
	if !strings.Contains(string(RewritePassthroughBody([]byte(minIn), "gemini-4-neon")), `"thinkingLevel":"LOW"`) {
		t.Fatalf("expected MINIMAL -> LOW rewrite")
	}
}

func TestImportFrom9Router(t *testing.T) {
	src := t.TempDir()
	dst := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "aliases.json"), []byte(`{"antigravity":{"a":"b"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "custom-models.json"), []byte(`{"antigravity":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	srcBefore, _ := os.ReadFile(filepath.Join(src, "aliases.json"))

	sum, err := ImportFrom9Router(src, dst, false)
	if err != nil {
		t.Fatalf("ImportFrom9Router: %v", err)
	}
	if len(sum.Copied) != 2 || len(sum.Missing) != 5 {
		t.Fatalf("unexpected summary: %+v", sum)
	}
	// Second import without overwrite skips existing files.
	sum2, err := ImportFrom9Router(src, dst, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(sum2.Skipped) != 2 {
		t.Fatalf("expected 2 skipped files, got %+v", sum2)
	}
	srcAfter, _ := os.ReadFile(filepath.Join(src, "aliases.json"))
	if !bytes.Equal(srcBefore, srcAfter) {
		t.Fatalf("source directory file was modified")
	}
}

type mockTokenSaver struct {
	mu      sync.Mutex
	applied int
	evID    string
	tokens  int
}

func (m *mockTokenSaver) Apply(body []byte, model string, stream bool, bypassHeader string, userAgent string) ([]byte, string, int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.applied++
	return body, "ev-1", 12
}

func (m *mockTokenSaver) RecordUsage(eventID string, completionTokens int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.evID = eventID
	m.tokens = completionTokens
}

func TestGatewayEndToEndTLS(t *testing.T) {
	dir := t.TempDir()
	hostsFile := filepath.Join(t.TempDir(), "hosts")

	// Mock Google upstream TLS server.
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, ":fetchAvailableModels"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"models":{"upstream-m":{"displayName":"Upstream","model":"MODEL_PLACEHOLDER_M10"}}}`))
		default:
			body, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"upstream":true,"host":"` + r.Host + `","body":` + string(body) + `}`))
		}
	}))
	defer upstream.Close()

	saver := &mockTokenSaver{}
	var seenModel, seenMethod string
	gemini := func(w http.ResponseWriter, r *http.Request, model, method string) {
		seenModel = model
		seenMethod = method
		w.Header().Set("Content-Type", "application/json")
		if method == "countTokens" {
			_, _ = w.Write([]byte(`{"totalTokens":123}`))
			return
		}
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]}}],"usageMetadata":{"candidatesTokenCount":19}}`))
	}

	cfg := Config{
		ListenAddr:       "127.0.0.1:0",
		Dir:              dir,
		HostsAutoManage:  false,
		HostsPath:        hostsFile,
		InsecureUpstream: true,
	}
	gw, err := NewGateway(cfg, gemini, saver)
	if err != nil {
		t.Fatalf("NewGateway: %v", err)
	}
	gw.upstreamOverride = upstream.URL
	gw.upstream = upstream.Client()
	gw.resolver.SetData(
		map[string]string{
			"gemini-4-argon-high": "aistudio2api/gemini-4-neon(high)",
			"claude-opus-5-5":     "ag/claude-opus-5-5",
		},
		[]CustomModel{
			{
				ID:             "9r-neon",
				DisplayName:    "Gemini 4 Neon",
				TargetModel:    "aistudio2api/gemini-4-neon",
				ThinkingLevels: []string{"high"},
				Enabled:        true,
			},
		},
		nil,
		PlaceholderMap{},
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := gw.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = gw.Stop(context.Background()) }()

	// Build HTTPS client trusting gw's Root CA and dialing gw.Addr().
	pool := x509.NewCertPool()
	pool.AddCert(gw.certs.CACert())
	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				RootCAs:    pool,
				ServerName: "daily-cloudcode-pa.googleapis.com",
			},
		},
	}

	// 1. :fetchAvailableModels injects custom model.
	req, _ := http.NewRequest(http.MethodPost, "https://"+gw.Addr()+"/v1internal:fetchAvailableModels", strings.NewReader(`{}`))
	req.Host = "daily-cloudcode-pa.googleapis.com"
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("fetchAvailableModels: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "9r-neon-high") {
		t.Fatalf("expected injected 9r-neon-high, status=%d body=%s", resp.StatusCode, body)
	}

	// 2. Local :generateContent route + TokenSaver usage recording.
	req, _ = http.NewRequest(http.MethodPost, "https://"+gw.Addr()+"/v1internal:generateContent", strings.NewReader(`{"model":"gemini-4-argon-high","request":{"contents":[]}}`))
	req.Host = "daily-cloudcode-pa.googleapis.com"
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("generateContent: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(string(body), `{"response":`) {
		t.Fatalf("unexpected local response: status=%d body=%s", resp.StatusCode, body)
	}
	if seenModel != "gemini-4-neon" || seenMethod != "generateContent" {
		t.Fatalf("unexpected handler args: model=%s method=%s", seenModel, seenMethod)
	}
	saver.mu.Lock()
	if saver.applied != 1 || saver.evID != "ev-1" || saver.tokens != 19 {
		t.Fatalf("unexpected token saver state: applied=%d ev=%s tokens=%d", saver.applied, saver.evID, saver.tokens)
	}
	saver.mu.Unlock()

	// 3. Local :countTokens route (does not invoke TokenSaver).
	req, _ = http.NewRequest(http.MethodPost, "https://"+gw.Addr()+"/v1internal:countTokens", strings.NewReader(`{"model":"gemini-4-argon-high","request":{"contents":[]}}`))
	req.Host = "daily-cloudcode-pa.googleapis.com"
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("countTokens: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || seenMethod != "countTokens" || !strings.Contains(string(body), `"totalTokens":123`) {
		t.Fatalf("unexpected countTokens response: status=%d method=%s body=%s", resp.StatusCode, seenMethod, body)
	}

	// 4. Passthrough unmapped model hits mock upstream.
	req, _ = http.NewRequest(http.MethodPost, "https://"+gw.Addr()+"/v1internal:generateContent", strings.NewReader(`{"model":"claude-opus-5-5","request":{"generationConfig":{"thinkingConfig":{"thinkingLevel":"XHIGH"}}}}`))
	req.Host = "daily-cloudcode-pa.googleapis.com"
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("passthrough: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"upstream":true`) || !strings.Contains(string(body), `"thinkingLevel":"HIGH"`) {
		t.Fatalf("unexpected passthrough response: status=%d body=%s", resp.StatusCode, body)
	}

	st := gw.Status()
	if st.TotalRequests != 4 || st.LocalRequests != 2 || st.PassthroughRequests != 2 {
		t.Fatalf("unexpected stats: %+v", st)
	}
}

func TestGatewaySSEFailsafeFallback(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"from-upstream\"}]}}]}}\r\n\r\n"))
	}))
	defer upstream.Close()

	var localStatus int
	gemini := func(w http.ResponseWriter, r *http.Request, model, method string) {
		if localStatus == http.StatusOK {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"from-local\"}]}}]}\r\n\r\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(localStatus)
		_, _ = w.Write([]byte(`{"error":{"code":` + strings.TrimSpace(http.StatusText(localStatus)) + `}}`))
	}

	gw, err := NewGateway(Config{
		ListenAddr:       "127.0.0.1:0",
		Dir:              t.TempDir(),
		HostsAutoManage:  false,
		HostsPath:        filepath.Join(t.TempDir(), "hosts"),
		FailsafeEnabled:  true,
		FailsafeOn429:    false,
		InsecureUpstream: true,
	}, gemini, nil)
	if err != nil {
		t.Fatal(err)
	}
	gw.upstreamOverride = upstream.URL
	gw.upstream = upstream.Client()
	gw.resolver.SetData(map[string]string{"gemini-4-argon-high": "aistudio2api/gemini-4-neon(high)"}, nil, nil, PlaceholderMap{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := gw.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gw.Stop(context.Background()) }()

	pool := x509.NewCertPool()
	pool.AddCert(gw.certs.CACert())
	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "daily-cloudcode-pa.googleapis.com"},
		},
	}

	send := func() (int, string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, "https://"+gw.Addr()+"/v1internal:streamGenerateContent?alt=sse", strings.NewReader(`{"model":"gemini-4-argon-high","request":{"contents":[]}}`))
		req.Host = "daily-cloudcode-pa.googleapis.com"
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, string(b)
	}

	// 1. SSE 404 falls back seamlessly to upstream passthrough.
	localStatus = http.StatusNotFound
	code, body := send()
	if code != http.StatusOK || !strings.Contains(body, "from-upstream") {
		t.Fatalf("expected 404 SSE fallback to upstream, got code=%d body=%s", code, body)
	}

	// 2. SSE 429 stays local when FailsafeOn429 is false.
	localStatus = http.StatusTooManyRequests
	code, body = send()
	if code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 SSE to stay local when FailsafeOn429=false, got code=%d body=%s", code, body)
	}

	// 3. SSE 429 falls back when FailsafeOn429 is enabled.
	cfg := gw.cfg
	cfg.FailsafeOn429 = true
	gw.UpdateConfig(cfg)
	code, body = send()
	if code != http.StatusOK || !strings.Contains(body, "from-upstream") {
		t.Fatalf("expected 429 SSE fallback when FailsafeOn429=true, got code=%d body=%s", code, body)
	}

	// 4. SSE 200 streams directly from local handler.
	localStatus = http.StatusOK
	code, body = send()
	if code != http.StatusOK || !strings.Contains(body, "from-local") || !strings.Contains(body, `"response":`) {
		t.Fatalf("expected wrapped local SSE stream, got code=%d body=%s", code, body)
	}
}

func TestCatalogMutationHideNativeModels(t *testing.T) {
	dir := t.TempDir()
	custom := CustomModelsStore{
		"antigravity": {
			{
				ID:               "9r-aistudio-flash",
				DisplayName:      "Gemini 3.8 Flash",
				TargetModel:      "aistudio2api/gemini-3.8-flash",
				TagTitle:         "AIStudio",
				SupportsImages:   true,
				SupportsThinking: true,
				Enabled:          true,
			},
		},
	}
	rawCustom, err := json.Marshal(custom)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, customModelsFileName), rawCustom, 0o644); err != nil {
		t.Fatal(err)
	}
	resolver, err := NewModelResolver(dir)
	if err != nil {
		t.Fatal(err)
	}
	resolver.SetHideNativeModels(true)

	upstream := `{
		"defaultAgentModelId": "gemini-native-pro",
		"models": {
			"gemini-native-pro": {"displayName": "Gemini Native Pro", "model": "MODEL_PLACEHOLDER_M1", "supportedMimeTypes": {"image/png": true}},
			"claude-opus": {"displayName": "Claude Opus", "model": "MODEL_PLACEHOLDER_M2"}
		},
		"groupedModels": {
			"gemini-native-pro": {"displayName": "Gemini Native Pro"}
		},
		"agentModelSorts": [{"groups": [{"modelIds": ["gemini-native-pro", "claude-opus"]}]}]
	}`
	out, err := resolver.MutateCatalog([]byte(upstream))
	if err != nil {
		t.Fatalf("MutateCatalog: %v", err)
	}
	var parsed struct {
		DefaultAgentModelID string         `json:"defaultAgentModelId"`
		Models              map[string]any `json:"models"`
		GroupedModels       map[string]any `json:"groupedModels"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, exists := parsed.Models["gemini-native-pro"]; exists {
		t.Fatalf("expected native model to be hidden, got models=%v", parsed.Models)
	}
	if _, exists := parsed.Models["claude-opus"]; exists {
		t.Fatalf("expected native claude model to be hidden, got models=%v", parsed.Models)
	}
	if _, exists := parsed.Models["9r-aistudio-flash"]; !exists {
		t.Fatalf("expected custom AIStudio model to remain, got models=%v", parsed.Models)
	}
	if parsed.DefaultAgentModelID != "9r-aistudio-flash" {
		t.Fatalf("expected defaultAgentModelId fallback to custom model, got %q", parsed.DefaultAgentModelID)
	}
}

func TestCatalogMutationHideNativeFallbackAndToggle(t *testing.T) {
	dir := t.TempDir()
	// Start with only a disabled custom model and one with invalid thinkingLevels.
	custom := CustomModelsStore{
		"antigravity": {
			{
				ID:          "disabled-model",
				DisplayName: "Disabled",
				TargetModel: "gemini-2.5-flash",
				Enabled:     false,
			},
			{
				ID:             "invalid-levels",
				DisplayName:    "Invalid Levels",
				TargetModel:    "gemini-2.5-pro",
				ThinkingLevels: []string{"bogus-level"},
				Enabled:        true,
			},
		},
	}
	rawCustom, err := json.Marshal(custom)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, customModelsFileName), rawCustom, 0o644); err != nil {
		t.Fatal(err)
	}
	resolver, err := NewModelResolver(dir)
	if err != nil {
		t.Fatal(err)
	}
	resolver.SetHideNativeModels(true)

	upstream := `{
		"defaultAgentModelId": "gemini-native-pro",
		"models": {
			"gemini-native-pro": {
				"displayName": "Gemini Native Pro",
				"model": "MODEL_PLACEHOLDER_M1",
				"supportedMimeTypes": {"image/png": true, "application/pdf": true}
			},
			"claude-opus": {
				"displayName": "Claude Opus",
				"model": "MODEL_PLACEHOLDER_M2"
			}
		},
		"groupedModels": {
			"gemini-native-pro": {"displayName": "Gemini Native Pro"}
		},
		"agentModelSorts": [{"groups": [{"modelIds": ["gemini-native-pro", "claude-opus"]}]}]
	}`

	// 1) hideNative=true with NO effectively injectable custom models -> native models stay visible.
	out, err := resolver.MutateCatalog([]byte(upstream))
	if err != nil {
		t.Fatalf("MutateCatalog fallback: %v", err)
	}
	var parsed struct {
		DefaultAgentModelID string                    `json:"defaultAgentModelId"`
		Models              map[string]map[string]any `json:"models"`
		GroupedModels       map[string]any            `json:"groupedModels"`
		AgentModelSorts     []struct {
			Groups []struct {
				ModelIDs []string `json:"modelIds"`
			} `json:"groups"`
		} `json:"agentModelSorts"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatal(err)
	}
	if _, ok := parsed.Models["gemini-native-pro"]; !ok {
		t.Fatalf("expected native model preserved when no injectable custom model exists")
	}
	if len(parsed.GroupedModels) != 1 || parsed.DefaultAgentModelID != "gemini-native-pro" {
		t.Fatalf("unexpected fallback groupedModels=%v default=%q", parsed.GroupedModels, parsed.DefaultAgentModelID)
	}

	// 2) Add an enabled custom model and reload; hideNative=true hides native models while preserving upstream MIME types.
	custom["antigravity"] = append(custom["antigravity"], CustomModel{
		ID:               "custom-flash",
		DisplayName:      "Custom Flash",
		TargetModel:      "gemini-2.5-flash",
		SupportsImages:   true,
		SupportsThinking: true,
		Enabled:          true,
	})
	rawCustom, err = json.Marshal(custom)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, customModelsFileName), rawCustom, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := resolver.Reload(); err != nil {
		t.Fatal(err)
	}
	out, err = resolver.MutateCatalog([]byte(upstream))
	if err != nil {
		t.Fatalf("MutateCatalog hide: %v", err)
	}
	parsed = struct {
		DefaultAgentModelID string                    `json:"defaultAgentModelId"`
		Models              map[string]map[string]any `json:"models"`
		GroupedModels       map[string]any            `json:"groupedModels"`
		AgentModelSorts     []struct {
			Groups []struct {
				ModelIDs []string `json:"modelIds"`
			} `json:"groups"`
		} `json:"agentModelSorts"`
	}{}
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Models) != 1 {
		t.Fatalf("expected only custom model when hideNative=true, got %v", parsed.Models)
	}
	if len(parsed.GroupedModels) != 0 {
		t.Fatalf("expected groupedModels cleared when hideNative=true, got %v", parsed.GroupedModels)
	}
	if parsed.DefaultAgentModelID != "custom-flash" {
		t.Fatalf("expected defaultAgentModelId=custom-flash, got %q", parsed.DefaultAgentModelID)
	}
	mimes, _ := parsed.Models["custom-flash"]["supportedMimeTypes"].(map[string]any)
	if mimes["image/png"] != true || mimes["application/pdf"] != true {
		t.Fatalf("expected upstream MIME types preserved on custom model, got %v", mimes)
	}
	if len(parsed.AgentModelSorts) != 1 || len(parsed.AgentModelSorts[0].Groups) != 1 || len(parsed.AgentModelSorts[0].Groups[0].ModelIDs) != 1 || parsed.AgentModelSorts[0].Groups[0].ModelIDs[0] != "custom-flash" {
		t.Fatalf("unexpected agentModelSorts when hideNative=true: %+v", parsed.AgentModelSorts)
	}

	// 3) Toggle hideNative=false live via UpdateConfig -> both native and custom models appear immediately.
	gw, err := NewGateway(Config{Dir: dir, HideNativeModels: true}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := gw.UpdateConfig(Config{Dir: dir, HideNativeModels: false}); err != nil {
		t.Fatal(err)
	}
	gw.mu.RLock()
	liveResolver := gw.resolver
	gw.mu.RUnlock()
	out, err = liveResolver.MutateCatalog([]byte(upstream))
	if err != nil {
		t.Fatalf("MutateCatalog live toggle false: %v", err)
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatal(err)
	}
	if _, ok := parsed.Models["gemini-native-pro"]; !ok {
		t.Fatalf("expected native model visible after toggling hideNativeModels=false")
	}
	if _, ok := parsed.Models["custom-flash"]; !ok {
		t.Fatalf("expected custom model visible after toggling hideNativeModels=false")
	}
	if parsed.DefaultAgentModelID != "gemini-native-pro" {
		t.Fatalf("expected upstream defaultAgentModelId preserved when hideNativeModels=false, got %q", parsed.DefaultAgentModelID)
	}

	// 4) Toggle hideNative=true live via UpdateConfig without restart -> native models hidden again.
	if err := gw.UpdateConfig(Config{Dir: dir, HideNativeModels: true}); err != nil {
		t.Fatal(err)
	}
	out, err = liveResolver.MutateCatalog([]byte(upstream))
	if err != nil {
		t.Fatalf("MutateCatalog live toggle true: %v", err)
	}
	parsed.Models = nil
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Models) != 1 || parsed.Models["custom-flash"] == nil {
		t.Fatalf("expected only custom-flash after toggling hideNativeModels=true, got %v", parsed.Models)
	}
}

func TestUnwrapEnvelopeThinkingLevelClearsPositiveBudget(t *testing.T) {
	body := []byte(`{"model":"gemini-4-neon","request":{"contents":[],"generationConfig":{"thinkingConfig":{"thinkingBudget":4096}}}}`)
	unwrapped, err := UnwrapEnvelope(body, Resolution{Model: "gemini-4-neon", ThinkingLevel: "low"})
	if err != nil {
		t.Fatalf("UnwrapEnvelope: %v", err)
	}
	var inner map[string]any
	if err := json.Unmarshal(unwrapped, &inner); err != nil {
		t.Fatal(err)
	}
	tc := inner["generationConfig"].(map[string]any)["thinkingConfig"].(map[string]any)
	if tc["thinkingLevel"] != "low" {
		t.Fatalf("expected thinkingLevel=low, got %v", tc["thinkingLevel"])
	}
	if _, hasBudget := tc["thinkingBudget"]; hasBudget {
		t.Fatalf("expected positive thinkingBudget to be stripped when thinkingLevel is set, got %v", tc["thinkingBudget"])
	}
}

func TestGatewayBodyLimitReturns413AndClearsDecodedEncoding(t *testing.T) {
	if maxRequestBodyBytes < 32<<20 {
		t.Fatalf("expected maxRequestBodyBytes >= 32 MiB, got %d", maxRequestBodyBytes)
	}
	var gotEncoding string
	var gotLen int
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotEncoding = r.Header.Get("Content-Encoding")
		data, _ := io.ReadAll(r.Body)
		gotLen = len(data)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	gw, err := NewGateway(Config{Dir: t.TempDir(), InsecureUpstream: true}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	gw.upstreamOverride = upstream.URL
	gw.upstream = upstream.Client()

	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	payload := `{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`
	_, _ = zw.Write([]byte(payload))
	_ = zw.Close()

	req := httptest.NewRequest(http.MethodPost, "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent", bytes.NewReader(gz.Bytes()))
	req.Host = "daily-cloudcode-pa.googleapis.com"
	req.Header.Set("Content-Encoding", "gzip")
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if gotEncoding != "" {
		t.Fatalf("expected Content-Encoding stripped after decoding body, got %q", gotEncoding)
	}
	if gotLen != len(payload) {
		t.Fatalf("expected decoded body length %d, got %d", len(payload), gotLen)
	}
}

func TestGatewayMITMHealthCheckReturns200WithoutError(t *testing.T) {
	gw, err := NewGateway(Config{Dir: t.TempDir()}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "https://127.0.0.1/_mitm_health", nil)
	req.Host = "127.0.0.1"
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for /_mitm_health, got %d: %s", rec.Code, rec.Body.String())
	}
	stats := gw.Status()
	if stats.Errors != 0 || stats.LastError != "" {
		t.Fatalf("expected zero errors after /_mitm_health, got errors=%d lastError=%q", stats.Errors, stats.LastError)
	}
}

func TestGatewayClearLastErrorAndCanceledPassthrough(t *testing.T) {
	gw, err := NewGateway(Config{Dir: t.TempDir()}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	gw.errorCount.Store(2)
	gw.setLastError(errors.New("boom"))
	if st := gw.Status(); st.Errors != 2 || st.LastError != "boom" {
		t.Fatalf("expected seeded error state, got errors=%d lastError=%q", st.Errors, st.LastError)
	}
	gw.ClearLastError()
	if st := gw.Status(); st.Errors != 0 || st.LastError != "" {
		t.Fatalf("expected cleared error state, got errors=%d lastError=%q", st.Errors, st.LastError)
	}

	gw.upstreamOverride = "https://127.0.0.1:1"
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodPost, "https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary", strings.NewReader(`{}`)).WithContext(ctx)
	req.Host = "daily-cloudcode-pa.googleapis.com"
	rec := httptest.NewRecorder()
	gw.handlePassthrough(rec, req, []byte(`{}`), "")
	if st := gw.Status(); st.Errors != 0 || st.LastError != "" {
		t.Fatalf("expected canceled passthrough to be ignored, got errors=%d lastError=%q", st.Errors, st.LastError)
	}
}

func TestMutateCatalogWithQuotasUsesLiveFractionAndResetTime(t *testing.T) {
	r, err := NewModelResolver("")
	if err != nil {
		t.Fatal(err)
	}
	r.SetData(nil, []CustomModel{
		{
			ID:             "9r-neon",
			DisplayName:    "Gemini 4 Neon",
			TargetModel:    "aistudio2api/gemini-4-neon",
			ThinkingLevels: []string{"medium"},
			Enabled:        true,
		},
	}, nil, nil)
	reset := "2026-12-27T08:00:00Z"
	out, err := r.MutateCatalogWithQuotas([]byte(`{"models":{}}`), map[string]ModelQuota{
		"gemini-4-neon": {RemainingFraction: 0.5, ResetTime: reset},
	})
	if err != nil {
		t.Fatalf("MutateCatalogWithQuotas: %v", err)
	}
	var parsed struct {
		Models map[string]struct {
			QuotaInfo struct {
				RemainingFraction float64 `json:"remainingFraction"`
				ResetTime         string  `json:"resetTime"`
			} `json:"quotaInfo"`
		} `json:"models"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatal(err)
	}
	q := parsed.Models["9r-neon-medium"].QuotaInfo
	if q.RemainingFraction != 0.5 || q.ResetTime != reset {
		t.Fatalf("expected quota (0.5, %q), got (%v, %q)", reset, q.RemainingFraction, q.ResetTime)
	}
}

func TestMutateCatalogOmitsQuotaInfoWhenUnavailable(t *testing.T) {
	r, err := NewModelResolver("")
	if err != nil {
		t.Fatal(err)
	}
	r.SetData(nil, []CustomModel{
		{
			ID:          "9r-neon",
			DisplayName: "Gemini 4 Neon",
			TargetModel: "aistudio2api/gemini-4-neon",
			Enabled:     true,
		},
	}, nil, nil)

	for _, quotas := range []map[string]ModelQuota{
		nil,
		{},
		{"other-model": {RemainingFraction: 0.25, ResetTime: "2026-12-27T08:00:00Z"}},
	} {
		out, err := r.MutateCatalogWithQuotas([]byte(`{"models":{}}`), quotas)
		if err != nil {
			t.Fatalf("MutateCatalogWithQuotas(%v): %v", quotas, err)
		}
		var parsed map[string]any
		if err := json.Unmarshal(out, &parsed); err != nil {
			t.Fatal(err)
		}
		models := parsed["models"].(map[string]any)
		entry := models["9r-neon"].(map[string]any)
		if _, hasQuota := entry["quotaInfo"]; hasQuota {
			t.Fatalf("expected quotaInfo omitted when live quota unavailable (%v), got %v", quotas, entry["quotaInfo"])
		}
	}
}

func TestPassthroughPreservesContentEncodingOnDecodeFallback(t *testing.T) {
	var gotEncoding string
	var gotBody []byte
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotEncoding = r.Header.Get("Content-Encoding")
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	gw, err := NewGateway(Config{Dir: t.TempDir(), InsecureUpstream: true}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	gw.upstreamOverride = upstream.URL
	gw.upstream = upstream.Client()

	rawPayload := []byte("opaque-custom-encoded-bytes")
	req := httptest.NewRequest(http.MethodPost, "https://daily-cloudcode-pa.googleapis.com/v1internal:customEndpoint", bytes.NewReader(rawPayload))
	req.Host = "daily-cloudcode-pa.googleapis.com"
	req.Header.Set("Content-Encoding", "x-custom-enc")
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if gotEncoding != "x-custom-enc" {
		t.Fatalf("expected Content-Encoding preserved as x-custom-enc, got %q", gotEncoding)
	}
	if !bytes.Equal(gotBody, rawPayload) {
		t.Fatalf("expected unmodified raw body forwarded, got %q", gotBody)
	}
}

func TestSSEFailsafeWriterReplacesExistingHeaders(t *testing.T) {
	rec := httptest.NewRecorder()
	rec.Header().Set("Content-Type", "application/json")
	gate := newSSEFailsafeWriter(rec, true, false)
	gate.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	gate.WriteHeader(http.StatusOK)

	vals := rec.Header().Values("Content-Type")
	if len(vals) != 1 || vals[0] != "text/event-stream; charset=utf-8" {
		t.Fatalf("expected single replaced Content-Type header, got %v", vals)
	}
}

func TestMockBypassAuthEndpointsAndRealTokenPassthrough(t *testing.T) {
	var upstreamHits atomic.Int32
	var lastUpstreamPath string
	var lastUpstreamBody string
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		lastUpstreamPath = r.URL.RequestURI()
		raw, _ := io.ReadAll(r.Body)
		lastUpstreamBody = string(raw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"upstream":true}`))
	}))
	defer upstream.Close()

	dir := t.TempDir()
	custom := map[string][]CustomModel{
		"antigravity": {{
			ID:          "9r-neon",
			DisplayName: "Gemini 4 Neon",
			TargetModel: "aistudio2api/gemini-4-neon",
			Enabled:     true,
		}},
	}
	rawCustom, _ := json.Marshal(custom)
	if err := os.WriteFile(filepath.Join(dir, customModelsFileName), rawCustom, 0o644); err != nil {
		t.Fatal(err)
	}

	gw, err := NewGateway(Config{Dir: dir, InsecureUpstream: true}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	gw.upstreamOverride = upstream.URL
	gw.upstream = upstream.Client()

	mockTok := MockBypassTokenPrefix + "123456"
	gw.mockTokenLoad = func() (string, string, bool) {
		return mockTok, "antigravity-bypass@local.dev", true
	}

	// 1. Mock tokeninfo on www.googleapis.com
	req := httptest.NewRequest(http.MethodGet, "https://www.googleapis.com/oauth2/v3/tokeninfo?access_token="+mockTok, nil)
	req.Host = "www.googleapis.com"
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("tokeninfo expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var ti map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &ti); err != nil {
		t.Fatal(err)
	}
	if expStr, ok := ti["expires_in"].(string); !ok || expStr == "" {
		t.Fatalf("tokeninfo expires_in must be non-empty string, got %#v", ti["expires_in"])
	}
	scope, _ := ti["scope"].(string)
	for _, need := range []string{"openid", "userinfo.email", "aicode", "cloud-platform", "cclog", "experimentsandconfigs"} {
		if !strings.Contains(scope, need) {
			t.Fatalf("tokeninfo missing required scope %q in %q", need, scope)
		}
	}

	// 2. Mock userinfo on www.googleapis.com
	req = httptest.NewRequest(http.MethodGet, "https://www.googleapis.com/oauth2/v2/userinfo", nil)
	req.Host = "www.googleapis.com"
	req.Header.Set("Authorization", "Bearer "+mockTok)
	rec = httptest.NewRecorder()
	gw.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"email"`) {
		t.Fatalf("userinfo failed: %d %s", rec.Code, rec.Body.String())
	}

	// 3. Mock loadCodeAssist, onboardUser, fetchUserInfo, getCodeAssistGlobalUserSetting, fetchAvailableModels,
	//    fetchAdminControls, listExperiments, plugins, automations/projects, quota summary, url checks
	for _, tc := range []struct {
		method string
		path   string
		want   string
	}{
		{http.MethodPost, "/v1internal:loadCodeAssist", `"cloudaicompanionProject":"antigravity-local-bypass"`},
		{http.MethodPost, "/v1internal:onboardUser", `"done":true`},
		{http.MethodPost, "/v1internal:onboardUserBackgroundTasks", `"done":true`},
		{http.MethodPost, "/v1internal:fetchUserInfo", `"userSettings"`},
		{http.MethodPost, "/v1internal:getCodeAssistGlobalUserSetting", `"cloudaicompanionProject":"antigravity-local-bypass"`},
		{http.MethodPost, "/v1internal:fetchAvailableModels", `"9r-neon"`},
		{http.MethodPost, "/v1internal:fetchAdminControls", `"pluginsDisabled":false`},
		{http.MethodPost, "/v1internal:fetchAdminControls", `"marketplaceDisabled":false`},
		{http.MethodPost, "/v1internal:fetchAdminControls", `"remoteAgentsEnabled":true`},
		{http.MethodPost, "/v1internal:fetchAdminControls", `"adminControlsApplicable":false`},
		{http.MethodPost, "/v1internal:listExperiments", `"customization-token-budget"`},
		{http.MethodPost, "/v1internal:listExperiments", `"scheduled-tasks-v2"`},
		{http.MethodPost, "/v1internal:listExperiments", `"enable-plugins"`},
		{http.MethodGet, "/v1internal/agentPlugins", `"agentPlugins":[]`},
		{http.MethodGet, "/v1internal/buildWithGooglePlugins", `"buildWithGooglePlugins":[]`},
		{http.MethodGet, "/v1internal/cascadeNuxes", `"cascadeNuxes":[]`},
		{http.MethodGet, "/v1internal/webDocsOptions", `"webDocsOptions":[]`},
		{http.MethodGet, "/v1internal:listCloudAICompanionProjects", `"antigravity-local-bypass"`},
		{http.MethodPost, "/v1internal:retrieveUserQuotaSummary", `"buckets":[]`},
		{http.MethodPost, "/v1internal:listModelConfigs", `"allowedModelConfigs":[]`},
		{http.MethodPost, "/v1internal:checkUrlDenylist", `"isDenied":false`},
		{http.MethodPost, "/v1internal:checkUrlAntivirus", `"isClean":true`},
		{http.MethodPost, "/v1internal:setUserSettings", `{}`},
		{http.MethodPost, "/v1internal:setCodeAssistGlobalUserSetting", `{}`},
	} {
		var body io.Reader
		if tc.method == http.MethodPost {
			body = strings.NewReader(`{}`)
		}
		req = httptest.NewRequest(tc.method, "https://daily-cloudcode-pa.googleapis.com"+tc.path, body)
		req.Host = "daily-cloudcode-pa.googleapis.com"
		req.Header.Set("Authorization", "Bearer "+mockTok)
		rec = httptest.NewRecorder()
		gw.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), tc.want) {
			t.Fatalf("%s %s expected 200 containing %s, got %d %s", tc.method, tc.path, tc.want, rec.Code, rec.Body.String())
		}
	}
	if upstreamHits.Load() != 0 {
		t.Fatalf("expected zero upstream hits for mock bypass token requests, got %d", upstreamHits.Load())
	}

	// 4. Real token on www.googleapis.com and daily-cloudcode-pa.googleapis.com passes through to upstream
	req = httptest.NewRequest(http.MethodGet, "https://www.googleapis.com/oauth2/v3/tokeninfo?access_token=ya29.real-token", nil)
	req.Host = "www.googleapis.com"
	rec = httptest.NewRecorder()
	gw.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"upstream":true`) {
		t.Fatalf("real tokeninfo passthrough failed: %d %s", rec.Code, rec.Body.String())
	}
	if upstreamHits.Load() != 1 || lastUpstreamPath != "/oauth2/v3/tokeninfo?access_token=ya29.real-token" {
		t.Fatalf("unexpected real tokeninfo upstream state: hits=%d path=%q", upstreamHits.Load(), lastUpstreamPath)
	}

	// 5. Streaming Drive upload on www.googleapis.com passes through unmodified
	req = httptest.NewRequest(http.MethodPost, "https://www.googleapis.com/upload/drive/v3/files?uploadType=resumable", strings.NewReader("drive-chunk-data"))
	req.Host = "www.googleapis.com"
	req.Header.Set("Authorization", "Bearer ya29.real-token")
	rec = httptest.NewRecorder()
	gw.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || lastUpstreamBody != "drive-chunk-data" {
		t.Fatalf("drive streaming passthrough failed: code=%d body=%q upstreamBody=%q", rec.Code, rec.Body.String(), lastUpstreamBody)
	}

	// 6. Real token on loadCodeAssist, fetchAdminControls, listExperiments, and GET /v1internal/agentPlugins passes through upstream
	hitsBefore := upstreamHits.Load()
	realCases := []struct {
		method string
		path   string
		header []string
		query  string
	}{
		{http.MethodPost, "/v1internal:loadCodeAssist", []string{"Bearer ya29.real-token"}, ""},
		{http.MethodPost, "/v1internal:fetchAdminControls", []string{"Bearer ya29.real-token"}, ""},
		{http.MethodPost, "/v1internal:listExperiments", []string{"Bearer ya29.real-token"}, ""},
		{http.MethodGet, "/v1internal/agentPlugins", []string{"Bearer ya29.real-token"}, ""},
		// Spoofed/different mock prefix must NOT trigger bypass.
		{http.MethodPost, "/v1internal:fetchAdminControls", []string{"Bearer " + MockBypassTokenPrefix + "wrong"}, ""},
		// Duplicate Authorization headers must NOT trigger bypass.
		{http.MethodPost, "/v1internal:fetchAdminControls", []string{"Bearer " + mockTok, "Bearer ya29.real-token"}, ""},
		// Real Authorization header must win over spoofed ?access_token= query param.
		{http.MethodPost, "/v1internal:fetchAdminControls", []string{"Bearer ya29.real-token"}, "?access_token=" + mockTok},
		// Wrong HTTP method on mock endpoints must pass through instead of returning mocks.
		{http.MethodPost, "/v1internal/agentPlugins", []string{"Bearer " + mockTok}, ""},
		{http.MethodGet, "/v1internal:fetchAvailableModels", []string{"Bearer " + mockTok}, ""},
		// Sub-resource path must NOT be swallowed by collection mock.
		{http.MethodGet, "/v1internal/agentPlugins/foo:install", []string{"Bearer " + mockTok}, ""},
	}
	for _, tc := range realCases {
		var body io.Reader
		if tc.method == http.MethodPost {
			body = strings.NewReader(`{"metadata":{}}`)
		}
		req = httptest.NewRequest(tc.method, "https://daily-cloudcode-pa.googleapis.com"+tc.path+tc.query, body)
		req.Host = "daily-cloudcode-pa.googleapis.com"
		for _, h := range tc.header {
			req.Header.Add("Authorization", h)
		}
		rec = httptest.NewRecorder()
		gw.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"upstream":true`) {
			t.Fatalf("expected upstream passthrough for %s %s%s, got %d %s", tc.method, tc.path, tc.query, rec.Code, rec.Body.String())
		}
	}
	if got := upstreamHits.Load() - hitsBefore; int(got) != len(realCases) {
		t.Fatalf("expected %d upstream hits, got %d", len(realCases), got)
	}

	// 7. Non-intercepted Host header must be rejected with 403 when upstreamOverride is unset.
	gwStrict, err := NewGateway(Config{Dir: dir}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodGet, "https://evil.internal/secret", nil)
	req.Host = "evil.internal"
	rec = httptest.NewRecorder()
	gwStrict.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-intercepted host, got %d %s", rec.Code, rec.Body.String())
	}

	// 8. redactError strips access_token query parameter.
	redacted := redactError(&url.Error{Op: "Get", URL: "https://www.googleapis.com/oauth2/v3/tokeninfo?access_token=ya29.secret&foo=bar", Err: errors.New("boom")})
	if strings.Contains(redacted, "ya29.secret") || !strings.Contains(redacted, "REDACTED") {
		t.Fatalf("expected access_token redacted, got %q", redacted)
	}
}
