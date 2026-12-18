package preview

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

// FromMetadata builds a metadata-level RepoPreview from GitHub repository
// metadata. It fills identity, a classified kind, and the activity metrics that
// come straight from the API.
//
// The evidence layer — claims, fit, walkthrough sections, media — is left empty
// here. It is produced later by the analysis pipeline, and the schema
// deliberately lets a preview carry only what has actually been determined, so
// a metadata-only preview never implies analysis that has not run.
func FromMetadata(r githubclient.Repo) apimodel.RepoPreview {
	kind := inferKind(r)
	status := apimodel.EvidenceInferred
	if kind == apimodel.KindOther {
		status = apimodel.EvidenceUnknown
	}
	return apimodel.RepoPreview{
		ID:                 r.FullName,
		GitHubID:           r.ID,
		Owner:              r.Owner,
		Name:               r.Name,
		Slug:               r.FullName,
		Kind:               kind,
		KindEvidenceStatus: status,
		EvidenceMode:       apimodel.NotExecuted,
		Language:           r.Language,
		Description:        r.Description,
		GitHubURL:          r.HTMLURL,
		License:            r.License,
		Metrics:            metadataMetrics(r),
	}
}

// reportedMetadataValue requires the retained provider field to establish the
// value. A zero-valued Go field alone cannot distinguish missing from reported.
func reportedMetadataValue(r githubclient.Repo, field, value string) bool {
	f, ok := r.Metadata[field]
	return ok && !f.Null && f.Value == value && value != ""
}

// metadataMetrics preserves feed display formats and legacy keys, but uses the
// same provider-value check as the analyzed preview before marking support.
func metadataMetrics(r githubclient.Repo) []apimodel.Metric {
	var metrics []apimodel.Metric
	add := func(key, label, field, raw, display string) {
		if !reportedMetadataValue(r, field, raw) {
			return
		}
		metrics = append(metrics, apimodel.Metric{
			Key: key, Label: label, Value: display,
			Source:     &apimodel.Source{Kind: apimodel.SourceMetadata, Ref: field},
			Confidence: apimodel.Confident, EvidenceStatus: apimodel.EvidenceSupported,
		})
	}
	add("stars", "stars", "stargazers_count", strconv.Itoa(r.Stars), formatCount(r.Stars))
	if !r.PushedAt.IsZero() {
		// Keep the legacy key; pushed_at reports a push, not a commit.
		add("last_commit", "since last push", "pushed_at", r.PushedAt.Format(time.RFC3339), humanizeDuration(time.Since(r.PushedAt)))
	}
	if r.License != "NOASSERTION" {
		add("license", "license", "license.spdx_id", r.License, r.License)
	}
	return metrics
}

// inferKind classifies a repo for the UI badge from GitHub metadata. Topics and
// description cues disambiguate libraries, CLIs, mobile apps, frontends, and
// backends before falling back to primary language. It remains a coarse
// metadata-only heuristic, honest about not having inspected source code.
func inferKind(r githubclient.Repo) apimodel.RepoKind {
	topics := make([]string, 0, len(r.Topics))
	topicSet := make(map[string]bool, len(r.Topics))
	for _, raw := range r.Topics {
		t := strings.ToLower(strings.TrimSpace(raw))
		if t == "" {
			continue
		}
		topics = append(topics, t)
		topicSet[t] = true
	}
	desc := strings.ToLower(strings.TrimSpace(r.Description))
	lang := strings.ToLower(strings.TrimSpace(r.Language))

	hasMobile := anyTopicMatches(topics, mobileTopicMarkers)
	hasLibrary := anyTopicMatches(topics, libraryTopicMarkers) || anyPhraseMatches(desc, libraryDescCues)
	hasStandaloneApp := anyTopicMatches(topics, standaloneAppTopicMarkers) || anyPhraseMatches(desc, standaloneAppDescCues)
	hasCLI := anyTopicMatches(topics, cliMarkers) || anyTopicMatches(topics, extraCLITopicMarkers) || anyPhraseMatches(desc, cliDescCues)
	hasFrontend := anyTopicMatches(topics, frontendTopicMarkers)
	hasBackend := anyTopicMatches(topics, backendTopicMarkers) || anyPhraseMatches(desc, backendDescCues)

	// 1. Mobile apps (unless explicitly a library/SDK/architecture framework).
	if hasMobile && !hasLibrary {
		return apimodel.KindMobile
	}
	if lang == "dart" && !hasLibrary && !hasCLI && !hasBackend {
		return apimodel.KindMobile
	}

	// 2. Importable libraries, SDKs, and frameworks — checked before generic CLI /
	// frontend / backend fallbacks so e.g. terminal/TUI libraries (rich, bubbletea)
	// and TS libraries (hono, trpc, zustand, query) are not misclassified.
	if hasLibrary && !hasStandaloneApp {
		return apimodel.KindLibrary
	}

	// 3. Standalone CLI tools, compilers, linters, formatters, prompts.
	if hasCLI {
		return apimodel.KindCLI
	}

	// 4. Frontend web apps.
	if hasFrontend {
		return apimodel.KindFrontend
	}

	// 5. Backend servers and services.
	if hasBackend {
		return apimodel.KindBackend
	}

	// 6. Language fallback (preserves G18 metadata contract for plain Go/TS repos).
	switch lang {
	case "typescript", "javascript", "vue", "svelte", "html", "css":
		return apimodel.KindFrontend
	case "go", "rust", "python", "ruby", "java", "c#", "elixir", "scala", "php":
		return apimodel.KindBackend
	case "swift", "kotlin", "objective-c":
		return apimodel.KindMobile
	default:
		return apimodel.KindOther
	}
}

// cliMarkers are topic tokens that mark a command-line tool. A topic matches if
// it equals a marker or has a hyphen-separated part that does (so "fish-prompt"
// and "shell-prompt" match via "prompt"). "cli" is matched as a whole token
// only, to avoid false hits like "client".
var cliMarkers = map[string]bool{
	"cli": true, "tui": true, "terminal": true, "shell": true,
	"prompt": true, "repl": true, "command-line": true,
	"command-line-tool": true, "command-line-interface": true, "cli-tool": true,
}

var extraCLITopicMarkers = map[string]bool{
	"linter": true, "formatter": true, "code-formatter": true, "compiler": true,
	"sql-compiler": true, "search-tool": true, "git-ui": true, "git-tui": true,
}

var mobileTopicMarkers = map[string]bool{
	"ios": true, "android": true, "react-native": true, "expo": true,
	"flutter": true, "swiftui": true, "uikit": true, "jetpack-compose": true,
	"mobile": true, "mobile-app": true,
}

var libraryTopicMarkers = map[string]bool{
	"library": true, "sdk": true, "package": true, "crate": true, "orm": true,
	"http-client": true, "state-management": true, "ui-library": true,
	"component-library": true, "tui-framework": true, "web-framework": true,
	"testing-library": true, "data-fetching": true, "validation": true,
	"rpc": true, "trpc": true, "composable-architecture": true,
	"middleware": true, "router": true, "components": true,
}

var standaloneAppTopicMarkers = map[string]bool{
	"cli-tool": true, "command-line-tool": true, "command-line-interface": true,
	"linter": true, "formatter": true, "code-formatter": true, "compiler": true,
	"sql-compiler": true, "prompt": true, "shell-prompt": true,
	"web-server": true, "reverse-proxy": true, "whiteboard": true,
	"git-tui": true, "git-ui": true, "search-tool": true, "markdown-reader": true,
}

var frontendTopicMarkers = map[string]bool{
	"webapp": true, "web-app": true, "whiteboard": true, "canvas": true,
	"dashboard": true, "editor": true, "spa": true, "nextjs": true,
	"sveltekit": true, "frontend": true,
}

var backendTopicMarkers = map[string]bool{
	"backend": true, "server": true, "web-server": true, "reverse-proxy": true,
	"api": true, "rest-api": true, "graphql": true, "database": true,
	"microservice": true, "proxy": true, "realtime": true,
}

var libraryDescCues = []string{
	"library", "sdk", "http client", "state management", "async state",
	"end-to-end typesafe", "terminal formatting", "tui framework",
	"web framework", "colored terminal text", "component library",
	"accessible components", "typesafe apis", "composable architecture",
	"framework for building", "build tool", "frontend tooling",
}

var standaloneAppDescCues = []string{
	"backend in 1 file", "realtime backend", "web server", "reverse proxy",
	"command-line tool", "command line tool", "python linter", "code formatter",
	"sql compiler", "cross-shell prompt", "virtual whiteboard", "terminal ui for git",
	"render markdown on the cli", "cat(1) clone", "recursively searches",
}

var cliDescCues = []string{
	"command-line", "command line", "cli tool", "linter", "formatter",
	"sql compiler", "cross-shell prompt", "terminal ui for git",
	"render markdown on the cli", "cat(1) clone", "recursively searches",
	"toolchain for web projects",
}

var backendDescCues = []string{
	"web server", "realtime backend", "reverse proxy", "backend in 1 file",
}

func anyTopicMatches(topics []string, markers map[string]bool) bool {
	for _, topic := range topics {
		if markers[topic] {
			return true
		}
		for _, part := range strings.Split(topic, "-") {
			if markers[part] {
				return true
			}
		}
	}
	return false
}

func anyPhraseMatches(text string, phrases []string) bool {
	if text == "" {
		return false
	}
	for _, phrase := range phrases {
		if strings.Contains(text, phrase) {
			return true
		}
	}
	return false
}

// formatCount renders a star count compactly: 18432 -> "18.4k", 134045 ->
// "134k", 1_250_000 -> "1.2m".
func formatCount(n int) string {
	switch {
	case n >= 1_000_000:
		return trimDecimal(float64(n)/1_000_000) + "m"
	case n >= 1000:
		return trimDecimal(float64(n)/1000) + "k"
	default:
		return fmt.Sprintf("%d", n)
	}
}

// trimDecimal formats to one decimal place, dropping a trailing ".0".
func trimDecimal(f float64) string {
	s := fmt.Sprintf("%.1f", f)
	return strings.TrimSuffix(s, ".0")
}

// humanizeDuration renders an age coarsely: "today", "3d", "2w", "5mo", "1y".
func humanizeDuration(d time.Duration) string {
	days := int(d.Hours() / 24)
	switch {
	case days <= 0:
		return "today"
	case days < 14:
		return fmt.Sprintf("%dd", days)
	case days < 60:
		return fmt.Sprintf("%dw", days/7)
	case days < 365:
		return fmt.Sprintf("%dmo", days/30)
	default:
		return fmt.Sprintf("%dy", days/365)
	}
}
