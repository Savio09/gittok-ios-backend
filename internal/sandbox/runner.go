package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

// SupportedRecipes lists the deterministic, zero-network container probes
// executable by cmd/sandboxrun.
var SupportedRecipes = map[string]bool{
	"python-import-probe-v1": true,
	"node-cli-probe-v1":      true,
	"go-inspect-probe-v1":    true,
}

const (
	MaxObservationOutputBytes = 8192
	HardenedIsolationLabel    = "docker --network=none --read-only --cap-drop=ALL"
)

var (
	ansiEscapePattern = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)
	secretRedaction   = regexp.MustCompile(`(?i)(gh[pousr]_[A-Za-z0-9_]{10,}|sk-[A-Za-z0-9_-]{16,}|AKIA[0-9A-Z]{16}|Bearer\s+[A-Za-z0-9._-]{16,})`)
)

// ProbeRequest identifies one commit-pinned repository workspace to execute
// inside an ephemeral hardened container.
type ProbeRequest struct {
	RepoID  int64
	Slug    string
	Commit  string
	Recipe  string
	WorkDir string
}

// CommandExecutor executes an external command (docker) and returns stdout,
// stderr, exit code, and transport/launch error. Injectable for unit tests.
type CommandExecutor func(ctx context.Context, name string, args ...string) (stdout, stderr []byte, exitCode int, err error)

// ScrubOutput removes ANSI escapes and control characters, redacts obvious
// credentials, and bounds byte length cleanly.
func ScrubOutput(raw string, maxBytes int) string {
	if maxBytes <= 0 {
		maxBytes = MaxObservationOutputBytes
	}
	cleaned := ansiEscapePattern.ReplaceAllString(raw, "")
	cleaned = secretRedaction.ReplaceAllString(cleaned, "[REDACTED]")
	var b strings.Builder
	b.Grow(min(len(cleaned), maxBytes))
	for _, r := range cleaned {
		if r == '\n' || r == '\t' || !unicode.IsControl(r) {
			if b.Len()+len(string(r)) > maxBytes {
				break
			}
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}

// DockerCommandArgs builds strictly hardened, read-only, zero-network Docker
// CLI arguments for one of the SupportedRecipes.
func DockerCommandArgs(recipe, workDir string) (image string, args []string, displayCmd string, err error) {
	if !SupportedRecipes[recipe] {
		return "", nil, "", fmt.Errorf("unsupported sandbox recipe %q", recipe)
	}
	if strings.TrimSpace(workDir) == "" {
		return "", nil, "", errors.New("workDir is required")
	}
	base := []string{
		"run", "--rm",
		"--network=none",
		"--read-only",
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges",
		"--pids-limit=64",
		"--memory=256m",
		"--cpus=0.5",
		"--tmpfs", "/tmp:rw,noexec,nosuid,size=64m",
		"-v", workDir + ":/workspace:ro",
		"-w", "/workspace",
	}

	switch recipe {
	case "python-import-probe-v1":
		image = "python:3.12-slim"
		script := "import importlib, os, sys; sys.path.insert(0, '/workspace'); " +
			"pkgs = sorted(d for d in os.listdir('/workspace') if os.path.isfile(os.path.join('/workspace', d, '__init__.py')) and not d.startswith(('.', 'test'))); " +
			"print('packages:', ', '.join(pkgs[:6]) or 'none'); " +
			"mod = importlib.import_module(pkgs[0]) if pkgs else None; " +
			"exports = [a for a in dir(mod) if not a.startswith('_')][:12] if mod else []; " +
			"print('imported:', pkgs[0] if mod else 'none'); print('exports:', ', '.join(exports))"
		args = append(base, "-e", "PYTHONDONTWRITEBYTECODE=1", image, "python3", "-c", script)
		displayCmd = "python3 -c '<import-probe>'"
	case "node-cli-probe-v1":
		image = "node:22-alpine"
		script := "const fs = require('fs'); const pkg = JSON.parse(fs.readFileSync('/workspace/package.json', 'utf8')); " +
			"console.log('package:', pkg.name || 'unknown', pkg.version || ''); " +
			"console.log('main:', pkg.main || (pkg.exports ? 'exports' : 'none')); " +
			"console.log('bin:', typeof pkg.bin === 'string' ? pkg.bin : Object.keys(pkg.bin || {}).join(', ') || 'none');"
		args = append(base, image, "node", "-e", script)
		displayCmd = "node -e '<package-probe>'"
	case "go-inspect-probe-v1":
		image = "golang:1.23-alpine"
		args = append(base, "-e", "GOPROXY=off", "-e", "GOCACHE=/tmp/gocache", "-e", "GOPATH=/tmp/gopath", image, "go", "list", "-e", "-f", "{{.ImportPath}} ({{.Name}})", "./...")
		displayCmd = "GOPROXY=off go list -e ./..."
	}
	return image, args, displayCmd, nil
}

// ExecuteContainerProbe runs a single commit-pinned container probe using execFn
// and returns a validated, scrubbed RuntimeObservation.
func ExecuteContainerProbe(ctx context.Context, execFn CommandExecutor, req ProbeRequest) (apimodel.RuntimeObservation, error) {
	if execFn == nil {
		return apimodel.RuntimeObservation{}, errors.New("command executor is required")
	}
	if req.RepoID <= 0 || req.Slug == "" || !githubclient.ValidCommitID(req.Commit) {
		return apimodel.RuntimeObservation{}, errors.New("invalid probe identity")
	}
	_, args, displayCmd, err := DockerCommandArgs(req.Recipe, req.WorkDir)
	if err != nil {
		return apimodel.RuntimeObservation{}, err
	}
	runCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	start := time.Now()
	stdout, stderr, exitCode, execErr := execFn(runCtx, "docker", args...)
	durMS := int(time.Since(start).Milliseconds())
	if durMS <= 0 {
		durMS = 1
	}
	if execErr != nil {
		return apimodel.RuntimeObservation{}, fmt.Errorf("sandbox container execution failed: %w", execErr)
	}

	now := time.Now().UTC().Format(time.RFC3339)
	scrubOut := ScrubOutput(string(stdout), MaxObservationOutputBytes)
	scrubErr := ScrubOutput(string(stderr), MaxObservationOutputBytes)
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d|%s|%s|%d|%s", req.RepoID, req.Commit, req.Recipe, exitCode, scrubOut)))

	obs := apimodel.RuntimeObservation{
		ObservationID: hex.EncodeToString(sum[:16]),
		RepoID:        req.RepoID,
		Slug:          req.Slug,
		Commit:        req.Commit,
		Recipe:        req.Recipe,
		Command:       displayCmd,
		ExitCode:      exitCode,
		Stdout:        scrubOut,
		Stderr:        scrubErr,
		DurationMS:    durMS,
		Isolation:     HardenedIsolationLabel,
		ObservedAt:    now,
		EvidenceMode:  apimodel.ObservedRunning,
	}
	if err := ValidateObservation(obs); err != nil {
		return apimodel.RuntimeObservation{}, err
	}
	return obs, nil
}

// ValidateObservation enforces strict provenance, recipe, isolation, and output
// bounds before persisting or serving any RuntimeObservation.
func ValidateObservation(obs apimodel.RuntimeObservation) error {
	if obs.RepoID <= 0 || strings.TrimSpace(obs.Slug) == "" || !githubclient.ValidCommitID(obs.Commit) {
		return errors.New("invalid observation repository identity")
	}
	if !SupportedRecipes[obs.Recipe] {
		return fmt.Errorf("unsupported observation recipe %q", obs.Recipe)
	}
	if strings.TrimSpace(obs.ObservationID) == "" || strings.TrimSpace(obs.Command) == "" || strings.TrimSpace(obs.Isolation) == "" {
		return errors.New("missing observation metadata")
	}
	if obs.EvidenceMode != apimodel.ObservedRunning {
		return errors.New("observation must carry observed_running evidence_mode")
	}
	if obs.DurationMS <= 0 || obs.DurationMS > 60000 {
		return errors.New("observation duration out of bounds")
	}
	if _, err := time.Parse(time.RFC3339, obs.ObservedAt); err != nil {
		return errors.New("invalid observation timestamp")
	}
	if len(obs.Stdout) > MaxObservationOutputBytes || len(obs.Stderr) > MaxObservationOutputBytes {
		return errors.New("observation output exceeds size bound")
	}
	return nil
}
