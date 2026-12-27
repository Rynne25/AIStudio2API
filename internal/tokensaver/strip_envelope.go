package tokensaver

import "regexp"

// antigravityEnvelopeRe matches Antigravity IDE's leading two-line timestamp header.
var antigravityEnvelopeRe = regexp.MustCompile(
	`^[ \t]*Created At:[ \t]*\S[^\r\n]*\r?\n[ \t]*Completed At:[ \t]*\S[^\r\n]*(?:(?:\r?\n)+|$)`,
)

// stripAntigravityToolEnvelope separates a leading Created At / Completed At
// header from the tool output body so filters, parsers, and dedup hashes see
// the underlying payload while preserving the original prefix.
func stripAntigravityToolEnvelope(text string) (prefix, body string, stripped bool) {
	if text == "" {
		return "", "", false
	}
	loc := antigravityEnvelopeRe.FindStringIndex(text)
	if loc == nil {
		return "", text, false
	}
	return text[:loc[1]], text[loc[1]:], true
}
