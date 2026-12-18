package preview

import (
	"fmt"
	"path"
	"regexp"
	"strings"
	"text/scanner"
	"unicode"
	"unicode/utf8"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/crawler"
)

// SourcePair compares a direct call with a uniquely named function in the
// same inspected file. It does not resolve imports, dispatch or build flags.
// A language-specific index or a documented example always takes priority.
func SourcePair(in Input, p apimodel.RepoPreview) *apimodel.SourceTrace {
	if !in.Repo.Public || in.Repo.ID <= 0 || in.Repo.ID != p.GitHubID || in.Repo.Owner+"/"+in.Repo.Name != p.Slug ||
		!ValidIdentity(in.Repo.Owner, in.Repo.Name) || !in.Inspection.Revision.Resolved {
		return nil
	}
	var best []apimodel.TraceBlock
	high, read := 0, 0
	for _, f := range in.Inspection.Files {
		ext := strings.ToLower(path.Ext(f.Path))
		switch ext {
		case ".js", ".mjs", ".c", ".cpp", ".rs":
		default:
			continue
		}
		if f.Truncated || len(f.Content) > 64<<10 || !utf8.ValidString(f.Content) || strings.Contains(f.Path, "\\") || strings.IndexFunc(f.Path, unicode.IsControl) >= 0 ||
			crawler.SupportingPath(f.Path) || strings.HasPrefix(path.Base(f.Path), "test.") || strings.Contains(f.Path, ".test.") || strings.Contains(f.Path, ".min.") {
			continue
		}
		if _, _, err := fileSource(in, crawler.Witness{Path: f.Path}); err != nil {
			continue
		}
		read++
		candidate, score := readingPair(f, ext, strings.ToLower(p.Description))
		if score > high {
			best, high = candidate, score
		}
	}
	if len(best) != 2 || read > len(in.Inspection.Paths) {
		return nil
	}
	return &apimodel.SourceTrace{Origin: "source_pair", RepoID: p.GitHubID, Slug: p.Slug, Commit: in.Inspection.Revision.Ref,
		Title: "From " + best[0].Symbol + " to " + best[1].Symbol, Tracked: len(in.Inspection.Paths), Indexed: read, Partial: true, Blocks: best}
}

type sourceToken struct {
	text string
	line int
}
type namedFunction struct {
	name                    string
	start, body, end, scope int
}

var simpleName = regexp.MustCompile("^[A-Za-z_][A-Za-z0-9_]{2,52}$")
var namePart = regexp.MustCompile("[A-Z]?[a-z]+|[A-Z]+|[0-9]+")

// Only compare simple top-level free functions. Drop strings and comments
// before looking for calls and build delimiter pairs once, in linear time.
func tokenizeSource(code, ext string) ([]sourceToken, map[int]int) {
	var scan scanner.Scanner
	scan.Init(strings.NewReader(code))
	scan.Error = func(*scanner.Scanner, string) {}
	scan.Mode = scanner.ScanIdents | scanner.ScanComments | scanner.SkipComments | scanner.ScanRawStrings | scanner.ScanStrings | scanner.ScanChars
	// Rust lifetime markers are not character literals.
	if ext == ".rs" {
		scan.Mode &^= scanner.ScanChars
	}
	var tokens []sourceToken
	var stack []int
	closeAt := map[int]int{}
	for kind := scan.Scan(); kind != scanner.EOF; kind = scan.Scan() {
		if len(tokens) > 24000 {
			return nil, nil
		}
		i := len(tokens)
		text := scan.TokenText()
		switch kind {
		case scanner.String, scanner.RawString, scanner.Char:
			text = "literal"
		case '(', '{':
			stack = append(stack, i)
		case ')', '}':
			if len(stack) == 0 {
				return nil, nil
			}
			start := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if (kind == ')') != (tokens[start].text == "(") {
				return nil, nil
			}
			closeAt[start] = i
		}
		tokens = append(tokens, sourceToken{text, scan.Position.Line})
	}
	if len(stack) > 0 {
		return nil, nil
	}
	return tokens, closeAt
}

func readingPair(file crawler.SourceFile, ext, description string) ([]apimodel.TraceBlock, int) {
	t, closeAt := tokenizeSource(file.Content, ext)
	defs := map[string]namedFunction{}
	var ordered []namedFunction
	counts := map[string]int{}
	scope := 0
	for i := 1; i+2 < len(t); i++ {
		if i >= scope {
			scope = 0
		}
		if t[i].text == "{" {
			// Enter only a single outer C++ namespace. Anonymous nested
			// namespaces, classes and method bodies remain opaque.
			if ext == ".cpp" && scope == 0 && namespaceBrace(t, i) {
				scope = closeAt[i]
				continue
			}
			i = closeAt[i]
			continue
		}
		if t[i+1].text != "(" || !simpleName.MatchString(t[i].text) {
			continue
		}
		prefix := t[i-1].text
		switch ext {
		case ".rs":
			if prefix != "fn" {
				continue
			}
		case ".js", ".mjs":
			if prefix != "function" {
				continue
			}
		default:
			switch prefix {
			case "void", "int", "bool", "float", "double", "size_t", "uint32_t", "int32_t":
			default:
				continue
			}
		}
		counts[t[i].text]++
		body := closeAt[i+1] + 1
		if ext == ".rs" && body+1 < len(t) && t[body].text == "-" && t[body+1].text == ">" {
			for body < len(t) && body-closeAt[i+1] < 18 && t[body].text != "{" && t[body].text != ";" {
				body++
			}
		}
		if body >= len(t) || t[body].text != "{" || closeAt[body] <= body+1 {
			continue
		}
		fn := namedFunction{t[i].text, i, body, closeAt[body], scope}
		defs[fn.name] = fn
		ordered = append(ordered, fn)
		i = fn.end
	}
	lines := strings.Split(file.Content, "\n")
	high := 0
	var best []apimodel.TraceBlock
	for _, fn := range ordered {
		if counts[fn.name] != 1 {
			continue
		}
		// A local binding or parameter with the same spelling makes the
		// comparison ambiguous. Reject that target for the entire caller.
		ambiguous := map[string]bool{}
		for i := fn.start + 2; i < fn.end; i++ {
			if _, ok := defs[t[i].text]; ok && t[i+1].text != "(" {
				ambiguous[t[i].text] = true
			}
		}
		for i := fn.body + 1; i < fn.end; i++ {
			target, ok := defs[t[i].text]
			if !ok || target.scope != fn.scope || counts[target.name] != 1 || ambiguous[target.name] || fn.name == target.name || t[i+1].text != "(" {
				continue
			}
			switch t[i-1].text {
			case ".", ">", ":", "function", "fn", "new":
				continue
			}
			callEnd := closeAt[i+1]
			if callEnd >= fn.end || t[callEnd].line-t[i].line > 3 {
				continue
			}
			score := 1
			if callEnd > i+2 {
				score += 2
			}
			if strings.HasPrefix(fn.name, "test_") || strings.HasPrefix(target.name, "test_") {
				continue
			}
			if strings.HasSuffix(file.Path, "main.rs") || strings.HasSuffix(file.Path, "app.js") {
				score += 2
			}
			if fn.name == "main" {
				score += 2
			}
			for _, name := range []string{fn.name, target.name} {
				parts := namePart.FindAllString(name, 5)
				if len(parts) > 1 {
					score += 2
				}
				for _, part := range parts {
					if len(part) >= 4 && strings.Contains(description, strings.ToLower(part)) {
						score += 4
					}
				}
			}
			if score <= high {
				continue
			}
			start := max(t[fn.start].line, t[i].line-3)
			end := min(t[fn.end].line, t[callEnd].line+1)
			dst := t[target.start].line
			if end >= dst && start <= t[target.end].line {
				continue
			}
			stop := min(t[target.end].line, dst+8)
			if t[target.body].line >= stop || t[target.body].line > dst+3 {
				continue
			}
			caller := strings.Join(lines[start-1:end], "\n")
			body := strings.Join(lines[dst-1:stop], "\n")
			if len(caller) > 1024 || len(body) > 1024 || !strings.Contains(caller, target.name+"(") {
				continue
			}
			// Explain the particular call, not a claim about execution.
			first := fmt.Sprintf("%s appears inside %s on line %d. Compare this call with the matching definition in the same file.", target.name, fn.name, t[i].line)
			second := fmt.Sprintf("%s starts at line %d. Check which values it reads before it returns to %s.", target.name, dst, fn.name)
			practice := fmt.Sprintf("Find a test that reaches %s through %s. Which case would be most useful to add?", target.name, fn.name)
			lo, hi := dst, t[target.body].line
			if ext == ".js" || ext == ".mjs" {
				if example := objectBranch(lines[t[i].line-1], lines[dst-1:stop], target.name); example != nil {
					first, second, practice = example.call, example.branch, example.practice
					lo, hi = dst+example.offset, dst+example.offset+1
				}
			}
			best = []apimodel.TraceBlock{
				{Title: "Find the call", Symbol: fn.name, Path: file.Path, Code: caller, Start: start, End: end, FocusStart: t[i].line, FocusEnd: t[callEnd].line, CallName: target.name,
					Explanation: first},
				{Title: "Inside " + target.name, Symbol: target.name, Path: file.Path, Code: body, Start: dst, End: stop, FocusStart: lo, FocusEnd: hi,
					Explanation: second, Contribution: practice},
			}
			high = score
		}
	}
	return best, high
}

func namespaceBrace(t []sourceToken, i int) bool {
	for j := i - 1; j >= 0 && j >= i-12; j-- {
		if t[j].text == "namespace" {
			return true
		}
		if t[j].text != ":" && !simpleName.MatchString(t[j].text) {
			break
		}
	}
	return false
}

var unpackCall = regexp.MustCompile("^(?:const|let) \\{ ([a-zA-Z0-9_]+), ([a-zA-Z0-9_]+) \\} = ([a-zA-Z0-9_]+)\\('([a-zA-Z0-9_-]+)'\\);?$")
var firstArgument = regexp.MustCompile("\\(([a-zA-Z0-9_]+)[,)]")

type comparedBranch struct {
	call, branch, practice string
	offset                 int
}

// Ground the explanation in the same string literal, parameter and two
// explicitly returned object fields. Other shapes keep the neutral comparison.
func objectBranch(call string, body []string, name string) *comparedBranch {
	m := unpackCall.FindStringSubmatch(strings.TrimSpace(call))
	if m == nil || m[3] != name || len(body) < 3 {
		return nil
	}
	arg := firstArgument.FindStringSubmatch(body[0])
	if arg == nil {
		return nil
	}
	for i := 1; i+1 < len(body); i++ {
		if strings.TrimSpace(body[i]) != "if ("+arg[1]+" === '"+m[4]+"') {" {
			continue
		}
		next := strings.TrimSpace(body[i+1])
		if !strings.HasPrefix(next, "return { "+m[1]+":") || !strings.Contains(next, ", "+m[2]+":") {
			continue
		}
		return &comparedBranch{
			fmt.Sprintf("This call passes “%s” to %s and keeps two values from the result, %s and %s.", m[4], name, m[1], m[2]),
			fmt.Sprintf("The %s check matches “%s”. The next line shows how the function calculates %s and %s for that case.", arg[1], m[4], m[1], m[2]),
			fmt.Sprintf("Compare %s and %s for “%s” with another %s. Check whether both cases have a test.", m[1], m[2], m[4], arg[1]), i,
		}
	}
	return nil
}
