package preview

import (
	"strings"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/crawler"
)

func TestSourcePairIsAnExactBoundedReadingPath(t *testing.T) {
	for _, tc := range []struct{ file, src string }{
		{"src/main.rs", "fn fit_frame(n: i32) -> i32 {\n    n * 2\n}\nfn render_frame() {\n    let width = fit_frame(42);\n}\n"},
		{"app.js", "function fit_frame(n) {\n  return n*2;\n}\nexport function render_frame() {\n  return fit_frame(10);\n}\n"},
		{"shared/video.c", "static int fit_frame(int n) {\n    return n * 2;\n}\nint render_frame(void) {\n    return fit_frame(10);\n}"},
		{"core.cpp", "static int fit_frame(int n) {\n    return n * 2;\n}\nint render_frame() {\n    return fit_frame(10);\n}"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			in := inputForTest()
			in.Repo.Public = true
			in.Repo.ID = 73
			in.Inspection = crawler.InspectionFromSources("", []string{tc.file}, map[string]string{tc.file: tc.src})
			in.Inspection.Revision = crawler.Revision{Resolved: true, Ref: testSHA}
			p := Build(in)
			trace := SourcePair(in, p)
			if trace == nil || len(trace.Blocks) != 2 || trace.Origin != "source_pair" || trace.RepoID != 73 || trace.Commit != testSHA || !trace.Partial {
				t.Fatalf("missing evidence: %+v", trace)
			}
			a, b := trace.Blocks[0], trace.Blocks[1]
			if a.Symbol != "render_frame" || a.CallName != "fit_frame" || b.Symbol != "fit_frame" || a.FocusStart != 5 || b.Start != 1 || b.Contribution == "" {
				t.Fatalf("missing focus: %+v %+v", a, b)
			}
			for _, block := range trace.Blocks {
				lines := strings.Split(tc.src, "\n")
				if block.Path != tc.file || block.Code != strings.Join(lines[block.Start-1:block.End], "\n") || block.End-block.Start > 8 {
					t.Fatalf("wrong citation %+v", block)
				}
			}
			p.GitHubID++
			if SourcePair(in, p) != nil {
				t.Fatal("ignored a repository change")
			}
		})
	}
}

func TestSourcePairRejectsCoincidences(t *testing.T) {
	for _, call := range []string{"// fit_frame(1);", "/* fit_frame(1); */", "'fit_frame(1)'", "obj.fit_frame(1);", "var fit_frame = other; fit_frame(1);", "return other(1);", "fit_frame(1); }\nfunction fit_frame(n) { return n*3;"} {
		in := inputForTest()
		in.Repo.Public = true
		in.Repo.ID = 73
		code := "function fit_frame(n) { return n * 2; }\nfunction render_frame() {\n" + call + "\n}\n"
		in.Inspection = crawler.InspectionFromSources("", []string{"app.js"}, map[string]string{"app.js": code})
		in.Inspection.Revision = crawler.Revision{Resolved: true, Ref: testSHA}
		if tr := SourcePair(in, Build(in)); tr != nil {
			t.Errorf("accepted %q", call)
		}
	}
}

func TestNamespaceAndDisplayBranch(t *testing.T) {
	cpp := crawler.SourceFile{Path: "battery.cpp", Content: "namespace app::battery {\nint read_level(int n) {\n return n*2;\n}\nint report_battery(int n) {\n return read_level(n);\n}\n}\n"}
	if b, _ := readingPair(cpp, ".cpp", "battery"); len(b) != 2 || b[1].Start != 2 {
		t.Fatalf("missing same namespace path: %+v", b)
	}
	cpp.Content = strings.Replace(cpp.Content, "int report_battery", "}\nnamespace client {\nint report_battery", 1)
	if b, _ := readingPair(cpp, ".cpp", "battery"); len(b) != 0 {
		t.Fatal("joined different namespaces")
	}
	js := crawler.SourceFile{Path: "display.js", Content: "function viewerSize(platform) {\n  if (platform === 'windows') {\n    return { width: w, height: h };\n  }\n  return defaults;\n}\nfunction chooseSize() {\n  const { width, height } = viewerSize('windows');\n}\n"}
	b, _ := readingPair(js, ".js", "display")
	if len(b) != 2 || !strings.Contains(b[0].Explanation, "windows") || b[1].FocusStart != 2 || b[1].FocusEnd != 3 || !strings.Contains(b[1].Explanation, "width") {
		t.Fatalf("no explanation for the selected branch: %+v", b)
	}
}
