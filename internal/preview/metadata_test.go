package preview

import (
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

func TestFromMetadataMapsIdentityAndMetrics(t *testing.T) {
	r := githubclient.Repo{
		Owner: "pocketbase", Name: "pocketbase", FullName: "pocketbase/pocketbase",
		Description: "Open Source realtime backend in 1 file",
		Language:    "Go", Stars: 61456, License: "MIT",
		HTMLURL:  "https://github.com/pocketbase/pocketbase",
		PushedAt: time.Now().Add(-72 * time.Hour),
		Topics:   []string{"go", "backend", "realtime"},
	}
	r.Metadata = map[string]githubclient.MetadataField{
		"stargazers_count": {Value: "61456"},
		"license.spdx_id":  {Value: "MIT"},
		"pushed_at":        {Value: r.PushedAt.Format(time.RFC3339)},
	}
	p := FromMetadata(r)

	if p.ID != "pocketbase/pocketbase" || p.Slug != "pocketbase/pocketbase" || p.Owner != "pocketbase" {
		t.Errorf("identity wrong: %+v", p)
	}
	if p.Kind != apimodel.KindBackend {
		t.Errorf("kind = %q, want backend", p.Kind)
	}
	if p.License != "MIT" || p.GitHubURL == "" {
		t.Errorf("license/url wrong: %+v", p)
	}
	// Metadata-only: the evidence layer must stay empty.
	if len(p.Sections) != 0 || p.Fit != nil || p.Media != nil {
		t.Errorf("evidence layer should be empty for metadata-only preview: %+v", p)
	}
	if got := metricValue(p, "stars"); got != "61.5k" {
		t.Errorf("stars metric = %q, want 61.5k", got)
	}
	if got := metricValue(p, "license"); got != "MIT" {
		t.Errorf("license metric = %q, want MIT", got)
	}
	if metricValue(p, "last_commit") == "" {
		t.Errorf("last_commit metric missing")
	}
}

func metricValue(p apimodel.RepoPreview, key string) string {
	for _, m := range p.Metrics {
		if m.Key == key {
			return m.Value
		}
	}
	return ""
}

func TestInferKind(t *testing.T) {
	cases := []struct {
		name string
		repo githubclient.Repo
		want apimodel.RepoKind
	}{
		{"cli by topic", githubclient.Repo{Language: "Rust", Topics: []string{"rust", "cli", "terminal"}}, apimodel.KindCLI},
		{"cli via hyphenated prompt", githubclient.Repo{Language: "Rust", Topics: []string{"rust", "fish-prompt", "zsh-prompt"}}, apimodel.KindCLI},
		{"client topic is not cli", githubclient.Repo{Language: "Go", Topics: []string{"client", "api"}}, apimodel.KindBackend},
		{"frontend by lang", githubclient.Repo{Language: "TypeScript", Topics: []string{"canvas", "react"}}, apimodel.KindFrontend},
		{"backend by lang", githubclient.Repo{Language: "Go", Topics: []string{"backend"}}, apimodel.KindBackend},
		{"plain Go fallback preserves G18", githubclient.Repo{Language: "Go", Description: "Author purpose"}, apimodel.KindBackend},
		{"other", githubclient.Repo{Language: "Haskell"}, apimodel.KindOther},
		// Real curated Layer-1 OSS repos
		{"ruff linter CLI", githubclient.Repo{Language: "Rust", Description: "An extremely fast Python linter and code formatter, written in Rust.", Topics: []string{"linter", "formatter", "python", "rust"}}, apimodel.KindCLI},
		{"biome toolchain CLI", githubclient.Repo{Language: "Rust", Description: "A toolchain for web projects, aimed to provide functionalities to maintain them.", Topics: []string{"formatter", "linter", "javascript", "typescript"}}, apimodel.KindCLI},
		{"sqlc compiler CLI", githubclient.Repo{Language: "Go", Description: "Generate type-safe code from SQL", Topics: []string{"go", "sql", "compiler"}}, apimodel.KindCLI},
		{"httpx Python library", githubclient.Repo{Language: "Python", Description: "A next generation HTTP client for Python.", Topics: []string{"python", "http", "http-client"}}, apimodel.KindLibrary},
		{"colorama Python library", githubclient.Repo{Language: "Python", Description: "Simple cross-platform colored terminal text in Python"}, apimodel.KindLibrary},
		{"rich terminal library", githubclient.Repo{Language: "Python", Description: "Rich is a Python library for rich text and beautiful formatting in the terminal.", Topics: []string{"python", "terminal", "tui"}}, apimodel.KindLibrary},
		{"bubbletea TUI framework library", githubclient.Repo{Language: "Go", Description: "A powerful little TUI framework", Topics: []string{"go", "tui", "terminal"}}, apimodel.KindLibrary},
		{"hono web framework library", githubclient.Repo{Language: "TypeScript", Description: "Web framework built on Web Standards", Topics: []string{"typescript", "web-framework", "edge"}}, apimodel.KindLibrary},
		{"trpc RPC library", githubclient.Repo{Language: "TypeScript", Description: "Move Fast and Break Nothing. End-to-end typesafe APIs made easy.", Topics: []string{"typescript", "rpc", "trpc"}}, apimodel.KindLibrary},
		{"zustand state library", githubclient.Repo{Language: "TypeScript", Description: "Bear necessities for state management in React", Topics: []string{"react", "state-management"}}, apimodel.KindLibrary},
		{"tanstack query library", githubclient.Repo{Language: "TypeScript", Description: "Powerful asynchronous state management, server-state utilities and data fetching", Topics: []string{"react", "data-fetching"}}, apimodel.KindLibrary},
		{"swift composable architecture library", githubclient.Repo{Language: "Swift", Description: "A library for building applications in a consistent and understandable way", Topics: []string{"swift", "ios", "swiftui", "composable-architecture"}}, apimodel.KindLibrary},
		{"excalidraw frontend app", githubclient.Repo{Language: "TypeScript", Description: "Virtual whiteboard for sketching hand-drawn like diagrams", Topics: []string{"whiteboard", "canvas", "react"}}, apimodel.KindFrontend},
		{"caddy backend server", githubclient.Repo{Language: "Go", Description: "Fast and extensible multi-platform HTTP/1-2-3 web server with automatic HTTPS", Topics: []string{"go", "web-server", "reverse-proxy"}}, apimodel.KindBackend},
		{"pocketbase backend", githubclient.Repo{Language: "Go", Description: "Open Source realtime backend in 1 file", Topics: []string{"go", "backend", "realtime"}}, apimodel.KindBackend},
		{"plantly mobile app", githubclient.Repo{Language: "TypeScript", Description: "Plant care app", Topics: []string{"expo", "react-native", "mobile"}}, apimodel.KindMobile},
		{"swift app fallback", githubclient.Repo{Language: "Swift", Description: "Native iOS habit tracker"}, apimodel.KindMobile},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := inferKind(c.repo); got != c.want {
				t.Errorf("inferKind = %q, want %q", got, c.want)
			}
		})
	}
}

func TestFormatCount(t *testing.T) {
	cases := map[int]string{0: "0", 42: "42", 999: "999", 1000: "1k", 18432: "18.4k", 134045: "134k", 1_250_000: "1.2m"}
	for n, want := range cases {
		if got := formatCount(n); got != want {
			t.Errorf("formatCount(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestHumanizeDuration(t *testing.T) {
	day := 24 * time.Hour
	cases := []struct {
		d    time.Duration
		want string
	}{
		{2 * time.Hour, "today"},
		{3 * day, "3d"},
		{20 * day, "2w"},
		{90 * day, "3mo"},
		{400 * day, "1y"},
	}
	for _, c := range cases {
		if got := humanizeDuration(c.d); got != c.want {
			t.Errorf("humanizeDuration(%v) = %q, want %q", c.d, got, c.want)
		}
	}
}
