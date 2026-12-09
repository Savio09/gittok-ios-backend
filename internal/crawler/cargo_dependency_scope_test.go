package crawler

import (
	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"testing"
)

func TestCargoDependencyScope(t *testing.T) {
	for _, tc := range []struct {
		name, deps string
		want       apimodel.RepoKind
		unresolved bool
	}{
		{"runtime alias", "[dependencies]\nweb={package='axum',version='0.8'}\n", apimodel.KindBackend, false},
		{"alias overrides misleading key", "[dependencies]\naxum={package='serde',version='1'}\n", apimodel.KindCLI, false},
		{"CLI alias", "[dependencies]\nargs={package='clap',version='4'}\n", apimodel.KindCLI, false},
		{"target framework", "[target.'cfg(unix)'.dependencies]\naxum='0.8'\n", apimodel.KindOther, true},
		{"target alias", "[target.'cfg(unix)'.dependencies]\nweb={package='axum',version='0.8'}\n", apimodel.KindOther, true},
		{"optional framework", "[dependencies]\naxum={version='0.8',optional=true}\n", apimodel.KindOther, true},
		{"workspace alias unknown", "[dependencies]\nweb={workspace=true}\n", apimodel.KindOther, true},
		{"workspace framework unknown", "[dependencies]\naxum={workspace=true}\n", apimodel.KindOther, true},
		{"dev framework", "[dev-dependencies]\naxum='0.8'\n", apimodel.KindCLI, false},
		{"build framework", "[build-dependencies]\naxum='0.8'\n", apimodel.KindCLI, false},
		{"target dev framework", "[target.'cfg(unix)'.dev-dependencies]\naxum='0.8'\n", apimodel.KindCLI, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			insp := InspectionFromSources("Rust", []string{"Cargo.toml", "src/main.rs"}, map[string]string{"Cargo.toml": "[package]\nname='renamed-product'\nedition='2021'\n" + tc.deps})
			got := Classify(insp)
			if tc.unresolved {
				if got.Status == VerdictResolved || got.Basis != nil {
					t.Fatalf("conditional dependency resolved as %s: %+v", got.Kind, got.Basis)
				}
				if len(got.Limitations) == 0 {
					t.Fatal("missing conditional coverage limitation")
				}
			} else if got.Kind != tc.want || got.Status != VerdictResolved {
				t.Fatalf("got %s/%s want %s: %v", got.Kind, got.Status, tc.want, got.Limitations)
			}
			if got.Basis != nil {
				basisPremisesValidate(t, insp, got.Basis)
			}
		})
	}
}

func TestCargoAliasWitnessBindsPackageIdentity(t *testing.T) {
	insp := InspectionFromSources("Rust", []string{"Cargo.toml", "src/main.rs"}, map[string]string{"Cargo.toml": "[package]\nname='api'\n[dependencies]\nweb={package='axum',version='0.8'}\n"})
	got := Classify(insp)
	if got.Basis == nil || got.Kind != apimodel.KindBackend {
		t.Fatalf("missing backend basis: %+v", got)
	}
	bound := false
	for _, p := range got.Basis.Premises {
		if p.Witness.Value == "axum" {
			bound = true
			changed := insp
			changed.Files = append([]SourceFile(nil), insp.Files...)
			changed.Files[0].Content = "[package]\nname='api'\n[dependencies]\nweb={package='serde',version='1'}\n"
			if validateWitness(indexInspection(changed), p.Witness) == nil {
				t.Fatal("alias witness survived package change")
			}
		}
	}
	if !bound {
		t.Fatal("basis does not bind canonical package name")
	}
}
