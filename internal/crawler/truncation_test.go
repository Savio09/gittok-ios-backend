package crawler

import (
	"strings"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
)

func TestTruncatedRequirementsKeepOnlyCompleteLogicalDeclarations(t *testing.T) {
	for _, tc := range []struct {
		name, consumed string
		want           map[string]string
	}{
		{"cut name", "requests==2\nfastapi", map[string]string{"requests": "requests==2"}},
		{"cut version", "requests==2\nfastapi==0.12", map[string]string{"requests": "requests==2"}},
		{"cut continued requirement", "requests==2\nfastapi \\\n >=0.12", map[string]string{"requests": "requests==2"}},
		{"cut CRLF continuation", "requests==2\r\nfastapi \\\r\n >=0.12", map[string]string{"requests": "requests==2"}},
		{"complete continuation", "requests \\\n >=2\nfastapi", map[string]string{"requests": "requests  >=2"}},
		{"clipped duplicate must not replace retained declaration", "requests==2\nrequests==3", map[string]string{"requests": "requests==2"}},
		{"no complete declaration", "fastapi", map[string]string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			insp := InspectionFromSources("Python", []string{"requirements.txt"}, map[string]string{"requirements.txt": tc.consumed})
			insp.Files[0].Truncated, insp.Files[0].Size = true, len(tc.consumed)+100
			facts := CollectFacts(insp)
			if len(facts) != len(tc.want) {
				t.Fatalf("facts = %+v, want only complete declarations %v", facts, tc.want)
			}
			for _, f := range facts {
				if want, ok := tc.want[f.Name]; !ok || f.Spec != want {
					t.Errorf("partial or changed declaration: %+v, want %v", f, tc.want)
				}
				if err := ValidateFact(insp, f); err != nil {
					t.Errorf("retained complete declaration does not validate: %v", err)
				}
			}
		})
	}
}

func TestTruncatedRequirementsDoNotProveNoFramework(t *testing.T) {
	for _, tc := range []struct {
		content string
		want    apimodel.RepoKind
	}{
		{"requests==2\nfastapi", apimodel.KindOther},
		{"requests==2\nunknown_dependency", apimodel.KindOther},
		{"fastapi==0.123\nrequests", apimodel.KindBackend},
	} {
		insp := InspectionFromSources("Python", []string{"pyproject.toml", "requirements.txt"}, map[string]string{
			"pyproject.toml": "[project]\nname='project'\nversion='1.0'\n", "requirements.txt": tc.content,
		})
		for i := range insp.Files {
			if insp.Files[i].Path == "requirements.txt" {
				insp.Files[i].Truncated, insp.Files[i].Size = true, len(tc.content)+100
			}
		}
		if got := Classify(insp); got.Kind != tc.want {
			t.Errorf("consumed %q: got %s, want %s; %v", tc.content, got.Kind, tc.want, got.Evidence())
		}
	}
}

func TestTruncatedPubspecDoesNotPublishGuessedDeclarationsOrRole(t *testing.T) {
	content := "name: widget\ndependencies:\n  flutter:\n    sdk: flutter\n  http: ^1.2"
	insp := InspectionFromSources("Dart", []string{"pubspec.yaml"}, map[string]string{"pubspec.yaml": content})
	insp.Files[0].Truncated, insp.Files[0].Size = true, len(content)+1
	if got := CollectFacts(insp); len(got) != 0 {
		t.Fatalf("truncated YAML declarations are not known complete: %+v", got)
	}
	if got := Classify(insp); got.Kind != apimodel.KindOther || got.Status != VerdictInconclusive {
		t.Fatalf("truncated YAML established product role: %+v", got)
	}
	insp.Files[0].Truncated = false
	if got := CollectFacts(insp); len(got) != 2 {
		t.Fatalf("full YAML lost declared dependencies: %+v", got)
	}
}

func TestTruncatedGoPackageNameRequiresObservedTerminator(t *testing.T) {
	for _, tc := range []struct {
		content   string
		truncated bool
		want      string
	}{
		{"package main", true, ""}, // could continue as mainlib
		{"package library", true, ""},
		{"package main\n", true, "main"},
		{"package main ", true, "main"},
		{"package main", false, "main"},
	} {
		got := analyzeGoFile(SourceFile{Path: "main.go", Content: tc.content, Truncated: tc.truncated})
		if got.pkg != tc.want {
			t.Errorf("content %q truncated=%t: package = %q, want %q", tc.content, tc.truncated, got.pkg, tc.want)
		}
	}
	insp := InspectionFromSources("Go", []string{"go.mod", "main.go"}, map[string]string{
		"go.mod":  "module example.com/lib\ngo 1.22\nrequire github.com/spf13/cobra v1.8.0\n",
		"main.go": "package main",
	})
	for i := range insp.Files {
		if insp.Files[i].Path == "main.go" {
			insp.Files[i].Truncated = true
		}
	}
	if got := Classify(insp); got.Kind == apimodel.KindCLI {
		t.Fatalf("clipped package mainlib prefix established CLI: %+v", got)
	}
}

func TestTruncatedDockerExposeRequiresCompleteLine(t *testing.T) {
	for _, tc := range []struct {
		content   string
		truncated bool
		want      bool
	}{
		{"FROM alpine\nEXPOSE 80", true, false}, // may continue as 8080
		{"FROM alpine\nEXPOSE 8080\nRUN ec", true, true},
		{"FROM alpine\nEXPOSE 8080", false, true},
		{"FROM alpine\nEXPOSE 80\\\n80", true, false},
		{"FROM alpine\nEXPOSE 80\\\n80\n", false, false},
		{"# escape=`\nFROM alpine\nEXPOSE 80`\n80", true, false},
		{"FROM alpine\nRUN echo \\\nEXPOSE 8080\n", true, false},
		{"FROM alpine\nRUN echo \\\n# comment\n\nEXPOSE 8080\n", true, false},
		{"FROM alpine\nEXPOSE 8080\nRUN echo \\\nmore", true, true},
	} {
		insp := InspectionFromSources("", []string{"Dockerfile"}, map[string]string{"Dockerfile": tc.content})
		insp.Files[0].Truncated = tc.truncated
		got := Classify(insp)
		start := strings.Index(tc.content, "EXPOSE")
		end := start + len(strings.Split(tc.content[start:], "\n")[0])
		w := Witness{Kind: WitnessSpan, Path: "Dockerfile", Start: start, End: end, Construct: constructDockerExpose}
		if valid := validateWitness(indexInspection(insp), w) == nil; valid != tc.want {
			t.Errorf("port witness validity=%t want %t", valid, tc.want)
		}
		hasPort := false
		for _, detail := range got.Evidence() {
			hasPort = hasPort || strings.Contains(detail, "declares EXPOSE")
		}
		if hasPort != tc.want {
			t.Errorf("content %q truncated=%t: port statement=%t want %t: %+v", tc.content, tc.truncated, hasPort, tc.want, got)
		}
	}
}
