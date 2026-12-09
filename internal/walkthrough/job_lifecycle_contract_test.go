package walkthrough

import (
	"strings"
	"testing"
	"time"
)

func TestExecutionTransitionsExactVocabulary(t *testing.T) {
	states := []executionState{"queued", "reading", "writing", "reviewing", "publishing", "ready", "failed", "interrupted", "expired", "cancelled", "unavailable"}
	allowed := map[executionState]string{
		"queued":     "queued reading failed interrupted expired cancelled unavailable",
		"reading":    "reading writing failed interrupted unavailable",
		"writing":    "writing reading reviewing failed interrupted unavailable",
		"reviewing":  "reviewing writing publishing failed interrupted unavailable",
		"publishing": "publishing ready failed interrupted unavailable",
		"ready":      "expired unavailable",
	}
	for _, from := range states {
		for _, to := range states {
			t.Run(string(from)+"/"+string(to), func(t *testing.T) {
				want := strings.Contains(" "+allowed[from]+" ", " "+string(to)+" ")
				if got := validateExecutionTransition(from, to) == nil; got != want {
					t.Fatalf("allowed=%t, want %t", got, want)
				}
			})
		}
	}
	for _, invalid := range []executionState{"", "probe", "running", "unknown", "Ready", "ready ", "settled"} {
		for _, state := range states {
			if validateExecutionTransition(invalid, state) == nil || validateExecutionTransition(state, invalid) == nil {
				t.Fatalf("unknown execution state accepted: %q", invalid)
			}
		}
		if _, err := restoredExecutionState(invalid); err == nil {
			t.Fatalf("unknown restoration state accepted: %q", invalid)
		}
	}
}

func TestExecutionRestoreNeverPromotesUncommittedWork(t *testing.T) {
	cases := map[executionState]executionState{
		"queued": "interrupted", "reading": "interrupted", "writing": "interrupted", "reviewing": "interrupted", "publishing": "interrupted",
		"ready": "ready", "failed": "failed", "interrupted": "interrupted", "expired": "expired", "cancelled": "cancelled", "unavailable": "unavailable",
	}
	for before, want := range cases {
		got, err := restoredExecutionState(before)
		if err != nil || got != want {
			t.Errorf("restore %q = %q, %v; want %q", before, got, err, want)
		}
	}
}

func publicationFixture() (publicationPermit, publicationCommitCheck) {
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	permit := publicationPermit{ExecutionID: "execution-1", Generation: 3, ArtifactID: "artifact-1", PayloadSHA256: strings.Repeat("a", 64), Deadline: now.Add(10 * time.Second), VisibilityGeneration: 4}
	check := publicationCommitCheck{State: "publishing", ExecutionID: permit.ExecutionID, Generation: permit.Generation, Eligible: true, AccountingFinal: true, ArtifactID: permit.ArtifactID, PayloadSHA256: permit.PayloadSHA256, ArtifactExpiresAt: now.Add(time.Hour), VisibilityGeneration: permit.VisibilityGeneration, PublicIdentityVerified: true, Now: now}
	return permit, check
}

func TestPublicationCommitRequiresCurrentEligiblePermit(t *testing.T) {
	p, c := publicationFixture()
	if err := validatePublicationCommit(p, c); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		mutate func(*publicationPermit, *publicationCommitCheck)
	}{
		{"other execution", func(p *publicationPermit, c *publicationCommitCheck) { c.ExecutionID = "execution-2" }},
		{"old worker", func(p *publicationPermit, c *publicationCommitCheck) { c.Generation++ }},
		{"other artifact", func(p *publicationPermit, c *publicationCommitCheck) { c.ArtifactID = "artifact-2" }},
		{"changed payload", func(p *publicationPermit, c *publicationCommitCheck) { c.PayloadSHA256 = strings.Repeat("b", 64) }},
		{"newer failed visibility check", func(p *publicationPermit, c *publicationCommitCheck) { c.VisibilityGeneration++ }},
		{"no fresh identity", func(p *publicationPermit, c *publicationCommitCheck) { c.PublicIdentityVerified = false }},
		{"shutdown eligibility revoked", func(p *publicationPermit, c *publicationCommitCheck) { c.Eligible = false }},
		{"unknown accounting", func(p *publicationPermit, c *publicationCommitCheck) { c.AccountingFinal = false }},
		{"publication deadline", func(p *publicationPermit, c *publicationCommitCheck) { c.Now = p.Deadline }},
		{"publication deadline passed", func(p *publicationPermit, c *publicationCommitCheck) { c.Now = p.Deadline.Add(time.Nanosecond) }},
		{"artifact expired", func(p *publicationPermit, c *publicationCommitCheck) { c.ArtifactExpiresAt = c.Now }},
		{"missing now", func(p *publicationPermit, c *publicationCommitCheck) { c.Now = time.Time{} }},
		{"missing deadline", func(p *publicationPermit, c *publicationCommitCheck) { p.Deadline = time.Time{} }},
		{"missing expiry", func(p *publicationPermit, c *publicationCommitCheck) { c.ArtifactExpiresAt = time.Time{} }},
		{"zero generation", func(p *publicationPermit, c *publicationCommitCheck) { p.Generation = 0; c.Generation = 0 }},
		{"missing execution", func(p *publicationPermit, c *publicationCommitCheck) { p.ExecutionID = ""; c.ExecutionID = "" }},
		{"invalid artifact path", func(p *publicationPermit, c *publicationCommitCheck) {
			p.ArtifactID = "../artifact"
			c.ArtifactID = p.ArtifactID
		}},
		{"oversized ID", func(p *publicationPermit, c *publicationCommitCheck) {
			p.ExecutionID = strings.Repeat("x", 129)
			c.ExecutionID = p.ExecutionID
		}},
		{"missing digest", func(p *publicationPermit, c *publicationCommitCheck) { p.PayloadSHA256 = ""; c.PayloadSHA256 = "" }},
		{"invalid digest", func(p *publicationPermit, c *publicationCommitCheck) {
			p.PayloadSHA256 = strings.Repeat("z", 64)
			c.PayloadSHA256 = p.PayloadSHA256
		}},
		{"noncanonical digest", func(p *publicationPermit, c *publicationCommitCheck) {
			p.PayloadSHA256 = strings.Repeat("A", 64)
			c.PayloadSHA256 = p.PayloadSHA256
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, c := publicationFixture()
			tc.mutate(&p, &c)
			if validatePublicationCommit(p, c) == nil {
				t.Fatal("invalid publication accepted")
			}
		})
	}
	for _, state := range []executionState{"queued", "reading", "writing", "reviewing", "ready", "failed", "interrupted", "expired", "cancelled", "unavailable", "probe", ""} {
		t.Run("state/"+string(state), func(t *testing.T) {
			p, c := publicationFixture()
			c.State = state
			if validatePublicationCommit(p, c) == nil {
				t.Fatal("published from ineligible state")
			}
		})
	}
	// A fresh public answer cannot resurrect a terminal execution after revocation.
	p, c = publicationFixture()
	c.State = "unavailable"
	c.PublicIdentityVerified = true
	if validatePublicationCommit(p, c) == nil {
		t.Fatal("revoked execution resurrected")
	}
}
