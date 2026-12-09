package walkthrough

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSuccessorAdviceFrozenWire(t *testing.T) {
	for _, tc := range []struct {
		name, state, reason, decision string
		repo, target                  int64
		expired                       bool
	}{
		{"ready_existing", "ready", "", "use_existing", 42, 42, false},
		{"ready_expired", "ready", "", "use_existing", 42, 42, true},
		{"failed_expired", "failed", "generation_failed", "eligible", 42, 43, true},
		{"interrupted_expired", "interrupted", "interrupted", "eligible", 42, 43, true},
		{"source_changed", "unavailable", "source_unavailable", "eligible", 42, 43, false},
		{"unknown_outcome", "failed", "provider_outcome_unknown", "accounting_unresolved", 42, 43, false},
		{"active", "writing", "", "prior_active", 42, 43, false},
		{"no_paid_cancelled", "cancelled", "cancelled", "eligible", 0, 43, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i := controlIntentFixture(7)
			i.RequestedName = "project"
			i.State, i.Reason = tc.state, tc.reason
			if tc.repo > 0 {
				i.Identity = &Identity{RepoID: tc.repo}
			}
			now := i.Created.Add(time.Hour)
			if tc.expired {
				now = i.RetryUntil
			}
			got, err := encodeSuccessorAdvice(projectSuccessorAdvice(i, tc.target, now, tc.decision))
			if err != nil {
				t.Fatal(err)
			}
			want, err := os.ReadFile(filepath.Join("testdata", "successor_advice", tc.name+".json"))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("wire changed\ngot  %s\nwant %s", got, want)
			}
			if len(got) > 2048 {
				t.Fatal("response cap")
			}
		})
	}
}
func TestSuccessorAdviceResponseLimit(t *testing.T) {
	i := controlIntentFixture(1)
	i.State = "failed"
	i.RequestedName = strings.Repeat("n", 100)
	i.RequestedOwner = strings.Repeat("o", 39)
	advice := projectSuccessorAdvice(i, int64(9223372036854775807), i.Created, "accounting_unresolved")
	if _, err := encodeSuccessorAdvice(advice); err != nil {
		t.Fatal("bounded fields exceed cap", err)
	}
	advice.Name = strings.Repeat("n", 2048)
	if _, err := encodeSuccessorAdvice(advice); err == nil {
		t.Fatal("oversize advice accepted")
	}
}
