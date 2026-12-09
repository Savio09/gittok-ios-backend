package sandbox

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestTransferAllowancesAndAccountScopedKeys(t *testing.T) {
	s, err := InitExperiment(filepath.Join(t.TempDir(), "experiment"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	content := strings.Repeat("9", 64)
	for _, q := range []Exposure{{0, 1}, {-1, 1}, {5_000_001, 1}, {10, 0}, {10, 251 << 20}} {
		if _, _, err := s.Reserve("owner", "invalid", content, q); !errors.Is(err, ErrBudget) {
			t.Fatal("invalid quote accepted", q, err)
		}
	}
	for i := 0; i < 5; i++ {
		amount := int64(250 << 20)
		if i == 4 {
			amount = 24 << 20
		}
		id, fresh, err := s.Reserve(fmt.Sprint("user", i), "same-key", content, Exposure{1, amount})
		if err != nil || !fresh {
			t.Fatal(i, err)
		}
		if err := s.ConfirmTeardown(id); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := s.Reserve("other", "next", content, Exposure{1, 1}); !errors.Is(err, ErrBudget) {
		t.Fatal("exceeded aggregate transfer", err)
	}
}
