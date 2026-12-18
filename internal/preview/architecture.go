package preview

import (
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/crawler"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

// BuildArchitecture synthesizes a deterministic, README-independent technical
// blueprint strictly from the commit-pinned Git file tree, manifests, and
// non-README inspected source files. It never reads README files and never
// executes repository code.
func BuildArchitecture(in Input, resolvedKind apimodel.RepoKind) *apimodel.CodeArchitecture {
	if !ValidIdentity(in.Repo.Owner, in.Repo.Name) ||
		!in.Inspection.Revision.Resolved ||
		!githubclient.ValidCommitID(in.Inspection.Revision.Ref) {
		return nil
	}
	if len(in.Inspection.Paths) == 0 && len(in.Inspection.Files) == 0 {
		return nil
	}

	lens := resolvedKind
	if !lens.Valid() || lens == "" {
		lens = apimodel.KindOther
	}

	commit := in.Inspection.Revision.Ref
	owner, name := in.Repo.Owner, in.Repo.Name

	// Collect non-README inspected files indexed by path.
	files := make(map[string]crawler.SourceFile, len(in.Inspection.Files))
	filePaths := make([]string, 0, len(in.Inspection.Files))
	for _, f := range in.Inspection.Files {
		if isReadmeFilename(f.Path) {
			continue
		}
		files[f.Path] = f
		filePaths = append(filePaths, f.Path)
	}
	sort.Strings(filePaths)

	// Collect all known non-README paths from the file tree (falling back to read files).
	pathSet := make(map[string]bool, len(in.Inspection.Paths)+len(filePaths))
	for _, p := range in.Inspection.Paths {
		if !isReadmeFilename(p) {
			pathSet[p] = true
		}
	}
	for _, p := range filePaths {
		pathSet[p] = true
	}
	allPaths := make([]string, 0, len(pathSet))
	for p := range pathSet {
		allPaths = append(allPaths, p)
	}
	sort.Strings(allPaths)

	modules := extractModules(owner, name, commit, allPaths)
	entryPoints := extractEntryPoints(owner, name, commit, allPaths, files)
	facts := filterNonReadmeFacts(crawler.CollectFacts(in.Inspection))
	highlights := extractHighlights(owner, name, commit, lens, allPaths, files, facts, modules)

	summary := buildArchitectureSummary(in.Repo.Language, lens, modules, entryPoints, highlights)

	return &apimodel.CodeArchitecture{
		Lens:              lens,
		Summary:           summary,
		ReadmeIndependent: true,
		EvidenceMode:      apimodel.NotExecuted,
		Commit:            commit,
		Modules:           modules,
		EntryPoints:       entryPoints,
		Highlights:        highlights,
	}
}

func isReadmeFilename(p string) bool {
	base := strings.ToLower(path.Base(p))
	return base == "readme" || strings.HasPrefix(base, "readme.")
}

func filterNonReadmeFacts(facts []crawler.Fact) []crawler.Fact {
	out := make([]crawler.Fact, 0, len(facts))
	for _, f := range facts {
		if f.Kind == crawler.FactReadme || f.Kind == crawler.FactExample || isReadmeFilename(f.Witness.Path) {
			continue
		}
		out = append(out, f)
	}
	return out
}

func githubBlobURL(owner, name, commit, relPath, lines string) string {
	escaped := escapeGitHubPath(relPath)
	u := fmt.Sprintf("https://github.com/%s/%s/blob/%s/%s", owner, name, commit, escaped)
	if lines != "" {
		if a, b, ok := strings.Cut(lines, "-"); ok {
			u += "#L" + a + "-L" + b
		} else {
			u += "#L" + lines
		}
	}
	return u
}

func githubTreeURL(owner, name, commit, relPath string) string {
	return fmt.Sprintf("https://github.com/%s/%s/tree/%s/%s", owner, name, commit, escapeGitHubPath(relPath))
}

func escapeGitHubPath(relPath string) string {
	parts := strings.Split(relPath, "/")
	for i, seg := range parts {
		parts[i] = url.PathEscape(seg)
	}
	return strings.Join(parts, "/")
}

var ignoredModuleDirs = map[string]bool{
	".git": true, ".github": true, ".vscode": true, ".idea": true, ".circleci": true,
	"node_modules": true, "vendor": true, "dist": true, "build": true, "target": true,
	"coverage": true, "docs": true, "doc": true, "examples": true, "example": true,
	"demos": true, "demo": true, "fixtures": true, "testdata": true, "test": true,
	"tests": true, "__tests__": true, "e2e": true, "benchmarks": true, "bench": true,
	"scripts": true, "tools": true, "ci": true, "assets": true, "public": true,
}

func extractModules(owner, name, commit string, allPaths []string) []apimodel.ArchitectureModule {
	counts := map[string]int{}
	workspaceContainers := map[string]bool{"packages": true, "crates": true, "apps": true, "cmd": true, "modules": true}
	subCounts := map[string]int{}

	for _, p := range allPaths {
		if !strings.Contains(p, "/") {
			continue
		}
		parts := strings.Split(p, "/")
		top := parts[0]
		lowerTop := strings.ToLower(top)
		if strings.HasPrefix(lowerTop, ".") || ignoredModuleDirs[lowerTop] {
			continue
		}
		counts[top]++
		if workspaceContainers[lowerTop] && len(parts) >= 3 {
			sub := top + "/" + parts[1]
			if !strings.HasPrefix(strings.ToLower(parts[1]), ".") && !ignoredModuleDirs[strings.ToLower(parts[1])] {
				subCounts[sub]++
			}
		}
	}

	type modCand struct {
		mod   apimodel.ArchitectureModule
		score int
	}
	var cands []modCand

	// If the repo is organized around workspace containers (packages/, crates/, apps/, cmd/)
	// and has concrete named sub-packages, surface the top sub-packages directly.
	useSub := len(subCounts) >= 2
	if useSub {
		for sub, n := range subCounts {
			role, prio := classifyModuleDir(sub)
			cands = append(cands, modCand{
				mod: apimodel.ArchitectureModule{
					Name:      path.Base(sub),
					Path:      sub,
					Role:      role,
					FileCount: n,
					URL:       githubTreeURL(owner, name, commit, sub),
				},
				score: prio*1000 + n,
			})
		}
	}
	for top, n := range counts {
		if useSub && workspaceContainers[strings.ToLower(top)] {
			continue
		}
		role, prio := classifyModuleDir(top)
		cands = append(cands, modCand{
			mod: apimodel.ArchitectureModule{
				Name:      top,
				Path:      top,
				Role:      role,
				FileCount: n,
				URL:       githubTreeURL(owner, name, commit, top),
			},
			score: prio*1000 + n,
		})
	}

	sort.Slice(cands, func(i, j int) bool {
		if cands[i].score != cands[j].score {
			return cands[i].score > cands[j].score
		}
		return cands[i].mod.Path < cands[j].mod.Path
	})
	if len(cands) > 6 {
		cands = cands[:6]
	}
	out := make([]apimodel.ArchitectureModule, len(cands))
	for i, c := range cands {
		out[i] = c.mod
	}
	return out
}

func classifyModuleDir(dir string) (role string, priority int) {
	lower := strings.ToLower(dir)
	base := path.Base(lower)
	switch {
	case strings.HasPrefix(lower, "cmd/") || base == "cmd" || strings.Contains(base, "cli"):
		return "CLI", 6
	case strings.HasSuffix(base, "-app") || strings.HasPrefix(lower, "apps/") || base == "app":
		return "App", 6
	case base == "api" || base == "server" || base == "handlers" || base == "routes" || base == "http":
		return "API", 5
	case base == "components" || base == "ui" || base == "views" || base == "screens" || base == "pages":
		return "UI", 5
	case base == "ios" || base == "android":
		return "Mobile", 5
	case base == "core" || base == "internal" || base == "pkg" || base == "lib" || base == "src" || base == "sources":
		return "Core", 4
	case base == "db" || base == "store" || base == "storage" || base == "models" || base == "schema":
		return "Data", 4
	case strings.HasPrefix(lower, "packages/") || strings.HasPrefix(lower, "crates/"):
		return "Package", 4
	default:
		return "Module", 2
	}
}

func extractEntryPoints(owner, name, commit string, allPaths []string, files map[string]crawler.SourceFile) []apimodel.CodeSurface {
	type entryCand struct {
		surface apimodel.CodeSurface
		score   int
	}
	var cands []entryCand

	for _, p := range allPaths {
		if crawler.SupportingPath(p) {
			continue
		}
		role, score := matchEntryPoint(p)
		if score == 0 {
			continue
		}
		depth := strings.Count(p, "/")
		lines := ""
		if f, ok := files[p]; ok {
			lines = firstEntryLineRange(p, f.Content)
		}
		cands = append(cands, entryCand{
			surface: apimodel.CodeSurface{
				Kind:   "entry",
				Label:  role,
				Detail: p,
				Path:   p,
				Lines:  lines,
				URL:    githubBlobURL(owner, name, commit, p, lines),
			},
			score: score*10 - depth,
		})
	}

	sort.Slice(cands, func(i, j int) bool {
		if cands[i].score != cands[j].score {
			return cands[i].score > cands[j].score
		}
		return cands[i].surface.Path < cands[j].surface.Path
	})
	if len(cands) > 4 {
		cands = cands[:4]
	}
	out := make([]apimodel.CodeSurface, len(cands))
	for i, c := range cands {
		out[i] = c.surface
	}
	return out
}

func matchEntryPoint(p string) (role string, score int) {
	lower := strings.ToLower(p)
	base := path.Base(lower)
	switch {
	case base == "main.go":
		return "Go entry point", 10
	case base == "main.rs":
		return "Rust binary entry", 10
	case base == "lib.rs":
		return "Rust library root", 9
	case base == "main.dart":
		return "Flutter app entry", 10
	case base == "androidmanifest.xml":
		return "Android manifest", 9
	case base == "package.swift":
		return "SwiftPM manifest", 9
	case base == "index.html":
		return "Web app shell", 9
	case strings.HasPrefix(base, "app.") && (strings.HasSuffix(base, ".tsx") || strings.HasSuffix(base, ".jsx") || strings.HasSuffix(base, ".ts") || strings.HasSuffix(base, ".js") || strings.HasSuffix(base, ".py")):
		return "Application entry", 9
	case base == "layout.tsx" || base == "layout.jsx":
		return "App router layout", 9
	case strings.HasPrefix(base, "main.") && (strings.HasSuffix(base, ".ts") || strings.HasSuffix(base, ".tsx") || strings.HasSuffix(base, ".js") || strings.HasSuffix(base, ".py")):
		return "Program entry", 9
	case base == "server.go" || base == "server.ts" || base == "server.js" || base == "server.py":
		return "Server entry", 9
	case base == "__init__.py" && strings.Count(lower, "/") == 1:
		return "Python package root", 8
	case (base == "index.ts" || base == "index.js" || base == "index.mjs") && strings.Count(lower, "/") <= 1:
		return "Package entry", 8
	case strings.HasSuffix(base, "app.swift"):
		return "SwiftUI app entry", 9
	default:
		return "", 0
	}
}

var reEntrySymbol = regexp.MustCompile(`(?m)^(?:func main\(|fn main\(|def main\(|export default |const app\b|let package = Package\(|<application\b)`)

func firstEntryLineRange(p, content string) string {
	loc := reEntrySymbol.FindStringIndex(content)
	if loc == nil {
		return ""
	}
	line := strings.Count(content[:loc[0]], "\n") + 1
	return fmt.Sprintf("%d", line)
}

func extractHighlights(
	owner, name, commit string,
	lens apimodel.RepoKind,
	allPaths []string,
	files map[string]crawler.SourceFile,
	facts []crawler.Fact,
	modules []apimodel.ArchitectureModule,
) []apimodel.CodeSurface {
	var out []apimodel.CodeSurface
	seen := map[string]bool{}
	add := func(s apimodel.CodeSurface) {
		key := s.Kind + "|" + strings.ToLower(s.Label)
		if s.Label == "" || seen[key] || len(out) >= 6 {
			return
		}
		seen[key] = true
		out = append(out, s)
	}

	switch lens {
	case apimodel.KindCLI:
		extractCLIHighlights(owner, name, commit, allPaths, files, facts, add)
	case apimodel.KindLibrary:
		extractLibraryHighlights(owner, name, commit, allPaths, files, facts, add)
	case apimodel.KindBackend:
		extractBackendHighlights(owner, name, commit, allPaths, files, facts, add)
	case apimodel.KindFrontend:
		extractFrontendHighlights(owner, name, commit, allPaths, files, facts, add)
	case apimodel.KindMobile:
		extractMobileHighlights(owner, name, commit, allPaths, files, facts, add)
	default:
		extractOtherHighlights(owner, name, commit, files, facts, modules, add)
	}
	return out
}

func extractCLIHighlights(owner, name, commit string, allPaths []string, files map[string]crawler.SourceFile, facts []crawler.Fact, add func(apimodel.CodeSurface)) {
	// 1. Declared executable command names
	for _, f := range facts {
		if f.Kind == crawler.FactCommand {
			binName := strings.TrimPrefix(f.Name, "bin.")
			if binName == "bin" {
				binName = name
			}
			add(apimodel.CodeSurface{
				Kind:   "command",
				Label:  "$ " + binName,
				Detail: "Declared executable in " + f.Witness.Path,
				Path:   f.Witness.Path,
				URL:    githubBlobURL(owner, name, commit, f.Witness.Path, ""),
			})
		}
	}
	// Go cmd/<bin>/main.go
	for _, p := range allPaths {
		lower := strings.ToLower(p)
		if strings.HasPrefix(lower, "cmd/") && strings.HasSuffix(lower, "/main.go") && !crawler.SupportingPath(p) {
			parts := strings.Split(p, "/")
			if len(parts) >= 3 {
				add(apimodel.CodeSurface{
					Kind:   "command",
					Label:  "$ " + parts[1],
					Detail: "Go command package (" + p + ")",
					Path:   p,
					URL:    githubBlobURL(owner, name, commit, p, ""),
				})
			}
		}
	}
	// Rust Cargo.toml binary name
	if cargo, ok := files["Cargo.toml"]; ok {
		if pkgName := extractTOMLPackageName(cargo.Content); pkgName != "" {
			add(apimodel.CodeSurface{
				Kind:   "command",
				Label:  "$ " + pkgName,
				Detail: "Cargo crate binary",
				Path:   "Cargo.toml",
				URL:    githubBlobURL(owner, name, commit, "Cargo.toml", ""),
			})
		}
	}
	// 2. CLI parser frameworks
	cliFrameworks := map[string]string{
		"github.com/spf13/cobra": "Cobra CLI", "github.com/urfave/cli": "urfave/cli",
		"clap": "Clap parser", "structopt": "StructOpt", "argh": "Argh parser",
		"commander": "Commander.js", "yargs": "Yargs", "click": "Click CLI", "typer": "Typer CLI",
	}
	for _, f := range facts {
		if f.Kind == crawler.FactDependency {
			for dep, title := range cliFrameworks {
				if strings.EqualFold(f.Name, dep) || strings.HasPrefix(strings.ToLower(f.Name), dep+"/") {
					add(apimodel.CodeSurface{
						Kind:   "framework",
						Label:  title,
						Detail: f.Name + " in " + f.Witness.Path,
						Path:   f.Witness.Path,
						URL:    githubBlobURL(owner, name, commit, f.Witness.Path, ""),
					})
				}
			}
		}
	}
	// 3. Static subcommand/flag definitions in inspected source
	reSubcmd := regexp.MustCompile(`(?m)(?:Use:\s*"([a-zA-Z0-9_-]+)"|#\[derive\([^)]*Parser[^)]*\)\]|add_command\(|flag\.(?:String|Bool|Int))`)
	for _, p := range sortedFileKeys(files) {
		if crawler.SupportingPath(p) || !isCodeSourceExt(p) {
			continue
		}
		if loc := reSubcmd.FindStringSubmatchIndex(files[p].Content); loc != nil {
			line := strings.Count(files[p].Content[:loc[0]], "\n") + 1
			label := "CLI argument parser"
			if loc[2] >= 0 && loc[3] > loc[2] {
				label = "Subcommand: " + files[p].Content[loc[2]:loc[3]]
			}
			add(apimodel.CodeSurface{
				Kind:   "subcommand",
				Label:  label,
				Detail: p,
				Path:   p,
				Lines:  fmt.Sprintf("%d", line),
				URL:    githubBlobURL(owner, name, commit, p, fmt.Sprintf("%d", line)),
			})
		}
	}
}

func extractLibraryHighlights(owner, name, commit string, allPaths []string, files map[string]crawler.SourceFile, facts []crawler.Fact, add func(apimodel.CodeSurface)) {
	// 1. Package coordinate from root manifest
	if coord, manifest := extractPackageCoordinate(files); coord != "" {
		add(apimodel.CodeSurface{
			Kind:   "package",
			Label:  coord,
			Detail: "Declared package in " + manifest,
			Path:   manifest,
			URL:    githubBlobURL(owner, name, commit, manifest, ""),
		})
	}
	// 2. Runtime dependency footprint
	runtimeDeps := 0
	manifestPath := ""
	for _, f := range facts {
		if f.Kind == crawler.FactDependency && isRuntimeDepCategory(f.Category) && !f.Optional {
			runtimeDeps++
			if manifestPath == "" {
				manifestPath = f.Witness.Path
			}
		}
	}
	if manifestPath != "" || hasAnyRootManifest(files) {
		label := fmt.Sprintf("%d runtime deps", runtimeDeps)
		if runtimeDeps == 0 {
			label = "Zero runtime deps"
		} else if runtimeDeps == 1 {
			label = "1 runtime dep"
		}
		ref := manifestPath
		if ref == "" {
			ref = firstRootManifest(files)
		}
		add(apimodel.CodeSurface{
			Kind:   "dependency_footprint",
			Label:  label,
			Detail: "Declared in " + ref,
			Path:   ref,
			URL:    githubBlobURL(owner, name, commit, ref, ""),
		})
	}
	// 3. Exported API entries from manifests & source
	if pkg, ok := files["package.json"]; ok {
		var raw struct {
			Main    string `json:"main"`
			Module  string `json:"module"`
			Types   string `json:"types"`
			Exports any    `json:"exports"`
		}
		if json.Unmarshal([]byte(pkg.Content), &raw) == nil {
			if raw.Exports != nil {
				add(apimodel.CodeSurface{Kind: "export", Label: "Package exports map", Detail: "package.json exports", Path: "package.json", URL: githubBlobURL(owner, name, commit, "package.json", "")})
			} else if raw.Module != "" {
				add(apimodel.CodeSurface{Kind: "export", Label: "ESM entry: " + raw.Module, Detail: "package.json module", Path: "package.json", URL: githubBlobURL(owner, name, commit, "package.json", "")})
			} else if raw.Main != "" {
				add(apimodel.CodeSurface{Kind: "export", Label: "Main entry: " + raw.Main, Detail: "package.json main", Path: "package.json", URL: githubBlobURL(owner, name, commit, "package.json", "")})
			}
			if raw.Types != "" {
				add(apimodel.CodeSurface{Kind: "export", Label: "TypeScript definitions", Detail: raw.Types, Path: "package.json", URL: githubBlobURL(owner, name, commit, "package.json", "")})
			}
		}
	}
	// Exported symbols in inspected source (Go/Rust/Python/Swift)
	rePub := regexp.MustCompile(`(?m)^(?:pub (?:mod|fn|struct|trait) ([A-Za-z_][A-Za-z0-9_]*)|__all__\s*=|public (?:struct|class|enum|func|protocol) ([A-Za-z_][A-Za-z0-9_]*))`)
	for _, p := range sortedFileKeys(files) {
		if crawler.SupportingPath(p) || !isCodeSourceExt(p) {
			continue
		}
		if m := rePub.FindStringSubmatchIndex(files[p].Content); m != nil {
			line := strings.Count(files[p].Content[:m[0]], "\n") + 1
			sym := "Public API exports"
			if m[2] >= 0 && m[3] > m[2] {
				sym = "pub " + files[p].Content[m[2]:m[3]]
			} else if m[4] >= 0 && m[5] > m[4] {
				sym = "public " + files[p].Content[m[4]:m[5]]
			}
			add(apimodel.CodeSurface{
				Kind:   "export",
				Label:  sym,
				Detail: p,
				Path:   p,
				Lines:  fmt.Sprintf("%d", line),
				URL:    githubBlobURL(owner, name, commit, p, fmt.Sprintf("%d", line)),
			})
		}
	}
}

func extractBackendHighlights(owner, name, commit string, allPaths []string, files map[string]crawler.SourceFile, facts []crawler.Fact, add func(apimodel.CodeSurface)) {
	// 1. Server frameworks & storage deps
	serverLabels := map[string]string{
		"express": "Express", "fastify": "Fastify", "koa": "Koa", "@nestjs/core": "NestJS",
		"hono": "Hono", "elysia": "Elysia", "fastapi": "FastAPI", "flask": "Flask",
		"django": "Django", "starlette": "Starlette", "litestar": "Litestar",
		"axum": "Axum", "actix-web": "Actix Web", "rocket": "Rocket", "tonic": "Tonic gRPC",
		"github.com/gin-gonic/gin": "Gin", "github.com/labstack/echo": "Echo",
		"github.com/gofiber/fiber": "Fiber", "github.com/go-chi/chi": "Chi",
		"github.com/pocketbase/pocketbase": "PocketBase",
	}
	storageLabels := map[string]string{
		"pgx": "PostgreSQL (pgx)", "postgres": "PostgreSQL", "psycopg": "PostgreSQL",
		"sqlite": "SQLite", "prisma": "Prisma ORM", "sqlalchemy": "SQLAlchemy",
		"redis": "Redis", "gorm": "GORM", "sqlx": "SQLx", "diesel": "Diesel ORM",
		"mongoose": "MongoDB", "drizzle-orm": "Drizzle ORM",
	}
	for _, f := range facts {
		if f.Kind == crawler.FactServerCall {
			add(apimodel.CodeSurface{
				Kind:   "framework",
				Label:  "net/http server (" + f.Name + ")",
				Detail: f.Witness.Path,
				Path:   f.Witness.Path,
				URL:    githubBlobURL(owner, name, commit, f.Witness.Path, ""),
			})
		}
		if f.Kind == crawler.FactDependency && isRuntimeDepCategory(f.Category) {
			lower := strings.ToLower(f.Name)
			for k, label := range serverLabels {
				if lower == k || strings.HasPrefix(lower, k+"/") {
					add(apimodel.CodeSurface{Kind: "framework", Label: label, Detail: f.Witness.Path, Path: f.Witness.Path, URL: githubBlobURL(owner, name, commit, f.Witness.Path, "")})
				}
			}
			for k, label := range storageLabels {
				if strings.Contains(lower, k) {
					add(apimodel.CodeSurface{Kind: "storage", Label: label, Detail: f.Name, Path: f.Witness.Path, URL: githubBlobURL(owner, name, commit, f.Witness.Path, "")})
				}
			}
		}
	}
	// 2. Static HTTP routes in inspected source files
	reRoute := regexp.MustCompile(`(?m)(?:HandleFunc|Handle)\(\s*"((?:GET|POST|PUT|DELETE|PATCH)?\s*/[^"]+)"|@(?:app|router)\.(get|post|put|delete|patch)\(\s*["'](/[^"']+)["']|(?:app|router)\.(get|post|put|delete|patch)\(\s*["'](/[^"']+)["']|\.route\(\s*"(/[^"]+)"`)
	for _, p := range sortedFileKeys(files) {
		if crawler.SupportingPath(p) || !isCodeSourceExt(p) {
			continue
		}
		matches := reRoute.FindAllStringSubmatchIndex(files[p].Content, 3)
		for _, m := range matches {
			line := strings.Count(files[p].Content[:m[0]], "\n") + 1
			route := formatRouteMatch(files[p].Content, m)
			if route != "" {
				add(apimodel.CodeSurface{
					Kind:   "route",
					Label:  route,
					Detail: p,
					Path:   p,
					Lines:  fmt.Sprintf("%d", line),
					URL:    githubBlobURL(owner, name, commit, p, fmt.Sprintf("%d", line)),
				})
			}
		}
	}
	// 3. Dockerfile EXPOSE (explicitly marked static/not verified listening)
	if df, ok := files["Dockerfile"]; ok {
		reExpose := regexp.MustCompile(`(?im)^\s*EXPOSE\s+(\d+(?:/\w+)?)`)
		if m := reExpose.FindStringSubmatchIndex(df.Content); m != nil {
			line := strings.Count(df.Content[:m[0]], "\n") + 1
			port := df.Content[m[2]:m[3]]
			add(apimodel.CodeSurface{
				Kind:   "container",
				Label:  "EXPOSE " + port,
				Detail: "Declared port · not verified listening",
				Path:   "Dockerfile",
				Lines:  fmt.Sprintf("%d", line),
				URL:    githubBlobURL(owner, name, commit, "Dockerfile", fmt.Sprintf("%d", line)),
			})
		}
	}
}

func formatRouteMatch(content string, m []int) string {
	seg := func(idx int) string {
		if idx*2+1 < len(m) && m[idx*2] >= 0 && m[idx*2+1] > m[idx*2] {
			return strings.TrimSpace(content[m[idx*2]:m[idx*2+1]])
		}
		return ""
	}
	if r := seg(1); r != "" {
		return r
	}
	if meth, p := seg(2), seg(3); meth != "" && p != "" {
		return strings.ToUpper(meth) + " " + p
	}
	if meth, p := seg(4), seg(5); meth != "" && p != "" {
		return strings.ToUpper(meth) + " " + p
	}
	if r := seg(6); r != "" {
		return "ROUTE " + r
	}
	return ""
}

func extractFrontendHighlights(owner, name, commit string, allPaths []string, files map[string]crawler.SourceFile, facts []crawler.Fact, add func(apimodel.CodeSurface)) {
	uiDeps := map[string]string{
		"react": "React", "next": "Next.js", "vue": "Vue", "nuxt": "Nuxt",
		"svelte": "Svelte", "@sveltejs/kit": "SvelteKit", "astro": "Astro",
		"solid-js": "SolidJS", "vite": "Vite", "tailwindcss": "Tailwind CSS",
	}
	for _, f := range facts {
		if f.Kind == crawler.FactDependency {
			if label, ok := uiDeps[strings.ToLower(f.Name)]; ok {
				add(apimodel.CodeSurface{
					Kind:   "framework",
					Label:  label,
					Detail: f.Witness.Path,
					Path:   f.Witness.Path,
					URL:    githubBlobURL(owner, name, commit, f.Witness.Path, ""),
				})
			}
		}
	}
	// Detect route/component directories in tree
	dirHits := map[string]string{}
	for _, p := range allPaths {
		if crawler.SupportingPath(p) {
			continue
		}
		for _, marker := range []struct {
			seg, label string
		}{
			{"components", "UI components"},
			{"pages", "Page routes"},
			{"routes", "App routes"},
			{"app", "App shell"},
		} {
			token := "/" + marker.seg + "/"
			lower := "/" + strings.ToLower(p)
			if idx := strings.Index(lower, token); idx >= 0 {
				dir := p[:idx+len(marker.seg)]
				if dir != "" && dirHits[marker.label] == "" {
					dirHits[marker.label] = dir
				}
			}
		}
	}
	for _, label := range []string{"App shell", "Page routes", "App routes", "UI components"} {
		if dir := dirHits[label]; dir != "" {
			add(apimodel.CodeSurface{
				Kind:   "ui_surface",
				Label:  label,
				Detail: dir + "/",
				Path:   dir,
				URL:    githubTreeURL(owner, name, commit, dir),
			})
		}
	}
	// Primary dev/build script
	for _, f := range facts {
		if f.Kind == crawler.FactScript && (f.Name == "dev" || f.Name == "start" || f.Name == "build") {
			add(apimodel.CodeSurface{
				Kind:   "script",
				Label:  "npm run " + f.Name,
				Detail: f.Spec,
				Path:   f.Witness.Path,
				URL:    githubBlobURL(owner, name, commit, f.Witness.Path, ""),
			})
		}
	}
}

func extractMobileHighlights(owner, name, commit string, allPaths []string, files map[string]crawler.SourceFile, facts []crawler.Fact, add func(apimodel.CodeSurface)) {
	mobileDeps := map[string]string{
		"expo": "Expo", "react-native": "React Native", "flutter": "Flutter",
	}
	for _, f := range facts {
		if f.Kind == crawler.FactDependency {
			if label, ok := mobileDeps[strings.ToLower(f.Name)]; ok {
				add(apimodel.CodeSurface{Kind: "platform", Label: label, Detail: f.Witness.Path, Path: f.Witness.Path, URL: githubBlobURL(owner, name, commit, f.Witness.Path, "")})
			}
		}
	}
	hasIOS, hasAndroid := false, false
	for _, p := range allPaths {
		lower := strings.ToLower(p)
		if strings.HasPrefix(lower, "ios/") || strings.HasSuffix(lower, ".xcodeproj/project.pbxproj") || strings.HasSuffix(lower, ".swift") {
			hasIOS = true
		}
		if strings.HasPrefix(lower, "android/") || path.Base(lower) == "androidmanifest.xml" {
			hasAndroid = true
		}
	}
	if hasIOS {
		add(apimodel.CodeSurface{Kind: "platform", Label: "iOS target", Detail: "iOS source/shell detected"})
	}
	if hasAndroid {
		add(apimodel.CodeSurface{Kind: "platform", Label: "Android target", Detail: "Android source/shell detected"})
	}
	for _, p := range allPaths {
		if crawler.SupportingPath(p) {
			continue
		}
		lower := "/" + strings.ToLower(p)
		for _, marker := range []struct{ seg, label string }{
			{"screens", "App screens"},
			{"views", "Mobile views"},
			{"features", "Feature modules"},
		} {
			if idx := strings.Index(lower, "/"+marker.seg+"/"); idx >= 0 {
				dir := p[:idx+len(marker.seg)]
				add(apimodel.CodeSurface{Kind: "ui_surface", Label: marker.label, Detail: dir + "/", Path: dir, URL: githubTreeURL(owner, name, commit, dir)})
			}
		}
	}
}

func extractOtherHighlights(owner, name, commit string, files map[string]crawler.SourceFile, facts []crawler.Fact, modules []apimodel.ArchitectureModule, add func(apimodel.CodeSurface)) {
	if coord, manifest := extractPackageCoordinate(files); coord != "" {
		add(apimodel.CodeSurface{
			Kind:   "package",
			Label:  coord,
			Detail: "Declared in " + manifest,
			Path:   manifest,
			URL:    githubBlobURL(owner, name, commit, manifest, ""),
		})
	}
	for _, f := range facts {
		if f.Kind == crawler.FactScript && (f.Name == "dev" || f.Name == "build" || f.Name == "test") {
			add(apimodel.CodeSurface{
				Kind:   "script",
				Label:  "script: " + f.Name,
				Detail: f.Spec,
				Path:   f.Witness.Path,
				URL:    githubBlobURL(owner, name, commit, f.Witness.Path, ""),
			})
		}
	}
	if len(modules) > 0 {
		add(apimodel.CodeSurface{
			Kind:   "note",
			Label:  fmt.Sprintf("%d primary code modules", len(modules)),
			Detail: "Type unconfirmed from bounded inspection",
		})
	}
}

func buildArchitectureSummary(language string, lens apimodel.RepoKind, modules []apimodel.ArchitectureModule, entries []apimodel.CodeSurface, highlights []apimodel.CodeSurface) string {
	lang := strings.TrimSpace(language)
	lensPhrase := map[apimodel.RepoKind]string{
		apimodel.KindFrontend: "web application",
		apimodel.KindBackend:  "backend service",
		apimodel.KindLibrary:  "importable library",
		apimodel.KindCLI:      "command-line tool",
		apimodel.KindMobile:   "mobile application",
		apimodel.KindOther:    "codebase (type unconfirmed)",
	}[lens]

	var lead string
	if lang != "" {
		lead = fmt.Sprintf("%s %s", lang, lensPhrase)
	} else {
		lead = strings.ToUpper(lensPhrase[:1]) + lensPhrase[1:]
	}

	var parts []string
	if len(modules) > 0 {
		names := make([]string, 0, min(3, len(modules)))
		for _, m := range modules[:min(3, len(modules))] {
			names = append(names, m.Path)
		}
		parts = append(parts, fmt.Sprintf("organized across %s", strings.Join(names, ", ")))
	}
	if len(entries) > 0 {
		parts = append(parts, fmt.Sprintf("starting at %s", entries[0].Path))
	}
	if len(parts) > 0 {
		return lead + " " + strings.Join(parts, ", ") + "."
	}
	if len(highlights) > 0 {
		return fmt.Sprintf("%s exposing %s.", lead, highlights[0].Label)
	}
	return lead + " derived from inspected repository files."
}

func extractPackageCoordinate(files map[string]crawler.SourceFile) (coord, manifest string) {
	if f, ok := files["go.mod"]; ok {
		for _, line := range strings.Split(f.Content, "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "module ") {
				return strings.TrimSpace(strings.TrimPrefix(trimmed, "module ")), "go.mod"
			}
		}
	}
	if f, ok := files["package.json"]; ok {
		var pkg struct {
			Name string `json:"name"`
		}
		if json.Unmarshal([]byte(f.Content), &pkg) == nil && pkg.Name != "" {
			return pkg.Name, "package.json"
		}
	}
	if f, ok := files["Cargo.toml"]; ok {
		if n := extractTOMLPackageName(f.Content); n != "" {
			return n, "Cargo.toml"
		}
	}
	if f, ok := files["pyproject.toml"]; ok {
		if n := extractTOMLProjectName(f.Content); n != "" {
			return n, "pyproject.toml"
		}
	}
	if f, ok := files["Package.swift"]; ok {
		re := regexp.MustCompile(`(?m)\bname\s*:\s*"([^"]+)"`)
		if m := re.FindStringSubmatch(f.Content); len(m) == 2 {
			return m[1], "Package.swift"
		}
	}
	return "", ""
}

func extractTOMLPackageName(content string) string {
	inPkg := false
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") {
			inPkg = trimmed == "[package]"
			continue
		}
		if inPkg && strings.HasPrefix(trimmed, "name") {
			if _, rhs, ok := strings.Cut(trimmed, "="); ok {
				return strings.Trim(strings.TrimSpace(rhs), `"'`)
			}
		}
	}
	return ""
}

func extractTOMLProjectName(content string) string {
	inProj := false
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") {
			inProj = trimmed == "[project]"
			continue
		}
		if inProj && strings.HasPrefix(trimmed, "name") {
			if _, rhs, ok := strings.Cut(trimmed, "="); ok {
				return strings.Trim(strings.TrimSpace(rhs), `"'`)
			}
		}
	}
	return ""
}

func isRuntimeDepCategory(cat string) bool {
	switch cat {
	case "dependencies", "require", "project.dependencies", "requirements":
		return true
	default:
		return false
	}
}

func hasAnyRootManifest(files map[string]crawler.SourceFile) bool {
	return firstRootManifest(files) != ""
}

func firstRootManifest(files map[string]crawler.SourceFile) string {
	for _, name := range []string{"package.json", "go.mod", "Cargo.toml", "pyproject.toml", "Package.swift", "pubspec.yaml"} {
		if _, ok := files[name]; ok {
			return name
		}
	}
	return ""
}

func isCodeSourceExt(p string) bool {
	switch strings.ToLower(path.Ext(p)) {
	case ".go", ".rs", ".py", ".ts", ".tsx", ".js", ".jsx", ".mjs", ".swift", ".kt", ".dart":
		return true
	default:
		return false
	}
}

func sortedFileKeys(m map[string]crawler.SourceFile) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

var reCommitInBlobURL = regexp.MustCompile(`/blob/([0-9a-f]{40})/`)

// BuildArchitectureFromPreview synthesizes a commit-pinned, README-independent
// CodeArchitecture from an already-built RepoPreview when raw source snapshots
// are not persisted alongside the cache envelope (e.g. Postgres DBPreviewCache).
// It strictly skips README passages and uses only non-README source claims.
func BuildArchitectureFromPreview(p *apimodel.RepoPreview) *apimodel.CodeArchitecture {
	if p == nil || !ValidIdentity(p.Owner, p.Name) {
		return nil
	}
	lens := p.Kind
	if !lens.Valid() || lens == "" {
		lens = apimodel.KindOther
	}

	commit := ""
	pathSet := map[string]bool{}
	var depNames []string
	var runtimeDepCount int
	var commands []apimodel.CodeSurface
	var scripts []apimodel.CodeSurface
	var otherHighlights []apimodel.CodeSurface

	collectSource := func(src apimodel.Source) {
		if src.Kind != apimodel.SourceFile || src.Ref == "" || isReadmeFilename(src.Ref) {
			return
		}
		pathSet[src.Ref] = true
		if commit == "" && src.URL != "" {
			if m := reCommitInBlobURL.FindStringSubmatch(src.URL); len(m) == 2 {
				commit = m[1]
			}
		}
	}

	for _, sec := range p.Sections {
		for _, c := range sec.Claims {
			if c.Label == "README passage" || c.Label == "Usage example" || isReadmeFilename(c.Source.Ref) {
				continue
			}
			collectSource(c.Source)
			for _, add := range c.AdditionalSources {
				collectSource(add)
			}
			switch {
			case strings.HasPrefix(c.Label, "Declares command "):
				cmdName := strings.TrimPrefix(c.Label, "Declares command ")
				commands = append(commands, apimodel.CodeSurface{
					Kind:   "command",
					Label:  "$ " + strings.TrimPrefix(cmdName, "bin."),
					Detail: c.Source.Ref,
					Path:   c.Source.Ref,
					Lines:  c.Source.Lines,
					URL:    c.Source.URL,
				})
			case strings.HasPrefix(c.Label, "Declares "):
				dep := strings.TrimPrefix(c.Label, "Declares ")
				depNames = append(depNames, dep)
				if !strings.Contains(strings.ToLower(c.Explanation), "devdependencies") &&
					!strings.Contains(strings.ToLower(c.Explanation), "dev-dependencies") &&
					!strings.Contains(strings.ToLower(c.Explanation), "optional") {
					runtimeDepCount++
				}
			case c.Label == "Contains net/http call":
				otherHighlights = append(otherHighlights, apimodel.CodeSurface{
					Kind:   "framework",
					Label:  "net/http server",
					Detail: c.Source.Ref,
					Path:   c.Source.Ref,
					Lines:  c.Source.Lines,
					URL:    c.Source.URL,
				})
			}
		}
	}
	for _, step := range p.SetupGuide {
		collectSource(step.Source)
		if (step.Kind == "test" || step.Kind == "prepare") && step.Text != "" && len(scripts) < 2 {
			scripts = append(scripts, apimodel.CodeSurface{
				Kind:   "script",
				Label:  step.Text,
				Detail: step.Source.Ref,
				Path:   step.Source.Ref,
				Lines:  step.Source.Lines,
				URL:    step.Source.URL,
			})
		}
	}

	if len(pathSet) == 0 {
		return nil
	}
	allPaths := make([]string, 0, len(pathSet))
	for rel := range pathSet {
		allPaths = append(allPaths, rel)
	}
	sort.Strings(allPaths)

	var modules []apimodel.ArchitectureModule
	var entryPoints []apimodel.CodeSurface
	if commit != "" {
		modules = extractModules(p.Owner, p.Name, commit, allPaths)
		entryPoints = extractEntryPoints(p.Owner, p.Name, commit, allPaths, nil)
	}

	var highlights []apimodel.CodeSurface
	seen := map[string]bool{}
	add := func(s apimodel.CodeSurface) {
		key := s.Kind + "|" + strings.ToLower(s.Label)
		if s.Label == "" || seen[key] || len(highlights) >= 6 {
			return
		}
		seen[key] = true
		highlights = append(highlights, s)
	}

	switch lens {
	case apimodel.KindCLI:
		for _, c := range commands {
			add(c)
		}
		for _, dep := range depNames {
			add(apimodel.CodeSurface{Kind: "framework", Label: dep})
		}
	case apimodel.KindLibrary:
		add(apimodel.CodeSurface{Kind: "package", Label: p.Name, Detail: p.Slug})
		depLabel := fmt.Sprintf("%d declared runtime deps", runtimeDepCount)
		if runtimeDepCount == 0 {
			depLabel = "Zero runtime deps"
		} else if runtimeDepCount == 1 {
			depLabel = "1 declared runtime dep"
		}
		add(apimodel.CodeSurface{Kind: "dependency_footprint", Label: depLabel})
		for _, dep := range depNames {
			add(apimodel.CodeSurface{Kind: "export", Label: dep})
		}
	case apimodel.KindBackend:
		for _, h := range otherHighlights {
			add(h)
		}
		for _, dep := range depNames {
			add(apimodel.CodeSurface{Kind: "framework", Label: dep})
		}
	case apimodel.KindFrontend:
		for _, dep := range depNames {
			add(apimodel.CodeSurface{Kind: "framework", Label: dep})
		}
		for _, s := range scripts {
			add(s)
		}
	case apimodel.KindMobile:
		for _, dep := range depNames {
			add(apimodel.CodeSurface{Kind: "platform", Label: dep})
		}
	default:
		for _, dep := range depNames {
			add(apimodel.CodeSurface{Kind: "package", Label: dep})
		}
		for _, s := range scripts {
			add(s)
		}
		add(apimodel.CodeSurface{Kind: "note", Label: "Type unconfirmed from bounded inspection"})
	}

	summary := buildArchitectureSummary(p.Language, lens, modules, entryPoints, highlights)
	return &apimodel.CodeArchitecture{
		Lens:              lens,
		Summary:           summary,
		ReadmeIndependent: true,
		EvidenceMode:      apimodel.NotExecuted,
		Commit:            commit,
		Modules:           modules,
		EntryPoints:       entryPoints,
		Highlights:        highlights,
	}
}
