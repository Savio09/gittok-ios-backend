package config

import (
	"strings"
	"testing"
)

func TestPaidGenerationRequiresIdentityConfiguration(t *testing.T) {
	walkthroughEnv(t)
	t.Setenv("WALKTHROUGH_OPERATOR_TOKEN", "")
	t.Setenv("CLERK_ISSUER", "")
	if _, err := Load(); err == nil {
		t.Fatal("paid anonymous deployment accepted")
	}
}
func TestClerkConfigurationPolicy(t *testing.T) {
	t.Setenv("WALKTHROUGH_ENABLED", "false")
	t.Setenv("CLERK_ISSUER", "https://test.clerk.accounts.dev")
	t.Setenv("CLERK_ALLOW_MISSING_AZP", "true")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Auth.Issuer != "https://test.clerk.accounts.dev" || !cfg.Auth.AllowMissingAuthorizedParty {
		t.Fatal("native policy lost")
	}
	t.Setenv("CLERK_ALLOW_MISSING_AZP", "yes")
	if _, err := Load(); err == nil {
		t.Fatal("malformed policy accepted")
	}
}
func TestOperatorConfigurationDoesNotLeak(t *testing.T) {
	t.Setenv("WALKTHROUGH_ENABLED", "false")
	t.Setenv("WALKTHROUGH_OPERATOR_TOKEN", "private-short-secret")
	_, err := Load()
	if err == nil || strings.Contains(err.Error(), "private-short-secret") {
		t.Fatal("invalid capability accepted or leaked")
	}
}

func TestAdmissionConfigurationValidatesExplicitBounds(t *testing.T) {
	walkthroughEnv(t)
	for _, name := range []string{"WALKTHROUGH_CALLER_STARTS", "WALKTHROUGH_GLOBAL_STARTS", "WALKTHROUGH_ACTIVE_PER_CALLER", "WALKTHROUGH_MAX_TRACKED", "WALKTHROUGH_ADMISSION_WINDOW", "WALKTHROUGH_FAILURE_COOLDOWN"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, "0")
			if _, err := Load(); err == nil {
				t.Fatalf("invalid %s accepted", name)
			}
		})
	}
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Walkthrough.AdmissionLimits.CallerStarts != 4 || cfg.Walkthrough.AdmissionLimits.GlobalStarts != 20 {
		t.Fatal("conservative defaults missing")
	}
}
