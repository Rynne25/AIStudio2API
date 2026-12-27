package tokensaver

import (
	"encoding/json"
	"regexp"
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

	rtkGitLogRe        = regexp.MustCompile(`(?m)^[*|/\\ ]*commit [0-9a-f]{7,40}$`)
	rtkGitDiffRe       = regexp.MustCompile(`(?m)^(?:diff --(?:git|cc|combined) |@@ |@@@ )`)
	rtkGitStatusRe     = regexp.MustCompile(`(?m)^(?:On branch |nothing to commit|Changes (?:not |to be )|Untracked files:)`)
	rtkGitShortRe      = regexp.MustCompile(`^[ MADRCU?!][ MADRCU?!] \S`)
	rtkTscParenRe      = regexp.MustCompile(`^(.+?)\((\d+),(\d+)\):\s*(error|warning)\s+(TS\d+):\s*(.*)$`)
	rtkTscColonRe      = regexp.MustCompile(`^(.+?):(\d+):(\d+)\s*-\s*(error|warning)\s+(TS\d+):\s*(.*)$`)
	rtkTscGlobalRe     = regexp.MustCompile(`^(error|warning)\s+(TS\d+):\s*(.*)$`)
	rtkVitestHeadRe    = regexp.MustCompile(`"(?:numTotalTests|testResults)":|Tests\s+(?:\d+\s+failed\s*\|\s*)?\d+\s+passed`)
	rtkVitestSumRe     = regexp.MustCompile(`Tests\s+(?:(\d+)\s+failed\s*\|\s*)?(\d+)\s+passed`)
	rtkPHPUnitRe       = regexp.MustCompile(`PHPUnit \d|Tests:\s*\d+,\s*Assertions:\s*\d+|OK \(\d+ tests?,\s*\d+ assertions?\)`)
	rtkCargoResRe      = regexp.MustCompile(`test result:\s*(ok|FAILED)\.`)
	rtkCargoRunRe      = regexp.MustCompile(`running \d+ tests?`)
	rtkPytestHeadRe    = regexp.MustCompile(`=== test session starts ===|\d+\s+(?:failed|passed).*\sin\s+[\d.]+s\s*=+`)
	rtkPytestSumRe     = regexp.MustCompile(`(?m)^=+.*(?:\d+\s+(?:failed|passed|error|skipped)).*=+$`)
	rtkGoTestRe        = regexp.MustCompile(`(?m)(?:^--- (?:FAIL|PASS): Test\w+|^(?:ok|FAIL)\s+\S+/\S*|"Action":"(?:pass|fail|output)","Package":)`)
	rtkMypyRe          = regexp.MustCompile(`(?m)(?:^.+?\.pyi?:\d+(?::\d+)?:\s*(?:error|warning):|^Success:\s+no issues found)`)
	rtkMypyLineRe      = regexp.MustCompile(`^(.+?\.pyi?):(\d+)(?::\d+)?:\s*(error|warning):\s*(.*?)(?:\s+\[([a-z0-9-]+)\])?$`)
	rtkRuffLineRe      = regexp.MustCompile(`^(.+?\.pyi?):(\d+):(\d+):\s*([A-Z]+\d+)\s+(.*)$`)
	rtkBuildRe         = regexp.MustCompile(`(?m)(?:^(?:npm|yarn) (?:warn|WARN|ERR!|error)|^\s*Compiling |^\s*Downloading |^\[ERROR\]|^BUILD (?:SUCCESS|FAILED)|^\s*Finished |^Successfully (?:installed|built)|^ERROR:)`)
	rtkGrepLineRe      = regexp.MustCompile(`^((?:[A-Za-z]:)?[^:\r\n]+):(\d+):(.*)$`)
	rtkTreeRe          = regexp.MustCompile(`[├└]──|│  `)
	rtkTreeSumRe       = regexp.MustCompile(`^\d+\s+director(?:y|ies)(?:,\s*\d+\s+files?)?$`)
	rtkLsTotalRe       = regexp.MustCompile(`(?m)^total \d+$`)
	rtkLsEntryRe       = regexp.MustCompile(`^([-dlbcps][rwx-]{9}\S*)\s+\d+\s+\S+\s+\S+\s+(\d+)\s+\S+\s+\S+\s+\S+\s+(.+)$`)
	rtkSearchListRe    = regexp.MustCompile(`^Result of search in '[^']*' \(total (\d+) files?\):`)
	rtkReadNumRe       = regexp.MustCompile(`^\s*\d+\|`)
	rtkURLSchemeRe     = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*://`)
	rtkTimeRe          = regexp.MustCompile(`^\d{1,2}:\d{2}:\d{2}`)
	rtkDeclLineRe      = regexp.MustCompile(`^\s*(?:import |export |package |func |type |class |def |interface |struct |enum |const |let |var |pub |fn |impl |mod |use |#include |return\b|[{}])`)
	rtkCommitTrailerRe = regexp.MustCompile(`(?i)^(?:Signed-off-by|Co-authored-by|Merge):`)
	rtkWinDriveRe      = regexp.MustCompile(`^[A-Za-z]:[\\/]`)
	rtkDiffStatRe      = regexp.MustCompile(`\d+\s+files?\s+changed`)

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
		prefix, body, _ := stripAntigravityToolEnvelope(orig)
		if len(body) < rtkMinLen || hasMarkerPrefix(body) || isJSONLike(body) {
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
