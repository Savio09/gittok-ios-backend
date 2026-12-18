package analysis

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

func exampleProvider() *snapshotGitHub {
	f := snapshotProvider()
	f.repo.Language = "JavaScript"
	f.repo.Metadata["language"] = githubclient.MetadataField{Value: f.repo.Language}
	f.tree.Entries = nil
	f.fetched.Files = nil
	for _, pair := range [][2]string{
		{"README.md", "Turn a name into a slug.\n\n~~~js\nimport slugify from 'tidy';\n\nslugify('My dog');\n//=> 'my-dog'\n~~~\n"},
		{"package.json", "{\"name\":\"tidy\",\"exports\":{\"default\":\"./index.js\"}}"},
		{"index.js", "// A small helper.\nexport default function slugify(name) {\n  return name.toLowerCase().replaceAll(' ', '-');\n}\n\nexport const other = 1;\n"},
		{"test.js", "import slugify from './index.js';\nassert.equal(slugify('A B'), 'a-b');\n"},
	} {
		f.tree.Entries = append(f.tree.Entries, githubclient.TreeEntry{Path: pair[0], Type: "blob", Size: len(pair[1])})
		f.fetched.Files = append(f.fetched.Files, githubclient.FileContent{Path: pair[0], Content: pair[1], Size: len(pair[1])})
	}
	return f
}

func TestPublishedExampleReachesExportAndAssertionOnColdAndCachedReads(t *testing.T) {
	f := exampleProvider()
	s := NewService(f)
	s.publicOnly = true
	s.cache = openTestCache(t, t.TempDir(), testLimits(), &fakeClock{time.Now()})
	p, err := s.Preview(context.Background(), "o", "r")
	if err != nil {
		t.Fatal(err)
	}
	tr := p.SourceTrace
	if tr == nil || tr.Commit != strings.Repeat("a", 40) || tr.RepoID != 42 || tr.Slug != "o/r" || tr.Origin != "documented_example" || len(tr.Blocks) != 3 || !tr.Partial {
		t.Fatalf("want a three-step documented example, got %+v", tr)
	}
	for i, b := range tr.Blocks {
		file := f.fetched.Files[[]int{0, 2, 3}[i]]
		lines := strings.Split(file.Content, "\n")
		if b.Path != file.Path || b.Start < 1 || b.End > len(lines) || b.Code != strings.Join(lines[b.Start-1:b.End], "\n") || !strings.Contains(b.Code, "slugify") || !strings.Contains(b.Code, "(") {
			t.Fatalf("missing or inaccurate citation: %+v", b)
		}
	}
	if tr.Blocks[1].End != 4 || !strings.Contains(tr.Blocks[1].Code, "replaceAll") || tr.Blocks[2].Contribution == "" {
		t.Fatalf("lost the actual implementation or practice step: %+v", tr)
	}
	if !strings.Contains(tr.Blocks[2].Explanation, "A B") || !strings.Contains(tr.Blocks[2].Explanation, "a-b") {
		t.Fatalf("reader must see both test values: %s", tr.Blocks[2].Explanation)
	}
	before := f.calls
	hit, err := s.Preview(context.Background(), "o", "r")
	if err != nil || f.calls != before+1 || !reflect.DeepEqual(hit.SourceTrace, tr) {
		t.Fatalf("cache hit lost path: %+v %v, metadata calls %d", hit.SourceTrace, err, f.calls-before)
	}
	f.finalPrivate = true
	if _, err = s.Preview(context.Background(), "o", "r"); err == nil {
		t.Fatal("served a private repository from cache")
	}
}

func TestPublishedExampleDeclinesUnrelatedOrUnverifiedCode(t *testing.T) {
	for _, tc := range []struct {
		name     string
		file     int
		from, to string
		want     int
	}{
		{"assigned result", 0, "slugify('My dog');", "const value = slugify('My dog');", 3},
		{"member of another object", 0, "slugify('My dog');", "const value = other.slugify('My dog');", 0},
		{"multiline assertion", 3, "assert.equal(slugify('A B'), 'a-b');", "t.is(\n  slugify('A B'),\n  'a-b'\n);", 3},
		{"unclosed assertion", 3, "assert.equal(slugify('A B'), 'a-b');", "t.is(\n  slugify('A B'),\n  'a-b'", 2},
		{"another package", 0, "from 'tidy'", "from 'wrong'", 0},
		{"unrelated call", 0, "slugify(", "other(", 0},
		{"wrong entry", 1, "index.js", "different.js", 0},
		{"no export", 2, "export default ", "", 0},
		{"ambiguous", 2, "export const other = 1;", "export default function slugify(a) { return a; }", 0},
		{"test uses another module", 3, "./index.js", "./other.js", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := exampleProvider()
			file := &f.fetched.Files[tc.file]
			file.Content = strings.ReplaceAll(file.Content, tc.from, tc.to)
			file.Size = len(file.Content)
			f.tree.Entries[tc.file].Size = file.Size
			s := NewService(f)
			s.publicOnly = true
			p, err := s.Preview(context.Background(), "o", "r")
			if err != nil {
				t.Fatal(err)
			}
			if (tc.want == 0 && p.SourceTrace != nil) || (tc.want > 0 && (p.SourceTrace == nil || len(p.SourceTrace.Blocks) != tc.want)) {
				t.Fatalf("want %d steps, got %+v", tc.want, p.SourceTrace)
			}
		})
	}
	if p, err := NewService(exampleProvider()).Preview(context.Background(), "o", "r"); err != nil || p.SourceTrace != nil {
		t.Fatal("unverified acquisition produced an example path")
	}
}

func TestExamplePathPrioritizesDocumentedOptionsOverParameterCheck(t *testing.T) {
	f := exampleProvider()
	file := &f.fetched.Files[2]
	file.Content = "export default function slugify(text, options) {\n  if (typeof text !== 'string') {\n    throw new TypeError('bad input');\n  }\n  options = {\n    separator: '-',\n    lowercase: true,\n    ...options\n  };\n  return apply(text, options);\n}"
	file.Size = len(file.Content)
	f.tree.Entries[2].Size = file.Size
	s := NewService(f)
	s.publicOnly = true
	p, err := s.Preview(context.Background(), "o", "r")
	if err != nil || p.SourceTrace == nil {
		t.Fatalf("missing example: %v", err)
	}
	b := p.SourceTrace.Blocks[1]
	if b.FocusStart != 6 || b.FocusEnd != 7 || !strings.Contains(b.Explanation, "separator") || !strings.Contains(b.Explanation, "lowercase") {
		t.Fatalf("want actual options, got %+v", b)
	}
}
