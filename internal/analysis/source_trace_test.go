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

func TestContributorEvidenceBoundToExcerptAndRevision(t *testing.T) {
	s := &Service{traceDir: t.TempDir()}
	commit := strings.Repeat("b", 40)
	block := apimodel.TraceBlock{
		Title: "Process", Symbol: "run", Path: "pkg/lib.py", Start: 2, End: 3, Code: "def run():\n    return parse()",
		FocusStart: 3, FocusEnd: 3, Contribution: "Try an empty record.",
		Test: &apimodel.TraceTest{Path: "tests/test_lib.py", Symbol: "test_parse", Start: 12, End: 14},
	}
	attach := func() *apimodel.SourceTrace {
		trace := apimodel.SourceTrace{RepoID: 42, Slug: "o/r", Commit: commit, Title: "Read a record", Tracked: 4, Indexed: 2, Blocks: []apimodel.TraceBlock{block, block}}
		payload, err := json.Marshal(trace)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(s.traceDir, "42-"+commit+".json"), payload, 0600); err != nil {
			t.Fatal(err)
		}
		p := apimodel.RepoPreview{GitHubID: 42, Slug: "o/r"}
		s.attachTrace(&p, commit)
		return p.SourceTrace
	}
	if got := attach(); got == nil || got.Blocks[0].Contribution != block.Contribution || got.Blocks[0].Test == nil || got.Blocks[0].Test.Symbol != "test_parse" {
		t.Fatal("missing contributor evidence")
	}
	block.Test.Code = "def test_parse():\n    result = run()\n    assert result"
	block.Test.CallLine = 13
	if got := attach(); got == nil || got.Blocks[0].Test.Code != block.Test.Code {
		t.Fatal("missing test code")
	}
	block.Test.CallLine = 16
	if attach() != nil {
		t.Fatal("test call outside excerpt")
	}
	block.Test.CallLine = 13
	block.Test.Code = "only one line"
	if attach() != nil {
		t.Fatal("mismatched test range")
	}
	block.Test.Code = ""
	block.Test.CallLine = 0
	block.FocusEnd = 4
	if attach() != nil {
		t.Fatal("accepted a highlight outside the excerpt")
	}
	block.FocusEnd = 3
	block.Test.Path = "../unrelated.py"
	if attach() != nil {
		t.Fatal("accepted a test outside the repository")
	}
}

func TestSourceExamplesMustCiteAVisibleExpectation(t *testing.T) {
	b := apimodel.TraceBlock{
		Symbol:  "format",
		Test:    &apimodel.TraceTest{Start: 4, End: 5, CallLine: 4, Code: "actual = format('a')\nassert actual == 'A'"},
		Example: &apimodel.TraceExample{Kind: "test", Line: 5, Expression: "actual", Expected: "'A'", Alternative: "'a'"},
	}
	if !validExample(b) {
		t.Fatal("missing cited test expectation")
	}
	for _, change := range []func(*apimodel.TraceExample){
		func(e *apimodel.TraceExample) { e.Line = 4 },
		func(e *apimodel.TraceExample) { e.Line = 6 },
		func(e *apimodel.TraceExample) { e.Expected = "'B'" },
		func(e *apimodel.TraceExample) { e.Alternative = e.Expected },
		func(e *apimodel.TraceExample) { e.Kind = "observed" },
		func(e *apimodel.TraceExample) { e.Expression = "" },
	} {
		altered := *b.Example
		change(&altered)
		other := b
		other.Example = &altered
		if validExample(other) {
			t.Fatalf("accepted unsupported example %+v", altered)
		}
	}
	b.Example = &apimodel.TraceExample{Kind: "doc", Line: 10, Expression: "format('a')", Expected: "'A'", Alternative: "'a'", Code: "    >>> format('a')\n    'A'"}
	if !validExample(b) {
		t.Fatal("missing documented example")
	}
	b.Symbol = "wrong"
	if validExample(b) {
		t.Fatal("cross-function example")
	}
}
