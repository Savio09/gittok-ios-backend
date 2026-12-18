// Package config loads and validates the backend's runtime configuration from
// the environment. It is the single place that reads process environment
// variables, so the rest of the system depends on a typed Config value rather
// than scattering os.Getenv calls across packages.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/auth"
)

// Config holds the validated runtime configuration for the GitTok backend.
type Config struct {
	// Port is the TCP port the HTTP server listens on.
	Port int
	// PublicToken (GITHUB_PUBLIC_TOKEN) is the optional, separate credential
	// for public discovery, search and previews: a classic personal access token
	// with no OAuth scopes. Empty selects explicit anonymous mode.
	PublicToken string
	// PreviewCacheTTL (PREVIEW_CACHE_TTL, a Go duration) bounds how long a
	// stored preview is served. PreviewCacheDir (PREVIEW_CACHE_DIR) names the
	// dedicated cache directory; empty selects the default.
	PreviewCacheTTL time.Duration
	PreviewCacheDir string
	// DatabaseURL (DATABASE_URL) enables durable PostgreSQL persistence for
	// accounts, previews, profiles, saved shortlists, and triage events.
	DatabaseURL string
	// AnalysisLimits bounds each repository acquisition and local inspection.
	AnalysisLimits analysis.Limits
	Walkthrough    Walkthrough
	AI             AIConfig
	GitHubOAuth    GitHubOAuthConfig
	Auth           auth.Config
}

const (
	defaultPort            = 8080
	defaultPreviewCacheTTL = 30 * time.Minute
)

// Load reads configuration from the environment and validates it. It fails
// loudly — returning an error rather than falling back to a default — when a
// required value is missing or malformed, so a misconfigured process never
// boots into a half-working state.
func Load() (Config, error) {
	cfg := Config{Port: defaultPort}

	if raw := os.Getenv("PORT"); raw != "" {
		port, err := strconv.Atoi(raw)
		if err != nil {
			return Config{}, fmt.Errorf("PORT %q is not a valid integer: %w", raw, err)
		}
		if port < 1 || port > 65535 {
			return Config{}, fmt.Errorf("PORT %d is out of range (1-65535)", port)
		}
		cfg.Port = port
	}

	cfg.PublicToken = os.Getenv("GITHUB_PUBLIC_TOKEN")
	if cfg.PublicToken != "" && cfg.PublicToken == os.Getenv("GITHUB_TOKEN") {
		return Config{}, fmt.Errorf("GITHUB_PUBLIC_TOKEN must be a separate credential from GITHUB_TOKEN")
	}
	cfg.PreviewCacheTTL = defaultPreviewCacheTTL
	if raw := os.Getenv("PREVIEW_CACHE_TTL"); raw != "" {
		ttl, err := time.ParseDuration(raw)
		if err != nil || ttl <= 0 {
			return Config{}, fmt.Errorf("PREVIEW_CACHE_TTL %q must be a positive duration such as 30m", raw)
		}
		cfg.PreviewCacheTTL = ttl
	}
	cfg.PreviewCacheDir = os.Getenv("PREVIEW_CACHE_DIR")
	cfg.DatabaseURL = strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if cfg.DatabaseURL != "" && !strings.HasPrefix(cfg.DatabaseURL, "postgres://") && !strings.HasPrefix(cfg.DatabaseURL, "postgresql://") {
		return Config{}, fmt.Errorf("DATABASE_URL must use a postgres:// or postgresql:// scheme")
	}
	cfg.AnalysisLimits = analysis.DefaultLimits()
	if raw := os.Getenv("ANALYSIS_TIMEOUT"); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil {
			return Config{}, fmt.Errorf("ANALYSIS_TIMEOUT must be a positive Go duration")
		}
		cfg.AnalysisLimits.Timeout = d
	}
	for _, setting := range []struct {
		name string
		dest *int
	}{
		{"ANALYSIS_MAX_TREE_ENTRIES", &cfg.AnalysisLimits.MaxTreeEntries},
		{"ANALYSIS_MAX_DEPTH", &cfg.AnalysisLimits.MaxDepth},
		{"ANALYSIS_MAX_FILES", &cfg.AnalysisLimits.MaxFiles},
		{"ANALYSIS_MAX_FILE_BYTES", &cfg.AnalysisLimits.MaxFileBytes},
		{"ANALYSIS_MAX_TOTAL_BYTES", &cfg.AnalysisLimits.MaxTotalBytes},
		{"ANALYSIS_MAX_API_CALLS", &cfg.AnalysisLimits.MaxAPICalls},
		{"ANALYSIS_MAX_RESPONSE_BYTES", &cfg.AnalysisLimits.MaxResponseBytes},
	} {
		if raw := os.Getenv(setting.name); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n <= 0 {
				return Config{}, fmt.Errorf("%s must be a positive integer", setting.name)
			}
			*setting.dest = n
		}
	}
	if err := cfg.AnalysisLimits.Validate(); err != nil {
		return Config{}, err
	}
	var err error
	cfg.Walkthrough, err = loadWalkthrough()
	if err != nil {
		return Config{}, err
	}
	cfg.AI, err = loadAI()
	if err != nil {
		return Config{}, err
	}
	cfg.GitHubOAuth, err = loadGitHubOAuth()
	if err != nil {
		return Config{}, err
	}
	if _, err := cfg.ValidatedPreviewCacheDir(); err != nil {
		return Config{}, err
	}

	cfg.Auth, err = loadAuth()
	if err != nil {
		return Config{}, err
	}
	if cfg.Walkthrough.Mode != WalkthroughDisabled && !cfg.Auth.Enabled() {
		return Config{}, fmt.Errorf("walkthrough generation requires CLERK_ISSUER or WALKTHROUGH_OPERATOR_TOKEN")
	}
	return cfg, nil
}
