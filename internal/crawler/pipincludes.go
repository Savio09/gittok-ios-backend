package crawler

import (
	"path"
	"strings"
)

// pip accepts attached short arguments and equals-separated long arguments.
// https://pip.pypa.io/en/stable/reference/requirements-file-format/
func requirementInclude(line string) (target string, constraint, include bool) {
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return
	}
	opt := fields[0]
	for _, form := range []struct {
		short, long string
		constraint  bool
	}{{"-r", "--requirement", false}, {"-c", "--constraint", true}} {
		switch {
		case opt == form.short || opt == form.long:
			if len(fields) == 2 {
				target = fields[1]
			}
			return target, form.constraint, true
		case strings.HasPrefix(opt, form.short) && !strings.HasPrefix(opt, "--"):
			if len(fields) == 1 {
				target = strings.TrimPrefix(opt, form.short)
			}
			return target, form.constraint, true
		case strings.HasPrefix(opt, form.long+"="):
			if len(fields) == 1 {
				target = strings.TrimPrefix(opt, form.long+"=")
			}
			return target, form.constraint, true
		}
	}
	return
}

// Only a single fully consumed option is ignored. Multiple-option lines are
// valid pip syntax, but stay unresolved rather than hiding a later -r/-c/-e.
func harmlessRequirementOption(fields []string) bool {
	if len(fields) == 0 {
		return false
	}
	opt := fields[0]
	key, value, attached := strings.Cut(opt, "=")
	takesValue := false
	switch key {
	case "--no-index", "--pre", "--prefer-binary", "--require-hashes", "--use-pep517", "--no-use-pep517":
		return len(fields) == 1 && !attached
	case "--index-url", "--extra-index-url", "--find-links", "--trusted-host", "--only-binary", "--no-binary", "--hash":
		takesValue = true
	default:
		if strings.HasPrefix(opt, "--") || !(strings.HasPrefix(opt, "-i") || strings.HasPrefix(opt, "-f")) {
			return false
		}
		if len(opt) > 2 {
			return len(fields) == 1
		}
		takesValue = true
	}
	if takesValue && attached {
		return value != "" && len(fields) == 1
	}
	return takesValue && len(fields) == 2 && !strings.HasPrefix(fields[1], "-")
}

// Resolve only bytes already acquired for this component. No filesystem, URL,
// network or installer access is performed. Every budget/boundary failure is an
// explicit completeness limitation. Constraints never install dependencies.
func acquiredRequirements(st *inspIndex, comp *component, root string) (deps []depDecl, issues []string) {
	owned := map[string]bool{}
	for _, p := range comp.paths {
		owned[p] = true
	}
	active, seen := map[string]bool{}, map[string]bool{}
	files, bytes := 0, 0
	var visit func(string, bool, int) string
	visit = func(p string, constraint bool, depth int) string {
		if st.ctx.Err() != nil {
			return "inspection canceled"
		}
		key := p
		if constraint {
			key += "\x00constraint"
		}
		if active[key] {
			return "include cycle"
		}
		if seen[key] {
			return ""
		}
		if depth > 8 || files >= 16 {
			return "include traversal budget exhausted"
		}
		if !owned[p] {
			return "target is outside the acquired component"
		}
		f, ok := st.files[p]
		if !ok {
			return st.describe(p)
		}
		if bytes+len(f.Content) > 256*1024 {
			return "include byte budget exhausted"
		}
		files++
		bytes += len(f.Content)
		active[key] = true
		seen[key] = true
		defer delete(active, key)
		if st.requirementSources == nil {
			st.requirementSources = map[string]bool{}
		}
		st.requirementSources[p] = st.requirementSources[p] || !constraint
		if !st.complete(p) {
			issues = append(issues, st.describe(p)+"; included dependencies may be incomplete")
		}
		content := completeRequirementContent(f.Content, st.complete(p))
		content = strings.ReplaceAll(strings.ReplaceAll(content, "\\\r\n", ""), "\\\n", "")
		for line := range strings.SplitSeq(content, "\n") {
			line = stripRequirementComment(line)
			if line == "" {
				continue
			}
			if target, isConstraint, include := requirementInclude(line); include {
				reason := ""
				switch {
				case target == "" || strings.ContainsAny(target, "\\:$'\"\x00") || path.IsAbs(target):
					reason = "unsupported, absolute or remote include target"
				default:
					next := path.Clean(path.Join(path.Dir(p), target))
					if next == ".." || strings.HasPrefix(next, "../") {
						reason = "include escapes repository"
					} else {
						// pip selects mode from each include edge, including -r inside -c.
						// https://github.com/pypa/pip/blob/main/src/pip/_internal/req/req_file.py
						reason = visit(next, isConstraint, depth+1)
					}
				}
				if reason != "" {
					issues = append(issues, p+" includes \""+line+"\", which was not followed: "+reason)
				}
				continue
			}
			specs, unsupported := parseRequirements(line)
			for _, u := range unsupported {
				issues = append(issues, p+" "+u)
			}
			if !constraint {
				for _, spec := range specs {
					name := pyDistName(spec)
					deps = append(deps, depDecl{Name: name, Spec: spec, Category: "requirements", Field: "requirements." + name, Source: p})
				}
			}
		}
		return ""
	}
	if reason := visit(root, false, 0); reason != "" {
		issues = append(issues, root+" "+reason)
	}
	return
}
