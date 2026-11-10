package walkthrough

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
)

func renderedSizeFixture(quote string) (Bundle, Draft, Review) {
	b, d, r := artifactInputsFixture()
	b.Files[0].Path = strings.Repeat("<", 500) + ".go"
	b.Paths = []string{b.Files[0].Path}
	b.Files[0].Content = quote
	d.Statements, r.Decisions = nil, nil
	d.Scenes = []Scene{{ID: "flow", Role: "workflow"}}
	for i := 0; i < maxStatements; i++ {
		kind := "design"
		if i < 4 {
			kind = []string{"purpose", "action", "mechanism", "result"}[i]
		}
		id := fmt.Sprintf("s%d", i)
		st := Statement{ID: id, Kind: kind, Text: fmt.Sprintf("Fixture %d", i), Visual: &apimodel.StoryVisual{Kind: "concept", Title: "Fixture", Lines: []string{"Fixture"}, Cue: "Fixture"}}
		for j := 0; j < maxSources; j++ {
			st.Sources = append(st.Sources, Citation{FileID: b.Files[0].ID, StartLine: 1, EndLine: 1, Quote: quote})
		}
		d.Statements = append(d.Statements, st)
		d.Scenes[0].StatementIDs = append(d.Scenes[0].StatementIDs, id)
		r.Decisions = append(r.Decisions, Decision{StatementID: id, Accepted: true, Reason: "Fixture"})
	}
	return b, d, r
}

func TestRenderedSectionsRejectEscapedCitationExpansion(t *testing.T) {
	b, d, r := renderedSizeFixture(strings.Repeat("<", maxQuoteChars))
	if err := ValidateDraft(b, d); !errors.Is(err, errRenderedSectionsSize) {
		t.Error("oversized rendered narrative passed pre-review validation")
	}
	if a, err := Accept(b, d, r); !errors.Is(err, errRenderedSectionsSize) || a.ID() != "" {
		t.Error("oversized rendered narrative accepted")
	}
}

func TestRenderedSectionsPreserveUnderLimitIdentityAndCitations(t *testing.T) {
	b, d, r := artifactInputsFixture()
	a, err := Accept(b, d, r)
	if err != nil {
		t.Fatal(err)
	}
	if a.ID() != "story-v1-4d78de7f2923ec367c7c7bd972902121dbbb9a238d583c0fde6d5fa8113d5557" {
		t.Fatal("under-limit story identity changed")
	}
	raw, err := json.Marshal(a.Sections())
	if err != nil {
		t.Fatal(err)
	}
	if sha256Digest(raw) != "fda3e2b27447a7426c21d48c69afceb885b693fd8fd25c3227875034680d7862" {
		t.Fatal("under-limit rendering or citations changed")
	}
}

// Tune source quotes, not the byte-limit implementation, to produce an actual
// valid narrative at the exact boundary. Each '<' adds six encoded bytes.
func TestRenderedSectionsExactBudgetAcrossScenes(t *testing.T) {
	for _, sceneCount := range []int{1, 2} {
		t.Run(fmt.Sprint(sceneCount), func(t *testing.T) {
			b, d, r := renderedSizeFixture(strings.Repeat("<", 1700))
			b.Files[0].Content = strings.Repeat("<", maxQuoteChars) + "aaaaaa"
			if sceneCount == 2 {
				ids := d.Scenes[0].StatementIDs
				d.Scenes[0].StatementIDs = ids[:20]
				d.Scenes = append(d.Scenes, Scene{ID: "detail", Role: "design", StatementIDs: ids[20:]})
			}
			a, err := Accept(b, d, r)
			if err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(a.Sections())
			remaining := maxRenderedSectionsBytes - len(raw)
			if remaining <= 0 {
				t.Fatal("fixture must start below boundary")
			}
			var last *Citation
			for i := range d.Statements {
				for j := range d.Statements[i].Sources {
					c := &d.Statements[i].Sources[j]
					extra := min(remaining/6, 690)
					c.Quote += strings.Repeat("<", extra)
					remaining -= extra * 6
					if remaining < 6 {
						c.Quote += strings.Repeat("a", remaining)
						remaining = 0
						last = c
						break
					}
				}
				if last != nil {
					break
				}
			}
			if last == nil {
				t.Fatal("fixture cannot reach boundary")
			}
			if err := ValidateDraft(b, d); err != nil {
				t.Fatal(err)
			}
			a, err = Accept(b, d, r)
			if err != nil {
				t.Fatal(err)
			}
			raw, _ = json.Marshal(a.Sections())
			if len(raw) != maxRenderedSectionsBytes {
				t.Fatalf("want exact boundary, got %d", len(raw))
			}
			last.Quote += "a"
			if err := validateDraftShape(b, d); err != nil {
				t.Fatal("over-budget fixture lost structural validity", err)
			}
			if err := ValidateDraft(b, d); !errors.Is(err, errRenderedSectionsSize) {
				t.Fatalf("limit+1 pre-review: %v", err)
			}
			if _, err := Accept(b, d, r); !errors.Is(err, errRenderedSectionsSize) {
				t.Fatalf("limit+1 acceptance: %v", err)
			}
		})
	}
}

func TestRenderedSectionAccountingMatchesJSON(t *testing.T) {
	b, d, r := artifactInputsFixture()
	b.Files[0].Path = "src/<>&雪.go"
	d.Statements[0].Text = "Fixture <>&雪"
	// Legacy statements may legitimately repeat across scenes.
	d.Scenes = append(d.Scenes, Scene{ID: "again", Role: "design", StatementIDs: []string{"purpose"}})
	a, err := Accept(b, d, r)
	if err != nil {
		t.Fatal(err)
	}
	used := 2
	sections := a.Sections()
	for i, section := range sections {
		used, err = addRenderedSectionBytes(used, i, section)
		if err != nil {
			t.Fatal(err)
		}
	}
	raw, _ := json.Marshal(sections)
	if used != len(raw) {
		t.Fatalf("measured %d, actual %d", used, len(raw))
	}
}
