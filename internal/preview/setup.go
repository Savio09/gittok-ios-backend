package preview

import (
	"context"
	"encoding/json"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/pelletier/go-toml/v2"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/crawler"
)

// SetupGuide deliberately has its own evidence budget. Installation is a
// different question from how the project works and must not displace usage.
func SetupGuide(ctx context.Context, in Input) []apimodel.SetupStep {
	if in.Coverage.IdentityUnverified || in.Coverage.AnalysisIncomplete || !ValidIdentity(in.Repo.Owner, in.Repo.Name) || !in.Inspection.Revision.Resolved {
		return nil
	}
	var steps []apimodel.SetupStep
	for _, f := range in.Inspection.Files {
		if ctx.Err() != nil {
			return nil
		}
		if f.Truncated || !contributionReadConsistent(f) || len(f.Content) > 128<<10 || !utf8.ValidString(f.Content) {
			continue
		}
		p := strings.ToLower(f.Path)
		var candidates []setupLine
		switch {
		case p == "pyproject.toml" || p == "cargo.toml" || p == "package.json":
			candidates = manifestRequirements(p, f.Content)
		case setupDocument.MatchString(p):
			candidates = documentSteps(in.Repo.Name, p, f.Content)
		case testWorkflow.MatchString(p):
			candidates = workflowCheck(f.Content)
		}
		for _, c := range candidates {
			if c.start < 0 || c.end > len(f.Content) || c.end <= c.start || c.end-c.start > 1024 {
				continue
			}
			src, quote, err := fileSource(in, crawler.Witness{Kind: crawler.WitnessSpan, Path: f.Path, Start: c.start, End: c.end, Quote: f.Content[c.start:c.end]})
			if err == nil && quote != "" && src.Lines != "" {
				steps = append(steps, apimodel.SetupStep{Kind: c.kind, Text: c.text, Windows: c.windows, Source: src})
			}
		}
	}
	return SelectSetup(steps)
}

// SelectSetup keeps a single bounded path. Prefer upstream development
// instructions over a CI example, and an actionable step over a heading.
func SelectSetup(steps []apimodel.SetupStep) []apimodel.SetupStep {
	steps = append([]apimodel.SetupStep(nil), steps...)
	// A file-order change in a cached inventory cannot change the guide.
	sort.SliceStable(steps, func(i, j int) bool {
		a, b := steps[i].Source.Ref, steps[j].Source.Ref
		if strings.Count(a, "/") != strings.Count(b, "/") {
			return strings.Count(a, "/") < strings.Count(b, "/")
		}
		return a < b
	})
	best := map[string]apimodel.SetupStep{}
	for _, step := range steps {
		old, ok := best[step.Kind]
		if !ok || (step.Windows != "" && old.Windows == "") {
			best[step.Kind] = step
		}
	}
	if _, ok := best["test"]; ok {
		delete(best, "ci")
		if strings.EqualFold(best["guide"].Text, "Testing") || strings.EqualFold(best["guide"].Text, "Running tests") {
			delete(best, "guide")
		}
	}
	if best["test"].Text != "" || best["ci"].Text != "" {
		delete(best, "suite")
	}
	if best["prepare"].Text != "" || best["install"].Text != "" {
		delete(best, "guide")
	}
	var out []apimodel.SetupStep
	for _, kind := range []string{"runtime", "requirements", "environment", "prepare", "test", "ci", "suite", "install", "guide", "contribution"} {
		if v, ok := best[kind]; ok {
			out = append(out, v)
		}
	}
	return out
}

type setupLine struct {
	kind, text, windows string
	start, end          int
}

var (
	versionRange  = regexp.MustCompile(`^[0-9~^><=][0-9.*^>=<~! ,|]{0,44}$`)
	manifestLine  = regexp.MustCompile(`(?m)^[ \t]*(requires-python|rust-version)[ \t]*=[ \t]*["']([^"'\r\n]+)["'][ \t]*(?:#[^\n]*)?\r?$`)
	nodeLine      = regexp.MustCompile(`"node"\s*:\s*"([^"]+)"`)
	setupDocument = regexp.MustCompile(`^(?:(?:docs?|\.github)/)?(?:readme(?:[-_.](?:hacking|dev|development))?|contributing|hacking|development|develop|setup|installation|install|getting[-_]started|testing|building|quickstart)(?:\.(?:md|rst|txt|mdx))?$`)
	testWorkflow  = regexp.MustCompile(`^\.github/workflows/(?:ci|test|tests|python-app|main)\.ya?ml$`)
)

// Read typed values first. A coincidental string in an example or an
// unrelated TOML table cannot provide the citation.
func manifestRequirements(path, body string) []setupLine {
	var value, language string
	var suite []setupLine
	var match []int
	if path == "package.json" {
		var doc map[string]json.RawMessage
		if json.Unmarshal([]byte(body), &doc) != nil || strings.Count(body, "\"engines\"") != 1 {
			return nil
		}
		var engines map[string]string
		if json.Unmarshal(doc["engines"], &engines) != nil {
			return nil
		}
		value, language = engines["node"], "Node.js"
		matches := nodeLine.FindAllStringSubmatchIndex(body, 2)
		if len(matches) != 1 {
			return nil
		}
		match = matches[0]
	} else {
		var doc map[string]any
		if toml.Unmarshal([]byte(body), &doc) != nil {
			return nil
		}
		if path == "pyproject.toml" {
			suite = toxSuite(doc, body)
		}
		table, key := "project", "requires-python"
		language = "Python"
		if path == "cargo.toml" {
			language, table, key = "Rust", "package", "rust-version"
			if workspace, ok := doc["workspace"].(map[string]any); ok && doc[table] == nil {
				doc = workspace
			}
		}
		project, _ := doc[table].(map[string]any)
		value, _ = project[key].(string)
		matches := manifestLine.FindAllStringSubmatchIndex(body, 2)
		if len(matches) != 1 || body[matches[0][2]:matches[0][3]] != key {
			return suite
		}
		match = matches[0]
	}
	if !versionRange.MatchString(value) || body[match[len(match)-2]:match[len(match)-1]] != value {
		return nil
	}
	if language == "Rust" {
		value = ">=" + value
	}
	return append(suite, setupLine{kind: "runtime", text: language + " " + value, start: match[0], end: match[1]})
}

var (
	contributionLead = regexp.MustCompile("(?i)^(?:the kinds of submissions|we (?:especially )?(?:welcome|encourage|accept) (?:pull requests|contributions|patches)|please (?:open an issue|include tests|add tests|run the tests))\\b")
	plainNote        = regexp.MustCompile("^[a-zA-Z0-9 ,.'()!?-]+$")
	packageInstall   = regexp.MustCompile(`^(?:(?:python3? -m )?pip3? install|npm (?:i|install)|pnpm add|yarn add|bun add|cargo install) ((?:@[a-zA-Z0-9_-]+/)?[a-zA-Z0-9][a-zA-Z0-9._-]{0,70})$`)
	prepareProject   = regexp.MustCompile(`^(?:make (?:bootstrap|init|setup|dev|install)|npm ci|(?:yarn|pnpm|npm|bun) install|uv sync(?: --(?:dev|locked|frozen))?|poetry install|(?:python3? -m )?pip install (?:-e \.(?:\[(?:dev|test)\])?|-r requirements(?:-dev)?\.txt))$`)
	testProject      = regexp.MustCompile(`^(?:make (?:test|check|tests)|(?:pnpm|npm|yarn|bun) (?:run )?test|(?:uv run |poetry run |python3? -m )?(?:pytest|tox|unittest(?: discover)?)|cargo test|go test \./\.\.\.)$`)
	setupHeading     = regexp.MustCompile(`(?i)^(?:install(?:ation|ing)?|setup|requirements|prerequisites|getting started|quick start|quickstart|development|building|build from source|running tests|testing)(?: [[:alnum:]_.-]+){0,3}$`)
	windowsScript    = regexp.MustCompile(`^\.\\(bootstrap|test|setup|install|check|tests)\.ps1$`)
)

func workflowCheck(body string) []setupLine {
	offset := 0
	for _, raw := range strings.SplitAfter(body, "\n") {
		line := strings.TrimSpace(raw)
		if command, ok := strings.CutPrefix(strings.TrimPrefix(line, "- "), "run: "); ok && testProject.MatchString(command) {
			return []setupLine{{kind: "ci", text: command, start: offset, end: offset + len(strings.TrimRight(raw, "\r\n"))}}
		}
		offset += len(raw)
	}
	return nil
}

func documentSteps(name, path, body string) []setupLine {
	lines := strings.SplitAfter(body, "\n")
	steps := map[string]setupLine{}
	var results []setupLine
	offset := 0
	development := !strings.HasPrefix(path, "readme.") || strings.Contains(path, "hacking")
	section := development
	inComment, platforms := false, false
	fence := ""
	for i, raw := range lines {
		start := offset
		offset += len(raw)
		t := strings.TrimSpace(raw)
		if inComment || strings.Contains(t, "<!--") {
			inComment = !strings.Contains(t, "-->")
			continue
		}
		if strings.HasPrefix(t, "~~~") || strings.HasPrefix(t, "```") {
			if fence == "" {
				fence = t[:3]
			} else if strings.HasPrefix(t, fence) {
				fence = ""
			}
			continue
		}
		if len(t) == 0 || len(t) > 1024 {
			platforms = false
			continue
		}
		end := start + len(strings.TrimRight(raw, "\r\n"))
		add := func(kind, text, windows string) {
			if _, exists := steps[kind]; !exists {
				step := setupLine{kind, text, windows, start, end}
				steps[kind] = step
				results = append(results, step)
			}
		}
		if fence == "" {
			if section {
				if requirements := requirementsInLine(t); requirements != "" {
					add("requirements", requirements, "")
				}
			}
			if demoLink.MatchString(t) {
				add("guide", "Play in a browser via the README", "")
			}
			if strings.HasPrefix(t, "#") {
				if method := zeroInstall.FindStringSubmatch(t); method != nil && section {
					// A linked example can be a multi-line recipe. Cite it, never flatten it.
					for j := range results {
						if results[j].kind == "guide" {
							results[j] = setupLine{"guide", "Try the " + method[1] + " example without installing", "", start, end}
						}
					}
				}
			}
			next := ""
			if i+1 < len(lines) {
				next = strings.TrimSpace(lines[i+1])
			}
			if strings.HasPrefix(t, "#") || (len(next) >= 3 && strings.Trim(next, "=-~^") == "") {
				title := strings.TrimSpace(strings.Trim(t, "#"))
				section = setupHeading.MatchString(title)
				if section && !strings.HasPrefix(strings.ToLower(title), "install") {
					add("guide", title, "")
				}
				continue
			}
			if development && (i == 0 || strings.TrimSpace(lines[i-1]) == "") && contributionLead.MatchString(t) {
				// A complete, short paragraph. Keep the author's wording and link
				// both lines for a wrapped sentence.
				last := i
				for last+1 < len(lines) && last < i+3 && strings.TrimSpace(lines[last+1]) != "" {
					last++
				}
				if last+1 == len(lines) || strings.TrimSpace(lines[last+1]) == "" {
					paragraph := strings.Join(lines[i:last+1], "")
					text := strings.Join(strings.Fields(paragraph), " ")
					if len(text) <= 225 && plainNote.MatchString(text) && strings.HasSuffix(text, ".") {
						end = start + len(strings.TrimRight(paragraph, "\r\n"))
						add("contribution", contributionAction(text), "")
					}
				}
				continue
			}
			if development && strings.HasPrefix(t, "|") {
				cells := strings.Split(strings.Trim(t, "|"), "|")
				if len(cells) == 3 {
					left, right := strings.TrimSpace(cells[1]), strings.TrimSpace(cells[2])
					if left == "Linux" && right == "Windows" {
						platforms = true
						continue
					}
					if platforms {
						cmd, ps := strings.Trim(left, "`"), strings.Trim(right, "`")
						if m := windowsScript.FindStringSubmatch(ps); m != nil && cmd == "make "+m[1] {
							if prepareProject.MatchString(cmd) {
								add("prepare", cmd, ps)
							}
							if testProject.MatchString(cmd) {
								add("test", cmd, ps)
							}
						}
					}
				}
				continue
			}
		}
		cmd := strings.TrimPrefix(t, "$ ")
		if m := packageInstall.FindStringSubmatch(cmd); m != nil && (section || strings.EqualFold(m[1], name)) {
			add("install", cmd, "")
		}
		if section && versionedVenv.MatchString(cmd) {
			add("environment", cmd, "")
			// Preserve the full sequence. A later command by itself would
			// point to a virtual environment that may not exist.
			if i+2 < len(lines) {
				prepare := strings.TrimSpace(lines[i+1])
				test := strings.TrimSpace(lines[i+2])
				if venvInstall.MatchString(prepare) && venvTest.MatchString(test) {
					start = offset
					end = start + len(strings.TrimRight(lines[i+1], "\r\n"))
					add("prepare", prepare, "")
					start = offset + len(lines[i+1])
					end = start + len(strings.TrimRight(lines[i+2], "\r\n"))
					add("test", test, "")
				}
			}
		}
		if section && prepareProject.MatchString(cmd) {
			add("prepare", cmd, "")
		}
		if (section || development) && testProject.MatchString(cmd) {
			add("test", cmd, "")
		}
	}
	return results
}
