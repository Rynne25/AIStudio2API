package tokensaver

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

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
