package tokensaver

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
)

func referenceSimhash64(s string) uint64 {
	var counts [64]int
	words := strings.Fields(s)
	addHash := func(h uint64) {
		for b := range 64 {
			if (h>>b)&1 == 1 {
				counts[b]++
			} else {
				counts[b]--
			}
		}
	}
	if len(words) >= 6 {
		for i := 0; i+2 < len(words); i++ {
			shingle := words[i] + " " + words[i+1] + " " + words[i+2]
			addHash(hashShingle64(shingle))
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
		if counts[b] > 0 {
			out |= 1 << b
		}
	}
	return out
}

func TestComputeSimhash64MatchesReference(t *testing.T) {
	cases := []string{
		"",
		"abc",
		"one two three four five",
		"one two three four five six",
		"  leading\t\ntabs\r\n  and   multiple   spaces  across   lines  here ",
		"Tiếng Việt có dấu và\u00a0non-breaking space cùng nhiều từ khác nhau để kiểm tra",
		strings.Repeat("alpha beta gamma delta epsilon zeta ", 200),
		strings.Repeat("nospacecontinuousidentifier", 120),
	}
	for i, tc := range cases {
		got := computeSimhash64(tc)
		want := referenceSimhash64(tc)
		if got != want {
			t.Fatalf("case %d mismatch: got=%016x want=%016x", i, got, want)
		}
	}
}

func TestCompactDescriptionMatchesReference(t *testing.T) {
	refRe := regexp.MustCompile(`\s+`)
	refCompact := func(s string, maxChars int) string {
		collapsed := strings.TrimSpace(refRe.ReplaceAllString(s, " "))
		if len([]rune(collapsed)) <= maxChars {
			return collapsed
		}
		keep := max(1, maxChars-3)
		runes := []rune(collapsed)
		trimmed := strings.TrimRight(string(runes[:keep]), " \t\r\n")
		return trimmed + "..."
	}

	cases := []struct {
		in  string
		max int
	}{
		{"", 120},
		{"   \t\n  ", 120},
		{"Clean ASCII description.", 120},
		{"  Leading  and\t\nmultiple   spaces  ", 120},
		{"Exact length 10", 15},
		{"Just one over!", 13},
		{strings.Repeat("word ", 60), 120},
		{"Tiếng Việt có   nhiều   khoảng\ttrắng   và dấu thanh điệu dài quá giới hạn ký tự", 30},
		{"   foo   bar   baz   ", 11},
		{"abc   ", 3},
	}
	for i, tc := range cases {
		got := compactDescription(tc.in, tc.max)
		want := refCompact(tc.in, tc.max)
		if got != want {
			t.Fatalf("case %d (%q, %d): got=%q want=%q", i, tc.in, tc.max, got, want)
		}
	}
}

func TestRTKMatchersFastGuards(t *testing.T) {
	if !matchBuildOutput("  Compiling serde v1.0.0\n", "") {
		t.Fatal("expected matchBuildOutput to match Compiling")
	}
	if !matchBuildOutput("npm warn deprecated foo\n", "") {
		t.Fatal("expected matchBuildOutput to match npm warn")
	}
	if matchBuildOutput("plain code line without build markers\n", "") {
		t.Fatal("unexpected matchBuildOutput false positive")
	}
	if !matchTsc("src/app.ts(10,4): error TS2322: Type 'string' is not assignable\n", "") {
		t.Fatal("expected matchTsc positive")
	}
	if !matchTree("├── cmd/\n└── internal/\n", "") {
		t.Fatal("expected matchTree positive")
	}
	if !matchFind("", "src/a.go\nsrc/b.go\nsrc/c.go\n") {
		t.Fatal("expected matchFind positive")
	}
	if matchFind("", "not a path line\nsrc/b.go\nsrc/c.go\n") {
		t.Fatal("expected matchFind negative")
	}
	var numbered strings.Builder
	for i := 1; i <= 260; i++ {
		fmt.Fprintf(&numbered, "%4d|line %d\n", i, i)
	}
	if !matchReadNumbered("", numbered.String()) {
		t.Fatal("expected matchReadNumbered positive")
	}
}
