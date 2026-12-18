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
)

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

func (s *Service) attachPreviewGuidance(ctx context.Context, p *apimodel.RepoPreview, commit string) {
	s.attachIndexedSetup(ctx, p, commit)
	if !s.publicOnly || s.readerDir == "" || ctx.Err() != nil || p.GitHubID <= 0 || p.Slug != p.Owner+"/"+p.Name || !preview.ValidIdentity(p.Owner, p.Name) || !githubclient.ValidCommitID(commit) {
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
	var r readerReport
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&r) != nil || decoder.Decode(&struct{}{}) != io.EOF || r.ID != p.GitHubID || r.Slug != p.Slug || r.Commit != commit || r.Model != readerModel {
		return
	}
	notes := r.review()
	if len(notes) == 0 || ctx.Err() != nil {
		return
	}
	// Source declarations alone supply commands. No model prose is executable.
	mergeSetup(ctx, p, commit, "azure_reader", r.Documents, 384<<10)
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
