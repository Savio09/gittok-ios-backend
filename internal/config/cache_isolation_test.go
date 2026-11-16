package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCacheIsolationProtectsEveryConfiguredFileFamily(t *testing.T) {
	for _, field := range []string{"ledger", "journal", "control"} {
		for _, suffix := range []string{"", ".lock", ".pending"} {
			t.Run(field+suffix, func(t *testing.T) {
				base := filepath.Join(t.TempDir(), "missing", "state")
				cfg := Config{PreviewCacheDir: base + suffix}
				switch field {
				case "ledger":
					cfg.Walkthrough.LedgerPath = base
				case "journal":
					cfg.Walkthrough.JournalPath = base
				case "control":
					cfg.Walkthrough.ControlPath = base
				}
				if _, err := cfg.ValidatedPreviewCacheDir(); err == nil {
					t.Fatal("file-family collision accepted")
				}
				if _, err := os.Lstat(filepath.Dir(base)); !os.IsNotExist(err) {
					t.Fatalf("validation created an absent parent: %v", err)
				}
			})
		}
	}
}

func TestCacheIsolationAliasesAndAbsentSuffixes(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "real")
	alias := filepath.Join(root, "alias")
	if err := os.Mkdir(real, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, alias); err != nil {
		t.Fatal(err)
	}
	for _, reverse := range []bool{false, true} {
		cache, store := filepath.Join(real, "absent", "cache"), filepath.Join(alias, "absent", "cache", "state")
		if reverse {
			cache, store = filepath.Join(alias, "absent", "cache"), filepath.Join(real, "absent", "cache", "state")
		}
		cfg := Config{PreviewCacheDir: cache, Walkthrough: Walkthrough{LedgerPath: store}}
		if _, err := cfg.ValidatedPreviewCacheDir(); err == nil {
			t.Fatal("aliased absent suffix accepted")
		}
	}
	entries, err := os.ReadDir(real)
	if err != nil || len(entries) != 0 {
		t.Fatal("alias validation mutated directory")
	}
}

func TestCacheIsolationArtifactContainmentAndSafeNeighbors(t *testing.T) {
	root := t.TempDir()
	for _, paths := range [][2]string{{"cache", "cache"}, {"cache", "cache/artifacts"}, {"artifacts/cache", "artifacts"}} {
		cfg := Config{PreviewCacheDir: filepath.Join(root, paths[0]), Walkthrough: Walkthrough{ArtifactPath: filepath.Join(root, paths[1])}}
		if _, err := cfg.ValidatedPreviewCacheDir(); err == nil {
			t.Fatalf("artifact/cache containment accepted: %v", paths)
		}
	}
	cfg := Config{PreviewCacheDir: filepath.Join(root, "cache"), Walkthrough: Walkthrough{LedgerPath: filepath.Join(root, "cache-other", "ledger"), ArtifactPath: filepath.Join(root, "artifacts")}}
	if dir, err := cfg.ValidatedPreviewCacheDir(); err != nil || dir != cfg.PreviewCacheDir {
		t.Fatalf("safe neighboring paths rejected: %q %v", dir, err)
	}
}

func TestCacheIsolationExistingCaseAlias(t *testing.T) {
	root := t.TempDir()
	cache := filepath.Join(root, "cache")
	if err := os.Mkdir(cache, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "CACHE")
	info, err := os.Stat(alias)
	if os.IsNotExist(err) {
		t.Skip("filesystem treats case variants as distinct directories")
	}
	original, statErr := os.Stat(cache)
	if err != nil || statErr != nil || !os.SameFile(info, original) {
		t.Fatal("cannot determine directory alias")
	}
	cfg := Config{PreviewCacheDir: cache, Walkthrough: Walkthrough{LedgerPath: filepath.Join(alias, "absent-ledger")}}
	if _, err := cfg.ValidatedPreviewCacheDir(); err == nil {
		t.Fatal("existing case alias accepted")
	}
	for _, field := range []string{"ledger", "journal", "control", "artifact"} {
		t.Run("absent-suffix-"+field, func(t *testing.T) {
			cfg := Config{PreviewCacheDir: filepath.Join(cache, "missing", "cache")}
			path := filepath.Join(alias, "missing", "cache", "state")
			switch field {
			case "ledger":
				cfg.Walkthrough.LedgerPath = path
			case "journal":
				cfg.Walkthrough.JournalPath = path
			case "control":
				cfg.Walkthrough.ControlPath = path
			case "artifact":
				cfg.Walkthrough.ArtifactPath = filepath.Dir(path)
			}
			if _, err := cfg.ValidatedPreviewCacheDir(); err == nil {
				t.Fatal("equal absent suffix under existing case alias accepted")
			}
			if _, err := os.Lstat(filepath.Join(cache, "missing")); !os.IsNotExist(err) {
				t.Fatal("validation created missing suffix")
			}
		})
	}
}

func TestCacheIsolationDefaultAndRelativeCache(t *testing.T) {
	root := t.TempDir()
	t.Setenv("TMPDIR", root)
	cfg := Config{Walkthrough: Walkthrough{JournalPath: filepath.Join(root, "gittok-preview-cache", "journal")}}
	if _, err := cfg.ValidatedPreviewCacheDir(); err == nil {
		t.Fatal("default cache overlap accepted")
	}
	t.Chdir(root)
	cfg = Config{PreviewCacheDir: "./cache", Walkthrough: Walkthrough{LedgerPath: "state/ledger"}}
	if dir, err := cfg.ValidatedPreviewCacheDir(); err != nil || dir != filepath.Join(root, "cache") {
		t.Fatalf("ordinary relative paths rejected: %q %v", dir, err)
	}
}

func TestCacheIsolationRejectsUnresolvedAndAmbiguousPathsWithoutLeaking(t *testing.T) {
	root := t.TempDir()
	if err := os.Symlink(filepath.Join(root, "absent"), filepath.Join(root, "dangling-secret")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "file-secret"), []byte("untouched"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root, filepath.Join(root, "alias-secret")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		filepath.Join(root, "dangling-secret", "cache"),
		filepath.Join(root, "file-secret", "cache"),
		root + "/alias-secret/../cache",
		strings.Repeat("secret", 700),
		"secret\x00cache",
	} {
		cfg := Config{PreviewCacheDir: path}
		if _, err := cfg.ValidatedPreviewCacheDir(); err == nil || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), root) {
			t.Fatalf("unsafe input accepted or disclosed: %v", err)
		}
	}
}

func TestCacheIsolationDoesNotResolveFinalCacheSymlinkForOpening(t *testing.T) {
	root := t.TempDir()
	real, alias := filepath.Join(root, "real"), filepath.Join(root, "alias")
	if err := os.Mkdir(real, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, alias); err != nil {
		t.Fatal(err)
	}
	cfg := Config{PreviewCacheDir: alias}
	if dir, err := cfg.ValidatedPreviewCacheDir(); err != nil || dir != alias {
		t.Fatalf("cache leaf symlink resolved into opening authority: %q %v", dir, err)
	}
}

func TestLoadRetainsInactivePathsForCacheIsolationOnly(t *testing.T) {
	root := t.TempDir()
	t.Setenv("WALKTHROUGH_ENABLED", "false")
	t.Setenv("OPENAI_API_KEY", "unused-secret")
	t.Setenv("OPENAI_MODEL", "")
	t.Setenv("PREVIEW_CACHE_DIR", filepath.Join(root, "cache"))
	paths := []string{"WALKTHROUGH_LEDGER_PATH", "WALKTHROUGH_JOURNAL_PATH", "WALKTHROUGH_CONTROL_PATH", "WALKTHROUGH_ARTIFACT_PATH"}
	for _, key := range paths {
		t.Setenv(key, filepath.Join(root, "state", key))
	}
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Walkthrough.Mode != WalkthroughDisabled || cfg.Walkthrough.Engine.APIKey != "" || cfg.Walkthrough.Engine.Model != "" {
		t.Fatal("safety paths enabled generation or loaded provider settings")
	}
	if cfg.Walkthrough.LedgerPath == "" || cfg.Walkthrough.JournalPath == "" || cfg.Walkthrough.ControlPath == "" || cfg.Walkthrough.ArtifactPath == "" {
		t.Fatal("inactive explicit paths discarded")
	}
	for _, key := range paths {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, filepath.Join(root, "cache", "state"))
			if _, err := Load(); err == nil {
				t.Fatal("disabled overlapping storage ignored")
			}
		})
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 0 {
		t.Fatal("configuration validation created storage")
	}
}
