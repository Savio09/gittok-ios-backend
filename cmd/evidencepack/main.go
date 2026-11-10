// Command evidencepack builds a per-repo "evidence pack" for the gold-standard
// previews (G13). For each repo it pulls metadata, a bounded file tree, and the
// contents of the key files that typically carry a project's signal (manifests,
// entry points, config, contribution docs, README) via the same ingestion
// client the backend uses. The output is raw material for a human to write the
// hand-made gold-standard preview against — it makes no claims of its own.
//
// Usage:
//
//	GITHUB_PUBLIC_TOKEN=... go run ./cmd/evidencepack            # the curated set
//	go run ./cmd/evidencepack owner/repo [owner/repo ...] # specific repos
//
// A token is optional but recommended; without one GitHub's anonymous rate
// limit (~60 req/hour) is easily exhausted.
package main

import (
	"context"
	"flag"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	pipeline "github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/crawler"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"github.com/Savio09/gittok-ios-backend/internal/preview"
)

var outDir string

func main() {
	flag.StringVar(&outDir, "out", "", "external directory for evidence packs (required)")
	flag.Parse()
	if outDir == "" {
		fmt.Fprintln(os.Stderr, "evidencepack: -out requires an explicit output directory")
		os.Exit(2)
	}
	repos := flag.Args()
	if len(repos) == 0 {
		repos = []string{
			"excalidraw/excalidraw",
			"pocketbase/pocketbase",
			"Savio09/plantly",
			"Savio09/face-recognition",
		}
	}

	client, err := githubclient.NewPublic(os.Getenv("GITHUB_PUBLIC_TOKEN"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "evidencepack: public credential configuration rejected")
		os.Exit(1)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	err = client.VerifyCredential(ctx)
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, "evidencepack: public credential verification failed")
		os.Exit(1)
	}
	ctx = context.Background()

	if err := os.MkdirAll(outDir, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, "mkdir:", err)
		os.Exit(1)
	}

	failed := 0
	for _, slug := range repos {
		owner, name, ok := splitSlug(slug)
		if !ok {
			fmt.Fprintf(os.Stderr, "skip %q: want owner/repo\n", slug)
			failed++
			continue
		}
		if err := buildPack(ctx, client, owner, name); err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", slug, err)
			failed++
			continue
		}
		fmt.Printf("wrote %s/%s__%s.md\n", outDir, owner, name)
	}
	if failed > 0 {
		os.Exit(1)
	}
}

func splitSlug(s string) (owner, name string, ok bool) {
	parts := strings.SplitN(strings.TrimSpace(s), "/", 2)
	if len(parts) != 2 || !preview.ValidIdentity(parts[0], parts[1]) {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// analysis is shared with the application; the command only renders it.
type analysis = pipeline.Result

func analyze(ctx context.Context, c *githubclient.Client, owner, name string) (analysis, error) {
	service, err := pipeline.NewPublicServiceFromClient(c)
	if err != nil {
		return analysis{}, err
	}
	return service.Acquire(ctx, owner, name)
}

func buildPack(ctx context.Context, c *githubclient.Client, owner, name string) error {
	a, err := analyze(ctx, c, owner, name)
	if err != nil {
		return err
	}
	md := renderPack(a.Repo, a.Tree, a.Requested, a.Fetched, a.Classification, packProvenance{Revision: a.Inspection.Revision, CapturedAt: a.CapturedAt, Outcome: a.Outcome.String(), Limitations: a.Limitations})
	path := filepath.Join(outDir, owner+"__"+name+".md")
	return os.WriteFile(path, []byte(md), 0o644)
}

// keyFilePaths selects the files worth reading using the canonical crawler
// selector — the same ranking and budget the analysis path uses — so the pack
// and the analyzer never diverge. It returns just the paths, which is all the
// fetch step needs. The selector only decides what a human (and the classifier)
// should read, never what is true.
func keyFilePaths(entries []githubclient.TreeEntry) []string {
	selected := crawler.SelectFiles(entries, crawler.DefaultSelectionBudget())
	paths := make([]string, len(selected))
	for i, s := range selected {
		paths[i] = s.Path
	}
	return paths
}

type packProvenance struct {
	Revision    crawler.Revision
	CapturedAt  time.Time
	Outcome     string
	Limitations []string
}

func renderPack(
	repo githubclient.Repo,
	tree githubclient.FileTree,
	requested []string,
	fetched githubclient.FetchedContents,
	class crawler.Classification,
	provenance ...packProvenance,
) string {
	var b strings.Builder
	var captured packProvenance
	if len(provenance) > 0 {
		captured = provenance[0]
	}
	sourceURL := func(file string) string {
		if !captured.Revision.Resolved || !githubclient.ValidCommitID(captured.Revision.Ref) || !preview.ValidIdentity(repo.Owner, repo.Name) {
			return ""
		}
		parts := strings.Split(file, "/")
		for i, p := range parts {
			if p == "" || p == "." || p == ".." {
				return ""
			}
			parts[i] = url.PathEscape(p)
		}
		return "https://github.com/" + url.PathEscape(repo.Owner) + "/" + url.PathEscape(repo.Name) + "/blob/" + captured.Revision.Ref + "/" + strings.Join(parts, "/")
	}
	title := repo.FullName
	if title == "" {
		title = repo.Owner + "/" + repo.Name
	}
	fmt.Fprintf(&b, "# Evidence pack — `%s`\n\n", title)
	b.WriteString("> Auto-generated raw material for the hand-made gold-standard preview (G13).\n")
	b.WriteString("> It reproduces what the ingestion client sees; it makes **no claims**. ")
	b.WriteString("Write the preview against this, citing the files below.\n\n")
	fmt.Fprintf(&b, "_Generated %s via `cmd/evidencepack`._\n\n", time.Now().UTC().Format("2006-01-02"))

	if captured.Revision.Resolved && githubclient.ValidCommitID(captured.Revision.Ref) {
		fmt.Fprintf(&b, "- **Pinned source commit:** `%s`\n", captured.Revision.Ref)
	} else {
		b.WriteString("- **Revision unavailable:** file provenance cannot be treated as a pinned reference.\n")
	}
	if !captured.CapturedAt.IsZero() {
		fmt.Fprintf(&b, "- **Acquired at:** %s\n", captured.CapturedAt.UTC().Format(time.RFC3339))
	}
	if captured.Outcome != "" {
		fmt.Fprintf(&b, "- **Acquisition outcome:** %s\n", captured.Outcome)
	}
	for _, limit := range captured.Limitations {
		fmt.Fprintf(&b, "- **Acquisition limitation:** %s\n", limit)
	}
	b.WriteString("\nMetadata below was observed at acquisition; it is not commit-pinned source.\n\n")
	// Identity / metadata.
	b.WriteString("## Metadata\n\n")
	fmt.Fprintf(&b, "- **Full name:** %s\n", title)
	fmt.Fprintf(&b, "- **Description:** %s\n", orDash(repo.Description))
	fmt.Fprintf(&b, "- **Primary language:** %s\n", orDash(repo.Language))
	fmt.Fprintf(&b, "- **Stars:** %d\n", repo.Stars)
	fmt.Fprintf(&b, "- **License:** %s\n", orDash(repo.License))
	fmt.Fprintf(&b, "- **Default branch:** %s\n", orDash(repo.DefaultBranch))
	fmt.Fprintf(&b, "- **Last pushed:** %s\n", repo.PushedAt.Format(time.RFC3339))
	fmt.Fprintf(&b, "- **Archived:** %t · **Fork:** %t\n", repo.Archived, repo.Fork)
	if len(repo.Topics) > 0 {
		fmt.Fprintf(&b, "- **Topics:** %s\n", strings.Join(repo.Topics, ", "))
	}
	fmt.Fprintf(&b, "- **URL:** %s\n\n", repo.HTMLURL)

	// Tree overview (depth-limited so huge repos stay readable).
	b.WriteString("## Structure (top 2 levels)\n\n")
	if tree.Truncated {
		b.WriteString("_Tree was truncated by the ingestion limits; deeper/more entries exist._\n\n")
	}
	b.WriteString("```\n")
	b.WriteString(renderTree(tree.Entries, 1))
	b.WriteString("```\n\n")
	fmt.Fprintf(&b, "_Total entries ingested: %d._\n\n", len(tree.Entries))

	// Key files fetched.
	b.WriteString("## Key files\n\n")
	fmt.Fprintf(&b, "Selected %d candidate key files; %d fetched, %d skipped.\n\n",
		len(requested), len(fetched.Files), len(fetched.Skipped))

	for _, f := range fetched.Files {
		fmt.Fprintf(&b, "### `%s`", f.Path)
		if f.Truncated {
			fmt.Fprintf(&b, " _(truncated; original %d bytes)_", f.Size)
		}
		b.WriteString("\n\n")
		if link := sourceURL(f.Path); link != "" {
			fmt.Fprintf(&b, "[Pinned source](%s)\n\n", link)
		}
		b.WriteString("```")
		b.WriteString(fenceLang(f.Path))
		b.WriteString("\n")
		b.WriteString(f.Content)
		if !strings.HasSuffix(f.Content, "\n") {
			b.WriteString("\n")
		}
		b.WriteString("```\n\n")
	}

	if len(fetched.Skipped) > 0 {
		b.WriteString("### Skipped\n\n")
		for _, s := range fetched.Skipped {
			fmt.Fprintf(&b, "- `%s` — %s\n", s.Path, s.Reason)
		}
		b.WriteString("\n")
	}

	// Evidence index — the SOURCE INDEX the preview cites against.
	b.WriteString("## Source index (cite against these)\n\n")
	for _, f := range fetched.Files {
		if link := sourceURL(f.Path); link != "" {
			fmt.Fprintf(&b, "- `%s` — [pinned source](%s)\n", f.Path, link)
		} else {
			fmt.Fprintf(&b, "- `%s` — revision unavailable\n", f.Path)
		}
	}
	b.WriteString("\n")

	// Crawler classification over the same inspection, shown for reference. The
	// pack still makes no claims of its own; this is the analyzer's verdict with
	// its evidence and the limits the bounded fetch imposed.
	b.WriteString("## Classification (crawler, for reference)\n\n")
	fmt.Fprintf(&b, "- **Kind:** %s\n- **Status:** %s\n\n", class.Kind, class.Status)
	if len(class.Observations) > 0 {
		b.WriteString("Observations (each validated against its witness):\n")
		for _, o := range class.Observations {
			if o.Path != "" {
				fmt.Fprintf(&b, "- `%s` — %s _(witness: %s)_\n", o.Path, o.Detail, o.Witness)
			} else {
				fmt.Fprintf(&b, "- %s _(witness: %s)_\n", o.Detail, o.Witness)
			}
		}
		b.WriteString("\n")
	}
	if len(class.Secondary) > 0 {
		label := "Secondary components:"
		if class.Status == crawler.VerdictInconclusive {
			label = "Candidates:"
		}
		b.WriteString(label + "\n")
		for _, o := range class.Secondary {
			owner := "repository root"
			if o.Component != "" {
				owner = "`" + o.Component + "`"
			}
			if o.Path != "" {
				fmt.Fprintf(&b, "- %s (%s): `%s` — %s _(witness: %s)_\n", owner, o.Role, o.Path, o.Detail, o.Witness)
			} else {
				fmt.Fprintf(&b, "- %s (%s): %s _(witness: %s)_\n", owner, o.Role, o.Detail, o.Witness)
			}
		}
		b.WriteString("\n")
	}
	if len(class.Limitations) > 0 {
		b.WriteString("Limitations:\n")
		for _, l := range class.Limitations {
			fmt.Fprintf(&b, "- %s\n", l)
		}
		b.WriteString("\n")
	}

	return b.String()
}

// renderTree prints entries up to maxDepth (0-based), directories first, as an
// indented listing. It keeps the overview readable for large repos.
func renderTree(entries []githubclient.TreeEntry, maxDepth int) string {
	kept := make([]githubclient.TreeEntry, 0, len(entries))
	for _, e := range entries {
		if strings.Count(e.Path, "/") <= maxDepth {
			kept = append(kept, e)
		}
	}
	sort.SliceStable(kept, func(i, j int) bool { return kept[i].Path < kept[j].Path })

	var b strings.Builder
	for _, e := range kept {
		depth := strings.Count(e.Path, "/")
		indent := strings.Repeat("  ", depth)
		name := filepath.Base(e.Path)
		if e.Type == "tree" {
			fmt.Fprintf(&b, "%s%s/\n", indent, name)
		} else {
			fmt.Fprintf(&b, "%s%s\n", indent, name)
		}
	}
	return b.String()
}

func fenceLang(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".go":
		return "go"
	case ".js", ".mjs", ".cjs":
		return "javascript"
	case ".ts":
		return "typescript"
	case ".py":
		return "python"
	case ".rs":
		return "rust"
	case ".json":
		return "json"
	case ".yml", ".yaml":
		return "yaml"
	case ".toml":
		return "toml"
	case ".md":
		return "markdown"
	case ".dart":
		return "dart"
	}
	if strings.EqualFold(filepath.Base(path), "dockerfile") {
		return "dockerfile"
	}
	if strings.EqualFold(filepath.Base(path), "makefile") {
		return "makefile"
	}
	return ""
}

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "—"
	}
	return s
}
