package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/Savio09/gittok-ios-backend/internal/walkthrough"
)

type WalkthroughMode string

const (
	WalkthroughDisabled WalkthroughMode = "disabled"
	WalkthroughLegacy   WalkthroughMode = "legacy"
	WalkthroughDurable  WalkthroughMode = "durable"
)

// Walkthrough is opt-in: configuring a key alone cannot silently start paid
// work. Accounting must already exist from the operator's explicit init step.
type Walkthrough struct {
	Mode            WalkthroughMode
	AdmissionLimits walkthrough.AdmissionLimits
	Engine          walkthrough.EngineConfig
	LedgerPath      string
	JournalPath     string
	// Explicit paths remain available for cache isolation even when disabled.
	ArtifactPath       string
	ControlPath        string
	OperatorRevision   string
	WindowID           string
	WindowBudgetMicros int64
}

func loadWalkthrough() (Walkthrough, error) {
	c := Walkthrough{
		LedgerPath: os.Getenv("WALKTHROUGH_LEDGER_PATH"), JournalPath: os.Getenv("WALKTHROUGH_JOURNAL_PATH"),
		ArtifactPath: os.Getenv("WALKTHROUGH_ARTIFACT_PATH"), ControlPath: os.Getenv("WALKTHROUGH_CONTROL_PATH"),
	}
	raw, old := os.Getenv("WALKTHROUGH_MODE"), os.Getenv("WALKTHROUGH_ENABLED")
	if raw != "" && old != "" {
		return c, fmt.Errorf("set only one walkthrough mode selector")
	}
	c.Mode = WalkthroughMode(raw)
	if raw == "" {
		switch old {
		case "", "false":
			c.Mode = WalkthroughDisabled
		case "true":
			c.Mode = WalkthroughLegacy
		default:
			return c, fmt.Errorf("WALKTHROUGH_ENABLED must be true or false")
		}
	}
	if _, err := c.SelectedMode(); err != nil {
		return c, err
	}
	if c.Mode == WalkthroughDisabled {
		return c, nil
	}
	c.OperatorRevision = os.Getenv("WALKTHROUGH_POLICY_REVISION")
	required := func(name string) (string, error) {
		v := os.Getenv(name)
		if strings.TrimSpace(v) == "" || strings.IndexFunc(v, unicode.IsControl) >= 0 {
			return "", fmt.Errorf("%s must be configured without control characters", name)
		}
		return v, nil
	}
	var err error
	if c.Engine.APIKey, err = required("OPENAI_API_KEY"); err != nil {
		return Walkthrough{}, err
	}
	if c.Engine.Model, err = required("OPENAI_MODEL"); err != nil {
		return Walkthrough{}, err
	}
	if len(c.Engine.Model) > 100 || strings.ContainsAny(c.Engine.Model, " /\\") {
		return Walkthrough{}, fmt.Errorf("OPENAI_MODEL must be a model identifier")
	}
	c.Engine.ReasoningEffort = os.Getenv("OPENAI_REASONING_EFFORT")
	switch c.Engine.ReasoningEffort {
	case "", "none", "low", "medium", "high", "xhigh", "max":
	default:
		return Walkthrough{}, fmt.Errorf("OPENAI_REASONING_EFFORT is not supported")
	}
	if c.LedgerPath, err = required("WALKTHROUGH_LEDGER_PATH"); err != nil {
		return Walkthrough{}, err
	}
	if c.Mode == WalkthroughLegacy {
		if c.JournalPath, err = required("WALKTHROUGH_JOURNAL_PATH"); err != nil {
			return c, err
		}
	} else {
		if c.ArtifactPath, err = required("WALKTHROUGH_ARTIFACT_PATH"); err != nil {
			return c, err
		}
		if c.ControlPath, err = required("WALKTHROUGH_CONTROL_PATH"); err != nil {
			return c, err
		}
		if c.OperatorRevision, err = required("WALKTHROUGH_POLICY_REVISION"); err != nil {
			return c, err
		}
	}
	if err := c.ValidatePaths(); err != nil {
		return c, err
	}
	if c.WindowID, err = required("WALKTHROUGH_WINDOW_ID"); err != nil {
		return Walkthrough{}, err
	}
	if len(c.WindowID) > 128 {
		return Walkthrough{}, fmt.Errorf("WALKTHROUGH_WINDOW_ID is too long")
	}
	value := func(name string, fallback, low, high int64) (int64, error) {
		raw := os.Getenv(name)
		if raw == "" {
			if fallback > 0 {
				return fallback, nil
			}
			return 0, fmt.Errorf("%s is required", name)
		}
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < low || v > high {
			return 0, fmt.Errorf("%s is outside its supported bounds", name)
		}
		return v, nil
	}
	if c.Engine.InputMicrosPerMillion, err = value("OPENAI_INPUT_MICROS_PER_MILLION", 0, 1, 1_000_000_000); err != nil {
		return Walkthrough{}, err
	}
	if c.Engine.OutputMicrosPerMillion, err = value("OPENAI_OUTPUT_MICROS_PER_MILLION", 0, 1, 1_000_000_000); err != nil {
		return Walkthrough{}, err
	}
	if c.WindowBudgetMicros, err = value("WALKTHROUGH_WINDOW_BUDGET_MICROS", 0, 1, 1_000_000_000); err != nil {
		return Walkthrough{}, err
	}
	if c.Engine.MaxJobMicros, err = value("WALKTHROUGH_MAX_JOB_MICROS", 500_000, 1, 1_000_000); err != nil {
		return Walkthrough{}, err
	}
	calls, err := value("WALKTHROUGH_MAX_CALLS", 8, 2, 16)
	if err != nil {
		return Walkthrough{}, err
	}
	c.Engine.MaxCalls = int(calls)
	revisions, err := value("WALKTHROUGH_MAX_REVISIONS", 1, 0, 1)
	if err != nil {
		return Walkthrough{}, err
	}
	c.Engine.MaxRevisions = int(revisions)
	if revisions == 1 && calls < 4 {
		return Walkthrough{}, fmt.Errorf("a reviewed revision requires at least four total model calls")
	}
	input, err := value("WALKTHROUGH_MAX_INPUT_BYTES", 512<<10, 4096, 2<<20)
	if err != nil {
		return Walkthrough{}, err
	}
	c.Engine.MaxInputBytes = int(input)
	output, err := value("WALKTHROUGH_MAX_OUTPUT_TOKENS", 12000, 1024, 32000)
	if err != nil {
		return Walkthrough{}, err
	}
	c.Engine.MaxOutputTokens = int(output)
	c.AdmissionLimits = walkthrough.DefaultAdmissionLimits()
	for _, setting := range []struct {
		name string
		dest *int
	}{
		{"WALKTHROUGH_CALLER_STARTS", &c.AdmissionLimits.CallerStarts},
		{"WALKTHROUGH_GLOBAL_STARTS", &c.AdmissionLimits.GlobalStarts},
		{"WALKTHROUGH_ACTIVE_PER_CALLER", &c.AdmissionLimits.ActivePerCaller},
		{"WALKTHROUGH_MAX_TRACKED", &c.AdmissionLimits.MaxTracked},
	} {
		if raw := os.Getenv(setting.name); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil {
				return Walkthrough{}, fmt.Errorf("%s must be a bounded positive integer", setting.name)
			}
			*setting.dest = n
		}
	}
	for _, setting := range []struct {
		name string
		dest *time.Duration
	}{
		{"WALKTHROUGH_ADMISSION_WINDOW", &c.AdmissionLimits.Window},
		{"WALKTHROUGH_FAILURE_COOLDOWN", &c.AdmissionLimits.FailureCooldown},
	} {
		if raw := os.Getenv(setting.name); raw != "" {
			d, err := time.ParseDuration(raw)
			if err != nil {
				return Walkthrough{}, fmt.Errorf("%s must be a bounded positive duration", setting.name)
			}
			*setting.dest = d
		}
	}
	if err := c.AdmissionLimits.Validate(); err != nil {
		return Walkthrough{}, err
	}
	return c, nil
}

// SelectedMode treats a zero programmatic configuration as disabled.
func (c Walkthrough) SelectedMode() (WalkthroughMode, error) {
	switch c.Mode {
	case "", WalkthroughDisabled:
		return WalkthroughDisabled, nil
	case WalkthroughLegacy, WalkthroughDurable:
		return c.Mode, nil
	default:
		return "", fmt.Errorf("WALKTHROUGH_MODE must be disabled, legacy or durable")
	}
}

// ValidatePaths validates only the selected owner; cache isolation separately
// protects all explicit inactive paths before any cache mutation.
func (c Walkthrough) ValidatePaths() error {
	mode, err := c.SelectedMode()
	if err != nil {
		return err
	}
	if mode == WalkthroughDisabled {
		return nil
	}
	paths := []string{c.LedgerPath}
	if mode == WalkthroughLegacy {
		if c.ArtifactPath != "" || c.ControlPath != "" || c.OperatorRevision != "" {
			return fmt.Errorf("durable settings require durable mode")
		}
		paths = append(paths, c.JournalPath)
	} else {
		if c.JournalPath != "" {
			return fmt.Errorf("durable mode cannot open a legacy journal")
		}
		if !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`).MatchString(c.OperatorRevision) {
			return fmt.Errorf("WALKTHROUGH_POLICY_REVISION is invalid")
		}
		paths = append(paths, c.ControlPath, c.ArtifactPath)
	}
	for _, path := range paths {
		if len(path) > 4096 || !filepath.IsAbs(path) || filepath.Clean(path) != path {
			return fmt.Errorf("walkthrough control paths must be clean absolute paths")
		}
	}
	// Reuse the read-only location comparison for aliases and absent suffixes.
	var locations []isolationLocation
	for _, base := range paths[:2] {
		for _, suffix := range []string{"", ".lock", ".pending"} {
			loc, err := isolationLocations(base + suffix)
			if err != nil {
				return fmt.Errorf("walkthrough storage paths cannot be resolved")
			}
			for _, previous := range locations {
				if isolationContains(previous, loc) || isolationContains(loc, previous) {
					return fmt.Errorf("walkthrough storage paths must be separate")
				}
			}
			locations = append(locations, loc)
		}
	}
	if mode == WalkthroughDurable {
		dir, err := isolationLocations(c.ArtifactPath)
		if err != nil {
			return fmt.Errorf("walkthrough artifact path cannot be resolved")
		}
		for _, loc := range locations {
			if isolationContains(dir, loc) || isolationContains(loc, dir) {
				return fmt.Errorf("walkthrough storage paths must be separate")
			}
		}
	}
	return nil
}
