package crawler

import (
	"fmt"
	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"strings"
	"testing"
)

func TestPipIncludesCannotProveDependencyAbsence(t *testing.T) {
	for _, directive := range []string{"-rbase.txt", "-r base.txt", "--requirement=base.txt", "--requirement base.txt", "-cbase.txt", "-c base.txt", "--constraint=base.txt", "--constraint base.txt", "-e../other", "--editable=../other", "--unknown-dependencies=x", "-r../outside.txt", "-rhttps://example.com/requirements.txt", "-r/absolute.txt"} {
		t.Run(directive, func(t *testing.T) {
			insp := InspectionFromSources("Python", []string{"pyproject.toml", "requirements.txt"}, map[string]string{"pyproject.toml": "[project]\nname='renamed'\n", "requirements.txt": directive + "\n"})
			got := Classify(insp)
			if got.Status == VerdictResolved || len(got.Limitations) == 0 {
				t.Fatalf("unresolved include yielded %s/%s: %v", got.Kind, got.Status, got.Limitations)
			}
		})
	}
}

func TestPipAcquiredIncludes(t *testing.T) {
	for _, tc := range []struct {
		name, directive string
		extra           map[string]string
		want            apimodel.RepoKind
		resolved        bool
	}{
		{"compact acquired", "-rbase.txt", map[string]string{"base.txt": "fastapi==0.115\n"}, apimodel.KindBackend, true},
		{"nested relative", "-rconfig/base.txt", map[string]string{"config/base.txt": "-r../shared.txt\n", "shared.txt": "flask\n"}, apimodel.KindBackend, true},
		{"nested requirements constraint does not install framework", "-cconfig/requirements.txt", map[string]string{"config/requirements.txt": "fastapi==0.115\n"}, apimodel.KindLibrary, true},
		{"constraint does not install framework", "-cbase.txt", map[string]string{"base.txt": "fastapi==0.115\n"}, apimodel.KindLibrary, true},
		{"cycle", "-rbase.txt", map[string]string{"base.txt": "-rrequirements.txt\n"}, apimodel.KindOther, false},
		{"escape", "-r../base.txt", map[string]string{"../base.txt": "fastapi\n"}, apimodel.KindOther, false},
		{"foreign component", "-rchild/base.txt", map[string]string{"child/pyproject.toml": "[project]\nname='child'\n", "child/base.txt": "requests\n"}, apimodel.KindOther, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{"pyproject.toml": "[project]\nname='renamed'\n", "requirements.txt": tc.directive + "\n"}
			for p, s := range tc.extra {
				files[p] = s
			}
			paths := sortedKeys(files)
			insp := InspectionFromSources("Python", paths, files)
			got := Classify(insp)
			if tc.resolved {
				if got.Status != VerdictResolved || got.Kind != tc.want {
					t.Fatalf("got %s/%s want %s: %v", got.Kind, got.Status, tc.want, got.Limitations)
				}
				basisPremisesValidate(t, insp, got.Basis)
			} else if got.Status == VerdictResolved {
				t.Fatalf("unresolved graph classified as %s", got.Kind)
			}
		})
	}
}

func TestPipIncludeBudgetAndClipping(t *testing.T) {
	files := map[string]string{"pyproject.toml": "[project]\nname='renamed'\n", "requirements.txt": "-r0.txt\n"}
	for i := 0; i < 30; i++ {
		files[fmt.Sprintf("%d.txt", i)] = fmt.Sprintf("-r%d.txt\n", i+1)
	}
	insp := InspectionFromSources("Python", sortedKeys(files), files)
	got := Classify(insp)
	if got.Status == VerdictResolved || !strings.Contains(strings.Join(got.Limitations, " "), "budget") {
		t.Fatalf("budget not surfaced: %+v", got)
	}
	files = map[string]string{"pyproject.toml": "[project]\nname='renamed'\n", "requirements.txt": "-rbase.txt\n", "base.txt": "fastapi"}
	insp = InspectionFromSources("Python", sortedKeys(files), files)
	for i := range insp.Files {
		if insp.Files[i].Path == "base.txt" {
			insp.Files[i].Truncated = true
			insp.Files[i].Size = 50
		}
	}
	got = Classify(insp)
	if got.Status == VerdictResolved {
		t.Fatalf("clipped include resolved as %s", got.Kind)
	}
}

func TestPipIncludedWitnessRequiresAcquiredIncludeChain(t *testing.T) {
	files := map[string]string{"requirements.txt": "-rbase.txt\n", "base.txt": "fastapi\n"}
	insp := InspectionFromSources("Python", sortedKeys(files), files)
	got := Classify(insp)
	if got.Basis == nil {
		t.Fatal("missing included framework basis")
	}
	witness := got.Basis.Premises[0].Witness
	if witness.Path != "base.txt" {
		t.Fatalf("unexpected dependency witness: %+v", witness)
	}
	for i := range insp.Files {
		if insp.Files[i].Path == "requirements.txt" {
			insp.Files[i].Content = "requests\n"
		}
	}
	if err := validateWitness(indexInspection(insp), witness); err == nil {
		t.Fatal("detached included file still validates as requirement source")
	}
}

func TestPipNonDependencyOptionsRemainSupported(t *testing.T) {
	specs, unsupported := parseRequirements("--index-url https://example.com/simple\n--extra-index-url=https://example.com/simple\n--hash=sha256:abc\n--no-index\n--find-links ./wheels\nrequests==2.32\n")
	if len(unsupported) != 0 || len(specs) != 1 || specs[0] != "requests==2.32" {
		t.Fatalf("specs=%v unsupported=%v", specs, unsupported)
	}
}
