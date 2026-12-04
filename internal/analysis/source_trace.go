package analysis

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

// UseSourceTraces sets the operator-published artifact directory before serving.
func (s *Service) UseSourceTraces(dir string) { s.traceDir = dir }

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
		if !fs.ValidPath(block.Path) || strings.ContainsAny(block.Path, "\\\r\n") || block.Start <= 0 || block.End < block.Start || block.End-block.Start > 16 || strings.Count(block.Code, "\n") != block.End-block.Start || block.Code == "" || block.Symbol == "" || block.Title == "" {
			return
		}
	}
	p.IndexRevision = ""
	p.SourceTrace = &trace
}
