package config

import (
	"strings"
	"testing"
)

func walkthroughEnv(t *testing.T) {
	t.Helper()
	t.Setenv("GITHUB_TOKEN", "feed")
	t.Setenv("WALKTHROUGH_MODE", "")
	t.Setenv("WALKTHROUGH_ARTIFACT_PATH", "")
	t.Setenv("WALKTHROUGH_CONTROL_PATH", "")
	t.Setenv("WALKTHROUGH_POLICY_REVISION", "")
	t.Setenv("WALKTHROUGH_ENABLED", "true")
	t.Setenv("WALKTHROUGH_OPERATOR_TOKEN", strings.Repeat("test-capability-", 3))
	t.Setenv("OPENAI_API_KEY", "test-secret-value")
	t.Setenv("OPENAI_MODEL", "gpt-5.4-mini-2026-03-17")
	t.Setenv("OPENAI_INPUT_MICROS_PER_MILLION", "750000")
	t.Setenv("OPENAI_OUTPUT_MICROS_PER_MILLION", "4500000")
	t.Setenv("WALKTHROUGH_LEDGER_PATH", "/private/tmp/operator-owned/spend.json")
	t.Setenv("WALKTHROUGH_JOURNAL_PATH", "/private/tmp/operator-owned/jobs.json")
	t.Setenv("WALKTHROUGH_WINDOW_ID", "capstone-demo")
	t.Setenv("WALKTHROUGH_WINDOW_BUDGET_MICROS", "2000000")
}
func TestWalkthroughDisabledDoesNotRequireOrExposeProviderConfiguration(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "feed")
	t.Setenv("WALKTHROUGH_ENABLED", "")
	t.Setenv("OPENAI_API_KEY", "unused-secret")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Walkthrough.Mode != WalkthroughDisabled || cfg.Walkthrough.Engine.APIKey != "" {
		t.Fatal("unused provider enabled")
	}
}
func TestWalkthroughRequiresExplicitProviderPricingAndAccounting(t *testing.T) {
	for _, key := range []string{"OPENAI_API_KEY", "OPENAI_MODEL", "OPENAI_INPUT_MICROS_PER_MILLION", "OPENAI_OUTPUT_MICROS_PER_MILLION", "WALKTHROUGH_LEDGER_PATH", "WALKTHROUGH_JOURNAL_PATH", "WALKTHROUGH_WINDOW_ID", "WALKTHROUGH_WINDOW_BUDGET_MICROS"} {
		t.Run(key, func(t *testing.T) {
			walkthroughEnv(t)
			t.Setenv(key, "")
			_, err := Load()
			if err == nil {
				t.Fatal("missing configuration accepted")
			}
			if strings.Contains(err.Error(), "test-secret-value") {
				t.Fatal("key leaked")
			}
		})
	}
}
func TestWalkthroughConfiguredAndCapped(t *testing.T) {
	walkthroughEnv(t)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Walkthrough.Mode != WalkthroughLegacy || cfg.Walkthrough.Engine.MaxCalls != 8 || cfg.Walkthrough.Engine.MaxOutputTokens != 12000 || cfg.Walkthrough.WindowBudgetMicros != 2000000 {
		t.Fatal("configuration lost")
	}
	for _, key := range []string{"WALKTHROUGH_MAX_CALLS", "WALKTHROUGH_MAX_OUTPUT_TOKENS", "WALKTHROUGH_MAX_INPUT_BYTES", "WALKTHROUGH_MAX_JOB_MICROS", "WALKTHROUGH_WINDOW_BUDGET_MICROS"} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, "9223372036854775807")
			if _, err := Load(); err == nil {
				t.Fatal("unbounded setting accepted")
			}
		})
	}
}

func TestWalkthroughRevisionIsBoundedAndCanBeDisabled(t *testing.T) {
	walkthroughEnv(t)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Walkthrough.Engine.MaxRevisions != 1 {
		t.Fatal("one bounded source revision was not configured")
	}
	t.Setenv("WALKTHROUGH_MAX_REVISIONS", "2")
	if _, err := Load(); err == nil {
		t.Fatal("unbounded revisions allowed")
	}
	t.Setenv("WALKTHROUGH_MAX_REVISIONS", "0")
	t.Setenv("WALKTHROUGH_MAX_CALLS", "2")
	cfg, err = Load()
	if err != nil || cfg.Walkthrough.Engine.MaxRevisions != 0 {
		t.Fatal("strict single-pass operation unavailable", err)
	}
}

func TestWalkthroughReasoningEffortIsExplicitAndValidated(t *testing.T) {
	walkthroughEnv(t)
	t.Setenv("OPENAI_REASONING_EFFORT", "low")
	cfg, err := Load()
	if err != nil || cfg.Walkthrough.Engine.ReasoningEffort != "low" {
		t.Fatal("reasoning choice missing", err)
	}
	t.Setenv("OPENAI_REASONING_EFFORT", "unbounded")
	if _, err := Load(); err == nil {
		t.Fatal("unknown effort accepted")
	}
}

func TestWalkthroughModeConflictsAndDurableRequirements(t *testing.T) {
	for _, selectors := range [][2]string{{"disabled", "true"}, {"legacy", "true"}, {"durable", "true"}, {"disabled", "false"}, {"durable", "false"}, {"invalid", ""}, {"", "invalid"}} {
		t.Run(selectors[0]+selectors[1], func(t *testing.T) {
			walkthroughEnv(t)
			t.Setenv("WALKTHROUGH_MODE", selectors[0])
			t.Setenv("WALKTHROUGH_ENABLED", selectors[1])
			if _, err := Load(); err == nil {
				t.Fatal("ambiguous or invalid mode accepted")
			}
		})
	}
	t.Run("durable-needs-stores", func(t *testing.T) {
		walkthroughEnv(t)
		t.Setenv("WALKTHROUGH_ENABLED", "")
		t.Setenv("WALKTHROUGH_MODE", "durable")
		t.Setenv("WALKTHROUGH_JOURNAL_PATH", "")
		if _, err := Load(); err == nil {
			t.Fatal("durable mode silently disabled or accepted missing stores")
		}
	})
}

func TestWalkthroughLegacyRejectsUnusedDurableSettings(t *testing.T) {
	for _, name := range []string{"WALKTHROUGH_ARTIFACT_PATH", "WALKTHROUGH_CONTROL_PATH", "WALKTHROUGH_POLICY_REVISION"} {
		t.Run(name, func(t *testing.T) {
			walkthroughEnv(t)
			t.Setenv(name, "/private/tmp/explicit-unused-durable-setting")
			if _, err := Load(); err == nil {
				t.Fatal("legacy accepted durable-only setting")
			}
		})
	}
}

func TestWalkthroughExplicitModeMatrix(t *testing.T) {
	for _, tc := range []struct {
		mode, old string
		want      WalkthroughMode
	}{
		{"", "", WalkthroughDisabled}, {"", "false", WalkthroughDisabled}, {"", "true", WalkthroughLegacy}, {"disabled", "", WalkthroughDisabled}, {"legacy", "", WalkthroughLegacy}, {"durable", "", WalkthroughDurable},
	} {
		t.Run(tc.mode+tc.old, func(t *testing.T) {
			walkthroughEnv(t)
			t.Setenv("WALKTHROUGH_MODE", tc.mode)
			t.Setenv("WALKTHROUGH_ENABLED", tc.old)
			if tc.want == WalkthroughDurable {
				t.Setenv("WALKTHROUGH_JOURNAL_PATH", "")
				t.Setenv("WALKTHROUGH_ARTIFACT_PATH", "/private/tmp/operator-owned/artifacts")
				t.Setenv("WALKTHROUGH_CONTROL_PATH", "/private/tmp/operator-owned/control.json")
				t.Setenv("WALKTHROUGH_POLICY_REVISION", "explicit-revision")
			}
			cfg, err := Load()
			if err != nil || cfg.Walkthrough.Mode != tc.want {
				t.Fatalf("mode %q error %v", cfg.Walkthrough.Mode, err)
			}
			if tc.want == WalkthroughDisabled && cfg.Walkthrough.Engine.APIKey != "" {
				t.Fatal("disabled loaded provider")
			}
		})
	}
}
func TestWalkthroughDurablePolicyPathsAndAuthRequired(t *testing.T) {
	for _, kind := range []string{"revision", "journal", "collision", "artifact-overlap", "auth"} {
		t.Run(kind, func(t *testing.T) {
			walkthroughEnv(t)
			t.Setenv("WALKTHROUGH_ENABLED", "")
			t.Setenv("WALKTHROUGH_MODE", "durable")
			t.Setenv("WALKTHROUGH_JOURNAL_PATH", "")
			t.Setenv("WALKTHROUGH_ARTIFACT_PATH", "/private/tmp/operator-owned/artifacts")
			t.Setenv("WALKTHROUGH_CONTROL_PATH", "/private/tmp/operator-owned/control.json")
			t.Setenv("WALKTHROUGH_POLICY_REVISION", "explicit-revision")
			switch kind {
			case "revision":
				t.Setenv("WALKTHROUGH_POLICY_REVISION", "bad revision")
			case "journal":
				t.Setenv("WALKTHROUGH_JOURNAL_PATH", "/private/tmp/operator-owned/legacy.json")
			case "collision":
				t.Setenv("WALKTHROUGH_CONTROL_PATH", "/private/tmp/operator-owned/spend.json.lock")
			case "artifact-overlap":
				t.Setenv("WALKTHROUGH_ARTIFACT_PATH", "/private/tmp/operator-owned")
			case "auth":
				t.Setenv("WALKTHROUGH_OPERATOR_TOKEN", "")
				t.Setenv("CLERK_ISSUER", "")
			}
			if _, err := Load(); err == nil {
				t.Fatal("invalid durable configuration accepted")
			}
		})
	}
}
