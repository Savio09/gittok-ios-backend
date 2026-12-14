package walkthrough

import "testing"

func TestWorkerControlChargesSettledActualAndUnresolvedMaximum(t *testing.T) {
	e := controlExecutionFixture()
	first := controlCallFixture()
	first.MaximumMicros = 20
	first.Disposition = "settled"
	actual := int64(5)
	first.ActualMicros = &actual
	second := controlCallFixture()
	second.Ordinal = 2
	second.ID = "responses-v1-2"
	second.MaximumMicros = 20
	second.Disposition = "planned"
	second.ActualMicros = nil
	e.MaxGenerationMicros = 30
	e.Calls = []controlCall{first, second}
	if err := validateControlExecution(e); err != nil {
		t.Fatalf("settled actual5 + planned20 should fit30: %v", err)
	}
	for _, state := range []string{"planned", "reserved", "dispatching", "unknown"} {
		e.Calls[0].Disposition = state
		e.Calls[0].ActualMicros = nil
		if err := validateControlExecution(e); err == nil {
			t.Fatalf("unresolved %s released maximum", state)
		}
	}
}
func TestWorkerControlPerCallOutputCapMayBeOne(t *testing.T) {
	call := controlCallFixture()
	call.MaxOutputTokens = 1
	if err := validateControlCall(call); err != nil {
		t.Fatalf("valid individual cap1 refused: %v", err)
	}
	for _, cap := range []int{0, -1} {
		call.MaxOutputTokens = cap
		if err := validateControlCall(call); err == nil {
			t.Fatal("nonpositive cap accepted")
		}
	}
}
