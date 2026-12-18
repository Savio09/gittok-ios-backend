package preview

import (
	"regexp"
	"strings"
)

// For tools with no local shell command, report the runner and suite the
// manifest pairs, without manufacturing a command from a CI matrix.
func toxSuite(doc map[string]any, body string) []setupLine {
	tool, _ := doc["tool"].(map[string]any)
	tox, _ := tool["tox"].(map[string]any)
	base, _ := tox["env_run_base"].(map[string]any)
	commands, _ := base["commands"].([]any)
	if len(commands) == 0 {
		return nil
	}
	first, _ := commands[0].([]any)
	if len(first) == 0 || first[0] != "pytest" {
		return nil
	}
	start := strings.Index(body, "[tool.tox.env_run_base]")
	if start < 0 {
		return nil
	}
	offset := start
	for _, raw := range strings.SplitAfter(body[start:], "\n") {
		line := strings.TrimSpace(raw)
		if offset > start && strings.HasPrefix(line, "[") {
			break
		}
		if strings.HasPrefix(line, "commands") {
			part := body[offset:]
			if loc := pytestCommand.FindStringIndex(part); loc != nil {
				return []setupLine{{kind: "suite", text: "tox runs pytest", start: offset, end: offset + loc[1]}}
			}
			break
		}
		offset += len(raw)
	}
	return nil
}

var (
	pytestCommand   = regexp.MustCompile(`^([ \t]*commands[ \t]*=[ \t]*\[[ \t]*\[[ \t]*\r?\n?[ \t]*["']pytest["'])`)
	markdownLabel   = regexp.MustCompile(`\[([[:alnum:]._-]+)\]\(https://[^)\s]+\)`)
	versionedTool   = regexp.MustCompile(`\b(?:Rust|cargo-gc|Bun|Node\.js|Zig|CMake|Python|Ruby|Java|Xcode|Go|pnpm|npm|yarn|Gradle|GCC|Clang|Docker) (?:\(stable\)|[0-9]{1,3}(?:\.[0-9]{1,4}){0,2}\+?)`)
	platformVersion = regexp.MustCompile(`^(?:macOS|Windows|Linux|Android|iOS) [0-9][a-zA-Z0-9 ()+./_-]{0,68}$`)
	hardware        = regexp.MustCompile(`^(Processor|CPU|GPU|Memory|RAM|Storage)$`)
	hardwareDetail  = regexp.MustCompile(`^[a-zA-Z0-9 .,+()/:-]{3,95}$`)
	demoLink        = regexp.MustCompile(`(?i)\[(?:play it here!?|play online)\]\(https?://[a-z0-9./_-]+\)`)
	zeroInstall     = regexp.MustCompile(`(?i)\bzero[- ]install (?:via|with) (npm|bun|pnpm|yarn)\b`)
	venvInstall     = regexp.MustCompile("^uv pip install --python \\.venv/bin/python (?:-e (?:\\.|[\"']?\\.\\[(?:dev|tests?|all)\\][\"']?)|-r requirements(?:-dev)?\\.txt)$")
	venvTest        = regexp.MustCompile("^\\.venv/bin/python -m (?:pytest|unittest(?: discover)?)$")
	versionedVenv   = regexp.MustCompile(`^uv venv --python 3\.[0-9]{1,2} \.venv$`)
	optionalHelp    = regexp.MustCompile(`(?:that|this) goal, or ((?:fix|add|support|improve) .+)$`)
)

func requirementsInLine(line string) string {
	if strings.HasPrefix(line, "You need ") || strings.HasPrefix(line, "Requires ") {
		clean := markdownLabel.ReplaceAllString(line, "$1")
		tools := versionedTool.FindAllString(clean, 6)
		if len(tools) >= 2 && !strings.Contains(clean, " or ") {
			return strings.Join(tools, ", ")
		}
	}
	if strings.HasPrefix(line, "|") {
		cells := strings.Split(strings.Trim(line, "|"), "|")
		if len(cells) < 2 {
			return ""
		}
		label := strings.Trim(strings.TrimSpace(cells[0]), "*")
		value := strings.TrimSpace(cells[1])
		if hardware.MatchString(label) && hardwareDetail.MatchString(value) {
			return label + ": " + value
		}
		if platformVersion.MatchString(value) && strings.HasPrefix(value, label+" ") {
			return value
		}
	}
	return ""
}

// A dependent clause about "that goal" loses its antecedent outside the
// guide. Keep only a self-contained action from the same paragraph.
func contributionAction(text string) string {
	if action := optionalHelp.FindStringSubmatch(text); action != nil && !strings.Contains(text, " not ") {
		value := strings.Replace(action[1], ", or ", " or ", 1)
		return strings.ToUpper(value[:1]) + value[1:]
	}
	return text
}
