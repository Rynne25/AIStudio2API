package tokensaver

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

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
