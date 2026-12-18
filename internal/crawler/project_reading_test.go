package crawler

import (
	"fmt"
	"strings"
	"testing"
)

func TestSourceHeavyWorkspaceStillHasAPurpose(t *testing.T) {
	files := []string{"Cargo.toml", "src/main.rs", "README.md", "CONTRIBUTING.md"}
	for i := 0; i < 24; i++ {
		files = append(files, fmt.Sprintf("crates/package%d/Cargo.toml", i))
	}
	budget := DefaultSelectionBudget()
	selected := SelectFiles(blobs(files...), budget)
	if len(selected) != budget.MaxFiles {
		t.Fatalf("unexpected selection size: %d", len(selected))
	}
	for _, name := range files[:4] {
		if !contains(selected, name) {
			t.Fatalf("lost %s in a workspace with many manifests", name)
		}
	}
}

func TestInstallersAndPrivilegedCommandsAreNotUsage(t *testing.T) {
	for _, setup := range []string{
		"curl -fsSL https://example.org/get | sh",
		"$ curl https://example.org/bootstrap | bash",
		"# macOS\ncurl -fsSL https://example.org/install.sh \\\n | sh",
		"docker run --rm -it \\\n  --security-opt seccomp=unconfined \\\n  some-container",
		"wget https://example.org/bootstrap -O- | sudo sh",
		"export API_KEY=... \ncli --auth $API_KEY",
		"pip install example\nexample --foo", "npm install -g foo", "git clone x\ncd x\nmake --all",
		"rm -rf ./example\nrun --interactive", "bash <(curl https://example.org/bootstrap)",
		"python -m venv .venv\nsource .venv/bin/activate\nexample --run",
	} {
		fenced := "~~~sh\n" + setup + "\n~~~"
		_, sample := readmeEvidence(SourceFile{Path: "README.md", Content: fenced})
		if sample.Quote != "" {
			t.Errorf("presented setup as usage: %q", sample.Quote)
		}
		_, sample = readmeEvidence(SourceFile{Path: "README.md", Content: fenced + "\n\n### Usage\n~~~sh\ntool --preview garden\n~~~"})
		if strings.TrimSpace(sample.Quote) != "tool --preview garden" {
			t.Errorf("lost actual usage to %q", setup)
		}
	}
}
