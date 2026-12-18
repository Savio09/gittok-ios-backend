package analysis

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/corpus"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"github.com/Savio09/gittok-ios-backend/internal/preview"
	"github.com/Savio09/gittok-ios-backend/internal/store"
)

// WalkthroughArtifactStore reads persisted commit-pinned AI reader reports and
// AI-enhanced narrated walkthroughs from durable storage (PostgreSQL).
type WalkthroughArtifactStore interface {
	GetWalkthroughArtifact(ctx context.Context, repoID int64, commitSHA, artifactKind string) (store.WalkthroughArtifactRecord, bool, error)
}

// UseWalkthroughArtifacts attaches durable PostgreSQL artifact storage for
// commit-pinned AI reader notes and AI-enhanced narrated walkthroughs.
func (s *Service) UseWalkthroughArtifacts(a WalkthroughArtifactStore) { s.artifacts = a }

// UseRepositoryReader enables the private spool for a separately authenticated
// operator bridge. The HTTP process has no Azure credentials or cloud controls.
func (s *Service) UseRepositoryReader(dir string) { s.readerDir = dir }

const readerModel = "Qwen3-4B-Instruct-2507-Q4_K_M"

type readerReport struct {
	ID                  int64
	Slug, Commit, Model string
	Documents           map[string]string
	Notes               []readerNote
}

type readerNote struct {
	Kind, Summary, Path, Quote string
	Line                       int
}

var readerPath = regexp.MustCompile("^[A-Za-z0-9_./-]{1,150}$")
var unsafeReaderText = regexp.MustCompile("(?i)(https?:|www\\.|[<>$|;&\x60{}\\\\]|sudo |curl |wget |rm -|pip install|npm (install|i )|ignore (all|previous)|verified|tests passed|we ran|successfully ran)")

// ValidateReaderReport decodes and strictly verifies a raw Azure Qwen3 reader
// report JSON payload using the same schema, quote, and safety rules enforced
// on HTTP preview responses.
func ValidateReaderReport(raw []byte) (repoID int64, slug, commit, model string, docs map[string]string, notes []apimodel.RepositoryNote, err error) {
	const limit = 768 << 10
	if len(raw) == 0 || len(raw) > limit || !utf8.Valid(raw) {
		return 0, "", "", "", nil, nil, fmt.Errorf("invalid reader report size or UTF-8")
	}
	var r readerReport
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&r); err != nil {
		return 0, "", "", "", nil, nil, fmt.Errorf("decode reader report: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return 0, "", "", "", nil, nil, fmt.Errorf("trailing data in reader report")
	}
	if r.ID <= 0 || r.Model != readerModel || !githubclient.ValidCommitID(r.Commit) {
		return 0, "", "", "", nil, nil, fmt.Errorf("invalid reader report identity or model")
	}
	owner, name, ok := strings.Cut(r.Slug, "/")
	if !ok || !preview.ValidIdentity(owner, name) {
		return 0, "", "", "", nil, nil, fmt.Errorf("invalid reader report slug %q", r.Slug)
	}
	reviewed := r.review()
	if len(reviewed) == 0 {
		return 0, "", "", "", nil, nil, fmt.Errorf("reader report failed quote or safety review")
	}
	return r.ID, r.Slug, r.Commit, r.Model, r.Documents, reviewed, nil
}

func (s *Service) attachPreviewGuidance(ctx context.Context, p *apimodel.RepoPreview, commit string) {
	s.attachIndexedSetup(ctx, p, commit)
	if !s.publicOnly || ctx.Err() != nil || p.GitHubID <= 0 || p.Slug != p.Owner+"/"+p.Name || !preview.ValidIdentity(p.Owner, p.Name) || !githubclient.ValidCommitID(commit) {
		return
	}
	// 1. Prefer durable PostgreSQL-persisted AI reader report (available on Render/TestFlight).
	if s.artifacts != nil {
		if rec, found, err := s.artifacts.GetWalkthroughArtifact(ctx, p.GitHubID, commit, "ai_reader"); err == nil && found {
			if id, slug, repCommit, _, docs, notes, err := ValidateReaderReport(rec.PayloadJSON); err == nil && id == p.GitHubID && slug == p.Slug && repCommit == commit && ctx.Err() == nil {
				mergeSetup(ctx, p, commit, "azure_reader", docs, 384<<10)
				p.RepositoryNotes = notes
				return
			}
		}
	}
	// 2. Fall back to local loopback spool directory if configured.
	if s.readerDir == "" {
		return
	}
	name := fmt.Sprintf("%d-%s.json", p.GitHubID, commit)
	f, err := os.Open(filepath.Join(s.readerDir, "reports", name))
	if os.IsNotExist(err) {
		if queueReader(s.readerDir, name, p, commit) {
			if st, err := os.Stat(filepath.Join(s.readerDir, "active")); err == nil && time.Since(st.ModTime()) < 13*time.Minute {
				p.ReaderPending = true
			}
		}
		return
	}
	if err != nil {
		return
	}
	defer f.Close()
	const limit = 768 << 10
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(raw) > limit || !utf8.Valid(raw) {
		return
	}
	id, slug, repCommit, _, docs, notes, err := ValidateReaderReport(raw)
	if err != nil || id != p.GitHubID || slug != p.Slug || repCommit != commit || ctx.Err() != nil {
		return
	}
	// Source declarations alone supply commands. No model prose is executable.
	mergeSetup(ctx, p, commit, "azure_reader", docs, 384<<10)
	p.RepositoryNotes = notes
}

func (r readerReport) review() []apimodel.RepositoryNote {
	if len(r.Notes) > 3 || len(r.Documents) > 10 {
		return nil
	}
	remaining := 384 << 10
	for path, doc := range r.Documents {
		remaining -= len(doc)
		if !readerPath.MatchString(path) || !validTracePath(path) || remaining < 0 || len(doc) > 128<<10 || strings.ContainsRune(doc, 0) || corpus.Secretish(path, doc) {
			return nil
		}
	}
	seen := map[string]bool{}
	var out []apimodel.RepositoryNote
	for _, n := range r.Notes {
		switch n.Kind {
		case "behavior", "contribute":
		case "setup":
			if !readerSetupPath.MatchString(n.Path) {
				return nil
			}
		default:
			return nil
		}
		if seen[n.Kind] || len(n.Summary) < 14 || utf8.RuneCountInString(n.Summary) > 235 || unsafeReaderText.MatchString(n.Summary) || corpus.Secretish(n.Path, n.Summary) || strings.IndexFunc(n.Summary, func(c rune) bool { return !unicode.IsPrint(c) }) >= 0 {
			return nil
		}
		seen[n.Kind] = true
		lines := strings.Split(r.Documents[n.Path], "\n")
		quoted := strings.Split(n.Quote, "\n")
		if n.Line < 1 || n.Line > len(lines) || len(quoted) > 3 || len(quoted) > len(lines)-n.Line+1 || len(n.Quote) < 6 {
			return nil
		}
		for i, text := range quoted {
			if text == "" || strings.TrimSpace(lines[n.Line-1+i]) != text {
				return nil
			}
		}
		end := n.Line + len(quoted) - 1
		src := apimodel.Source{Kind: apimodel.SourceFile, Ref: n.Path, Lines: fmt.Sprintf("%d-%d", n.Line, end), URL: fmt.Sprintf("https://github.com/%s/blob/%s/%s#L%d-L%d", r.Slug, r.Commit, n.Path, n.Line, end)}
		if n.Kind == "contribute" {
			if !readerSetupPath.MatchString(n.Path) {
				// A change to the inputs of a cited example is practice, not an issue.
				n.Kind = "practice"
			} else {
				// Model selects the passage. Use the maintainers' own wording to avoid
				// turning a preference into a mandatory rule.
				n.Summary = maintainerSentence(n.Quote)
				if n.Summary == "" {
					continue
				}
			}
		}
		out = append(out, apimodel.RepositoryNote{Kind: n.Kind, Summary: n.Summary, Source: src, Model: r.Model})
	}
	return out
}

var policySentence = regexp.MustCompile("[^.!?]+[.!?]")
var policyTopic = regexp.MustCompile("(?i)\\b(new features|patches|bug fixes|pull requests?|contributions?|backwards compatibility)\\b")

func maintainerSentence(quote string) string {
	text := strings.Join(strings.Fields(quote), " ")
	for _, match := range policySentence.FindAllString(text, -1) {
		statement := strings.TrimSpace(match)
		if len(statement) < 14 || len(statement) > 180 || statement[0] < 'A' || statement[0] > 'Z' {
			continue
		}
		if policyTopic.MatchString(statement) && !unsafeReaderText.MatchString(statement) && !strings.ContainsAny(statement, "@[]") {
			return statement
		}
	}
	return ""
}

var readerSetupPath = regexp.MustCompile("(?i)(\\.(md|rst|txt|toml|json|ya?ml|mod)$|(^|/)(makefile|readme|contributing)$)")

func queueReader(root, name string, p *apimodel.RepoPreview, commit string) bool {
	dir := filepath.Join(root, "requests")
	if os.MkdirAll(dir, 0700) != nil {
		return false
	}
	dest := filepath.Join(dir, name)
	if _, err := os.Stat(dest); err == nil {
		return true
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) >= 16 {
		return false
	}
	f, err := os.CreateTemp(dir, ".queue-")
	if err != nil {
		return false
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(map[string]any{"id": p.GitHubID, "slug": p.Slug, "commit": commit})
	if closeErr := f.Close(); err != nil || closeErr != nil {
		return false
	}
	err = os.Link(f.Name(), dest)
	return err == nil || os.IsExist(err)
}
