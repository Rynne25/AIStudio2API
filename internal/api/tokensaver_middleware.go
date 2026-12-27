package api

import (
	"bytes"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/tokensaver"
)

const publicTokenSaverMaxBodyBytes = 16 << 20

// PublicTokenSaver applies TokenSaver compression to public API JSON request bodies.
type PublicTokenSaver interface {
	EnabledForPublicAPI() bool
	ApplyPublicJSON(body []byte, format, model, bypassHeader, userAgent string) ([]byte, bool)
}

func tokenSaverMiddleware(ts PublicTokenSaver, next http.Handler) http.Handler {
	if ts == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ts.EnabledForPublicAPI() || r.Method != http.MethodPost {
			next.ServeHTTP(w, r)
			return
		}
		if strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Token-Saver")), "off") {
			next.ServeHTTP(w, r)
			return
		}
		format, ok := publicTokenSaverFormat(r.URL.Path)
		if !ok || !isJSONContentType(r.Header.Get("Content-Type")) {
			next.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, publicTokenSaverMaxBodyBytes+1))
		_ = r.Body.Close()
		if err != nil || len(body) == 0 || len(body) > publicTokenSaverMaxBodyBytes {
			r.Body = io.NopCloser(bytes.NewReader(body))
			next.ServeHTTP(w, r)
			return
		}
		out, changed := ts.ApplyPublicJSON(body, format, "", r.Header.Get("X-Token-Saver"), r.UserAgent())
		if !changed {
			out = body
		}
		r.Body = io.NopCloser(bytes.NewReader(out))
		r.ContentLength = int64(len(out))
		r.Header.Set("Content-Length", strconv.Itoa(len(out)))
		next.ServeHTTP(w, r)
	})
}

func publicTokenSaverFormat(path string) (string, bool) {
	switch path {
	case "/v1/chat/completions":
		return tokensaver.FormatOpenAI, true
	case "/v1/responses":
		return tokensaver.FormatResponses, true
	case "/v1/messages":
		return tokensaver.FormatAnthropic, true
	}
	if strings.HasPrefix(path, "/v1beta/models/") || strings.HasPrefix(path, "/v1/models/") {
		return tokensaver.FormatGemini, true
	}
	return "", false
}

func isJSONContentType(ct string) bool {
	ct = strings.ToLower(strings.TrimSpace(ct))
	if ct == "" {
		return true
	}
	mediaType, _, _ := strings.Cut(ct, ";")
	mediaType = strings.TrimSpace(mediaType)
	return mediaType == "application/json" || strings.HasSuffix(mediaType, "+json")
}
