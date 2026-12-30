package mitm

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	rootCACertFile = "rootCA.crt"
	rootCAKeyFile  = "rootCA.key"
	rootCAMinLife  = 30 * 24 * time.Hour
	rootCALife     = 10 * 365 * 24 * time.Hour
	leafCertLife   = 365 * 24 * time.Hour
	leafMinLife    = 24 * time.Hour
)

// CertStore manages the MITM Root CA and dynamically generated per-SNI leaf certificates.
type CertStore struct {
	dir        string
	mu         sync.RWMutex
	genMu      sync.Mutex
	caCert     *x509.Certificate
	caKey      *rsa.PrivateKey
	leafCache  sync.Map
	now        func() time.Time
	caCertPath string
	caKeyPath  string
}

// NewCertStore loads or generates the Root CA inside dir.
func NewCertStore(dir string) (*CertStore, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, fmt.Errorf("mitm: cert directory is empty")
	}
	cs := &CertStore{
		dir:        dir,
		now:        time.Now,
		caCertPath: filepath.Join(dir, rootCACertFile),
		caKeyPath:  filepath.Join(dir, rootCAKeyFile),
	}
	if err := cs.EnsureCACert(); err != nil {
		return nil, err
	}
	return cs, nil
}

// CACertPath returns the absolute or configured path to rootCA.crt.
func (cs *CertStore) CACertPath() string {
	return cs.caCertPath
}

// CACert returns the active Root CA certificate.
func (cs *CertStore) CACert() *x509.Certificate {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	return cs.caCert
}

// InstallCATrustHint returns a user-facing command to trust the Root CA in Windows.
func (cs *CertStore) InstallCATrustHint() string {
	return fmt.Sprintf(`certutil -addstore -f Root "%s"`, cs.caCertPath)
}

// TrustRootCAWindows installs certPath into the Windows Root certificate store.
// It must only be invoked explicitly from a UI or CLI action.
func TrustRootCAWindows(certPath string) error {
	if runtime.GOOS != "windows" {
		return fmt.Errorf("mitm: TrustRootCAWindows is only supported on windows")
	}
	if strings.TrimSpace(certPath) == "" {
		return fmt.Errorf("mitm: certificate path is empty")
	}
	cmd := exec.Command("certutil", "-addstore", "-f", "Root", certPath)
	hideCmdWindow(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mitm: certutil failed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// EnsureCACert loads an existing valid Root CA or creates a fresh RSA 2048 CA (10y validity).
func (cs *CertStore) EnsureCACert() error {
	cs.mu.Lock()
	defer cs.mu.Unlock()

	if cert, key, err := loadCA(cs.caCertPath, cs.caKeyPath, cs.now()); err == nil {
		cs.caCert = cert
		cs.caKey = key
		return nil
	}

	if err := os.MkdirAll(cs.dir, 0o755); err != nil {
		return fmt.Errorf("mitm: create cert dir %s: %w", cs.dir, err)
	}
	cert, key, certPEM, keyPEM, err := generateRootCA(cs.now())
	if err != nil {
		return err
	}
	if err := writeFileAtomic(cs.caKeyPath, keyPEM, 0o600); err != nil {
		return fmt.Errorf("mitm: write %s: %w", cs.caKeyPath, err)
	}
	if err := writeFileAtomic(cs.caCertPath, certPEM, 0o644); err != nil {
		return fmt.Errorf("mitm: write %s: %w", cs.caCertPath, err)
	}
	cs.caCert = cert
	cs.caKey = key
	cs.leafCache.Range(func(k, _ any) bool {
		cs.leafCache.Delete(k)
		return true
	})
	return nil
}

// GetCertificate satisfies tls.Config.GetCertificate with cached per-SNI leaf certificates.
func (cs *CertStore) GetCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	host := ""
	if hello != nil {
		host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(hello.ServerName), "."))
	}
	if host == "" {
		host = InterceptedHosts[0]
	}

	now := cs.now()
	if cached, ok := cs.leafCache.Load(host); ok {
		tc := cached.(*tls.Certificate)
		if tc.Leaf != nil && tc.Leaf.NotAfter.Sub(now) > leafMinLife {
			return tc, nil
		}
	}

	cs.genMu.Lock()
	defer cs.genMu.Unlock()

	if cached, ok := cs.leafCache.Load(host); ok {
		tc := cached.(*tls.Certificate)
		if tc.Leaf != nil && tc.Leaf.NotAfter.Sub(now) > leafMinLife {
			return tc, nil
		}
	}

	cs.mu.RLock()
	caCert, caKey := cs.caCert, cs.caKey
	cs.mu.RUnlock()
	if caCert == nil || caKey == nil {
		return nil, fmt.Errorf("mitm: root CA not initialized")
	}

	tc, err := generateLeafCert(host, caCert, caKey, now)
	if err != nil {
		return nil, err
	}
	cs.leafCache.Store(host, tc)
	return tc, nil
}

func loadCA(certPath, keyPath string, now time.Time) (*x509.Certificate, *rsa.PrivateKey, error) {
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		return nil, nil, err
	}
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, nil, err
	}
	certBlock, _ := pem.Decode(certPEM)
	if certBlock == nil {
		return nil, nil, fmt.Errorf("invalid CA cert PEM")
	}
	cert, err := x509.ParseCertificate(certBlock.Bytes)
	if err != nil {
		return nil, nil, err
	}
	if cert.NotAfter.Sub(now) < rootCAMinLife || !cert.IsCA {
		return nil, nil, fmt.Errorf("CA cert expired or expiring soon")
	}
	key, err := parseRSAPrivateKeyPEM(keyPEM)
	if err != nil {
		return nil, nil, err
	}
	certPub, ok := cert.PublicKey.(*rsa.PublicKey)
	if !ok || certPub.N.Cmp(key.PublicKey.N) != 0 || certPub.E != key.PublicKey.E {
		return nil, nil, fmt.Errorf("CA key does not match certificate")
	}
	return cert, key, nil
}

// parseRSAPrivateKeyPEM accepts both PKCS#1 (openssl/node-forge) and PKCS#8 PEM keys.
func parseRSAPrivateKeyPEM(data []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, fmt.Errorf("invalid private key PEM")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse private key: %w", err)
	}
	rsaKey, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("CA key is not RSA")
	}
	return rsaKey, nil
}

func generateRootCA(now time.Time) (*x509.Certificate, *rsa.PrivateKey, []byte, []byte, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("mitm: generate CA key: %w", err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	ski := sha1.Sum(pubDER)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject: pkix.Name{
			CommonName:   "AIStudio2API MITM Root CA",
			Organization: []string{"AIStudio2API"},
			Country:      []string{"US"},
		},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(rootCALife),
		BasicConstraintsValid: true,
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		SubjectKeyId:          ski[:],
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("mitm: create CA cert: %w", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	return cert, key, certPEM, keyPEM, nil
}

func generateLeafCert(host string, caCert *x509.Certificate, caKey *rsa.PrivateKey, now time.Time) (*tls.Certificate, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, fmt.Errorf("mitm: generate leaf key: %w", err)
	}
	maxSerial := new(big.Int).Lsh(big.NewInt(1), 127)
	serial, err := rand.Int(rand.Reader, maxSerial)
	if err != nil {
		return nil, fmt.Errorf("mitm: generate leaf serial: %w", err)
	}
	if serial.Sign() <= 0 {
		serial.SetInt64(1)
	}

	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName: host,
		},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(leafCertLife),
		BasicConstraintsValid: true,
		IsCA:                  false,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	if ip := net.ParseIP(host); ip != nil {
		tmpl.IPAddresses = []net.IP{ip}
	} else {
		tmpl.DNSNames = []string{host, "*." + host}
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
	if err != nil {
		return nil, fmt.Errorf("mitm: sign leaf cert for %s: %w", host, err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  key,
		Leaf:        leaf,
	}, nil
}
