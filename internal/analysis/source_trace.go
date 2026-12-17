package analysis

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

// UseSourceTraces sets the operator-published artifact directory before serving.
func (s *Service) UseSourceTraces(dir string) { s.traceDir = dir }

func validTracePath(path string) bool {
	return fs.ValidPath(path) && path != "." && !strings.ContainsAny(path, "\\\r\n")
}

func validTraceTest(test *apimodel.TraceTest) bool {
	if test == nil {
		return true
	}
	if !validTracePath(test.Path) || test.Symbol == "" || test.Start < 1 || test.End < test.Start {
		return false
	}
	if test.Code == "" {
		return test.CallLine == 0
	}
	return test.CallLine >= test.Start && test.CallLine <= test.End &&
		test.End-test.Start <= 16 && len(test.Code) <= 2048 &&
		strings.Count(test.Code, "\n") == test.End-test.Start
}

func validExample(block apimodel.TraceBlock) bool {
	e := block.Example
	if e == nil {
		return true
	}
	for _, text := range []string{e.Expression, e.Expected, e.Alternative} {
		if strings.TrimSpace(text) == "" || len(text) > 256 || strings.IndexFunc(text, func(c rune) bool { return !unicode.IsPrint(c) }) >= 0 {
			return false
		}
	}
	if e.Line < 1 || e.Expected == e.Alternative {
		return false
	}
	switch e.Kind {
	case "test":
		test := block.Test
		if test == nil || test.Code == "" || e.Code != "" || e.Line < test.CallLine || e.Line > test.End {
			return false
		}
		lines := strings.Split(test.Code, "\n")
		i := e.Line - test.Start
		return i >= 0 && i < len(lines) && strings.Contains(lines[i], e.Expression) && strings.Contains(lines[i], e.Expected)
	case "doc":
		pair := strings.Split(e.Code, "\n")
		return len(pair) == 2 && len(e.Code) <= 1024 && strings.HasPrefix(e.Expression, block.Symbol+"(") &&
			strings.TrimSpace(pair[0]) == ">>> "+e.Expression && strings.TrimSpace(pair[1]) == e.Expected
	default:
		return false
	}
}

// Attach only after Preview's public-visibility check, including on a cache hit.
// Trace files do not enter the preview cache or the paid generation pipeline.
func (s *Service) attachTrace(p *apimodel.RepoPreview, commit string) {
	p.SourceTrace = nil
	p.IndexRevision = ""
	if s.indexSocket != "" && s.publicOnly && p.GitHubID > 0 && p.Language == "Python" && githubclient.ValidCommitID(commit) {
		p.IndexRevision = commit
	}
	if s.traceDir == "" || p.GitHubID <= 0 || !githubclient.ValidCommitID(commit) {
		return
	}
	f, err := os.Open(filepath.Join(s.traceDir, fmt.Sprintf("%d-%s.json", p.GitHubID, commit)))
	if err != nil {
		return
	}
	defer f.Close()
	blob, err := io.ReadAll(io.LimitReader(f, 64*1024+1))
	if err != nil || len(blob) > 64*1024 {
		return
	}
	var trace apimodel.SourceTrace
	if json.Unmarshal(blob, &trace) != nil || trace.RepoID != p.GitHubID || trace.Commit != commit || trace.Slug != p.Slug || trace.Title == "" || trace.Indexed < 1 || trace.Tracked < trace.Indexed || len(trace.Blocks) < 2 || len(trace.Blocks) > 10 {
		return
	}
	for _, block := range trace.Blocks {
		if !validTracePath(block.Path) || block.Start <= 0 || block.End < block.Start || block.End-block.Start > 16 || strings.Count(block.Code, "\n") != block.End-block.Start || block.Code == "" || block.Symbol == "" || block.Title == "" {
			return
		}
		if (block.FocusStart != 0 || block.FocusEnd != 0) &&
			(block.FocusStart < block.Start || block.FocusEnd < block.FocusStart || block.FocusEnd > block.End) {
			return
		}
		if !validTraceTest(block.Test) || !validExample(block) ||
			(block.CallerCount != nil && *block.CallerCount < 0) ||
			(block.CallName != "" && (!strings.Contains(block.Code, block.CallName) || len(block.CallName) > 256)) {
			return
		}
	}
	p.IndexRevision = ""
	p.SourceTrace = &trace
}
