package crawler

import (
	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"testing"
)

func TestViteProductRoles(t *testing.T) {
	for _, tc := range []struct {
		name, config string
		paths        []string
		want         apimodel.RepoKind
		resolved     bool
	}{
		{"library with a root demo", `export default {build: {lib: {entry: 'src/main.ts'}}}`, []string{"index.html", "src/main.ts"}, apimodel.KindLibrary, true},
		{"static library", `export default {build: {lib: {entry: 'src/index.ts', formats: ['es']}}}`, nil, apimodel.KindLibrary, true},
		{"defineConfig library", `import { defineConfig } from 'vite'; export default defineConfig({build: {lib: {entry: 'src/index.ts'}}});`, nil, apimodel.KindLibrary, true},
		{"dynamic config with demo entry", `export default chooseConfig()`, []string{"index.html", "src/main.tsx"}, apimodel.KindOther, false},
		{"dynamic configuration", `export default defineConfig(({mode}) => mode === 'lib' ? library : app)`, nil, apimodel.KindOther, false},
		{"library text in comment", `// build: {lib: {entry: 'src/index.ts'}}
export default chooseConfig()`, nil, apimodel.KindOther, false},
		{"actual app entry", `export default {}`, []string{"index.html", "src/main.tsx"}, apimodel.KindFrontend, true},
		{"CI helper entry", `export default {build: {lib: {entry: 'src/index.ts'}}}`, []string{"ci/index.html"}, apimodel.KindLibrary, true},
		{"demo entry", `export default {build: {lib: {entry: 'src/index.ts'}}}`, []string{"demo/index.html"}, apimodel.KindLibrary, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paths := append([]string{"package.json", "vite.config.ts", "src/index.ts"}, tc.paths...)
			insp := InspectionFromSources("TypeScript", paths, map[string]string{"package.json": `{"name":"renamed-kit","exports":"./dist/index.js","dependencies":{"react":"19"},"devDependencies":{"vite":"6"}}`, "vite.config.ts": tc.config})
			got := Classify(insp)
			if tc.resolved {
				if got.Kind != tc.want || got.Status != VerdictResolved {
					t.Fatalf("got %s/%s, want %s: %v", got.Kind, got.Status, tc.want, got.Limitations)
				}
				basisPremisesValidate(t, insp, got.Basis)
			} else if got.Status == VerdictResolved || got.Basis != nil {
				t.Fatalf("dynamic configuration resolved as %s", got.Kind)
			}
		})
	}
}

func TestStaticViteConfigurationRejectsExecutableAndClippedEvidence(t *testing.T) {
	for _, source := range []string{
		`export default {build:{lib:{entry:process.env.ENTRY}}}`,
		`export default {build:{lib:{entry:'src/index.ts'}}, ...overrides}`,
		`export default defineConfig({build:{lib:{entry:'src/index.ts'}}})`,
		"export default {build:{lib:{entry:`src/index.ts`}}}",
		`export default {build:{lib:{entry:'src/index.ts'}},plugins:[run()]}`,
	} {
		if staticViteLibrary(source) {
			t.Fatalf("accepted executable/unsupported config: %s", source)
		}
	}
	files := map[string]string{"package.json": `{"exports":"./dist/index.js","dependencies":{"react":"19"}}`, "vite.config.ts": `export default {build:{lib:{entry:'src/index.ts'}}}`}
	insp := InspectionFromSources("TypeScript", sortedKeys(files), files)
	for i := range insp.Files {
		if insp.Files[i].Path == "vite.config.ts" {
			insp.Files[i].Truncated = true
			insp.Files[i].Size += 20
		}
	}
	if got := Classify(insp); got.Status == VerdictResolved {
		t.Fatalf("clipped configuration resolved as %s", got.Kind)
	}
}
