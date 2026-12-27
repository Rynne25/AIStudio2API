package tokensaver

import (
	"fmt"
	"strings"
)

const (
	agEpochThresholdTokens = 40000
	foldMinChars           = 2000
	foldMinSavingBytes     = 400
	foldMaxLinesThreshold  = 26
	foldHeadLines          = 14
	foldTailLines          = 8
	foldLineMaxRunes       = 280
	foldHeadChars          = 900
	foldTailChars          = 400
)

type mediaPartRef struct {
	turnIdx  int
	partIdx  int
	parts    []any
	rawBytes int64
	mime     string
}

func applyCompact(contents []any, cfg Config, agCompact bool, estTokensBefore int) (CompactStats, bool) {
	var stats CompactStats
	if len(contents) == 0 {
		return stats, false
	}

	// Step A: Media prune.
	mediaRefs, totalMediaBytes := collectMediaRefs(contents)
	forceMedia := agCompact
	limitBytes := cfg.MediaInlineLimitBytes
	if forceMedia || totalMediaBytes > limitBytes {
		targetBytes := cfg.MediaTargetBytes
		if forceMedia && targetBytes > limitBytes {
			targetBytes = limitBytes
		}
		keepRecent := max(1, cfg.KeepRecentMediaTurns)
		cutoff := max(0, len(contents)-keepRecent)
		pruneMedia := func(maxTurnExclusive int, stopAt int64) {
			for i := range mediaRefs {
				m := &mediaRefs[i]
				if totalMediaBytes <= stopAt || m.turnIdx >= maxTurnExclusive {
					continue
				}
				if m.rawBytes <= 0 {
					continue
				}
				origBytes := jsonLen(m.parts[m.partIdx])
				replacement := map[string]any{
					"text": fmt.Sprintf("[aistudio2api-media-compact: %s (%s) pruned from earlier turn]", m.mime, humanBytes(m.rawBytes)),
				}
				newBytes := jsonLen(replacement)
				m.parts[m.partIdx] = replacement
				totalMediaBytes -= m.rawBytes
				m.rawBytes = 0
				if origBytes > newBytes {
					stats.BytesSaved += origBytes - newBytes
				}
				stats.PrunedMedia++
				stats.Hits++
			}
		}
		pruneMedia(cutoff, targetBytes)
		// Under extreme pressure, prune up to the second-to-last turn, never the final turn.
		if totalMediaBytes > limitBytes && len(contents) > 1 {
			pruneMedia(len(contents)-1, limitBytes)
		}
	}

	epochThreshold := cfg.EpochThresholdTokens
	if agCompact {
		epochThreshold = agEpochThresholdTokens
	}
	epochActive := cfg.CompactStrategy == StrategyAgg || estTokensBefore >= epochThreshold
	if !epochActive {
		stats.TokensSaved = estTokens(stats.BytesSaved)
		return stats, stats.PrunedMedia > 0
	}

	// Step B: Thought prune (never drop parts holding functionCall or thoughtSignature).
	thoughtCutoff := max(0, len(contents)-cfg.KeepThoughtTurns)
	for turnIdx := 0; turnIdx < thoughtCutoff; turnIdx++ {
		turn, ok := contents[turnIdx].(map[string]any)
		if !ok || turn == nil {
			continue
		}
		parts, ok := turn["parts"].([]any)
		if !ok || len(parts) == 0 {
			continue
		}
		kept := make([]any, 0, len(parts))
		dropped := 0
		for _, rawPart := range parts {
			part, ok := rawPart.(map[string]any)
			if ok && shouldDropThought(part) {
				stats.BytesSaved += jsonLen(part)
				stats.ThoughtPruned++
				stats.Hits++
				dropped++
				continue
			}
			kept = append(kept, rawPart)
		}
		if dropped > 0 {
			if len(kept) == 0 {
				kept = []any{map[string]any{"text": ""}}
			}
			turn["parts"] = kept
		}
	}

	// Step C: Epoch fold old large tool outputs.
	if len(contents) > cfg.KeepRecentTurns {
		rawCutoff := max(0, len(contents)-cfg.KeepRecentTurns)
		cutoff := rawCutoff
		if !agCompact && cfg.CompactStrategy != StrategyAgg && rawCutoff >= 10 {
			// Quantize fold cutoff to multiples of 10 turns so prompt-cache prefix stays stable.
			cutoff = 10 * (rawCutoff / 10)
		}
		refs := collectToolTextRefs(contents)
		for _, ref := range refs {
			if ref.turnIdx >= cutoff {
				continue
			}
			orig := ref.get()
			_, strippedBody, _ := stripAntigravityToolEnvelope(orig)
			if len(orig) < foldMinChars || hasMarkerPrefix(orig) || hasMarkerPrefix(strippedBody) {
				continue
			}
			replacement, saved := foldToolOutput(orig)
			if saved < foldMinSavingBytes {
				continue
			}
			ref.set(replacement)
			stats.BytesSaved += saved
			stats.FoldedTurns++
			stats.Hits++
		}
	}

	stats.TokensSaved = estTokens(stats.BytesSaved)
	mutated := stats.PrunedMedia > 0 || stats.ThoughtPruned > 0 || stats.FoldedTurns > 0
	return stats, mutated
}

func collectMediaRefs(contents []any) ([]mediaPartRef, int64) {
	var refs []mediaPartRef
	var total int64
	for turnIdx, rawTurn := range contents {
		turn, ok := rawTurn.(map[string]any)
		if !ok || turn == nil {
			continue
		}
		parts, ok := turn["parts"].([]any)
		if !ok {
			continue
		}
		for partIdx, rawPart := range parts {
			part, ok := rawPart.(map[string]any)
			if !ok || part == nil {
				continue
			}
			inline, ok := part["inlineData"].(map[string]any)
			if !ok || inline == nil {
				inline, ok = part["inline_data"].(map[string]any)
			}
			if !ok || inline == nil {
				continue
			}
			b64, ok := inline["data"].(string)
			if !ok || b64 == "" {
				continue
			}
			mime, _ := inline["mimeType"].(string)
			if mime == "" {
				mime, _ = inline["mime_type"].(string)
			}
			if mime == "" {
				mime = "application/octet-stream"
			}
			rawBytes := estimateBase64Bytes(b64)
			refs = append(refs, mediaPartRef{
				turnIdx:  turnIdx,
				partIdx:  partIdx,
				parts:    parts,
				rawBytes: rawBytes,
				mime:     mime,
			})
			total += rawBytes
		}
	}
	return refs, total
}

func estimateBase64Bytes(b64 string) int64 {
	s := strings.TrimSpace(b64)
	n := len(s)
	if n == 0 {
		return 0
	}
	var pad int64
	if strings.HasSuffix(s, "==") {
		pad = 2
	} else if strings.HasSuffix(s, "=") {
		pad = 1
	}
	est := (3*int64(n))/4 - pad
	if est < 0 {
		return 0
	}
	return est
}

func humanBytes(n int64) string {
	const (
		kb = 1024
		mb = 1024 * kb
	)
	switch {
	case n >= mb:
		return fmt.Sprintf("%.1fMB", float64(n)/float64(mb))
	case n >= kb:
		return fmt.Sprintf("%.1fKB", float64(n)/float64(kb))
	default:
		return fmt.Sprintf("%dB", n)
	}
}

func shouldDropThought(part map[string]any) bool {
	if part["thought"] != true {
		return false
	}
	if part["functionCall"] != nil {
		return false
	}
	// Hardening: Gemini thinking signatures are required for subsequent tool-call turns.
	if sig, _ := part["thoughtSignature"].(string); sig != "" {
		return false
	}
	if sig, _ := part["thought_signature"].(string); sig != "" {
		return false
	}
	return true
}

func foldToolOutput(orig string) (string, int) {
	prefix, body := splitWrapperPrefix(orig)
	norm := body
	if strings.IndexByte(body, '\r') >= 0 {
		norm = strings.ReplaceAll(body, "\r\n", "\n")
	}
	lines := strings.Split(norm, "\n")
	var foldedBody string
	if len(lines) > foldMaxLinesThreshold {
		var sb strings.Builder
		for i := 0; i < foldHeadLines; i++ {
			sb.WriteString(truncateRunes(lines[i], foldLineMaxRunes, "…"))
			sb.WriteByte('\n')
		}
		fmt.Fprintf(&sb, "... [%d lines folded] ...", len(lines)-foldHeadLines-foldTailLines)
		for i := len(lines) - foldTailLines; i < len(lines); i++ {
			sb.WriteByte('\n')
			sb.WriteString(truncateRunes(lines[i], foldLineMaxRunes, "…"))
		}
		foldedBody = sb.String()
	} else {
		if len(norm) <= foldHeadChars+foldTailChars {
			return orig, 0
		}
		foldedBody = fmt.Sprintf(
			"%s\n... [%d chars folded] ...\n%s",
			headUTF8(norm, foldHeadChars),
			len(norm)-foldHeadChars-foldTailChars,
			tailUTF8(norm, foldTailChars),
		)
	}
	if len(orig)-len(foldedBody)-90 < foldMinSavingBytes {
		return orig, 0
	}
	digest := sha8(norm)
	origTok := max(1, estTokens(len(orig)))
	approxHeaderLen := 96
	savedEst := max(0, len(orig)-(len(prefix)+len(foldedBody)+approxHeaderLen))
	header := fmt.Sprintf(
		"[aistudio2api-epoch-compact: tool output folded (%d lines, sha256:%s, ~%d tokens saved, orig ~%d tok)]",
		len(lines), digest, estTokens(savedEst), origTok,
	)
	replacement := prefix + header + "\n" + foldedBody
	saved := len(orig) - len(replacement)
	if saved < foldMinSavingBytes {
		return orig, 0
	}
	// Recompute header once with exact saved tokens if digit count changes cleanly.
	exactHeader := fmt.Sprintf(
		"[aistudio2api-epoch-compact: tool output folded (%d lines, sha256:%s, ~%d tokens saved, orig ~%d tok)]",
		len(lines), digest, estTokens(saved), origTok,
	)
	exact := prefix + exactHeader + "\n" + foldedBody
	if s := len(orig) - len(exact); s >= foldMinSavingBytes {
		return exact, s
	}
	return replacement, saved
}
