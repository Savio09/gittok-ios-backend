package walkthrough

import (
	"errors"
	"fmt"
	"testing"
)

func TestProviderErrorStatusDiagnosticsBoundedAndWrapped(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want int
	}{
		{nil, 0}, {(*ProviderStatusError)(nil), 0}, {errors.New("PRIVATE_TRANSPORT_DETAILS"), 0},
		{&ProviderStatusError{Status: 429}, 429}, {fmt.Errorf("private wrapper: %w", &ProviderStatusError{Status: 400}), 400},
		{&ProviderStatusError{Status: -1}, 0}, {&ProviderStatusError{Status: 999999}, 0},
	} {
		if got := providerErrorStatus(tc.err); got != tc.want {
			t.Fatalf("status %d, want %d", got, tc.want)
		}
	}
}
