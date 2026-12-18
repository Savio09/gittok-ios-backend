package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// AIConfig holds optional provider-agnostic OpenAI-compatible settings for
// Tier-2 on-demand narrated walkthrough enhancement. When APIKey is empty,
// Tier-2 degrades gracefully while Tier-1 $0 code-derived walkthroughs remain
// 100% active.
type AIConfig struct {
	BaseURL                string
	APIKey                 string
	Model                  string
	Provider               string
	BudgetMicros           int64
	BudgetWindow           string
	MaxRepoMicros          int64
	DailyUserLimit         int
	InputMicrosPerMillion  int64
	OutputMicrosPerMillion int64
}

// Enabled reports whether Tier-2 AI enhancement credentials are configured.
func (c AIConfig) Enabled() bool {
	return c.APIKey != "" && c.BaseURL != "" && c.Model != ""
}

// WindowID returns the configured budget window or the current UTC YYYY-MM month.
func (c AIConfig) WindowID(now time.Time) string {
	if c.BudgetWindow != "" {
		return c.BudgetWindow
	}
	return now.UTC().Format("2006-01")
}

func loadAI() (AIConfig, error) {
	cfg := AIConfig{
		BaseURL:                "https://api.openai.com/v1",
		Model:                  "gpt-4o-mini",
		Provider:               "openai",
		BudgetMicros:           2_000_000, // $2.00 per window
		MaxRepoMicros:          20_000,    // $0.02 per repo max
		DailyUserLimit:         3,
		InputMicrosPerMillion:  150_000, // $0.15 / 1M tokens
		OutputMicrosPerMillion: 600_000, // $0.60 / 1M tokens
	}
	if v := strings.TrimSpace(os.Getenv("AI_API_BASE_URL")); v != "" {
		cfg.BaseURL = strings.TrimRight(v, "/")
	}
	cfg.APIKey = strings.TrimSpace(os.Getenv("AI_API_KEY"))
	if v := strings.TrimSpace(os.Getenv("AI_MODEL")); v != "" {
		cfg.Model = v
	}
	if v := strings.TrimSpace(os.Getenv("AI_PROVIDER")); v != "" {
		cfg.Provider = v
	}
	cfg.BudgetWindow = strings.TrimSpace(os.Getenv("AI_BUDGET_WINDOW"))

	for _, item := range []struct {
		name string
		dest *int64
	}{
		{"AI_BUDGET_MICROS", &cfg.BudgetMicros},
		{"AI_MAX_REPO_MICROS", &cfg.MaxRepoMicros},
		{"AI_INPUT_MICROS_PER_MILLION", &cfg.InputMicrosPerMillion},
		{"AI_OUTPUT_MICROS_PER_MILLION", &cfg.OutputMicrosPerMillion},
	} {
		if raw := strings.TrimSpace(os.Getenv(item.name)); raw != "" {
			n, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || n <= 0 {
				return AIConfig{}, fmt.Errorf("%s must be a positive integer", item.name)
			}
			*item.dest = n
		}
	}
	if raw := strings.TrimSpace(os.Getenv("AI_DAILY_USER_LIMIT")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			return AIConfig{}, fmt.Errorf("AI_DAILY_USER_LIMIT must be a positive integer")
		}
		cfg.DailyUserLimit = n
	}
	return cfg, nil
}
