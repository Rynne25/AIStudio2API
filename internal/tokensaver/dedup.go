package tokensaver

import (
	"fmt"
	"math/bits"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	dedupMinChars       = 600
	dedupMinSavingBytes = 200
	simhashMinChars     = 900
	simhashMaxHamming   = 3
	fileDedupMaxHamming = 6
	fnvOffset64         = uint64(0xcbf29ce484222325)
	fnvPrime64          = uint64(1099511628211)
)

var (
	fileReadToolRe  = regexp.MustCompile(`(?i)^(?:read_file|view_file|read_slices|view_file_outline|view_code_item|read|cat|file_read|open_file|get_file_contents|read_resource)$`)
	fileWriteToolRe = regexp.MustCompile(`(?i)^(?:write_file|write_to_file|edit_file|edit|replace_file_content|multi_replace_file_content|apply_patch|patch|create_file|str_replace_editor|str_replace|insert_file|update_file|append_file|delete_file|remove_file)$`)
	filePathKeys    = []string{"AbsolutePath", "path", "Path", "file_path", "filePath", "target_file", "TargetFile", "filename", "Uri"}
	startLineKeys   = []string{"StartLine", "start_line", "startLine", "offset"}
	endLineKeys     = []string{"EndLine", "end_line", "endLine"}
	limitKeys       = []string{"limit"}
)

type lineRange struct {
	hasStart bool
	start    int
	hasEnd   bool
	end      int
	rawKey   string
}

func (r lineRange) isFull() bool {
	return !r.hasStart && !r.hasEnd && r.rawKey == ""
}

func (r lineRange) label() string {
	if r.rawKey != "" {
		return r.rawKey
	}
	switch {
	case r.hasStart && r.hasEnd:
		return fmt.Sprintf("L%d-%d", r.start, r.end)
	case r.hasStart:
		return fmt.Sprintf("L%d+", r.start)
	case r.hasEnd:
		return fmt.Sprintf("L1-%d", r.end)
	default:
		return "full"
	}
}

func (r lineRange) key() string {
	return r.label()
}

type fileCallMeta struct {
	path string
	rng  lineRange
}

type dedupItem struct {
	slot     int
	ref      toolTextRef
	orig     string
	prefix   string
	norm     string
	hash     string
	lines    int
	file     *fileCallMeta
	simhash  uint64
	hasSim   bool
	replaced bool
}

func applyDedup(contents []any, mode string, fileDedupEnabled, epochActive bool) (DedupStats, bool) {
	return applyDedupRefs(contents, collectToolTextRefs(contents), mode, fileDedupEnabled, epochActive)
}

func applyDedupRefs(contents []any, refs []toolTextRef, mode string, fileDedupEnabled, epochActive bool) (DedupStats, bool) {
	if mode != DedupRecency {
		mode = DedupCacheSafe
	}
	stats := DedupStats{Mode: mode}
	if len(refs) == 0 {
		return stats, false
	}

	var fileByID map[string]fileCallMeta
	var fileByName map[string][]fileCallMeta
	writes := collectFileWriteCalls(contents)
	if fileDedupEnabled || len(writes) > 0 {
		fileByID, fileByName = collectFileReadCalls(contents)
	}

	items := make([]*dedupItem, 0, len(refs))
	for i, ref := range refs {
		orig := ref.get()
		if len(orig) < dedupMinChars || hasDedupMarker(orig) {
			continue
		}
		prefix, body, _ := stripAntigravityToolEnvelope(orig)
		if hasDedupMarker(body) {
			continue
		}
		norm := body
		if strings.IndexByte(norm, '\r') >= 0 {
			norm = strings.ReplaceAll(norm, "\r\n", "\n")
		}
		norm = strings.TrimSpace(norm)
		if len(norm) < dedupMinChars {
			continue
		}
		item := &dedupItem{
			slot:   i + 1,
			ref:    ref,
			orig:   orig,
			prefix: prefix,
			norm:   norm,
			hash:   sha8(norm),
			lines:  countLines(norm),
		}
		if fileDedupEnabled || len(writes) > 0 {
			item.file = matchFileCall(ref, fileByID, fileByName)
		}
		items = append(items, item)
	}
	if len(items) < 2 {
		return stats, false
	}

	// Tier 1: Exact SHA-256 deduplication.
	groups := make(map[string][]*dedupItem)
	order := make([]string, 0)
	for _, it := range items {
		if _, ok := groups[it.hash]; !ok {
			order = append(order, it.hash)
		}
		groups[it.hash] = append(groups[it.hash], it)
	}
	for _, h := range order {
		g := groups[h]
		if len(g) < 2 {
			continue
		}
		anchor := g[0]
		if mode == DedupRecency {
			anchor = g[len(g)-1]
		}
		for _, it := range g {
			if it == anchor || it.replaced {
				continue
			}
			saved := replaceExactDup(it, anchor, mode)
			if saved >= dedupMinSavingBytes {
				stats.BytesSaved += saved
				stats.Hits++
			}
		}
	}

	// Tier 2: File-read correlation deduplication.
	if fileDedupEnabled {
		if mode == DedupRecency || epochActive {
			byPath := make(map[string][]*dedupItem)
			var pathOrder []string
			for _, it := range items {
				if it.replaced || it.file == nil {
					continue
				}
				p := it.file.path
				if _, ok := byPath[p]; !ok {
					pathOrder = append(pathOrder, p)
				}
				byPath[p] = append(byPath[p], it)
			}
			for _, p := range pathOrder {
				g := byPath[p]
				if len(g) < 2 {
					continue
				}
				latest := g[len(g)-1]
				for _, earlier := range g[:len(g)-1] {
					if earlier.replaced || !rangesSuperseded(earlier.file.rng, latest.file.rng) {
						continue
					}
					saved := replaceFileSuperseded(earlier, latest)
					if saved >= dedupMinSavingBytes {
						stats.BytesSaved += saved
						stats.FileDedupHits++
						stats.Hits++
					}
				}
			}
		} else {
			type fileKey struct{ path, rng string }
			byPathRange := make(map[fileKey][]*dedupItem)
			var keyOrder []fileKey
			for _, it := range items {
				if it.replaced || it.file == nil || len(it.norm) < simhashMinChars {
					continue
				}
				k := fileKey{path: it.file.path, rng: it.file.rng.key()}
				if _, ok := byPathRange[k]; !ok {
					keyOrder = append(keyOrder, k)
				}
				byPathRange[k] = append(byPathRange[k], it)
			}
			for _, k := range keyOrder {
				g := byPathRange[k]
				if len(g) < 2 {
					continue
				}
				anchor := g[0]
				ensureSimhash(anchor)
				for _, it := range g[1:] {
					if it.replaced {
						continue
					}
					if hasInterveningWrite(anchor, it, writes) {
						// Invalidate pre-edit anchor so post-edit reads are never replaced by a stale stub.
						anchor = it
						ensureSimhash(anchor)
						continue
					}
					ensureSimhash(it)
					dist := bits.OnesCount64(anchor.simhash ^ it.simhash)
					if dist > fileDedupMaxHamming {
						continue
					}
					saved := replaceFileRepeat(it, anchor, dist)
					if saved >= dedupMinSavingBytes {
						stats.BytesSaved += saved
						stats.FileDedupHits++
						stats.Hits++
					}
				}
			}
		}
	}

	// Tier 3: 64-bit SimHash near-duplicate detection (cache-safe anchor order).
	var anchors []*dedupItem
	for _, it := range items {
		if it.replaced || len(it.norm) < simhashMinChars {
			continue
		}
		ensureSimhash(it)
		bestIdx := -1
		bestDist := simhashMaxHamming + 1
		for i, anchor := range anchors {
			if (anchor.file != nil || it.file != nil) && hasInterveningWrite(anchor, it, writes) {
				continue
			}
			if !simhashLengthCompatible(len(anchor.norm), len(it.norm)) {
				continue
			}
			dist := bits.OnesCount64(anchor.simhash ^ it.simhash)
			if dist <= simhashMaxHamming && dist < bestDist {
				bestDist = dist
				bestIdx = i
			}
		}
		if bestIdx >= 0 {
			saved := replaceSimhashDup(it, anchors[bestIdx], bestDist)
			if saved >= dedupMinSavingBytes {
				stats.BytesSaved += saved
				stats.SimhashHits++
				stats.Hits++
				continue
			}
		}
		anchors = append(anchors, it)
	}

	stats.TokensSaved = estTokens(stats.BytesSaved)
	return stats, stats.Hits > 0
}

func hasDedupMarker(s string) bool {
	trimmed := strings.TrimLeft(s, " \t\r\n")
	return strings.HasPrefix(trimmed, "[9router-") || strings.HasPrefix(trimmed, "[aistudio2api-")
}

type fileWriteEvent struct {
	turnIdx int
	partIdx int
	path    string
}

func collectFileWriteCalls(contents []any) []fileWriteEvent {
	var writes []fileWriteEvent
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
			fc, ok := part["functionCall"].(map[string]any)
			if !ok || fc == nil {
				continue
			}
			name, _ := fc["name"].(string)
			if !fileWriteToolRe.MatchString(name) {
				continue
			}
			var path string
			if args, ok := fc["args"].(map[string]any); ok && args != nil {
				path = extractNormalizedPath(args)
			}
			writes = append(writes, fileWriteEvent{
				turnIdx: turnIdx,
				partIdx: partIdx,
				path:    path,
			})
		}
	}
	return writes
}

func hasInterveningWrite(earlier, later *dedupItem, writes []fileWriteEvent) bool {
	if len(writes) == 0 || earlier == nil || later == nil {
		return false
	}
	for _, w := range writes {
		afterEarlier := w.turnIdx > earlier.ref.turnIdx || (w.turnIdx == earlier.ref.turnIdx && w.partIdx > earlier.ref.partIdx)
		beforeLater := w.turnIdx < later.ref.turnIdx || (w.turnIdx == later.ref.turnIdx && w.partIdx < later.ref.partIdx)
		if !afterEarlier || !beforeLater {
			continue
		}
		if w.path == "" {
			return true
		}
		if earlier.file != nil && strings.EqualFold(w.path, earlier.file.path) {
			return true
		}
		if later.file != nil && strings.EqualFold(w.path, later.file.path) {
			return true
		}
	}
	return false
}

func collectFileReadCalls(contents []any) (map[string]fileCallMeta, map[string][]fileCallMeta) {
	byID := make(map[string]fileCallMeta)
	byName := make(map[string][]fileCallMeta)
	for _, rawTurn := range contents {
		turn, ok := rawTurn.(map[string]any)
		if !ok || turn == nil {
			continue
		}
		parts, ok := turn["parts"].([]any)
		if !ok {
			continue
		}
		for _, rawPart := range parts {
			part, ok := rawPart.(map[string]any)
			if !ok || part == nil {
				continue
			}
			fc, ok := part["functionCall"].(map[string]any)
			if !ok || fc == nil {
				continue
			}
			name, _ := fc["name"].(string)
			if !fileReadToolRe.MatchString(name) {
				continue
			}
			args, ok := fc["args"].(map[string]any)
			if !ok || args == nil {
				continue
			}
			path := extractNormalizedPath(args)
			if path == "" {
				continue
			}
			meta := fileCallMeta{
				path: path,
				rng:  extractLineRange(args),
			}
			if id, _ := fc["id"].(string); id != "" {
				byID[id] = meta
			} else {
				key := strings.ToLower(name)
				byName[key] = append(byName[key], meta)
			}
		}
	}
	return byID, byName
}

func matchFileCall(ref toolTextRef, byID map[string]fileCallMeta, byName map[string][]fileCallMeta) *fileCallMeta {
	if ref.callID != "" {
		if meta, ok := byID[ref.callID]; ok {
			copyMeta := meta
			return &copyMeta
		}
	}
	if ref.fnName == "" {
		return nil
	}
	key := strings.ToLower(ref.fnName)
	queue := byName[key]
	if len(queue) == 0 {
		return nil
	}
	meta := queue[0]
	byName[key] = queue[1:]
	return &meta
}

func extractNormalizedPath(args map[string]any) string {
	for _, k := range filePathKeys {
		raw, ok := args[k].(string)
		if !ok || strings.TrimSpace(raw) == "" {
			continue
		}
		p := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
		if len(p) >= 2 && p[1] == ':' && ((p[0] >= 'A' && p[0] <= 'Z') || (p[0] >= 'a' && p[0] <= 'z')) {
			p = strings.ToLower(p[:1]) + p[1:]
		}
		if len(p) > 1 {
			p = strings.TrimRight(p, "/")
		}
		return p
	}
	return ""
}

func extractLineRange(args map[string]any) lineRange {
	var r lineRange
	if vr, ok := args["view_range"].([]any); ok && len(vr) >= 2 {
		if s, ok := asInt(vr[0]); ok {
			r.hasStart = true
			r.start = s
		}
		if e, ok := asInt(vr[1]); ok && e > 0 {
			r.hasEnd = true
			r.end = e
		}
		return r
	}
	if lr, ok := args["lineRanges"]; ok && lr != nil {
		b, err := marshalNoEscape(lr)
		if err == nil && len(b) > 0 {
			r.rawKey = string(b)
			return r
		}
	}
	for _, k := range startLineKeys {
		if s, ok := asInt(args[k]); ok && s > 0 {
			r.hasStart = true
			r.start = s
			break
		}
	}
	for _, k := range endLineKeys {
		if e, ok := asInt(args[k]); ok && e > 0 {
			r.hasEnd = true
			r.end = e
			break
		}
	}
	if !r.hasEnd {
		for _, k := range limitKeys {
			if lim, ok := asInt(args[k]); ok && lim > 0 {
				start := 1
				if r.hasStart {
					start = r.start
				}
				r.hasEnd = true
				r.end = start + lim - 1
				break
			}
		}
	}
	return r
}

func rangesSuperseded(earlier, later lineRange) bool {
	if later.isFull() {
		return true
	}
	if earlier.rawKey != "" || later.rawKey != "" {
		return earlier.rawKey == later.rawKey
	}
	if earlier.isFull() {
		return false
	}
	if earlier.key() == later.key() {
		return true
	}
	if !earlier.hasStart || !earlier.hasEnd || !later.hasStart || !later.hasEnd {
		return false
	}
	if later.start <= earlier.start && later.end >= earlier.end {
		return true
	}
	overlapStart := max(earlier.start, later.start)
	overlapEnd := min(earlier.end, later.end)
	if overlapEnd < overlapStart {
		return false
	}
	earlierLen := earlier.end - earlier.start + 1
	if earlierLen <= 0 {
		return false
	}
	overlapLen := overlapEnd - overlapStart + 1
	return overlapLen*2 >= earlierLen
}

func replaceExactDup(it, anchor *dedupItem, mode string) int {
	savedEst := max(0, len(it.orig)-140)
	var marker string
	if mode == DedupRecency {
		marker = fmt.Sprintf(
			"[aistudio2api-dedup: identical to later tool_result #%d (sha256:%s, %d lines, ~%d tokens saved) — see latest output verbatim]",
			anchor.slot, it.hash, it.lines, estTokens(savedEst),
		)
	} else {
		marker = fmt.Sprintf(
			"[aistudio2api-dedup: identical to earlier tool_result #%d (sha256:%s, %d lines, ~%d tokens saved) — reuse earlier output verbatim]",
			anchor.slot, it.hash, it.lines, estTokens(savedEst),
		)
	}
	replacement := it.prefix + marker
	saved := len(it.orig) - len(replacement)
	if saved < dedupMinSavingBytes {
		return 0
	}
	it.ref.set(replacement)
	it.replaced = true
	return saved
}

func replaceFileSuperseded(earlier, latest *dedupItem) int {
	savedEst := max(0, len(earlier.orig)-160)
	marker := fmt.Sprintf(
		"[aistudio2api-file-dedup: earlier read of %s (%s, %d lines, sha256:%s, ~%d tokens saved) superseded by later tool_result #%d (%s) — see latest version]",
		earlier.file.path, earlier.file.rng.label(), earlier.lines, earlier.hash, estTokens(savedEst), latest.slot, latest.file.rng.label(),
	)
	replacement := earlier.prefix + marker
	saved := len(earlier.orig) - len(replacement)
	if saved < dedupMinSavingBytes {
		return 0
	}
	earlier.ref.set(replacement)
	earlier.replaced = true
	return saved
}

func replaceFileRepeat(it, anchor *dedupItem, dist int) int {
	savedEst := max(0, len(it.orig)-160)
	marker := fmt.Sprintf(
		"[aistudio2api-file-dedup: repeat read of %s (%s, %d lines, sha256:%s, hamming=%d, ~%d tokens saved) matches earlier tool_result #%d]",
		it.file.path, it.file.rng.label(), it.lines, it.hash, dist, estTokens(savedEst), anchor.slot,
	)
	replacement := it.prefix + marker
	saved := len(it.orig) - len(replacement)
	if saved < dedupMinSavingBytes {
		return 0
	}
	it.ref.set(replacement)
	it.replaced = true
	return saved
}

func replaceSimhashDup(it, anchor *dedupItem, dist int) int {
	savedEst := max(0, len(it.orig)-160)
	marker := fmt.Sprintf(
		"[aistudio2api-dedup: near-duplicate of earlier tool_result #%d (simhash:%016x, hamming=%d, %d lines, ~%d tokens saved) — reuse earlier output with minor delta]",
		anchor.slot, it.simhash, dist, it.lines, estTokens(savedEst),
	)
	replacement := it.prefix + marker
	saved := len(it.orig) - len(replacement)
	if saved < dedupMinSavingBytes {
		return 0
	}
	it.ref.set(replacement)
	it.replaced = true
	return saved
}

func ensureSimhash(it *dedupItem) {
	if it.hasSim {
		return
	}
	it.simhash = computeSimhash64(it.norm)
	it.hasSim = true
}

func simhashLengthCompatible(a, b int) bool {
	if a <= 0 || b <= 0 {
		return false
	}
	minL, maxL := min(a, b), max(a, b)
	return minL*2 >= maxL
}

func isFieldSpaceASCII(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\v' || b == '\f' || b == '\r'
}

func nextFieldWord(s string, pos int) (word string, next int, ok bool) {
	n := len(s)
	for pos < n {
		b := s[pos]
		if b < utf8.RuneSelf {
			if !isFieldSpaceASCII(b) {
				break
			}
			pos++
			continue
		}
		r, sz := utf8.DecodeRuneInString(s[pos:])
		if !unicode.IsSpace(r) {
			break
		}
		pos += sz
	}
	if pos >= n {
		return "", n, false
	}
	start := pos
	for pos < n {
		b := s[pos]
		if b < utf8.RuneSelf {
			if isFieldSpaceASCII(b) {
				break
			}
			pos++
			continue
		}
		r, sz := utf8.DecodeRuneInString(s[pos:])
		if unicode.IsSpace(r) {
			break
		}
		pos += sz
	}
	return s[start:pos], pos, true
}

func computeSimhash64(s string) uint64 {
	var ones [64]int
	total := 0
	addHash := func(h uint64) {
		total++
		for b := 0; b < 64; b += 8 {
			ones[b+0] += int(h & 1)
			ones[b+1] += int((h >> 1) & 1)
			ones[b+2] += int((h >> 2) & 1)
			ones[b+3] += int((h >> 3) & 1)
			ones[b+4] += int((h >> 4) & 1)
			ones[b+5] += int((h >> 5) & 1)
			ones[b+6] += int((h >> 6) & 1)
			ones[b+7] += int((h >> 7) & 1)
			h >>= 8
		}
	}

	var first [6]string
	nFirst := 0
	pos := 0
	for nFirst < 6 {
		w, next, ok := nextFieldWord(s, pos)
		if !ok {
			break
		}
		first[nFirst] = w
		nFirst++
		pos = next
	}

	if nFirst == 6 {
		addHash(hashShingle3(first[0], first[1], first[2]))
		addHash(hashShingle3(first[1], first[2], first[3]))
		addHash(hashShingle3(first[2], first[3], first[4]))
		addHash(hashShingle3(first[3], first[4], first[5]))
		w0, w1 := first[4], first[5]
		for {
			w2, next, ok := nextFieldWord(s, pos)
			if !ok {
				break
			}
			pos = next
			addHash(hashShingle3(w0, w1, w2))
			w0, w1 = w1, w2
		}
	} else {
		runes := []rune(s)
		step := 1
		if len(s) > 2000 {
			step = 2
		}
		if len(runes) < 5 {
			addHash(hashShingle64(s))
		} else {
			for i := 0; i+5 <= len(runes); i += step {
				addHash(hashShingle64(string(runes[i : i+5])))
			}
		}
	}

	var out uint64
	for b := range 64 {
		if ones[b]*2 > total {
			out |= 1 << b
		}
	}
	return out
}

func hashShingle3(w0, w1, w2 string) uint64 {
	h := fnvOffset64
	for i := 0; i < len(w0); i++ {
		h ^= uint64(w0[i])
		h *= fnvPrime64
	}
	h ^= uint64(' ')
	h *= fnvPrime64
	for i := 0; i < len(w1); i++ {
		h ^= uint64(w1[i])
		h *= fnvPrime64
	}
	h ^= uint64(' ')
	h *= fnvPrime64
	for i := 0; i < len(w2); i++ {
		h ^= uint64(w2[i])
		h *= fnvPrime64
	}
	// splitmix64 finalizer
	h ^= h >> 30
	h *= 0xbf58476d1ce4e5b9
	h ^= h >> 27
	h *= 0x94d049bb133111eb
	h ^= h >> 31
	return h
}

func hashShingle64(s string) uint64 {
	h := fnvOffset64
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= fnvPrime64
	}
	// splitmix64 finalizer
	h ^= h >> 30
	h *= 0xbf58476d1ce4e5b9
	h ^= h >> 27
	h *= 0x94d049bb133111eb
	h ^= h >> 31
	return h
}
