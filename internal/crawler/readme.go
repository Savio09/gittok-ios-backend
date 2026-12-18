package crawler

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// Preserve exact spans, including indentation and Windows line endings.
// Only a complete fenced block or indented RST code directive supplies usage.
func readmeEvidence(f SourceFile) (purpose, example Witness) {
	if !utf8.ValidString(f.Content) {
		return
	}
	lines := strings.SplitAfter(f.Content, "\n")
	offsets := make([]int, len(lines)+1)
	for i, l := range lines {
		offsets[i+1] = offsets[i] + len(l)
	}
	text := func(i int) string { return strings.TrimSpace(lines[i]) }
	span := func(a, b int, kind string) Witness {
		start := offsets[a]
		quote := strings.TrimRight(f.Content[start:offsets[b]], "\r\n")
		if len(quote) > 1024 || quote == "" || (f.Truncated && offsets[b] == len(f.Content) && !strings.HasSuffix(f.Content, "\n")) {
			return Witness{}
		}
		return Witness{Kind: WitnessSpan, Path: f.Path, Start: start, End: start + len(quote), Quote: quote, Construct: kind}
	}
	heading := func(i int) bool {
		t := text(i)
		return strings.HasPrefix(t, "#") || len(t) >= 3 && strings.Trim(t, "=-~^*") == ""
	}
	indented := func(i int) bool { return strings.HasPrefix(lines[i], " ") || strings.HasPrefix(lines[i], "\t") }
	fence := func(t string) bool { return strings.HasPrefix(t, "~~~") || strings.HasPrefix(t, "```") }
	inComment := false
	best := 0
	for i := 0; i < len(lines); {
		t := text(i)
		if inComment || strings.Contains(t, "<!--") {
			inComment = !strings.Contains(t, "-->")
			i++
			continue
		}
		if t == "" || heading(i) {
			i++
			continue
		}
		directive := strings.HasPrefix(t, ".. code-block::") || strings.HasPrefix(t, ".. code::")
		if fence(t) || directive {
			i++
			for i < len(lines) && text(i) == "" {
				i++
			}
			a := i
			if fence(t) {
				marker := t[:len(t)-len(strings.TrimLeft(t, t[:1]))]
				for i < len(lines) && !(strings.HasPrefix(text(i), marker) && strings.Trim(text(i), t[:1]) == "") {
					i++
				}
				if i == len(lines) {
					break
				}
			} else {
				for i < len(lines) && (indented(i) || text(i) == "") {
					i++
				}
				if i == len(lines) && f.Truncated {
					break
				}
			}
			b := i
			if fence(t) {
				i++
			}
			for b > a && text(b-1) == "" {
				b--
			}
			// Check the whole block before selecting a shorter passage. Never
			// promote an installer just because it contains command flags.
			if a >= b || setupBlock(f.Content[offsets[a]:offsets[b]]) {
				continue
			}
			// Prefer a complete interactive example with its printed result.
			// Subscribing a listener without showing the event is only setup.
			for j := a; j < b; j++ {
				if !strings.HasPrefix(text(j), ">>> ") || !strings.Contains(text(j), "(") {
					continue
				}
				k := j + 1
				for k < b && strings.HasPrefix(text(k), "...") {
					k++
				}
				if k == b || text(k) == "" || strings.HasPrefix(text(k), ">>>") ||
					strings.HasPrefix(text(k), "<") || strings.HasPrefix(text(k), "Traceback") {
					continue
				}
				end := k + 1
				for end < b && text(end) != "" && !strings.HasPrefix(text(end), ">>>") {
					end++
				}
				start := j
				// Include nearby assignments referenced by the expression, but
				// stop at the preceding paragraph or unrelated output.
				for start > a && end-start < 10 && strings.HasPrefix(text(start-1), ">>> ") {
					start--
				}
				if end-start <= 10 && usageScore(lines[j]) > 0 && span(start, end, "readme.example").Quote != "" {
					a, b = start, end
					break
				}
			}
			if b-a > 10 && usageScore(f.Content[offsets[a]:offsets[a+5]]) == 0 {
				// Find the operation after a long preamble of imports.
				for a < b && usageScore(lines[a]) == 0 {
					a++
				}
			}
			end := min(b, a+10)
			definition := ""
			for j := a; j < end; j++ {
				if name, ok := strings.CutPrefix(text(j), "def "); ok {
					definition, _, _ = strings.Cut(name, "(")
					continue
				}
				if definition != "" {
					if strings.Contains(text(j), "("+definition+")") && usageScore(lines[j]) > 0 {
						end = j + 1
						break
					}
					continue
				}
				if j-a >= 3 && text(j) == "" && usageScore(f.Content[offsets[a]:offsets[j]]) > 0 {
					end = j
					break
				}
			}
			sample := span(a, end, "readme.example")
			if score := usageScore(sample.Quote); score > best {
				best = score
				example = sample
			}
			continue
		}
		a := i
		i++
		for i < len(lines) && text(i) != "" && !heading(i) && !fence(text(i)) && !strings.HasPrefix(text(i), ".. ") && !strings.Contains(text(i), "<!--") {
			i++
		}
		if purpose.Quote != "" || i == a+1 && i < len(lines) && heading(i) && !strings.HasPrefix(text(i), "#") {
			continue
		}
		passage := span(a, i, "readme.quote")
		if usefulProse(passage.Quote) {
			purpose = passage
			// A short tagline can be jargon. Keep the adjacent use case
			// with it, without drifting into installation or another heading.
			if strings.HasPrefix(t, "> ") && len(passage.Quote) < 80 && i+1 < len(lines) && text(i) == "" {
				next := strings.ToLower(text(i + 1))
				if strings.HasPrefix(next, "useful for ") || strings.HasPrefix(next, "use it ") || strings.HasPrefix(next, "use this ") {
					if combined := span(a, i+2, "readme.quote"); len(combined.Quote) <= 300 && usefulProse(combined.Quote) && !strings.Contains(combined.Quote, "<!--") {
						purpose = combined
					}
				}
			}
		}
	}
	return
}

var linkOnly = regexp.MustCompile("\\[[^\\]\\n]+\\]\\([^\\n)]*\\)")
var commandFlag = regexp.MustCompile("[ \\t]--[a-zA-Z][a-zA-Z0-9-]*")
var callSyntax = regexp.MustCompile("[a-zA-Z_$][a-zA-Z0-9_$]*\\(.*\\)")

func usefulProse(quote string) bool {
	t := strings.ToLower(strings.TrimSpace(quote))
	if len(strings.Fields(t)) < 2 || strings.Trim(linkOnly.ReplaceAllString(t, ""), " .!_*·|\t\r\n") == "" {
		return false
	}
	for _, prefix := range []string{".. ", ":", "<", "![", "[!", "> [!", "|", "+--", "$", "http://", "https://", "- [", "* [", "install ", "npm ", "pip "} {
		if strings.HasPrefix(t, prefix) {
			return false
		}
	}
	return !strings.Contains(t, "shields.io") && !strings.Contains(t, "/badge.svg") && !strings.Contains(t, "]:") && !strings.Contains(t, "<img")
}

func usageScore(sample string) int {
	score := 0
	for _, line := range strings.Split(sample, "\n") {
		t := strings.TrimPrefix(strings.TrimSpace(line), "$ ")
		if t == "" || strings.HasPrefix(t, "#") && !strings.HasPrefix(t, "# =>") {
			continue
		}
		if strings.HasPrefix(t, "import ") || strings.HasPrefix(t, "from ") || strings.HasPrefix(t, "def ") || strings.HasPrefix(t, "func ") || strings.HasPrefix(t, "function ") {
			continue
		}
		if strings.Contains(t, " install ") || strings.HasPrefix(t, "git clone ") || strings.HasPrefix(t, "sudo ") || strings.HasPrefix(t, "cd ") {
			return 0
		}
		switch {
		case strings.Contains(t, "//=>") || strings.Contains(t, "# =>") || strings.HasPrefix(t, ">>> ") && strings.Contains(t, "("):
			score = max(score, 5)
		case strings.Contains(t, "print(") || strings.Contains(t, "console.log(") || strings.HasPrefix(t, "curl "):
			score = max(score, 4)
		case callSyntax.MatchString(t) || strings.Contains(t, " | ") && strings.HasPrefix(t, "echo "):
			score = max(score, 2)
		case commandFlag.MatchString(t) || strings.HasPrefix(strings.TrimSpace(line), "$ "):
			score = max(score, 1)
		}
	}
	return score
}

// An installation or deployment recipe belongs outside the behavior example.
// No excerpt is a command recommendation or permission to run repository code.
func setupBlock(block string) bool {
	for _, line := range strings.Split(strings.ToLower(block), "\n") {
		t := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "$ "))
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		for _, prefix := range []string{
			"sudo ", "rm ", "chmod ", "chown ", "git clone ", "git checkout ", "cd ", "source ", "export ",
			"docker run ", "docker compose ", "docker-compose ", "docker build ", "kubectl ", "wget ",
			"bash ", "sh ", "brew ", "apt ", "apt-get ", "pnpm add ", "yarn add ", "cargo add ", "go get ",
		} {
			if strings.HasPrefix(t, prefix) {
				return true
			}
		}
		for _, part := range []string{" install ", " -m venv ", "/install.sh", ".ps1", "$env:", "| sh", "|sh", "| bash", "|bash", "| sudo", "<(", "$(", "--privileged", "--security-opt", "_api_key", "_token="} {
			if strings.Contains(t, part) {
				return true
			}
		}
		if strings.HasPrefix(t, "curl ") && (strings.ContainsAny(t, "|>\\") || strings.Contains(t, " -o ")) {
			return true
		}
	}
	return false
}
