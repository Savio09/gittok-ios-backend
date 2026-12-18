package sandbox

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
)

func TestDockerCommandArgsHardening(t *testing.T) {
	for recipe := range SupportedRecipes {
		_, args, display, err := DockerCommandArgs(recipe, "/tmp/repo")
		if err != nil {
			t.Fatalf("DockerCommandArgs(%s): %v", recipe, err)
		}
		if display == "" {
			t.Fatalf("expected non-empty display command for %s", recipe)
		}
		for _, required := range []string{"--rm", "--network=none", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--pids-limit=64", "--memory=256m"} {
			if !slices.Contains(args, required) {
				t.Fatalf("recipe %s missing hardening flag %s in %v", recipe, required, args)
			}
		}
	}
}

func TestExecuteContainerProbeAndScrubbing(t *testing.T) {
	commit := "841634ed2a0da5d5ac2d867db533da8131266cb2"
	mockExec := func(_ context.Context, name string, args ...string) ([]byte, []byte, int, error) {
		if name != "docker" {
			t.Fatalf("expected docker binary, got %q", name)
		}
		return []byte("\x1b[32mimported: colorama\x1b[0m\ntoken: ghp_1234567890abcdefghij\n"), nil, 0, nil
	}
	obs, err := ExecuteContainerProbe(context.Background(), mockExec, ProbeRequest{
		RepoID:  18892209,
		Slug:    "tartley/colorama",
		Commit:  commit,
		Recipe:  "python-import-probe-v1",
		WorkDir: "/tmp/colorama",
	})
	if err != nil {
		t.Fatalf("ExecuteContainerProbe: %v", err)
	}
	if obs.EvidenceMode != apimodel.ObservedRunning || obs.ExitCode != 0 {
		t.Fatalf("unexpected obs: %+v", obs)
	}
	if strings.Contains(obs.Stdout, "\x1b") || strings.Contains(obs.Stdout, "ghp_1234567890") {
		t.Fatalf("output was not scrubbed: %q", obs.Stdout)
	}
	if !strings.Contains(obs.Stdout, "imported: colorama") || !strings.Contains(obs.Stdout, "[REDACTED]") {
		t.Fatalf("expected scrubbed content in stdout, got %q", obs.Stdout)
	}
}
