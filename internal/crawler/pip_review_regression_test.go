package crawler

import (
	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"testing"
)

func TestPipReviewedIncludeSemantics(t *testing.T) {
	for _, tc := range []struct {
		name    string
		files   map[string]string
		backend bool
	}{
		{"requirement nested in constraint resets mode", map[string]string{"requirements.txt": "-cconstraints.txt\n", "constraints.txt": "-rbase.txt\n", "base.txt": "fastapi\n"}, true},
		{"independent requirements retains uncertainty", map[string]string{"requirements.txt": "requests\n", "config/requirements.txt": "fastapi\n"}, false},
		{"multiple options cannot hide includes", map[string]string{"requirements.txt": "--no-index --requirement=base.txt\n", "base.txt": "fastapi\n"}, false},
		{"option value then include cannot hide dependencies", map[string]string{"requirements.txt": "--index-url https://example.com/simple -rbase.txt\n", "base.txt": "fastapi\n"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.files["pyproject.toml"] = "[project]\nname='renamed'\n"
			insp := InspectionFromSources("Python", sortedKeys(tc.files), tc.files)
			got := Classify(insp)
			if tc.backend {
				if got.Kind != apimodel.KindBackend || got.Status != VerdictResolved {
					t.Fatalf("expected runtime backend, got %s/%s: %v", got.Kind, got.Status, got.Limitations)
				}
				basisPremisesValidate(t, insp, got.Basis)
			} else if got.Status == VerdictResolved || len(got.Limitations) == 0 {
				t.Fatalf("unknown dependency scope resolved as %s/%s: %v", got.Kind, got.Status, got.Limitations)
			}
		})
	}
}

func TestPipRuntimeWitnessRejectsChangedConstraintEdge(t *testing.T) {
	for _, included := range []string{"base.txt", "config/requirements.txt"} {
		t.Run(included, func(t *testing.T) {
			files := map[string]string{"requirements.txt": "-r" + included + "\n", included: "fastapi\n"}
			insp := InspectionFromSources("Python", sortedKeys(files), files)
			got := Classify(insp)
			if got.Basis == nil {
				t.Fatal("expected runtime backend basis")
			}
			w := got.Basis.Premises[0].Witness
			if err := validateWitness(indexInspection(insp), w); err != nil {
				t.Fatalf("original runtime witness rejected: %v", err)
			}
			for i := range insp.Files {
				if insp.Files[i].Path == "requirements.txt" {
					insp.Files[i].Content = "-c" + included + "\n"
				}
			}
			if err := validateWitness(indexInspection(insp), w); err == nil {
				t.Fatal("runtime witness survives changing requirement edge to constraint")
			}
		})
	}
}
