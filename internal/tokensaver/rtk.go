package tokensaver

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const (
	rtkMinLen         = 500
	rtkMaxLen         = 10 * 1024 * 1024
	rtkJSONParseLimit = 65536
	rtkDetectHeadLen  = 1024
)

var (
	ansiRe = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)

	rtkGitLogRe     = regexp.MustCompile(`(?m)^[*|/\\ ]*commit [0-9a-f]{7,40}$`)
	rtkGitDiffRe    = regexp.MustCompile(`(?m)^(?:diff --(?:git|cc|combined) |@@ |@@@ )`)
	rtkGitStatusRe  = regexp.MustCompile(`(?m)^(?:On branch |nothing to commit|Changes (?:not |to be )|Untracked files:)`)
	rtkGitShortRe   = regexp.MustCompile(`^[ MADRCU?!][ MADRCU?!] \S`)
	rtkTscParenRe   = regexp.MustCompile(`^(.+?)\((\d+),(\d+)\):\s*(error|warning)\s+(TS\d+):\s*(.*)$`)
	rtkTscColonRe   = regexp.MustCompile(`^(.+?):(\d+):(\d+)\s*-\s*(error|warning)\s+(TS\d+):\s*(.*)$`)
	rtkTscGlobalRe  = regexp.MustCompile(`^(error|warning)\s+(TS\d+):\s*(.*)$`)
	rtkVitestHeadRe = regexp.MustCompile(`"(?:numTotalTests|testResults)":|Tests\s+(?:\d+\s+failed\s*\|\s*)?\d+\s+passed`)
	rtkVitestSumRe  = regexp.MustCompile(`Tests\s+(?:(\d+)\s+failed\s*\|\s*)?(\d+)\s+passed`)
	rtkPHPUnitRe    = regexp.MustCompile(`PHPUnit \d|Tests:\s*\d+,\s*Assertions:\s*\d+|OK \(\d+ tests?,\s*\d+ assertions?\)`)
	rtkCargoResRe   = regexp.MustCompile(`test result:\s*(ok|FAILED)\.`)
	rtkCargoRunRe   = regexp.MustCompile(`running \d+ tests?`)
	rtkPytestHeadRe = regexp.MustCompile(`=== test session starts ===|\d+\s+(?:failed|passed).*\sin\s+[\d.]+s\s*=+`)
	rtkPytestSumRe  = regexp.MustCompile(`(?m)^=+.*(?:\d+\s+(?:failed|passed|error|skipped)).*=+$`)
	rtkGoTestRe     = regexp.MustCompile(`(?m)(?:^--- (?:FAIL|PASS): Test\w+|^(?:ok|FAIL)\s+\S+/\S*|"Action":"(?:pass|fail|output)","Package":)`)
	rtkMypyRe       = regexp.MustCompile(`(?m)(?:^.+?\.pyi?:\d+(?::\d+)?:\s*(?:error|warning):|^Success:\s+no issues found)`)
	rtkMypyLineRe   = regexp.MustCompile(`^(.+?\.pyi?):(\d+)(?::\d+)?:\s*(error|warning):\s*(.*?)(?:\s+\[([a-z0-9-]+)\])?$`)
	rtkRuffLineRe   = regexp.MustCompile(`^(.+?\.pyi?):(\d+):(\d+):\s*([A-Z]+\d+)\s+(.*)$`)
	rtkBuildRe      = regexp.MustCompile(`(?m)(?:^(?:npm|yarn) (?:warn|WARN|ERR!|error)|^\s*Compiling |^\s*Downloading |^\[ERROR\]|^BUILD (?:SUCCESS|FAILED)|^\s*Finished |^Successfully (?:installed|built)|^ERROR:)`)
	rtkGrepLineRe   = regexp.MustCompile(`^((?:[A-Za-z]:)?[^:\r\n]+):(\d+):(.*)$`)
	rtkTreeRe       = regexp.MustCompile(`[├└]──|│  `)
	rtkTreeSumRe    = regexp.MustCompile(`^\d+\s+director(?:y|ies)(?:,\s*\d+\s+files?)?$`)
	rtkLsTotalRe    = regexp.MustCompile(`(?m)^total \d+$`)
	rtkLsEntryRe    = regexp.MustCompile(`^([-dlbcps][rwx-]{9}\S*)\s+\d+\s+\S+\s+\S+\s+(\d+)\s+\S+\s+\S+\s+\S+\s+(.+)$`)
	rtkSearchListRe = regexp.MustCompile(`^Result of search in '[^']*' \(total (\d+) files?\):`)
	rtkReadNumRe    = regexp.MustCompile(`^\s*\d+\|`)
	rtkURLSchemeRe  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*://`)
	rtkTimeRe       = regexp.MustCompile(`^\d{1,2}:\d{2}:\d{2}`)
	rtkDeclLineRe   = regexp.MustCompile(`^\s*(?:import |export |package |func |type |class |def |interface |struct |enum |const |let |var |pub |fn |impl |mod |use |#include |return\b|[{}])`)
	rtkCommitTrailerRe = regexp.MustCompile(`(?i)^(?:Signed-off-by|Co-authored-by|Merge):`)
	rtkWinDriveRe   = regexp.MustCompile(`^[A-Za-z]:[\\/]`)
	rtkDiffStatRe   = regexp.MustCompile(`\d+\s+files?\s+changed`)

	rtkLsIgnored = map[string]struct{}{
		"node_modules": {}, ".git": {}, "target": {}, "__pycache__": {},
		".next": {}, "dist": {}, "build": {}, ".cache": {}, ".turbo": {},
		".vercel": {}, ".pytest_cache": {}, ".mypy_cache": {}, ".tox": {},
		".venv": {}, "venv": {}, "env": {}, "coverage": {}, ".nyc_output": {},
		".DS_Store": {}, "Thumbs.db": {}, ".idea": {}, ".vscode": {}, ".vs": {},
		".eggs": {},
	}
)

type rtkFilter struct {
	name  string
	match func(head, full string) bool
	apply func(full string) string
}

var rtkFilters = []rtkFilter{
	{"git-log", matchGitLog, filterGitLog},
	{"git-diff", matchGitDiff, filterGitDiff},
	{"git-status", matchGitStatus, filterGitStatus},
	{"tsc", matchTsc, filterTsc},
	{"vitest", matchVitest, filterVitest},
	{"phpunit", matchPHPUnit, filterPHPUnit},
	{"cargo-test", matchCargoTest, filterCargoTest},
	{"pytest", matchPytest, filterPytest},
	{"go-test", matchGoTest, filterGoTest},
	{"mypy", matchMypy, filterMypy},
	{"ruff-check", matchRuffCheck, filterRuffCheck},
	{"build-output", matchBuildOutput, filterBuildOutput},
	{"grep", matchGrep, filterGrep},
	{"find", matchFind, filterFind},
	{"tree", matchTree, filterTree},
	{"ls", matchLs, filterLs},
	{"search-list", matchSearchList, filterSearchList},
	{"read-numbered", matchReadNumbered, filterReadNumbered},
	{"dedup-log", matchDedupLog, filterDedupLog},
	{"smart-truncate", matchSmartTruncate, filterSmartTruncate},
}

func applyRTK(contents []any) (LayerStats, bool) {
	return applyRTKRefs(collectToolTextRefs(contents))
}

func applyRTKRefs(refs []toolTextRef) (LayerStats, bool) {
	var stats LayerStats
	for _, ref := range refs {
		orig := ref.get()
		if len(orig) < rtkMinLen || len(orig) > rtkMaxLen || hasMarkerPrefix(orig) {
			continue
		}
		prefix, body := splitWrapperPrefix(orig)
		if len(body) < rtkMinLen || isJSONLike(body) {
			continue
		}
		out := runRTKFilter(body)
		if out == "" || len(out) >= len(body) {
			continue
		}
		replacement := prefix + out
		if len(replacement) >= len(orig) {
			continue
		}
		ref.set(replacement)
		stats.BytesSaved += len(orig) - len(replacement)
		stats.Hits++
	}
	stats.TokensSaved = estTokens(stats.BytesSaved)
	return stats, stats.Hits > 0
}

func runRTKFilter(body string) (out string) {
	defer func() {
		if recover() != nil {
			out = ""
		}
	}()
	norm := body
	if strings.IndexByte(body, '\r') >= 0 {
		norm = strings.ReplaceAll(body, "\r\n", "\n")
	}
	head := headUTF8(norm, rtkDetectHeadLen)
	for _, f := range rtkFilters {
		if f.match(head, norm) {
			res := f.apply(norm)
			if res != "" && len(res) < len(norm) {
				return res
			}
			return ""
		}
	}
	return ""
}

func isJSONLike(s string) bool {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) < 2 {
		return false
	}
	first, last := trimmed[0], trimmed[len(trimmed)-1]
	isObj := first == '{' && last == '}'
	isArr := first == '[' && last == ']'
	if !isObj && !isArr {
		return false
	}
	if len(trimmed) > rtkJSONParseLimit {
		return true
	}
	return json.Valid([]byte(trimmed))
}

func stripANSI(s string) string {
	if !strings.ContainsRune(s, '\x1b') {
		return s
	}
	return ansiRe.ReplaceAllString(s, "")
}

func matchGitLog(head, _ string) bool {
	if !strings.Contains(head, "commit ") {
		return false
	}
	return rtkGitLogRe.MatchString(head)
}

func filterGitLog(full string) string {
	lines := strings.Split(full, "\n")
	var out []string
	commits := 0
	bodyLines := 0
	inCommit := false
	inDiff := false
	const maxCommits = 50
	for _, line := range lines {
		if rtkGitLogRe.MatchString(line) {
			if commits >= maxCommits {
				break
			}
			commits++
			bodyLines = 0
			inCommit = true
			inDiff = false
			out = append(out, strings.TrimSpace(line))
			continue
		}
		if !inCommit {
			continue
		}
		trim := strings.TrimSpace(line)
		if trim == "" || strings.Trim(trim, "|/\\* ") == "" {
			continue
		}
		if strings.HasPrefix(trim, "diff --git ") {
			inDiff = true
			continue
		}
		if inDiff {
			if rtkDiffStatRe.MatchString(trim) {
				out = append(out, trim)
			}
			continue
		}
		if rtkCommitTrailerRe.MatchString(trim) {
			continue
		}
		if strings.HasPrefix(trim, "Author:") || strings.HasPrefix(trim, "Date:") || rtkDiffStatRe.MatchString(trim) {
			out = append(out, trim)
			continue
		}
		if bodyLines < 3 {
			out = append(out, "  "+truncateRunes(trim, 160, "..."))
			bodyLines++
		}
	}
	if commits == 0 {
		return ""
	}
	return strings.Join(out, "\n")
}

func matchGitDiff(head, _ string) bool {
	if !strings.Contains(head, "diff --") && !strings.Contains(head, "@@ ") && !strings.Contains(head, "@@@ ") {
		return false
	}
	return rtkGitDiffRe.MatchString(head)
}

func filterGitDiff(full string) string {
	const (
		maxLines      = 500
		maxLeadingCtx = 3
		maxHunkBody   = 100
	)
	lines := strings.Split(full, "\n")
	type fileStat struct {
		name      string
		adds, del int
	}
	var stats []fileStat
	curFile := ""
	adds, dels := 0, 0
	flushFile := func() {
		if curFile != "" {
			stats = append(stats, fileStat{curFile, adds, dels})
		}
	}
	var body []string
	inHunk := false
	ctxCount := 0
	hunkBodyCount := 0
	truncAdds, truncDels := 0, 0
	flushTrunc := func() {
		if truncAdds > 0 || truncDels > 0 {
			body = append(body, fmt.Sprintf("... (%d deletions, %d additions truncated)", truncDels, truncAdds))
			truncAdds, truncDels = 0, 0
		}
	}
	for _, line := range lines {
		if strings.HasPrefix(line, "diff --git ") || strings.HasPrefix(line, "diff --cc ") || strings.HasPrefix(line, "diff --combined ") {
			flushTrunc()
			flushFile()
			parts := strings.Fields(line)
			if len(parts) >= 4 {
				curFile = strings.TrimPrefix(parts[len(parts)-1], "b/")
			} else {
				curFile = line
			}
			adds, dels = 0, 0
			inHunk = false
			if len(body) < maxLines {
				body = append(body, line)
			}
			continue
		}
		if strings.HasPrefix(line, "@@") {
			flushTrunc()
			inHunk = true
			ctxCount = 0
			hunkBodyCount = 0
			if len(body) < maxLines {
				body = append(body, line)
			}
			continue
		}
		if strings.HasPrefix(line, "--- ") || strings.HasPrefix(line, "+++ ") || strings.HasPrefix(line, "index ") {
			if len(body) < maxLines {
				body = append(body, line)
			}
			continue
		}
		if !inHunk {
			continue
		}
		isAdd := strings.HasPrefix(line, "+")
		isDel := strings.HasPrefix(line, "-")
		if isAdd {
			adds++
		} else if isDel {
			dels++
		}
		if hunkBodyCount == 0 && !isAdd && !isDel {
			ctxCount++
			if ctxCount > maxLeadingCtx {
				continue
			}
		} else {
			hunkBodyCount++
			if hunkBodyCount > maxHunkBody {
				if isAdd {
					truncAdds++
				} else if isDel {
					truncDels++
				}
				continue
			}
		}
		if len(body) < maxLines {
			body = append(body, line)
		}
	}
	flushTrunc()
	flushFile()
	var out []string
	if len(stats) > 0 {
		for _, s := range stats {
			out = append(out, fmt.Sprintf("%s (+%d -%d)", s.name, s.adds, s.del))
		}
		out = append(out, "")
	}
	out = append(out, body...)
	out = append(out, "[full diff: rtk git diff --no-compact]")
	return strings.Join(out, "\n")
}

func matchGitStatus(head, _ string) bool {
	if (strings.Contains(head, "On branch ") ||
		strings.Contains(head, "nothing to commit") ||
		strings.Contains(head, "Changes ") ||
		strings.Contains(head, "Untracked files:")) && rtkGitStatusRe.MatchString(head) {
		return true
	}
	nonEmpty, matched := 0, 0
	for rest := head; ; {
		var line string
		if idx := strings.IndexByte(rest, '\n'); idx >= 0 {
			line = rest[:idx]
			rest = rest[idx+1:]
		} else {
			line = rest
			rest = ""
		}
		if strings.TrimSpace(line) != "" {
			nonEmpty++
			if len(line) >= 4 && line[2] == ' ' && rtkGitShortRe.MatchString(line) {
				matched++
			}
		}
		if rest == "" {
			break
		}
	}
	return nonEmpty >= 3 && matched*5 >= nonEmpty*3
}

func filterGitStatus(full string) string {
	lines := strings.Split(full, "\n")
	var out []string
	for _, line := range lines {
		trim := strings.TrimSpace(line)
		if trim == "" || strings.HasPrefix(trim, `(use "git `) {
			continue
		}
		if strings.HasPrefix(trim, "## ") {
			out = append(out, "* "+strings.TrimPrefix(trim, "## "))
			continue
		}
		out = append(out, strings.TrimRight(line, " \t"))
	}
	if len(out) == 1 && strings.HasPrefix(out[0], "* ") {
		out = append(out, "clean — nothing to commit")
	}
	return strings.Join(out, "\n")
}

func matchTsc(head, _ string) bool {
	h := stripANSI(head)
	if !strings.Contains(h, "TS") {
		return false
	}
	for rest := h; ; {
		var line string
		if idx := strings.IndexByte(rest, '\n'); idx >= 0 {
			line = rest[:idx]
			rest = rest[idx+1:]
		} else {
			line = rest
			rest = ""
		}
		t := strings.TrimSpace(line)
		if strings.Contains(t, "TS") && (rtkTscParenRe.MatchString(t) || rtkTscColonRe.MatchString(t) || rtkTscGlobalRe.MatchString(t)) {
			return true
		}
		if rest == "" {
			break
		}
	}
	return false
}

func filterTsc(full string) string {
	clean := stripANSI(full)
	byFile := make(map[string][]string)
	codeCounts := make(map[string]int)
	total := 0
	for _, line := range strings.Split(clean, "\n") {
		t := strings.TrimSpace(line)
		switch {
		case rtkTscParenRe.MatchString(t):
			m := rtkTscParenRe.FindStringSubmatch(t)
			byFile[m[1]] = append(byFile[m[1]], fmt.Sprintf("  L%s:%s %s: %s", m[2], m[3], m[5], truncateRunes(m[6], 120, "...")))
			codeCounts[m[5]]++
			total++
		case rtkTscColonRe.MatchString(t):
			m := rtkTscColonRe.FindStringSubmatch(t)
			byFile[m[1]] = append(byFile[m[1]], fmt.Sprintf("  L%s:%s %s: %s", m[2], m[3], m[5], truncateRunes(m[6], 120, "...")))
			codeCounts[m[5]]++
			total++
		case rtkTscGlobalRe.MatchString(t):
			m := rtkTscGlobalRe.FindStringSubmatch(t)
			byFile["<global>"] = append(byFile["<global>"], fmt.Sprintf("  %s: %s", m[2], truncateRunes(m[3], 120, "...")))
			codeCounts[m[2]]++
			total++
		}
	}
	if total == 0 {
		return ""
	}
	return formatGroupedDiagnostics("tsc", total, byFile, codeCounts)
}

func formatGroupedDiagnostics(tool string, total int, byFile map[string][]string, codes map[string]int) string {
	type fileEntry struct {
		file  string
		items []string
	}
	files := make([]fileEntry, 0, len(byFile))
	for f, items := range byFile {
		files = append(files, fileEntry{f, items})
	}
	sort.Slice(files, func(i, j int) bool {
		if len(files[i].items) != len(files[j].items) {
			return len(files[i].items) > len(files[j].items)
		}
		return files[i].file < files[j].file
	})
	type codeEntry struct {
		code  string
		count int
	}
	topCodes := make([]codeEntry, 0, len(codes))
	for c, n := range codes {
		topCodes = append(topCodes, codeEntry{c, n})
	}
	sort.Slice(topCodes, func(i, j int) bool {
		if topCodes[i].count != topCodes[j].count {
			return topCodes[i].count > topCodes[j].count
		}
		return topCodes[i].code < topCodes[j].code
	})
	var out []string
	header := fmt.Sprintf("%s: %d issues in %d files", tool, total, len(files))
	if len(topCodes) > 0 {
		var parts []string
		for i, c := range topCodes {
			if i >= 5 {
				break
			}
			parts = append(parts, fmt.Sprintf("%s(%d)", c.code, c.count))
		}
		header += " [" + strings.Join(parts, ", ") + "]"
	}
	out = append(out, header)
	for _, f := range files {
		out = append(out, fmt.Sprintf("%s (%d):", f.file, len(f.items)))
		limit := min(len(f.items), 10)
		out = append(out, f.items[:limit]...)
		if len(f.items) > limit {
			out = append(out, fmt.Sprintf("  ... +%d more", len(f.items)-limit))
		}
	}
	return strings.Join(out, "\n")
}

func matchVitest(head, _ string) bool {
	h := stripANSI(head)
	if !strings.Contains(h, "Tests") && !strings.Contains(h, `"numTotalTests"`) && !strings.Contains(h, `"testResults"`) {
		return false
	}
	return rtkVitestHeadRe.MatchString(h)
}

func filterVitest(full string) string {
	clean := stripANSI(full)
	if strings.HasPrefix(strings.TrimSpace(clean), "{") {
		var doc struct {
			NumPassed int `json:"numPassedTests"`
			NumFailed int `json:"numFailedTests"`
			Results   []struct {
				Name    string `json:"name"`
				Status  string `json:"status"`
				Message string `json:"message"`
			} `json:"testResults"`
		}
		if json.Unmarshal([]byte(clean), &doc) == nil && len(doc.Results) > 0 {
			out := []string{fmt.Sprintf("PASS (%d) FAIL (%d)", doc.NumPassed, doc.NumFailed)}
			failed := 0
			for _, r := range doc.Results {
				if r.Status != "failed" {
					continue
				}
				failed++
				if failed > 5 {
					break
				}
				out = append(out, fmt.Sprintf("FAIL %s: %s", r.Name, truncateRunes(strings.TrimSpace(r.Message), 160, "...")))
			}
			return strings.Join(out, "\n")
		}
	}
	passed, failed := 0, 0
	if m := rtkVitestSumRe.FindStringSubmatch(clean); m != nil {
		failed, _ = strconv.Atoi(m[1])
		passed, _ = strconv.Atoi(m[2])
	}
	var fails []string
	for _, line := range strings.Split(clean, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "FAIL ") || strings.HasPrefix(t, "× ") {
			fails = append(fails, truncateRunes(t, 160, "..."))
			if len(fails) >= 5 {
				break
			}
		}
	}
	if passed == 0 && failed == 0 && len(fails) == 0 {
		return ""
	}
	out := []string{fmt.Sprintf("PASS (%d) FAIL (%d)", passed, failed)}
	out = append(out, fails...)
	return strings.Join(out, "\n")
}

func matchPHPUnit(head, _ string) bool {
	h := stripANSI(head)
	if !strings.Contains(h, "PHPUnit ") && !strings.Contains(h, "Tests:") && !strings.Contains(h, "OK (") {
		return false
	}
	return rtkPHPUnitRe.MatchString(h)
}

func filterPHPUnit(full string) string {
	lines := strings.Split(stripANSI(full), "\n")
	var out []string
	var summary string
	fails := 0
	detail := 0
	inFail := false
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "Tests:") || strings.HasPrefix(t, "OK (") {
			summary = t
			continue
		}
		if len(t) > 3 && t[0] >= '0' && t[0] <= '9' && strings.Contains(t, ") ") && strings.Contains(t, "::") {
			if fails >= 10 {
				inFail = false
				continue
			}
			fails++
			detail = 0
			inFail = true
			out = append(out, t)
			continue
		}
		if inFail && t != "" && detail < 2 {
			out = append(out, "  "+truncateRunes(t, 160, "..."))
			detail++
		}
	}
	if summary == "" && len(out) == 0 {
		return ""
	}
	if summary != "" {
		out = append([]string{summary}, out...)
	}
	return strings.Join(out, "\n")
}

func matchCargoTest(head, full string) bool {
	clean := stripANSI(head)
	hasRes := strings.Contains(clean, "test result:")
	if hasRes && rtkCargoResRe.MatchString(clean) {
		return true
	}
	if !strings.Contains(clean, "running ") {
		return false
	}
	return rtkCargoRunRe.MatchString(clean) && strings.Contains(full, "test result:") && rtkCargoResRe.MatchString(stripANSI(full))
}

func filterCargoTest(full string) string {
	lines := strings.Split(stripANSI(full), "\n")
	var summaries []string
	var out []string
	inFailures := false
	failBlocks := 0
	detail := 0
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if rtkCargoResRe.MatchString(t) {
			summaries = append(summaries, t)
			inFailures = false
			continue
		}
		if t == "failures:" {
			inFailures = true
			continue
		}
		if inFailures {
			if strings.HasPrefix(t, "---- ") && strings.HasSuffix(t, " ----") {
				if failBlocks >= 10 {
					detail = 99
					continue
				}
				failBlocks++
				detail = 0
				out = append(out, t)
				continue
			}
			if failBlocks > 0 && t != "" && detail < 4 {
				out = append(out, "  "+truncateRunes(t, 160, "..."))
				detail++
			}
		}
	}
	if len(summaries) == 0 && len(out) == 0 {
		return ""
	}
	return strings.Join(append(summaries, out...), "\n")
}

func matchPytest(head, _ string) bool {
	h := stripANSI(head)
	if !strings.Contains(h, "test session starts") && !strings.Contains(h, "=") {
		return false
	}
	return rtkPytestHeadRe.MatchString(h)
}

func filterPytest(full string) string {
	clean := stripANSI(full)
	var summary string
	if m := rtkPytestSumRe.FindAllString(clean, -1); len(m) > 0 {
		summary = strings.TrimSpace(m[len(m)-1])
	}
	var out []string
	fails := 0
	eLines := 0
	inFail := false
	for _, line := range strings.Split(clean, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "FAILED ") {
			if fails < 10 {
				fails++
				eLines = 0
				inFail = true
				out = append(out, truncateRunes(t, 180, "..."))
			}
			continue
		}
		if inFail && strings.HasPrefix(t, "E   ") && eLines < 2 {
			out = append(out, "  "+truncateRunes(t, 160, "..."))
			eLines++
		}
	}
	if summary != "" {
		out = append([]string{summary}, out...)
	}
	if len(out) == 0 {
		return ""
	}
	return strings.Join(out, "\n")
}

func matchGoTest(head, _ string) bool {
	h := stripANSI(head)
	if !strings.Contains(h, "--- ") && !strings.Contains(h, "ok ") && !strings.Contains(h, "ok\t") &&
		!strings.Contains(h, "FAIL ") && !strings.Contains(h, "FAIL\t") && !strings.Contains(h, `"Action":"`) {
		return false
	}
	return rtkGoTestRe.MatchString(h)
}

func filterGoTest(full string) string {
	lines := strings.Split(stripANSI(full), "\n")
	if strings.HasPrefix(strings.TrimSpace(full), "{") {
		return filterGoTestJSONL(lines)
	}
	var summary []string
	var fails []string
	passCount := 0
	failCount := 0
	inFail := false
	detail := 0
	for _, line := range lines {
		t := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(t, "--- PASS:"):
			passCount++
			inFail = false
		case strings.HasPrefix(t, "--- FAIL:"):
			failCount++
			inFail = failCount <= 10
			detail = 0
			if inFail {
				fails = append(fails, t)
			}
		case strings.HasPrefix(t, "ok ") || strings.HasPrefix(t, "ok\t") || strings.HasPrefix(t, "FAIL ") || strings.HasPrefix(t, "FAIL\t"):
			summary = append(summary, t)
			inFail = false
		default:
			if inFail && t != "" && detail < 4 && !strings.HasPrefix(t, "=== RUN") {
				fails = append(fails, "  "+truncateRunes(t, 160, "..."))
				detail++
			}
		}
	}
	if passCount == 0 && failCount == 0 && len(summary) == 0 {
		return ""
	}
	out := []string{fmt.Sprintf("go test: %d passed, %d failed", passCount, failCount)}
	out = append(out, fails...)
	out = append(out, summary...)
	return strings.Join(out, "\n")
}

func filterGoTestJSONL(lines []string) string {
	type ev struct {
		Action  string `json:"Action"`
		Package string `json:"Package"`
		Test    string `json:"Test"`
		Output  string `json:"Output"`
	}
	pass, fail := 0, 0
	var out []string
	failOut := make(map[string][]string)
	var failOrder []string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var e ev
		if json.Unmarshal([]byte(line), &e) != nil {
			continue
		}
		key := e.Package + ":" + e.Test
		switch e.Action {
		case "pass":
			if e.Test != "" {
				pass++
			}
		case "fail":
			if e.Test != "" {
				fail++
				if len(failOrder) < 10 {
					failOrder = append(failOrder, key)
				}
			}
		case "output":
			if e.Test != "" && len(failOut[key]) < 4 {
				msg := strings.TrimSpace(e.Output)
				if msg != "" && !strings.HasPrefix(msg, "=== RUN") && !strings.HasPrefix(msg, "--- ") {
					failOut[key] = append(failOut[key], "  "+truncateRunes(msg, 160, "..."))
				}
			}
		}
	}
	if pass == 0 && fail == 0 {
		return ""
	}
	out = append(out, fmt.Sprintf("go test: %d passed, %d failed", pass, fail))
	for _, k := range failOrder {
		out = append(out, "FAIL "+k)
		out = append(out, failOut[k]...)
	}
	return strings.Join(out, "\n")
}

func matchMypy(head, _ string) bool {
	h := stripANSI(head)
	if !strings.Contains(h, ".py") && !strings.Contains(h, "Success:") {
		return false
	}
	return rtkMypyRe.MatchString(h)
}

func filterMypy(full string) string {
	clean := stripANSI(full)
	if strings.Contains(clean, "Success: no issues found") {
		return "mypy: Success: no issues found"
	}
	byFile := make(map[string][]string)
	codes := make(map[string]int)
	total := 0
	for _, line := range strings.Split(clean, "\n") {
		m := rtkMypyLineRe.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		code := m[5]
		if code == "" {
			code = m[3]
		}
		byFile[m[1]] = append(byFile[m[1]], fmt.Sprintf("  L%s [%s]: %s", m[2], code, truncateRunes(m[4], 120, "...")))
		codes[code]++
		total++
	}
	if total == 0 {
		return ""
	}
	return formatGroupedDiagnostics("mypy", total, byFile, codes)
}

func matchRuffCheck(head, _ string) bool {
	clean := strings.TrimSpace(stripANSI(head))
	if strings.HasPrefix(clean, "[") && strings.Contains(clean, `"filename"`) && strings.Contains(clean, `"code"`) {
		return true
	}
	if !strings.Contains(clean, ".py") {
		return false
	}
	for rest := clean; ; {
		var line string
		if idx := strings.IndexByte(rest, '\n'); idx >= 0 {
			line = rest[:idx]
			rest = rest[idx+1:]
		} else {
			line = rest
			rest = ""
		}
		if strings.Contains(line, ".py") && rtkRuffLineRe.MatchString(strings.TrimSpace(line)) {
			return true
		}
		if rest == "" {
			break
		}
	}
	return false
}

func filterRuffCheck(full string) string {
	clean := strings.TrimSpace(stripANSI(full))
	byFile := make(map[string][]string)
	codes := make(map[string]int)
	total := 0
	if strings.HasPrefix(clean, "[") {
		var items []struct {
			Filename string `json:"filename"`
			Code     string `json:"code"`
			Message  string `json:"message"`
			Location struct {
				Row int `json:"row"`
			} `json:"location"`
		}
		if json.Unmarshal([]byte(clean), &items) == nil && len(items) > 0 {
			for _, it := range items {
				byFile[it.Filename] = append(byFile[it.Filename], fmt.Sprintf("  L%d %s: %s", it.Location.Row, it.Code, truncateRunes(it.Message, 120, "...")))
				codes[it.Code]++
				total++
			}
			return formatGroupedDiagnostics("ruff", total, byFile, codes)
		}
	}
	for _, line := range strings.Split(clean, "\n") {
		m := rtkRuffLineRe.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		byFile[m[1]] = append(byFile[m[1]], fmt.Sprintf("  L%s %s: %s", m[2], m[4], truncateRunes(m[5], 120, "...")))
		codes[m[4]]++
		total++
	}
	if total == 0 {
		return ""
	}
	return formatGroupedDiagnostics("ruff", total, byFile, codes)
}

func matchBuildOutput(head, _ string) bool {
	h := stripANSI(head)
	for rest := h; ; {
		var line string
		if idx := strings.IndexByte(rest, '\n'); idx >= 0 {
			line = rest[:idx]
			rest = rest[idx+1:]
		} else {
			line = rest
			rest = ""
		}
		if strings.HasPrefix(line, "npm ") || strings.HasPrefix(line, "yarn ") ||
			strings.HasPrefix(line, "[ERROR]") || strings.HasPrefix(line, "BUILD ") ||
			strings.HasPrefix(line, "Successfully ") || strings.HasPrefix(line, "ERROR:") {
			if rtkBuildRe.MatchString(line) {
				return true
			}
		} else {
			trimmed := strings.TrimLeft(line, " \t")
			if strings.HasPrefix(trimmed, "Compiling ") || strings.HasPrefix(trimmed, "Downloading ") || strings.HasPrefix(trimmed, "Finished ") {
				return true
			}
		}
		if rest == "" {
			break
		}
	}
	return false
}

func filterBuildOutput(full string) string {
	lines := strings.Split(stripANSI(full), "\n")
	var errs []string
	var warns []string
	var depWarns []string
	var summary []string
	compiled, downloaded := 0, 0
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		lower := strings.ToLower(t)
		switch {
		case strings.Contains(lower, "compiling"):
			compiled++
		case strings.Contains(lower, "downloading"):
			downloaded++
		case strings.HasPrefix(t, "[ERROR]") || strings.HasPrefix(t, "ERROR:") || strings.Contains(t, "ERR!") || strings.Contains(t, "BUILD FAILED"):
			errs = append(errs, truncateRunes(t, 180, "..."))
		case strings.HasPrefix(t, "BUILD SUCCESS") || strings.HasPrefix(t, "Finished ") || strings.HasPrefix(t, "Successfully installed") || strings.HasPrefix(t, "Successfully built"):
			summary = append(summary, truncateRunes(t, 180, "..."))
		case strings.Contains(lower, "deprecated"):
			if len(depWarns) < 3 {
				depWarns = append(depWarns, truncateRunes(t, 160, "..."))
			}
		case strings.Contains(lower, "warn"):
			if len(warns) < 5 {
				warns = append(warns, truncateRunes(t, 160, "..."))
			}
		}
	}
	var out []string
	if compiled > 0 {
		out = append(out, fmt.Sprintf("Compiled %d units", compiled))
	}
	if downloaded > 0 {
		out = append(out, fmt.Sprintf("Downloaded %d items", downloaded))
	}
	out = append(out, depWarns...)
	out = append(out, warns...)
	out = append(out, errs...)
	out = append(out, summary...)
	if len(out) == 0 {
		return ""
	}
	return strings.Join(out, "\n")
}

func parseGrepLine(line string) (path, lineNum, content string, ok bool) {
	t := strings.TrimSpace(line)
	if t == "" || rtkURLSchemeRe.MatchString(t) || rtkTimeRe.MatchString(t) {
		return "", "", "", false
	}
	m := rtkGrepLineRe.FindStringSubmatch(t)
	if m == nil {
		return "", "", "", false
	}
	if strings.ContainsAny(m[1], " \t") {
		return "", "", "", false
	}
	return m[1], m[2], strings.TrimSpace(m[3]), true
}

func matchGrep(head, _ string) bool {
	if strings.IndexByte(head, ':') < 0 {
		return false
	}
	checked := 0
	for rest := head; ; {
		var line string
		if idx := strings.IndexByte(rest, '\n'); idx >= 0 {
			line = rest[:idx]
			rest = rest[idx+1:]
		} else {
			line = rest
			rest = ""
		}
		if strings.TrimSpace(line) != "" {
			if strings.IndexByte(line, ':') >= 0 {
				if _, _, _, ok := parseGrepLine(line); ok {
					return true
				}
			}
			checked++
			if checked >= 5 {
				break
			}
		}
		if rest == "" {
			break
		}
	}
	return false
}

func filterGrep(full string) string {
	byFile := make(map[string][]string)
	var fileOrder []string
	total := 0
	for _, line := range strings.Split(full, "\n") {
		p, ln, c, ok := parseGrepLine(line)
		if !ok {
			continue
		}
		if _, exists := byFile[p]; !exists {
			fileOrder = append(fileOrder, p)
		}
		byFile[p] = append(byFile[p], fmt.Sprintf("  %s: %s", ln, truncateRunes(c, 160, "...")))
		total++
	}
	if total == 0 {
		return ""
	}
	out := []string{fmt.Sprintf("%d matches in %d files:", total, len(fileOrder))}
	for _, f := range fileOrder {
		items := byFile[f]
		out = append(out, fmt.Sprintf("%s (%d):", f, len(items)))
		limit := min(len(items), 10)
		out = append(out, items[:limit]...)
		if len(items) > limit {
			out = append(out, fmt.Sprintf("  ... +%d more", len(items)-limit))
		}
	}
	return strings.Join(out, "\n")
}

func looksLikePathLine(s string) bool {
	if s == "" || strings.Contains(s, "  ") || strings.Contains(s, "://") {
		return false
	}
	return strings.Contains(s, "/") || strings.Contains(s, "\\") || strings.HasPrefix(s, ".") || rtkWinDriveRe.MatchString(s)
}

func matchFind(_, full string) bool {
	nonEmpty := 0
	for rest := full; ; {
		var line string
		if idx := strings.IndexByte(rest, '\n'); idx >= 0 {
			line = rest[:idx]
			rest = rest[idx+1:]
		} else {
			line = rest
			rest = ""
		}
		t := strings.TrimSpace(line)
		if t != "" {
			if !looksLikePathLine(t) {
				return false
			}
			nonEmpty++
		}
		if rest == "" {
			break
		}
	}
	return nonEmpty >= 3
}

func formatGroupedPaths(paths []string) string {
	byDir := make(map[string][]string)
	var dirs []string
	for _, p := range paths {
		norm := strings.ReplaceAll(p, "\\", "/")
		dir := filepath.ToSlash(filepath.Dir(norm))
		base := filepath.Base(norm)
		if _, ok := byDir[dir]; !ok {
			dirs = append(dirs, dir)
		}
		byDir[dir] = append(byDir[dir], base)
	}
	out := []string{fmt.Sprintf("%d paths in %d dirs:", len(paths), len(dirs))}
	maxDirs := min(len(dirs), 20)
	for _, d := range dirs[:maxDirs] {
		files := byDir[d]
		limit := min(len(files), 10)
		line := d + "/ " + strings.Join(files[:limit], " ")
		if len(files) > limit {
			line += fmt.Sprintf(" (+%d)", len(files)-limit)
		}
		out = append(out, line)
	}
	if len(dirs) > maxDirs {
		out = append(out, fmt.Sprintf("... +%d more dirs", len(dirs)-maxDirs))
	}
	return strings.Join(out, "\n")
}

func filterFind(full string) string {
	var paths []string
	for _, line := range strings.Split(full, "\n") {
		t := strings.TrimSpace(line)
		if t != "" {
			paths = append(paths, t)
		}
	}
	if len(paths) < 3 {
		return ""
	}
	return formatGroupedPaths(paths)
}

func matchTree(head, _ string) bool {
	return strings.Contains(head, "├──") || strings.Contains(head, "└──") || strings.Contains(head, "│  ")
}

func filterTree(full string) string {
	const maxLines = 200
	var out []string
	for _, line := range strings.Split(full, "\n") {
		t := strings.TrimSpace(line)
		if rtkTreeSumRe.MatchString(t) {
			continue
		}
		if len(out) >= maxLines {
			out = append(out, "... [tree truncated]")
			break
		}
		out = append(out, strings.TrimRight(line, " \t"))
	}
	return strings.Join(out, "\n")
}

func matchLs(head, _ string) bool {
	if strings.Contains(head, "total ") && rtkLsTotalRe.MatchString(head) {
		return true
	}
	matched := 0
	for rest := head; ; {
		var line string
		if idx := strings.IndexByte(rest, '\n'); idx >= 0 {
			line = rest[:idx]
			rest = rest[idx+1:]
		} else {
			line = rest
			rest = ""
		}
		t := strings.TrimSpace(line)
		if len(t) >= 12 {
			switch t[0] {
			case '-', 'd', 'l', 'b', 'c', 'p', 's':
				if rtkLsEntryRe.MatchString(t) {
					matched++
					if matched >= 3 {
						return true
					}
				}
			}
		}
		if rest == "" {
			break
		}
	}
	return false
}

func shouldIgnoreLsName(name string) bool {
	if _, ok := rtkLsIgnored[name]; ok {
		return true
	}
	return strings.HasSuffix(name, ".egg-info")
}

func filterLs(full string) string {
	const maxEntries = 50
	var out []string
	skipped := 0
	for _, line := range strings.Split(full, "\n") {
		t := strings.TrimSpace(line)
		if t == "" || rtkLsTotalRe.MatchString(t) {
			continue
		}
		m := rtkLsEntryRe.FindStringSubmatch(t)
		if m == nil {
			continue
		}
		mode, sizeStr, name := m[1], m[2], m[3]
		if name == "." || name == ".." || shouldIgnoreLsName(name) {
			continue
		}
		if len(out) >= maxEntries {
			skipped++
			continue
		}
		if strings.HasPrefix(mode, "d") {
			out = append(out, name+"/")
		} else {
			sz, _ := strconv.ParseInt(sizeStr, 10, 64)
			out = append(out, fmt.Sprintf("%s  %s", name, humanBytes(sz)))
		}
	}
	if skipped > 0 {
		out = append(out, fmt.Sprintf("... +%d more entries", skipped))
	}
	if len(out) == 0 {
		return ""
	}
	return strings.Join(out, "\n")
}

func matchSearchList(head, _ string) bool {
	first := strings.TrimSpace(strings.SplitN(head, "\n", 2)[0])
	return rtkSearchListRe.MatchString(first)
}

func filterSearchList(full string) string {
	lines := strings.Split(full, "\n")
	var paths []string
	for _, line := range lines[1:] {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "- ") {
			paths = append(paths, strings.TrimSpace(strings.TrimPrefix(t, "- ")))
		}
	}
	if len(paths) == 0 {
		return ""
	}
	return lines[0] + "\n" + formatGroupedPaths(paths)
}

func matchReadNumbered(_, full string) bool {
	if strings.Count(full, "\n")+1 < 250 {
		return false
	}
	nonEmpty, matched := 0, 0
	for rest := full; ; {
		var line string
		if idx := strings.IndexByte(rest, '\n'); idx >= 0 {
			line = rest[:idx]
			rest = rest[idx+1:]
		} else {
			line = rest
			rest = ""
		}
		if strings.TrimSpace(line) != "" {
			nonEmpty++
			if strings.IndexByte(line, '|') >= 0 && rtkReadNumRe.MatchString(line) {
				matched++
			}
			if nonEmpty >= 100 {
				break
			}
		}
		if rest == "" {
			break
		}
	}
	return nonEmpty > 0 && matched*10 >= nonEmpty*7
}

func filterReadNumbered(full string) string {
	lines := strings.Split(full, "\n")
	if len(lines) <= 180 {
		return ""
	}
	var out []string
	out = append(out, lines[:120]...)
	out = append(out, fmt.Sprintf("... [%d lines omitted] ...", len(lines)-180))
	out = append(out, lines[len(lines)-60:]...)
	return strings.Join(out, "\n")
}

func matchDedupLog(_, full string) bool {
	if strings.Count(full, "\n") < 4 {
		return false
	}
	nonEmpty := 0
	prev := ""
	run := 0
	for rest := full; ; {
		var line string
		if idx := strings.IndexByte(rest, '\n'); idx >= 0 {
			line = rest[:idx]
			rest = rest[idx+1:]
		} else {
			line = rest
			rest = ""
		}
		if strings.TrimSpace(line) != "" {
			nonEmpty++
			if line == prev {
				run++
			} else {
				prev = line
				run = 1
			}
			if nonEmpty >= 5 && run >= 3 {
				return true
			}
		}
		if rest == "" {
			break
		}
	}
	return false
}

func filterDedupLog(full string) string {
	const maxLines = 2000
	lines := strings.Split(full, "\n")
	var out []string
	collapsed := false
	for i := 0; i < len(lines); {
		if len(out) >= maxLines {
			out = append(out, fmt.Sprintf("... [%d more lines]", len(lines)-i))
			break
		}
		line := lines[i]
		if strings.TrimSpace(line) == "" {
			out = append(out, line)
			i++
			continue
		}
		j := i + 1
		for j < len(lines) && lines[j] == line {
			j++
		}
		count := j - i
		if count >= 3 {
			out = append(out, fmt.Sprintf("%s [x%d]", line, count))
			collapsed = true
		} else {
			for k := i; k < j; k++ {
				out = append(out, lines[k])
			}
		}
		i = j
	}
	if !collapsed {
		return ""
	}
	return strings.Join(out, "\n")
}

func matchSmartTruncate(_, full string) bool {
	return strings.Count(full, "\n")+1 >= 300
}

func filterSmartTruncate(full string) string {
	const (
		headCount = 150
		maxOut    = 299
	)
	lines := strings.Split(full, "\n")
	if len(lines) < 300 {
		return ""
	}
	out := make([]string, 0, maxOut+1)
	out = append(out, lines[:headCount]...)
	omitted := 0
	for _, line := range lines[headCount:] {
		if len(out) < maxOut && rtkDeclLineRe.MatchString(line) {
			out = append(out, line)
		} else {
			omitted++
		}
	}
	if omitted == 0 {
		return ""
	}
	out = append(out, fmt.Sprintf("[%d more lines]", omitted))
	return strings.Join(out, "\n")
}
