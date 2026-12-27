package tokensaver

import (
	"fmt"
	"strings"
)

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
