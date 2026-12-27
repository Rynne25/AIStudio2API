package mitm

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
)

const (
	// DefaultAntigravityIDEVersion is the default impersonated Antigravity IDE version.
	DefaultAntigravityIDEVersion = "2.40.1"
	antigravityUAHubPrefix       = "antigravity/hub/"
	antigravityUABarePrefix      = "antigravity/"
)

// RewriteAntigravityUserAgent replaces the version token in Antigravity Hub or bare User-Agents
// while preserving any trailing platform suffix (e.g. " darwin/arm64").
func RewriteAntigravityUserAgent(userAgent, version string) string {
	if userAgent == "" || version == "" {
		return userAgent
	}
	if strings.HasPrefix(userAgent, antigravityUAHubPrefix) {
		return antigravityUAHubPrefix + version + trailingUASuffix(userAgent, antigravityUAHubPrefix)
	}
	if strings.HasPrefix(userAgent, antigravityUABarePrefix) {
		return antigravityUABarePrefix + version + trailingUASuffix(userAgent, antigravityUABarePrefix)
	}
	return userAgent
}

func trailingUASuffix(userAgent, prefix string) string {
	rest := userAgent[len(prefix):]
	idx := strings.IndexByte(rest, ' ')
	if idx < 0 {
		return ""
	}
	return rest[idx:]
}

// ApplyAntigravityIDEVersionOverride rewrites User-Agent and metadata.ideVersion for passthrough
// generation requests when enabled. Catalog and non-generation endpoints are left untouched.
func ApplyAntigravityIDEVersionOverride(body []byte, headers http.Header, requestPath string, enabled bool, version string) ([]byte, bool) {
	if !enabled || !isGenerationEndpoint(requestPath) {
		return body, false
	}
	if strings.TrimSpace(version) == "" {
		version = DefaultAntigravityIDEVersion
	}

	applied := rewriteHeadersUserAgent(headers, version)
	if len(bytes.TrimSpace(body)) == 0 {
		return body, applied
	}

	outer, err := scanTopLevelJSONObject(body)
	if err != nil || outer == nil {
		return body, applied
	}
	rawMeta, ok := outer["metadata"]
	if !ok {
		return body, applied
	}
	var meta map[string]any
	if json.Unmarshal(rawMeta, &meta) != nil || !shouldOverrideMetadata(meta) {
		return body, applied
	}
	if cur, _ := meta["ideVersion"].(string); cur == version {
		return body, applied
	}
	meta["ideVersion"] = version
	encodedMeta, err := json.Marshal(meta)
	if err != nil {
		return body, applied
	}
	outer["metadata"] = encodedMeta
	assembled, err := assembleRawJSONObject(outer)
	if err != nil {
		return body, applied
	}
	return assembled, true
}

func isGenerationEndpoint(requestPath string) bool {
	return strings.Contains(requestPath, ":generateContent") ||
		strings.Contains(requestPath, ":streamGenerateContent")
}

func rewriteHeadersUserAgent(headers http.Header, version string) bool {
	if headers == nil {
		return false
	}
	ua := headers.Get("User-Agent")
	if ua == "" {
		return false
	}
	next := RewriteAntigravityUserAgent(ua, version)
	if next == ua {
		return false
	}
	headers.Set("User-Agent", next)
	return true
}

func shouldOverrideMetadata(meta map[string]any) bool {
	if meta == nil {
		return false
	}
	if name, _ := meta["ideName"].(string); strings.EqualFold(name, "antigravity") {
		return true
	}
	if kind, _ := meta["ideType"].(string); strings.EqualFold(kind, "ANTIGRAVITY") {
		return true
	}
	_, hasVersion := meta["ideVersion"]
	return hasVersion
}
