package crawler

import (
	"path"
	"sort"
	"strconv"
	"strings"
)

// Go role evidence uses already-acquired component sources and listing scope.
// goanalysis.go parses source constructs; gopremises.go independently validates
// the absence scopes built here. Shared detector order stays in classify.go.
var (
	goServerDeps = []string{
		"github.com/gin-gonic/gin", "github.com/labstack/echo", "github.com/labstack/echo/v4",
		"github.com/gofiber/fiber", "github.com/gofiber/fiber/v2",
		"github.com/go-chi/chi", "github.com/go-chi/chi/v5",
		"github.com/gorilla/mux", "github.com/pocketbase/pocketbase",
	}
)

var (
	goCLIDeps = []string{
		"github.com/spf13/cobra", "github.com/urfave/cli", "gopkg.in/urfave/cli.v1",
		"github.com/spf13/pflag", "github.com/alecthomas/kong", "github.com/alecthomas/kingpin", "gopkg.in/alecthomas/kingpin.v2",
	}
)

// unreadGoEntries lists primary-scope main.go paths the component owns whose
// content was not read.
func (ix *repoIndex) unreadGoEntries() []string {
	if !ix.isGo() {
		return nil
	}
	var unread []string
	for _, p := range ix.paths {
		if strings.ToLower(path.Base(p)) == "main.go" && ix.scope(p) <= 1 && !ix.isRead(p) {
			unread = append(unread, p)
		}
	}
	sort.Strings(unread)
	return unread
}

// commandObs cites a Go command by its package clause.
func commandObs(g goFile) Observation {
	return spanObs(g.path, g.pkgStart, g.pkgEnd, "main", constructGoPackageMain, "package main (produces a binary)")
}

// isGo reports whether the component is a Go module (or, for the repository
// root, a Go repository without a module file).
func (ix *repoIndex) isGo() bool {
	return ix.goMod.present() || (ix.isRoot && ix.language == "go")
}

func isGoSource(p string) bool {
	lp := strings.ToLower(p)
	return strings.HasSuffix(lp, ".go") && !strings.HasSuffix(lp, "_test.go")
}

// primaryGoFiles are the read Go sources in the component's primary scope —
// excluding example, docs and tooling directories.
func (ix *repoIndex) primaryGoFiles() []goFile {
	var out []goFile
	for _, g := range ix.goFiles {
		if ix.scope(g.path) <= 1 {
			out = append(out, g)
		}
	}
	return out
}

func (ix *repoIndex) goFileAt(p string) (goFile, bool) {
	for _, g := range ix.goFiles {
		if g.path == p {
			return g, true
		}
	}
	return goFile{}, false
}

// goCommand returns a primary-scope, non-test Go source whose package clause is
// main. The clause is read from the file itself, so a clipped file still counts
// as a command — the clause is a positive fact.
func (ix *repoIndex) goCommand() (goFile, bool) {
	cmds := ix.goCommands()
	if len(cmds) == 0 {
		return goFile{}, false
	}
	return cmds[0], true
}

// goCommands returns one read file per primary-scope command directory (a
// package clause naming main), path-sorted, so evidence cites every command the
// inspection saw rather than only the first.
func (ix *repoIndex) goCommands() []goFile {
	var out []goFile
	seen := map[string]bool{}
	for _, g := range ix.primaryGoFiles() {
		if dir := path.Dir(g.path); !g.test && g.pkg == "main" && !seen[dir] {
			seen[dir] = true
			out = append(out, g)
		}
	}
	return out
}

// commandObservations cites every read command.
func (ix *repoIndex) commandObservations() []Observation {
	var out []Observation
	for _, c := range ix.goCommands() {
		out = append(out, commandObs(c))
	}
	return out
}

// goNoServerPremise reports whether "this command starts no server" is backed by
// inspected source. Its scope is the command's own package and the module's
// declared requirements:
//
//   - the listing covers every file at the command directory's depth;
//   - every non-test Go file listed in (or read from) the command's directory was
//     read in full and parsed;
//   - go.mod was read in full and parsed, so no server framework requirement is
//     hiding in it;
//   - the command imports no package from its own module, since imports are not
//     followed and a server could be started there.
//
// Third-party packages other than the recognised server frameworks are not
// inspected; that bound is part of the documented policy.
func (ix *repoIndex) goNoServerPremise(cmd goFile) (bool, []string) {
	var why []string
	if err := validateGoPackageListing(ix.st, ix.noServerScope(cmd)); err != nil {
		why = append(why, err.Error())
	}
	dir := path.Dir(cmd.path)
	seen := map[string]bool{}
	check := func(p string) {
		if seen[p] || path.Dir(p) != dir || !isGoSource(p) {
			return
		}
		seen[p] = true
		g, read := ix.goFileAt(p)
		switch {
		case !read:
			why = append(why, ix.st.describe(p)+"; it may contain a server call")
		case !g.complete:
			why = append(why, ix.st.describe(p)+"; a server call may lie in the unread remainder")
		case !g.parsed:
			why = append(why, p+" could not be parsed ("+g.parseErr+"); a server call cannot be ruled out")
		}
		for _, u := range g.uncertain {
			why = append(why, p+" "+u)
		}
	}
	for _, p := range ix.paths {
		check(p)
	}
	if !ix.goMod.complete() || !ix.goModOK {
		why = append(why, "go.mod was not read in full and parsed; a server framework requirement cannot be ruled out")
	}
	if ix.modPath != "" {
		for _, g := range ix.goFiles {
			if path.Dir(g.path) != dir || g.test {
				continue
			}
			for _, im := range g.imports {
				if im == ix.modPath || strings.HasPrefix(im, ix.modPath+"/") {
					why = append(why, g.path+" imports "+im+" from its own module, which was not followed; a server started there cannot be ruled out")
				}
			}
		}
	}
	return len(why) == 0, why
}

// goImportablePackage returns a read, primary-scope, non-test Go source whose
// package is importable from outside the module: not main and not under an
// internal/ or cmd/ directory.
func (ix *repoIndex) goImportablePackage() (goFile, bool) {
	// Prefer the module root's own package — the one the module path imports.
	files := ix.primaryGoFiles()
	sort.SliceStable(files, func(i, j int) bool {
		return dirOf(files[i].path) == ix.comp.root && dirOf(files[j].path) != ix.comp.root
	})
	for _, g := range files {
		if g.test || g.pkg == "" || g.pkg == "main" || strings.HasSuffix(g.pkg, "_test") {
			continue
		}
		dir := "/" + path.Dir(ix.comp.rel(g.path)) + "/"
		if strings.Contains(dir, "/internal/") || strings.HasPrefix(dir, "/cmd/") {
			continue
		}
		return g, true
	}
	return goFile{}, false
}

// goNoCommandPremise reports whether "this module has no command" is backed by
// inspected evidence. Go places a command's package in its own directory, and by
// convention commands live at the module root or under cmd/<name>/. The premise
// therefore requires:
//
//   - the module root's package clause to be known from a read file (or the
//     listing to show no root Go files at all);
//   - the listing to cover cmd/<name>/ and every Go file listed under cmd/ to
//     have an established package clause;
//   - every listed main.go to have been read (enforced by the unread-entry block).
//
// A command placed in some other directory, under a file name other than
// main.go, is outside this bounded scope; that blind spot is documented here
// rather than closed by fetching every file.
func (ix *repoIndex) goNoCommandPremise() (bool, []string) {
	var why []string
	rootListed, rootKnown, rootExample := false, false, ""
	for _, p := range ix.goCandidatePaths() {
		if dirOf(p) != ix.comp.root {
			continue
		}
		rootListed = true
		if g, ok := ix.goFileAt(p); ok && g.pkg != "" {
			rootKnown = true
		} else if rootExample == "" {
			rootExample = p
		}
	}
	switch {
	case rootListed && !rootKnown:
		why = append(why, "the module root's package clause was not inspected ("+ix.st.describe(rootExample)+"); the root could be a command")
	case !rootListed && !ix.covers(1):
		why = append(why, "the listing may omit Go files at the module root; the root could be a command")
	}
	if !ix.covers(3) {
		why = append(why, "the listing does not cover cmd/<name>/; a command there cannot be ruled out")
	}
	for _, p := range ix.goCandidatePaths() {
		if strings.HasPrefix(strings.ToLower(ix.comp.rel(p)), "cmd/") {
			g, read := ix.goFileAt(p)
			switch {
			case !read:
				why = append(why, ix.st.describe(p)+"; it may be a command")
			case g.pkg == "":
				why = append(why, p+" has no established package clause; it may be a command")
			}
		}
	}
	return len(why) == 0, dedupe(why)
}

// noCommandScope is the basis of goNoCommandPremise: go.mod, then every Go
// source under cmd/ and the read module-root sources whose package clauses it
// consulted, path-sorted. Its witness re-derives each clause (see
// validateGoNoCommand), so no premise rests on a tree name alone.
func (ix *repoIndex) noCommandScope() []string {
	var files []string
	for _, p := range ix.goCandidatePaths() {
		rel := ix.comp.rel(p)
		if strings.HasPrefix(strings.ToLower(rel), "cmd/") {
			files = append(files, p)
		} else if dirOf(p) == ix.comp.root {
			if g, ok := ix.goFileAt(p); ok && g.pkg != "" {
				files = append(files, p)
			}
		}
	}
	sort.Strings(files)
	return append([]string{ix.goMod.path}, files...)
}

// goCandidatePaths lists every primary-scope, non-test Go source the component
// owns, path-sorted.
func (ix *repoIndex) goCandidatePaths() []string {
	var out []string
	for _, p := range ix.paths {
		if isGoSource(p) && ix.scope(p) <= 1 {
			out = append(out, p)
		}
	}
	return out
}

// unreadGoSample names a few unread Go sources, for a limitation.
func (ix *repoIndex) unreadGoSample() string {
	var unread []string
	for _, p := range ix.goCandidatePaths() {
		if !ix.isRead(p) {
			unread = append(unread, p)
		}
	}
	if len(unread) == 0 {
		return ""
	}
	if len(unread) > 3 {
		unread = append(unread[:3], "…")
	}
	return " (listed but not read: " + strings.Join(unread, ", ") + ")"
}

// goServerObservation returns evidence that a Go component is a server: a read
// source containing a call the type checker resolved to a net/http server entry
// point (see scanServerCalls), witnessed by the call's exact span; or a declared
// server-framework requirement in go.mod, witnessed by the require field. Both
// are positive static facts, so they may come from a partial file; neither says
// the server was observed running.
func (ix *repoIndex) goServerObservation() (Observation, bool) {
	for _, g := range ix.primaryGoFiles() {
		// go build excludes _test.go; test calls are not product-role evidence.
		// https://pkg.go.dev/cmd/go@go1.25.5#hdr-Compile_packages_and_dependencies
		if g.test {
			continue
		}
		if len(g.serverCalls) > 0 {
			c := g.serverCalls[0]
			what := "net/http package function"
			if c.method {
				what = "method on *net/http.Server"
			}
			detail := "contains a call expression " + c.callee + "(…) at line " + strconv.Itoa(c.line) + ", resolved to the " + what + " " +
				c.callee[strings.LastIndex(c.callee, ".")+1:] + " (static syntax, not observed running)"
			return spanObs(g.path, c.start, c.end, g.content[c.start:c.end], constructGoServerCall, detail), true
		}
	}
	if req, ver := ix.goRequirement(goServerDeps); req != "" {
		return fieldObs(ix.goMod.path, []string{"require", req}, ver, "requires \""+req+"\" (server framework)"), true
	}
	return Observation{}, false
}

// goRequirement returns the full module path and version of the first go.mod
// requirement matching one of wants (canonical module families),
// parsed with the official module-file parser so a module named only in a
// comment never counts.
func (ix *repoIndex) goRequirement(wants []string) (modPath, version string) {
	if !ix.goMod.readable() {
		return "", ""
	}
	f, err := parseGoModSource(ix.goMod.path, ix.goMod.content)
	if err != nil {
		return "", ""
	}
	for _, w := range wants {
		for _, r := range f.Require {
			if matchesGoModule(r.Mod.Path, w) {
				return r.Mod.Path, r.Mod.Version
			}
		}
	}
	return "", ""
}

// noServerScope is the basis of the no-server premise: go.mod and every non-test
// Go file the component lists in the command's directory.
func (ix *repoIndex) noServerScope(cmd goFile) []string {
	paths := []string{ix.goMod.path}
	dir := path.Dir(cmd.path)
	for _, p := range ix.paths {
		if path.Dir(p) == dir && isGoSource(p) {
			paths = append(paths, p)
		}
	}
	return paths
}
