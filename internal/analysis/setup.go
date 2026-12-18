package analysis

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/crawler"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"github.com/Savio09/gittok-ios-backend/internal/preview"
)

// attachIndexedSetup reads only host-published Git documents. Unlike a call
// graph, these can be present even if no calls resolve. A missing or invalid
// artifact must never erase immediate evidence or initiate a worker job.
func (s *Service) attachIndexedSetup(ctx context.Context, p *apimodel.RepoPreview, commit string) {
	if !s.publicOnly || s.traceDir == "" || ctx.Err() != nil || p.GitHubID <= 0 || p.Slug != p.Owner+"/"+p.Name || !githubclient.ValidCommitID(commit) {
		return
	}
	f, err := os.Open(filepath.Join(s.traceDir, "setup", fmt.Sprintf("%d-%s.json", p.GitHubID, commit)))
	if err != nil {
		return
	}
	defer f.Close()
	const maxEncoded = 512 << 10
	data, err := io.ReadAll(io.LimitReader(f, maxEncoded+1))
	if err != nil || len(data) > maxEncoded {
		return
	}
	var doc struct {
		ID                   int64 `json:"repo_id"`
		Slug, Commit, Origin string
		Documents            map[string]string
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if d.Decode(&doc) != nil || d.Decode(&struct{}{}) != io.EOF || doc.ID != p.GitHubID || doc.Slug != p.Slug || doc.Commit != commit ||
		(doc.Origin != "sandbox_static" && doc.Origin != "local_static") || len(doc.Documents) > 12 {
		return
	}
	mergeSetup(ctx, p, commit, doc.Origin, doc.Documents, 128<<10)
}

func mergeSetup(ctx context.Context, p *apimodel.RepoPreview, commit, origin string, documents map[string]string, remaining int) {
	in := preview.Input{Repo: githubclient.Repo{Owner: p.Owner, Name: p.Name, FullName: p.Slug}}
	in.Inspection.Revision = crawler.Revision{Ref: commit, Resolved: true}

	for path, content := range documents {
		remaining -= len(content)
		if remaining < 0 || !validTracePath(path) {
			return
		}
		in.Inspection.Files = append(in.Inspection.Files, crawler.SourceFile{Path: path, Content: content, Size: len(content)})
	}
	extra := preview.SetupGuide(ctx, in)
	if len(extra) == 0 {
		return
	}
	for i := range extra {
		extra[i].Origin = origin
	}
	p.SetupGuide = preview.SelectSetup(append(extra, p.SetupGuide...))
}
