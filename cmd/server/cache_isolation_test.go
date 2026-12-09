package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/config"
	"github.com/Savio09/gittok-ios-backend/internal/generation"
)

func TestPreviewCacheIsolationPreservesChargedLedger(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		for _, name := range []string{strings.Repeat("a", 64) + ".json", ".tmp-spending"} {
			t.Run(name+map[bool]string{false: "-disabled", true: "-enabled"}[enabled], func(t *testing.T) {
				dir := t.TempDir()
				if err := os.Chmod(dir, 0700); err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(dir, name)
				limits := generation.LedgerLimits{WindowID: "cache-isolation-test", MaxWindowMicros: 1000, MaxReservations: 1024}
				if err := generation.InitializeLedger(path, limits, limits.WindowID); err != nil {
					t.Fatal(err)
				}
				ledger, err := generation.OpenLedger(path, limits, time.Now)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := ledger.Reserve("test-job", "test-call", 40); err != nil {
					t.Fatal(err)
				}
				if err := ledger.Close(); err != nil {
					t.Fatal(err)
				}
				// Cache startup must not even chmod a conflicting directory.
				if err := os.Chmod(dir, 0750); err != nil {
					t.Fatal(err)
				}
				before := map[string][]byte{}
				for _, suffix := range []string{"", ".lock"} {
					before[suffix], err = os.ReadFile(path + suffix)
					if err != nil {
						t.Fatal(err)
					}
				}
				cfg := config.Config{PreviewCacheDir: dir, PreviewCacheTTL: time.Minute, Walkthrough: config.Walkthrough{Mode: map[bool]config.WalkthroughMode{false: config.WalkthroughDisabled, true: config.WalkthroughLegacy}[enabled], LedgerPath: path}}
				if _, err := previewService(context.Background(), cfg); err == nil {
					t.Error("cache overlap accepted")
				}
				for suffix, want := range before {
					got, err := os.ReadFile(path + suffix)
					if err != nil || !bytes.Equal(got, want) {
						t.Errorf("accounting evidence changed: suffix %q, error %v", suffix, err)
					}
				}
				info, err := os.Stat(dir)
				if err != nil || info.Mode().Perm() != 0750 {
					t.Fatal("conflicting directory permissions changed")
				}
			})
		}
	}
}

func TestPreviewCacheIsolationRefusesBeforeCreatingDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "absent", "cache")
	cfg := config.Config{PreviewCacheDir: dir, PreviewCacheTTL: time.Minute, Walkthrough: config.Walkthrough{JournalPath: filepath.Join(dir, ".tmp-journal")}}
	if _, err := previewService(context.Background(), cfg); err == nil {
		t.Fatal("absent overlap accepted")
	}
	if _, err := os.Lstat(filepath.Dir(dir)); !os.IsNotExist(err) {
		t.Fatalf("cache created overlapping parent: %v", err)
	}
}

func TestPreviewCacheIsolationProtectsInactiveStorageAndFinalSymlink(t *testing.T) {
	for _, kind := range []string{"journal", "control", "artifact", "final-cache-symlink"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, strings.Repeat("b", 64)+".json")
			want := []byte("persistent evidence, not a cache entry")
			for _, suffix := range []string{"", ".lock", ".pending"} {
				if err := os.WriteFile(path+suffix, want, 0600); err != nil {
					t.Fatal(err)
				}
			}
			cfg := config.Config{PreviewCacheDir: dir, PreviewCacheTTL: time.Minute}
			switch kind {
			case "journal":
				cfg.Walkthrough.JournalPath = path
			case "control":
				cfg.Walkthrough.ControlPath = path
			case "artifact":
				cfg.Walkthrough.ArtifactPath = dir
			case "final-cache-symlink":
				cfg.PreviewCacheDir = filepath.Join(t.TempDir(), "alias")
				if err := os.Symlink(dir, cfg.PreviewCacheDir); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := previewService(context.Background(), cfg); err == nil {
				t.Fatal("unsafe cache startup accepted")
			}
			for _, suffix := range []string{"", ".lock", ".pending"} {
				got, err := os.ReadFile(path + suffix)
				if err != nil || !bytes.Equal(got, want) {
					t.Fatalf("inactive storage mutated: suffix %q, error %v", suffix, err)
				}
			}
		})
	}
}
