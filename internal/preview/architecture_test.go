package preview

import (
	"reflect"
	"strings"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/crawler"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

func TestBuildArchitectureIsStrictlyReadmeIndependent(t *testing.T) {
	cases := []struct {
		name string
		in   Input
		kind apimodel.RepoKind
	}{
		{"cli corpus", corpusInput(t, "cli__cli.json"), apimodel.KindCLI},
		{"plantly mobile corpus", corpusInput(t, "Savio09__plantly.json"), apimodel.KindMobile},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withReadme := BuildArchitecture(tc.in, tc.kind)
			if withReadme == nil {
				t.Fatal("expected non-nil architecture")
			}
			if !withReadme.ReadmeIndependent {
				t.Error("expected ReadmeIndependent=true")
			}
			if withReadme.EvidenceMode != apimodel.NotExecuted {
				t.Errorf("EvidenceMode = %q, want not_executed", withReadme.EvidenceMode)
			}

			stripped := tc.in
			stripped.Inspection.Paths = nil
			for _, p := range tc.in.Inspection.Paths {
				if !isReadmeFilename(p) {
					stripped.Inspection.Paths = append(stripped.Inspection.Paths, p)
				}
			}
			stripped.Inspection.Files = nil
			for _, f := range tc.in.Inspection.Files {
				if !isReadmeFilename(f.Path) {
					stripped.Inspection.Files = append(stripped.Inspection.Files, f)
				}
			}

			withoutReadme := BuildArchitecture(stripped, tc.kind)
			if !reflect.DeepEqual(withReadme, withoutReadme) {
				t.Fatalf("README affected CodeArchitecture!\nwith:    %+v\nwithout: %+v", withReadme, withoutReadme)
			}
		})
	}
}

func TestBuildArchitectureAcrossAllSixLenses(t *testing.T) {
	sha := strings.Repeat("a", 40)
	baseRepo := func(name, lang string) githubclient.Repo {
		return githubclient.Repo{Owner: "acme", Name: name, FullName: "acme/" + name, Language: lang, Public: true, ID: 42}
	}
	makeInput := func(name, lang string, paths []string, files map[string]string) Input {
		insp := crawler.InspectionFromSources(lang, paths, files)
		insp.Revision = crawler.Revision{Ref: sha, Resolved: true}
		return Input{Repo: baseRepo(name, lang), Inspection: insp}
	}

	t.Run("backend routes and storage", func(t *testing.T) {
		in := makeInput("api-svc", "Go",
			[]string{"go.mod", "cmd/server/main.go", "internal/http/routes.go", "Dockerfile"},
			map[string]string{
				"go.mod":                  "module github.com/acme/api-svc\nrequire github.com/jackc/pgx/v5 v5.5.0\n",
				"cmd/server/main.go":      "package main\nimport \"net/http\"\nfunc main() { http.ListenAndServe(\":8080\", nil) }\n",
				"internal/http/routes.go": "package http\nfunc register(mux *http.ServeMux) { mux.HandleFunc(\"GET /v1/items\", list) }\n",
				"Dockerfile":              "FROM golang:1.22\nEXPOSE 8080\n",
			},
		)
		arch := BuildArchitecture(in, apimodel.KindBackend)
		if arch == nil || arch.Lens != apimodel.KindBackend {
			t.Fatalf("unexpected arch: %+v", arch)
		}
		if len(arch.EntryPoints) == 0 || arch.EntryPoints[0].Path != "cmd/server/main.go" {
			t.Fatalf("missing Go entrypoint: %+v", arch.EntryPoints)
		}
		hasRoute, hasStorage, hasExpose := false, false, false
		for _, h := range arch.Highlights {
			if h.Kind == "route" && strings.Contains(h.Label, "/v1/items") {
				hasRoute = true
			}
			if h.Kind == "storage" && strings.Contains(h.Label, "PostgreSQL") {
				hasStorage = true
			}
			if h.Kind == "container" && strings.Contains(h.Label, "EXPOSE 8080") {
				hasExpose = true
			}
		}
		if !hasRoute || !hasStorage || !hasExpose {
			t.Fatalf("expected route+storage+expose highlights, got %+v", arch.Highlights)
		}
	})

	t.Run("library coordinate and zero deps", func(t *testing.T) {
		in := makeInput("tiny-lib", "Rust",
			[]string{"Cargo.toml", "src/lib.rs", "src/parser.rs"},
			map[string]string{
				"Cargo.toml": "[package]\nname = \"tiny-lib\"\nversion = \"0.1.0\"\n",
				"src/lib.rs": "pub mod parser;\npub fn parse(s: &str) -> bool { !s.is_empty() }\n",
			},
		)
		arch := BuildArchitecture(in, apimodel.KindLibrary)
		if arch == nil || arch.Lens != apimodel.KindLibrary {
			t.Fatalf("unexpected arch: %+v", arch)
		}
		hasCoord, hasZeroDeps, hasPub := false, false, false
		for _, h := range arch.Highlights {
			if h.Kind == "package" && h.Label == "tiny-lib" {
				hasCoord = true
			}
			if h.Kind == "dependency_footprint" && h.Label == "Zero runtime deps" {
				hasZeroDeps = true
			}
			if h.Kind == "export" && strings.Contains(h.Label, "pub ") {
				hasPub = true
			}
		}
		if !hasCoord || !hasZeroDeps || !hasPub {
			t.Fatalf("expected package+zero-deps+export highlights, got %+v", arch.Highlights)
		}
	})

	t.Run("frontend app shell and components", func(t *testing.T) {
		in := makeInput("web-ui", "TypeScript",
			[]string{"package.json", "index.html", "src/App.tsx", "src/components/Board.tsx", "src/pages/Home.tsx"},
			map[string]string{
				"package.json": `{"name":"web-ui","private":true,"dependencies":{"react":"^18.0.0","tailwindcss":"^3.4.0"},"scripts":{"dev":"vite"}}`,
			},
		)
		arch := BuildArchitecture(in, apimodel.KindFrontend)
		if arch == nil || arch.Lens != apimodel.KindFrontend || len(arch.Highlights) == 0 {
			t.Fatalf("unexpected frontend arch: %+v", arch)
		}
	})

	t.Run("other lens stays honest", func(t *testing.T) {
		in := makeInput("mystery", "Rust",
			[]string{"crates/core/src/a.rs", "crates/cli/src/b.rs"},
			map[string]string{},
		)
		arch := BuildArchitecture(in, apimodel.KindOther)
		if arch == nil || arch.Lens != apimodel.KindOther || !strings.Contains(arch.Summary, "type unconfirmed") {
			t.Fatalf("unexpected other arch: %+v", arch)
		}
	})

	t.Run("fallback from cached preview ignores README claims", func(t *testing.T) {
		p := Build(corpusInput(t, "cli__cli.json"))
		arch := BuildArchitectureFromPreview(&p)
		if arch == nil || arch.Lens != apimodel.KindCLI || !arch.ReadmeIndependent {
			t.Fatalf("unexpected fallback arch: %+v", arch)
		}
		if arch.Commit == "" {
			t.Errorf("expected commit extracted from source URLs")
		}
	})
}
