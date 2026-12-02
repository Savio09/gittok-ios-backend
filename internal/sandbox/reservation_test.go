package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestReservationSurvivesUncertainCreateAndTeardown(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "azure-experiment")
	store, err := InitExperiment(dir)
	if err != nil {
		t.Fatal(err)
	}
	content := strings.Repeat("c", 64)
	q := Exposure{MaxMicros: 3_000_000, TransferBytes: 250 << 20}
	first, fresh, err := store.Reserve("owner", "first", content, q)
	if err != nil || !fresh || first == "" {
		t.Fatal(first, fresh, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = OpenExperiment(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	replay, create, err := store.Reserve("owner", "first", content, q)
	if err != nil || create || replay != first {
		t.Fatal("replay could create twice", replay, create, err)
	}
	if _, _, err := store.Reserve("owner", "first", strings.Repeat("d", 64), q); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if _, _, err := store.Reserve("owner", "new", strings.Repeat("d", 64), q); !errors.Is(err, ErrUnresolved) {
		t.Fatal(err)
	}
	if err := store.ConfirmTeardown(first); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Reserve("owner", "next", strings.Repeat("d", 64), q); !errors.Is(err, ErrBudget) {
		t.Fatal("release recycled allowance", err)
	}
	if again, fresh, err := store.Reserve("owner", "first", content, q); err != nil || fresh || again != first {
		t.Fatal("terminal replay", again, fresh, err)
	}
	if _, fresh, err := store.Reserve("owner", "second", content, Exposure{2_000_000, 1}); err != nil || !fresh {
		t.Fatal("fresh explicit successor", fresh, err)
	}
	summary, err := store.Budget()
	want := BudgetSummary{LimitMicros: 5_000_000, ReservedMicros: 5_000_000, ReservedTransferBytes: q.TransferBytes + 1, Attempts: 2, Unresolved: 1}
	if err != nil || summary != want {
		t.Fatalf("budget after replay, teardown and retry: got %+v, want %+v, error %v", summary, want, err)
	}
}

func TestReserveCoalescesConcurrentRequests(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "experiment")
	store, err := InitExperiment(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	type result struct {
		id    string
		fresh bool
		err   error
	}
	results := make(chan result, 12)
	var wg sync.WaitGroup
	for i := 0; i < cap(results); i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			id, fresh, err := store.Reserve("owner", string(rune('a'+n)), strings.Repeat("b", 64), Exposure{1_000_000, 1 << 20})
			results <- result{id, fresh, err}
		}(i)
	}
	wg.Wait()
	close(results)
	var first string
	var creates int
	for r := range results {
		if r.err != nil || first != "" && r.id != first {
			t.Fatal(r)
		}
		first = r.id
		if r.fresh {
			creates++
		}
	}
	if creates != 1 {
		t.Fatal("creation permissions", creates)
	}
}

func TestExperimentCannotSilentlyReset(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "experiment")
	if _, err := OpenExperiment(dir); err == nil {
		t.Fatal("opened missing experiment")
	}
	s, err := InitExperiment(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := InitExperiment(dir); err == nil {
		t.Fatal("reset experiment")
	}
	if err := os.WriteFile(filepath.Join(dir, "reservations.db"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenExperiment(dir); err == nil {
		t.Fatal("reinitialized lost history")
	}
}

func TestEarlierValidDatabaseCannotEraseAcknowledgedCharge(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "experiment")
	s, err := InitExperiment(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "reservations.db")
	old, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	s, err = OpenExperiment(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, fresh, err := s.Reserve("a", "b", strings.Repeat("f", 64), Exposure{5_000_000, 32}); err != nil || !fresh {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, old, 0600); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenExperiment(dir)
	if err == nil {
		reopened.Close()
		t.Fatal("accepted rollback to a valid snapshot before the acknowledged reservation")
	}
}

func TestInconsistentOrMissingWitnessStopsAdmission(t *testing.T) {
	for _, scenario := range []string{"missing", "truncated", "ahead"} {
		t.Run(scenario, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "experiment")
			s, err := InitExperiment(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			p := filepath.Join(dir, "reservations.witness")
			switch scenario {
			case "missing":
				err = os.Remove(p)
			case "truncated":
				err = os.Truncate(p, 7)
			case "ahead":
				var f *os.File
				f, err = os.OpenFile(p, os.O_WRONLY|os.O_APPEND, 0600)
				if err == nil {
					_, err = f.Write(make([]byte, 32))
					f.Close()
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, fresh, err := s.Reserve("owner", "one", strings.Repeat("c", 64), Exposure{1, 1}); err == nil || fresh {
				t.Fatal("admitted with broken witness")
			}
		})
	}
}

func TestReservationLookupCannotAdmitOrRebind(t *testing.T) {
	s, err := InitExperiment(filepath.Join(t.TempDir(), "budget"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	content := strings.Repeat("a", 64)
	if _, err := s.ReservationID("a", "first", content); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	id, fresh, err := s.Reserve("a", "first", content, Exposure{250000, 100})
	if err != nil || !fresh {
		t.Fatal(err)
	}
	got, err := s.ReservationID("a", "first", content)
	if got != id || err != nil {
		t.Fatal(got, err)
	}
	if _, err := s.ReservationID("b", "first", content); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if _, err := s.ReservationID("a", "first", strings.Repeat("b", 64)); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
}
