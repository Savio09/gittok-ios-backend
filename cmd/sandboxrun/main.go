// Command sandboxrun executes commit-pinned repository probes inside ephemeral
// hardened Docker containers (--network=none --read-only --cap-drop=ALL).
//
// In --worker mode it pulls jobs over outbound HTTPS from Render (requiring zero
// inbound ports on the Azure VM gittok-reader-01) and posts verified observations
// back to the server. In --once mode it runs one repository directly into Postgres.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/sandbox"
	"github.com/Savio09/gittok-ios-backend/internal/store"
)

func main() {
	workerMode := flag.Bool("worker", false, "Run as outbound HTTPS pull worker against GitTok backend")
	onceMode := flag.Bool("once", false, "Run a single repository probe directly into Postgres")
	apiURL := flag.String("api-url", os.Getenv("GITTOK_API_URL"), "Backend base URL for --worker mode")
	token := flag.String("token", os.Getenv("SANDBOX_WORKER_TOKEN"), "Worker Bearer token for --worker mode")
	workerID := flag.String("worker-id", "gittok-reader-01", "Worker identifier")
	pollInterval := flag.Duration("poll", 15*time.Second, "Poll interval when queue is empty")
	maxJobs := flag.Int("max-jobs", 0, "Optional maximum jobs to process before exiting (0 = unlimited)")

	repoSlug := flag.String("repo", "", "owner/name for --once mode")
	repoID := flag.Int64("repo-id", 0, "GitHub numeric repo ID for --once mode")
	commitSHA := flag.String("commit", "", "40-hex commit SHA for --once mode")
	recipe := flag.String("recipe", "python-import-probe-v1", "Sandbox recipe for --once mode")
	dbURL := flag.String("database-url", os.Getenv("DATABASE_URL"), "Postgres URL for --once mode")
	flag.Parse()

	if *workerMode {
		if *apiURL == "" || *token == "" {
			log.Fatal("sandboxrun: --api-url and --token (or SANDBOX_WORKER_TOKEN) are required in --worker mode")
		}
		runWorkerLoop(strings.TrimRight(*apiURL, "/"), *token, *workerID, *pollInterval, *maxJobs)
		return
	}
	if *onceMode {
		if *repoSlug == "" || *repoID <= 0 || *commitSHA == "" || *dbURL == "" {
			log.Fatal("sandboxrun: --repo, --repo-id, --commit, and --database-url are required in --once mode")
		}
		if err := runOnce(context.Background(), *dbURL, *repoID, *repoSlug, *commitSHA, *recipe); err != nil {
			log.Fatalf("sandboxrun: %v", err)
		}
		return
	}
	flag.Usage()
	os.Exit(2)
}

func runWorkerLoop(apiURL, token, workerID string, poll time.Duration, maxJobs int) {
	client := &http.Client{Timeout: 20 * time.Second}
	processed := 0
	for {
		if maxJobs > 0 && processed >= maxJobs {
			log.Printf("sandboxrun: reached --max-jobs=%d, exiting cleanly", maxJobs)
			return
		}
		job, found, err := claimJob(client, apiURL, token, workerID)
		if err != nil {
			log.Printf("sandboxrun: claim error: %v", err)
			time.Sleep(poll)
			continue
		}
		if !found {
			time.Sleep(poll)
			continue
		}
		log.Printf("sandboxrun: claimed %s @ %s (%s)", job.Slug, job.CommitSHA[:7], job.Recipe)
		obs, runErr := checkoutAndProbe(context.Background(), job.RepoID, job.Slug, job.CommitSHA, job.Recipe)
		if runErr != nil {
			log.Printf("sandboxrun: probe failed for %s: %v", job.Slug, runErr)
			_ = completeJob(client, apiURL, token, job.RepoID, job.CommitSHA, "failed", runErr.Error(), nil)
		} else {
			log.Printf("sandboxrun: probe succeeded for %s (exit=%d, %dms)", job.Slug, obs.ExitCode, obs.DurationMS)
			if err := completeJob(client, apiURL, token, job.RepoID, job.CommitSHA, "completed", "", &obs); err != nil {
				log.Printf("sandboxrun: complete error: %v", err)
			}
		}
		processed++
	}
}

func runOnce(ctx context.Context, dbURL string, repoID int64, slug, commit, recipe string) error {
	db, err := store.Open(ctx, dbURL)
	if err != nil {
		return err
	}
	defer db.Close()
	obs, err := checkoutAndProbe(ctx, repoID, slug, commit, recipe)
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(obs)
	if err != nil {
		return err
	}
	if err := db.UpsertRuntimeObservation(ctx, store.RuntimeObservationRecord{
		RepoID:      obs.RepoID,
		CommitSHA:   obs.Commit,
		Slug:        obs.Slug,
		Recipe:      obs.Recipe,
		Status:      "observed_running",
		PayloadJSON: encoded,
	}); err != nil {
		return err
	}
	fmt.Printf("sandboxrun: stored observation %s for %s @ %s (exit=%d, %dms)\n", obs.ObservationID, obs.Slug, obs.Commit[:7], obs.ExitCode, obs.DurationMS)
	return nil
}

func checkoutAndProbe(ctx context.Context, repoID int64, slug, commit, recipe string) (apimodel.RuntimeObservation, error) {
	tmpDir, err := os.MkdirTemp("", "gittok-sandbox-*")
	if err != nil {
		return apimodel.RuntimeObservation{}, err
	}
	defer os.RemoveAll(tmpDir)

	cloneCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	repoURL := "https://github.com/" + slug + ".git"
	if out, err := exec.CommandContext(cloneCtx, "git", "clone", "--depth", "1", "--no-checkout", repoURL, tmpDir).CombinedOutput(); err != nil {
		return apimodel.RuntimeObservation{}, fmt.Errorf("git clone failed: %s (%w)", strings.TrimSpace(string(out)), err)
	}
	if out, err := exec.CommandContext(cloneCtx, "git", "-C", tmpDir, "fetch", "--depth", "1", "origin", commit).CombinedOutput(); err != nil {
		return apimodel.RuntimeObservation{}, fmt.Errorf("git fetch commit failed: %s (%w)", strings.TrimSpace(string(out)), err)
	}
	if out, err := exec.CommandContext(cloneCtx, "git", "-C", tmpDir, "checkout", "--detach", commit).CombinedOutput(); err != nil {
		return apimodel.RuntimeObservation{}, fmt.Errorf("git checkout commit failed: %s (%w)", strings.TrimSpace(string(out)), err)
	}

	return sandbox.ExecuteContainerProbe(ctx, execDocker, sandbox.ProbeRequest{
		RepoID:  repoID,
		Slug:    slug,
		Commit:  commit,
		Recipe:  recipe,
		WorkDir: tmpDir,
	})
}

func execDocker(ctx context.Context, name string, args ...string) ([]byte, []byte, int, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return stdout.Bytes(), stderr.Bytes(), exitErr.ExitCode(), nil
		}
		return nil, nil, -1, err
	}
	return stdout.Bytes(), stderr.Bytes(), 0, nil
}

func claimJob(client *http.Client, apiURL, token, workerID string) (store.SandboxJobRecord, bool, error) {
	body, _ := json.Marshal(map[string]string{"worker_id": workerID})
	req, err := http.NewRequest(http.MethodPost, apiURL+"/v1/internal/sandbox/claim", bytes.NewReader(body))
	if err != nil {
		return store.SandboxJobRecord{}, false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return store.SandboxJobRecord{}, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent {
		return store.SandboxJobRecord{}, false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return store.SandboxJobRecord{}, false, fmt.Errorf("claim HTTP %d", resp.StatusCode)
	}
	var job store.SandboxJobRecord
	if err := json.NewDecoder(resp.Body).Decode(&job); err != nil {
		return store.SandboxJobRecord{}, false, err
	}
	return job, true, nil
}

func completeJob(client *http.Client, apiURL, token string, repoID int64, commit, status, errMsg string, obs *apimodel.RuntimeObservation) error {
	body, _ := json.Marshal(map[string]any{
		"repo_id":     repoID,
		"commit_sha":  commit,
		"status":      status,
		"error":       errMsg,
		"observation": obs,
	})
	req, err := http.NewRequest(http.MethodPost, apiURL+"/v1/internal/sandbox/complete", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("complete HTTP %d", resp.StatusCode)
	}
	return nil
}
