package preview

import (
	"encoding/json"
	"github.com/Savio09/gittok-ios-backend/internal/corpus"
	"strings"
	"testing"
)

func TestReviewPublicPreviewWithholdsRecognizedCredentialFromGuide(t *testing.T) {
	marker := "gh" + "p_" + strings.Repeat("A", 30)
	text := "Send a patch after reviewing the project. Example credential: " + marker + ".\n"
	if !corpus.Secretish("CONTRIBUTING.md", text) {
		t.Fatal("synthetic witness does not exercise existing detector")
	}
	p := Build(contributionInput(contributionFile("CONTRIBUTING.md", text)))
	bytes, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(bytes), marker) {
		t.Fatal("public preview publishes a recognized synthetic credential from contribution prose")
	}
}
