package corpus

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCapturedTreePreservesModeSHAAndRejectsLinkContent(t *testing.T) {
	raw := `{"version":2,"repo":"o/r","resolved_sha":"` + strings.Repeat("a", 40) + `","tree":{"entries":[{"p":"main.go","t":"blob","m":"120000","sha":"` + strings.Repeat("b", 40) + `"},{"p":"sub","t":"commit","m":"160000","sha":"` + strings.Repeat("c", 40) + `"}]},"files":{"main.go":{"content":"package main","size":12},"unlisted.go":{"content":"package fake","size":12}}}`
	var s Snapshot
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		t.Fatal(err)
	}
	tree := s.FileTree()
	if tree.Entries[0].Mode != "120000" || tree.Entries[0].SHA != strings.Repeat("b", 40) || tree.Entries[1].Mode != "160000" {
		t.Fatalf("provenance lost: %+v", tree)
	}
	got := s.Fetched([]string{"main.go", "unlisted.go"})
	if len(got.Files) != 0 || len(got.Skipped) != 2 {
		t.Fatalf("symlink replayed as source: %+v", got)
	}
	path := filepath.Join(t.TempDir(), "capture.json")
	if err := s.Save(path); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.FileTree().Entries[0].Mode != "120000" {
		t.Fatal("round trip lost mode")
	}
}

func TestLegacyCaptureDoesNotInventModeAndUnknownVersionFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "capture.json")
	if err := os.WriteFile(path, []byte(`{"repo":"o/r","tree":{"entries":[{"p":"main.go","t":"blob"}]}}`), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if s.FileTree().Entries[0].Mode != "" {
		t.Fatal("invented legacy mode")
	}
	if err := os.WriteFile(path, []byte(`{"version":99}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("unknown capture version accepted")
	}
}
