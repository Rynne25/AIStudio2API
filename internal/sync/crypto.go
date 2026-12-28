package sync

import (
	"bytes"
	"compress/gzip"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"golang.org/x/crypto/scrypt"
)

const (
	topicSalt  = "9r-universal-topic-v2"
	cipherSalt = "9r-universal-cipher-v2"

	scryptN = 16384
	scryptR = 8
	scryptP = 1
	keyLen  = 32

	gcmNonceSize       = 12
	gcmTagSize         = 16
	wireVersionV2      = 2
	maxWireAge         = 24 * time.Hour
	maxWireFutureSkew  = 5 * time.Minute
	maxDecompressedLen = 8 << 20 // 8 MiB zip-bomb guard
)

type keyCache struct {
	mu         sync.RWMutex
	passphrase string
	topic      string
	key        []byte
}

var derivedKeyCache keyCache

type encryptedWireV2 struct {
	IV   string `json:"iv"`
	Tag  string `json:"tag"`
	Data string `json:"data"`
	V    int    `json:"v"`
	TS   int64  `json:"ts"`
}

// DeriveTopicAndKey computes the 9Router-compatible ntfy topic and AES-256 key.
// Both values match crypto.createHash('sha256') and crypto.scryptSync defaults in Node.js.
func DeriveTopicAndKey(passphrase string) (topic string, key []byte, err error) {
	if len(passphrase) < MinPassphraseLength {
		return "", nil, fmt.Errorf("passphrase must be at least %d characters", MinPassphraseLength)
	}

	derivedKeyCache.mu.RLock()
	if derivedKeyCache.passphrase == passphrase && len(derivedKeyCache.key) == keyLen {
		cachedTopic := derivedKeyCache.topic
		cachedKey := append([]byte(nil), derivedKeyCache.key...)
		derivedKeyCache.mu.RUnlock()
		return cachedTopic, cachedKey, nil
	}
	derivedKeyCache.mu.RUnlock()

	sum := sha256.Sum256([]byte(passphrase + ":" + topicSalt))
	topic = "r9_" + hex.EncodeToString(sum[:])[:24]

	derived, err := scrypt.Key([]byte(passphrase), []byte(cipherSalt), scryptN, scryptR, scryptP, keyLen)
	if err != nil {
		return "", nil, fmt.Errorf("derive sync cipher key: %w", err)
	}

	derivedKeyCache.mu.Lock()
	derivedKeyCache.passphrase = passphrase
	derivedKeyCache.topic = topic
	derivedKeyCache.key = append([]byte(nil), derived...)
	derivedKeyCache.mu.Unlock()

	return topic, derived, nil
}

// EncryptPayload encodes and encrypts any JSON-serializable object in 9Router v2 wire format.
func EncryptPayload(payload any, key []byte) (string, error) {
	if len(key) != keyLen {
		return "", errors.New("invalid AES-256 key length")
	}
	plaintext, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshal payload: %w", err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", fmt.Errorf("create aes cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("create gcm: %w", err)
	}

	iv := make([]byte, gcmNonceSize)
	if _, err := rand.Read(iv); err != nil {
		return "", fmt.Errorf("generate nonce: %w", err)
	}
	ts := time.Now().UnixMilli()
	aad := formatWireAAD(wireVersionV2, ts)
	sealed := gcm.Seal(nil, iv, plaintext, aad)
	if len(sealed) < gcmTagSize {
		return "", errors.New("unexpected gcm sealed output")
	}
	split := len(sealed) - gcmTagSize
	ciphertext := sealed[:split]
	tag := sealed[split:]

	wire := encryptedWireV2{
		IV:   base64.StdEncoding.EncodeToString(iv),
		Tag:  base64.StdEncoding.EncodeToString(tag),
		Data: base64.StdEncoding.EncodeToString(ciphertext),
		V:    wireVersionV2,
		TS:   ts,
	}
	out, err := json.Marshal(wire)
	if err != nil {
		return "", fmt.Errorf("marshal encrypted wire: %w", err)
	}
	return string(out), nil
}

// DecryptPayload decrypts a 9Router v2 wire string into out.
func DecryptPayload(raw string, key []byte, out any) error {
	if len(key) != keyLen {
		return errors.New("invalid AES-256 key length")
	}
	var wire encryptedWireV2
	if err := json.Unmarshal([]byte(raw), &wire); err != nil {
		return fmt.Errorf("unmarshal wire: %w", err)
	}
	if err := validateWireMetadata(wire.V, wire.TS, time.Now()); err != nil {
		return err
	}
	if wire.IV == "" || wire.Tag == "" || wire.Data == "" {
		return errors.New("incomplete encrypted envelope")
	}
	iv, err := base64.StdEncoding.DecodeString(wire.IV)
	if err != nil || len(iv) != gcmNonceSize {
		return errors.New("invalid encrypted iv")
	}
	tag, err := base64.StdEncoding.DecodeString(wire.Tag)
	if err != nil || len(tag) != gcmTagSize {
		return errors.New("invalid encrypted auth tag")
	}
	data, err := base64.StdEncoding.DecodeString(wire.Data)
	if err != nil {
		return errors.New("invalid encrypted data")
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return fmt.Errorf("create aes cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return fmt.Errorf("create gcm: %w", err)
	}

	combined := make([]byte, len(data)+len(tag))
	copy(combined, data)
	copy(combined[len(data):], tag)

	aad := formatWireAAD(wire.V, wire.TS)
	plaintext, err := gcm.Open(nil, iv, combined, aad)
	if err != nil {
		return fmt.Errorf("decrypt payload: %w", err)
	}
	if err := json.Unmarshal(plaintext, out); err != nil {
		return fmt.Errorf("unmarshal plaintext: %w", err)
	}
	return nil
}

func formatWireAAD(version int, ts int64) []byte {
	return []byte(fmt.Sprintf("v=%d;ts=%d", version, ts))
}

func validateWireMetadata(version int, ts int64, now time.Time) error {
	if version != wireVersionV2 {
		return fmt.Errorf("unsupported encrypted wire version: %d", version)
	}
	if ts <= 0 {
		return errors.New("missing encrypted envelope timestamp")
	}
	msgTime := time.UnixMilli(ts)
	if now.Sub(msgTime) > maxWireAge {
		return errors.New("stale encrypted envelope timestamp")
	}
	if msgTime.Sub(now) > maxWireFutureSkew {
		return errors.New("future encrypted envelope timestamp")
	}
	return nil
}

// CompressCookiesGzip serializes cookies as gzip-compressed base64 JSON matching 9Router.
func CompressCookiesGzip(cookies []aistudio.StateCookie) (string, error) {
	if len(cookies) == 0 {
		return "", errors.New("no cookies to compress")
	}
	raw, err := json.Marshal(cookies)
	if err != nil {
		return "", fmt.Errorf("marshal cookies: %w", err)
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(raw); err != nil {
		_ = gz.Close()
		return "", fmt.Errorf("gzip cookies: %w", err)
	}
	if err := gz.Close(); err != nil {
		return "", fmt.Errorf("close gzip cookies: %w", err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes()), nil
}

// DecompressCookiesGzip decodes base64(gzip(cookies JSON)) with bounded memory limits.
func DecompressCookiesGzip(encoded string) ([]aistudio.StateCookie, error) {
	compressed, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("decode cookies base64: %w", err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, fmt.Errorf("open gzip reader: %w", err)
	}
	defer gz.Close()

	limited := io.LimitReader(gz, maxDecompressedLen+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("read gzip cookies: %w", err)
	}
	if len(raw) > maxDecompressedLen {
		return nil, errors.New("decompressed cookies exceed size limit")
	}

	var cookies []aistudio.StateCookie
	if err := json.Unmarshal(raw, &cookies); err != nil {
		return nil, fmt.Errorf("unmarshal cookies JSON: %w", err)
	}
	if len(cookies) == 0 {
		return nil, errors.New("decompressed cookie list is empty")
	}
	return cookies, nil
}

// SanitizeAuthExtensionForSync returns a portable copy of Chrome OAuth renewal metadata.
// Only unbound tokens (empty WrappedBindingKey) are exported because TPM/NCrypt-bound
// refresh tokens cannot pass DBSC challenge verification on another machine.
func SanitizeAuthExtensionForSync(ext *aistudio.AuthExtension) *aistudio.AuthExtension {
	if ext == nil || ext.OAuth == nil || strings.TrimSpace(ext.OAuth.RefreshToken) == "" {
		return nil
	}
	if len(ext.OAuth.WrappedBindingKey) > 0 {
		return nil
	}
	return &aistudio.AuthExtension{
		Source: ext.Source,
		OAuth: &aistudio.ChromeOAuthMaterial{
			GaiaID:       ext.OAuth.GaiaID,
			RefreshToken: ext.OAuth.RefreshToken,
		},
		DeviceBound: false,
	}
}

// CompressAuthExtensionGzip serializes a sanitized AuthExtension as base64(gzip(json)).
func CompressAuthExtensionGzip(ext *aistudio.AuthExtension) (string, error) {
	sanitized := SanitizeAuthExtensionForSync(ext)
	if sanitized == nil {
		return "", nil
	}
	raw, err := json.Marshal(sanitized)
	if err != nil {
		return "", fmt.Errorf("marshal auth extension: %w", err)
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(raw); err != nil {
		_ = gz.Close()
		return "", fmt.Errorf("gzip auth extension: %w", err)
	}
	if err := gz.Close(); err != nil {
		return "", fmt.Errorf("close gzip auth extension: %w", err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes()), nil
}

// DecompressAuthExtensionGzip decodes base64(gzip(AuthExtension JSON)) with bounded memory limits
// and strips any non-portable hardware-bound fields.
func DecompressAuthExtensionGzip(encoded string) (*aistudio.AuthExtension, error) {
	encoded = strings.TrimSpace(encoded)
	if encoded == "" {
		return nil, nil
	}
	compressed, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("decode auth extension base64: %w", err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, fmt.Errorf("open auth extension gzip reader: %w", err)
	}
	defer gz.Close()

	limited := io.LimitReader(gz, maxDecompressedLen+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("read gzip auth extension: %w", err)
	}
	if len(raw) > maxDecompressedLen {
		return nil, errors.New("decompressed auth extension exceeds size limit")
	}

	var ext aistudio.AuthExtension
	if err := json.Unmarshal(raw, &ext); err != nil {
		return nil, fmt.Errorf("unmarshal auth extension JSON: %w", err)
	}
	return SanitizeAuthExtensionForSync(&ext), nil
}
