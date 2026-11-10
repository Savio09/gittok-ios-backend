package preview

import (
	"strings"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/crawler"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

func TestEcosystemRoleProofsRemainVisibleAndRevalidate(t *testing.T) {
	for _, tc := range []struct {
		name     string
		files    map[string]string
		want     apimodel.RepoKind
		decisive string
	}{
		{"Flutter app", map[string]string{"pubspec.yaml": "name: actual_app\ndependencies:\n  flutter:\n    sdk: flutter\n", "lib/main.dart": "void main() {}\n"}, apimodel.KindMobile, "Flutter application entry"},
		{"Vite library with demo", map[string]string{"package.json": `{"exports":"./dist/index.js","dependencies":{"react":"19"}}`, "vite.config.ts": `export default {build: {lib: {entry: 'src/index.ts'}}}`, "index.html": "<div id=demo></div>", "src/index.ts": "export const value = 1"}, apimodel.KindLibrary, "static Vite library build entry"},
		{"Cargo alias", map[string]string{"Cargo.toml": "[package]\nname='api'\n[dependencies]\nweb={package='axum',version='0.8'}\n", "src/main.rs": "fn main(){}"}, apimodel.KindBackend, "axum"},
		{"pip acquired include", map[string]string{"pyproject.toml": "[project]\nname='api'\n", "requirements.txt": "-rbase.txt\n", "base.txt": "fastapi==0.115\n"}, apimodel.KindBackend, "fastapi==0.115"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var paths []string
			for p := range tc.files {
				paths = append(paths, p)
			}
			insp := crawler.InspectionFromSources("", paths, tc.files)
			insp.Revision = crawler.Revision{Ref: proofSHA, Resolved: true}
			insp.TreeRequest = githubclient.TreeRequestPath("o", "r", proofSHA)
			in := Input{Repo: githubclient.Repo{Owner: "o", Name: "r", FullName: "o/r"}, Inspection: insp}
			preview := Build(in)
			claim, ok := kindProof(preview)
			if preview.Kind != tc.want || !ok {
				t.Fatalf("got %s proof=%v want %s", preview.Kind, ok, tc.want)
			}
			if !strings.Contains(claim.Explanation, tc.decisive) {
				t.Fatalf("missing decisive premise %q: %s", tc.decisive, claim.Explanation)
			}
			if err := ValidateClaim(in, claim); err != nil {
				t.Fatalf("proof rejected: %v", err)
			}
		})
	}
}
