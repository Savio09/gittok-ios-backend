package analysis

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
)

func TestSourceTraceRequiresMatchingPublicPreviewAndRevision(t *testing.T) {
	s := &Service{traceDir: t.TempDir()}
	commit := strings.Repeat("a", 40)
	block := apimodel.TraceBlock{Title: "Read input", Path: "pkg/cli.py", Symbol: "main", Start: 1, End: 1, Code: "def main():"}
	trace := apimodel.SourceTrace{RepoID: 42, Slug: "o/r", Commit: commit, Title: "Handle input", Tracked: 4, Indexed: 2, Blocks: []apimodel.TraceBlock{block, block}}
	payload, _ := json.Marshal(trace)
	if err := os.WriteFile(filepath.Join(s.traceDir, "42-"+commit+".json"), payload, 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		slug, ref string
		id        int64
		want      bool
	}{
		{"o/r", commit, 42, true}, {"o/renamed", commit, 42, false}, {"o/r", commit, 73, false}, {"o/r", "main", 42, false}, {"o/r", strings.Repeat("b", 40), 42, false},
	} {
		p := apimodel.RepoPreview{GitHubID: tc.id, Slug: tc.slug}
		s.attachTrace(&p, tc.ref)
		if (p.SourceTrace != nil) != tc.want {
			t.Errorf("wrong evidence for %s %s %d", tc.slug, tc.ref, tc.id)
		}
	}
}
