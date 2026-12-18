package preview

import (
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/crawler"
)

// A reading path through one documented ES module. Require the exact package,
// import, published entry, exported name and example call. This is a comparison
// of source passages, never a resolved call graph or an observation of a run.
var moduleImport = regexp.MustCompile("(?m)^[ \\t]*import[ \\t]+([a-zA-Z_$][a-zA-Z0-9_$]{0,63})(?:,[ \\t]*\\{[^}\\n]*\\})?[ \\t]+from[ \\t]+['\"]([@./a-zA-Z0-9_-]+)['\"];?[ \\t]*\\r?$")
var assignment = regexp.MustCompile("^(?:const|let|var)[ \\t]+[a-zA-Z_$][a-zA-Z0-9_$]*[ \\t]*=[ \\t]*")
var moduleExport = regexp.MustCompile("(?m)^export default (?:async )?function ([a-zA-Z_$][a-zA-Z0-9_$]{0,63})\\([^\\n]*\\)[ \\t]*\\{[ \\t]*\\r?$")

func ExampleTrace(in Input, p apimodel.RepoPreview) *apimodel.SourceTrace {
	if in.Repo.ID <= 0 || !in.Repo.Public || in.Repo.ID != p.GitHubID || p.Slug != in.Repo.Owner+"/"+in.Repo.Name ||
		!in.Inspection.Revision.Resolved || len(in.Inspection.Paths) < 2 {
		return nil
	}
	for _, section := range p.Sections {
		if section.Kind != apimodel.SectionHow {
			continue
		}
		for _, claim := range section.Claims {
			if claim.Label != "Usage example" || claim.EvidenceStatus != apimodel.EvidenceSupported || claim.Excerpt == "" || !moduleImport.MatchString(claim.Excerpt) {
				continue
			}
			if ValidateClaim(in, claim) != nil {
				return nil
			}
			return moduleTrace(in, p, claim)
		}
	}
	return nil
}

// Resolve only the simple root export shapes. A conditional export with a
// separate import target, a subpackage or an unreadable manifest is ambiguous.
func moduleEntry(manifest string) (string, string) {
	var m struct {
		Name    string
		Main    string
		Exports json.RawMessage
	}
	if json.Unmarshal([]byte(manifest), &m) != nil || m.Name == "" {
		return "", ""
	}
	file := m.Main
	if len(m.Exports) > 0 {
		if json.Unmarshal(m.Exports, &file) != nil {
			var targets map[string]string
			if json.Unmarshal(m.Exports, &targets) != nil {
				return "", ""
			}
			for key := range targets {
				if key != "types" && key != "default" {
					return "", ""
				}
			}
			file = targets["default"]
		}
		if !strings.HasPrefix(file, "./") {
			return "", ""
		}
	}
	file = strings.TrimPrefix(file, "./")
	if path.Clean(file) != file || strings.HasPrefix(file, "/") || strings.HasPrefix(file, "../") || strings.Contains(file, "\\") || strings.IndexFunc(file, unicode.IsControl) >= 0 ||
		(path.Ext(file) != ".js" && path.Ext(file) != ".mjs") {
		return "", ""
	}
	return m.Name, file
}

// Values are reported only for simple literal options and assertions. Do
// not infer what a nested expression or an escaped string evaluates to.
var optionValue = regexp.MustCompile("^[ \\t]*([a-zA-Z][a-zA-Z0-9_]{0,35}):[ \\t]*(true|false|[0-9]+|'[^'\\\\]{1,24}'|\"[^\"\\\\]{1,24}\"),[ \\t]*$")
var assertionValues = regexp.MustCompile("^assert\\.(?:strictEqual|equal)\\(([a-zA-Z_$][a-zA-Z0-9_$]*)\\(('([^'\\\\]{1,60})')\\),[ \\t]*'([^'\\\\]{1,60})'\\);?$")

func moduleTrace(in Input, p apimodel.RepoPreview, c apimodel.Claim) *apimodel.SourceTrace {
	// Apply the same duplicate, unavailable, revision and secret checks as
	// normal file citations. Never send entire files to a client.
	files := map[string]string{}
	for _, f := range in.Inspection.Files {
		if f.Truncated || !utf8.ValidString(f.Content) {
			continue
		}
		if _, _, err := fileSource(in, crawler.Witness{Path: f.Path}); err == nil {
			files[f.Path] = f.Content
		}
	}
	pkg, entry := moduleEntry(files["package.json"])
	if pkg == "" || files[entry] == "" {
		return nil
	}
	imports := moduleImport.FindAllStringSubmatch(c.Excerpt, -1)
	exports := moduleExport.FindAllStringSubmatchIndex(files[entry], 2)
	if len(imports) != 1 || imports[0][2] != pkg || len(exports) != 1 || strings.Count(files[entry], "export default ") != 1 {
		return nil
	}
	name := imports[0][1]
	exp := exports[0]
	content := files[entry]
	if content[exp[2]:exp[3]] != name {
		return nil
	}
	var a, b int
	if _, err := fmt.Sscanf(c.Source.Lines, "%d-%d", &a, &b); err != nil || a < 1 || b < a || b-a > 9 {
		return nil
	}
	call := 0
	for i, line := range strings.Split(c.Excerpt, "\n") {
		if strings.HasPrefix(assignment.ReplaceAllString(strings.TrimSpace(line), ""), name+"(") && i > 0 {
			call = a + i
			break
		}
	}
	if call == 0 {
		return nil
	}
	sample := apimodel.TraceBlock{
		Path: c.Source.Ref, Start: a, End: b, Code: c.Excerpt, Symbol: name,
		FocusStart: call, FocusEnd: call, Title: "Start with the input",
		Explanation: "The README imports " + name + " from " + pkg + ". Look at the value between the parentheses, then follow it into the function.",
	}
	start := 1 + strings.Count(content[:exp[0]], "\n")
	lines := strings.Split(content[exp[0]:], "\n")
	end := min(len(lines), 12)
	for i := 1; i < end; i++ {
		if strings.TrimRight(lines[i], " \t\r") == "}" {
			end = i + 1
			break
		}
	}
	for end > 1 && (strings.TrimSpace(lines[end-1]) == "" || len(strings.Join(lines[:end], "\n")) > 1024) {
		end--
	}
	if end < 2 {
		return nil
	}
	code := strings.Join(lines[:end], "\n")
	body := apimodel.TraceBlock{
		Path: entry, Start: start, End: start + end - 1, Code: code, Symbol: name,
		FocusStart: start, FocusEnd: start, Title: "Inside " + name,
		Explanation: entry + " is the package entry point. Its default export has the same name as the call in the example.",
	}
	// Highlight parameter checks or a return statement when the code has
	// them. Do not speculate about a result from a partial function body.
	for i, line := range lines[:end] {
		if i > 0 && strings.Contains(line, "throw new TypeError(") && strings.Contains(lines[i-1], "typeof ") {
			body.FocusStart, body.FocusEnd = start+i-1, start+i
			body.Explanation = "The function checks the input type here. A value that fails the check leads to a TypeError before the rest of the function runs."
			break
		}
		if i > 0 && strings.HasPrefix(strings.TrimSpace(line), "return ") {
			body.FocusStart, body.FocusEnd = start+i, start+i
			body.Explanation = "Compare the input to " + name + " with the expression after return. This is the value the function gives back to its caller."
			break
		}
	}
	// When a call has a short options literal, show the concrete settings
	// beside the example instead of making an input guard the whole lesson.
	for i := 1; i+2 < end; i++ {
		if strings.TrimSpace(lines[i]) != "options = {" || !strings.Contains(lines[0], ", options)") {
			continue
		}
		first, second := optionValue.FindStringSubmatch(lines[i+1]), optionValue.FindStringSubmatch(lines[i+2])
		if first == nil || second == nil || first[1] == second[1] {
			continue
		}
		body.Title = "Compare the options"
		body.Explanation = fmt.Sprintf("Compare the README result with these settings. The code sets %s to %s and %s to %s.", first[1], first[2], second[1], second[2])
		body.FocusStart, body.FocusEnd = start+i+1, start+i+2
		break
	}
	blocks := []apimodel.TraceBlock{sample, body}
	if check, ok := moduleAssertion(files, entry, name); ok {
		blocks = append(blocks, check)
	} else {
		blocks[1].Contribution = "Try the documented call with one different input. Write down the expected result before changing the implementation."
	}
	return &apimodel.SourceTrace{Origin: "documented_example", Slug: p.Slug, RepoID: p.GitHubID, Commit: in.Inspection.Revision.Ref,
		Title: "Follow " + name + " from example to source", Tracked: len(in.Inspection.Paths), Indexed: len(files), Partial: true, Blocks: blocks}
}

func moduleAssertion(files map[string]string, entry, name string) (apimodel.TraceBlock, bool) {
	for _, file := range []string{"test.js", "test/index.js", "test.mjs", "index.test.js"} {
		content := files[file]
		relative := "./" + entry
		if strings.HasPrefix(file, "test/") {
			relative = "../" + entry
		}
		imported := false
		for _, m := range moduleImport.FindAllStringSubmatch(content, -1) {
			if m[1] == name && m[2] == relative {
				imported = true
				break
			}
		}
		if !imported {
			continue
		}
		lines := strings.Split(content, "\n")
		for i, line := range lines {
			t := strings.TrimSpace(line)
			last, symbol := i, "assert"
			switch {
			case strings.HasPrefix(t, "assert.equal("+name+"("), strings.HasPrefix(t, "assert.strictEqual("+name+"("):
				if !strings.Contains(t, "), ") || !strings.HasSuffix(strings.TrimSuffix(t, ";"), ")") {
					continue
				}
			case t == "t.is(" && i+3 < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i+1]), name+"("):
				if !strings.HasSuffix(strings.TrimSpace(lines[i+1]), "),") || strings.TrimSpace(lines[i+2]) == "" || strings.TrimSuffix(strings.TrimSpace(lines[i+3]), ";") != ")" {
					continue
				}
				last, symbol = i+3, "t.is"
			default:
				continue
			}
			code := strings.Join(lines[i:last+1], "\n")
			if len(code) > 512 {
				continue
			}
			explanation := "The first argument calls " + name + ". The second is the expected value. GitTok hasn’t run this test."
			if values := assertionValues.FindStringSubmatch(t); values != nil && values[1] == name {
				explanation = fmt.Sprintf("The test expects %s to turn “%s” into “%s”. GitTok hasn’t run this test.", name, values[3], values[4])
			}
			return apimodel.TraceBlock{
				Path: file, Start: i + 1, End: last + 1, Code: code, Symbol: symbol, FocusStart: i + 1, FocusEnd: last + 1,
				Title: "Check the expected result", Explanation: explanation,
				Contribution: "Find a different input in the README. Check whether the tests already cover it before adding a case alongside this one.",
			}, true
		}
	}
	return apimodel.TraceBlock{}, false
}
