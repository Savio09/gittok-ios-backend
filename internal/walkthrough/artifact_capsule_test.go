package walkthrough

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

func artifactInputsFixture() (Bundle, Draft, Review) {
	b := Bundle{Identity: Identity{RepoID: 12, Owner: "owner", Name: "project", Commit: strings.Repeat("a", 40)}, Files: []EvidenceFile{{ID: "src", Path: "main.go", Content: "package main\nfunc main() {}\n"}}, Paths: []string{"main.go"}, CapturedAt: time.Now().UTC().Add(-time.Second), Complete: true}
	d := Draft{Scenes: []Scene{{ID: "scene", Role: "workflow"}}}
	r := Review{Accepted: true, Reason: "The fixture is supported by its source."}
	for _, kind := range []string{"purpose", "action", "mechanism", "result"} {
		d.Statements = append(d.Statements, Statement{ID: kind, Kind: kind, Text: "Fixture " + kind, Sources: []Citation{{FileID: "src", StartLine: 1, EndLine: 1, Quote: "package main"}}})
		d.Scenes[0].StatementIDs = append(d.Scenes[0].StatementIDs, kind)
		r.Decisions = append(r.Decisions, Decision{StatementID: kind, Accepted: true, Reason: "Supported."})
	}
	return b, d, r
}

func TestAcceptanceCapsuleCopiesExactReviewedInputs(t *testing.T) {
	b, d, r := artifactInputsFixture()
	d.Statements[0].Visual = &apimodel.StoryVisual{Kind: "concept", Title: "Purpose", Lines: []string{"Fixture purpose"}, Cue: "Fixture"}
	unused := d.Statements[0]
	unused.ID, unused.Kind, unused.Visual = "unused", "design", nil
	d.Statements = append(d.Statements, unused)
	r.Decisions = append(r.Decisions, Decision{StatementID: "unused", Accepted: false, Reason: "Not selected."})
	a, err := Accept(b, d, r)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.capsule.inputs.Draft.Statements) != 5 || a.capsule.inputs.Review.Decisions[4].Accepted {
		t.Fatal("capsule discarded unreferenced reviewed input")
	}
	want, _ := json.Marshal(a.capsule.inputs)
	b.Files[0].Content = "changed"
	b.Paths[0] = "changed.go"
	d.Statements[0].Sources[0].Quote = "changed"
	d.Statements[0].Visual.Lines[0] = "changed"
	d.Scenes[0].StatementIDs[0] = "changed"
	r.Decisions[0].Accepted = false
	got, _ := json.Marshal(a.capsule.inputs)
	if string(got) != string(want) {
		t.Fatal("acceptance capsule aliases caller data")
	}
	restored, err := Accept(a.capsule.inputs.Bundle, a.capsule.inputs.Draft, a.capsule.inputs.Review)
	if err != nil || restored.ID() != a.ID() || !reflect.DeepEqual(restored.Sections(), a.Sections()) {
		t.Fatalf("copied acceptance cannot reproduce story: %v", err)
	}
	if a.capsule.acceptedAt.Before(a.capsule.inputs.Bundle.CapturedAt) {
		t.Fatal("invalid acceptance time")
	}
}

func TestInvestigationCapturesPrivateOriginalProvenance(t *testing.T) {
	g := investigationFixture()
	g.repo.Topics = []string{"original"}
	g.repo.Metadata = map[string]githubclient.MetadataField{"description": {Value: "original"}}
	for i := range g.entries {
		g.entries[i].SHA = strings.Repeat("b", 40)
		g.entries[i].Size = len(g.files[g.entries[i].Path])
		if g.entries[i].Path == "main.go" {
			g.entries[i].Mode = "100755"
		}
	}
	limits := analysis.DefaultLimits()
	limits.MaxFileBytes = 15
	s, err := BeginInvestigation(context.Background(), g, "owner", "project", limits)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err = s.Read("main.go"); err != nil {
		t.Fatal(err)
	}
	if err = s.Verify(); err != nil {
		t.Fatal(err)
	}
	b := s.Snapshot()
	p := b.provenance
	if p == nil || p.OriginalSizes["main.go"] != len(g.files["main.go"]) || p.ConsumedBytes != 15 || len(b.Files[0].Content) != 15 {
		t.Fatalf("original size/consumed bytes lost: %+v", p)
	}
	if p.MetadataObservedAt.IsZero() || p.MetadataObservedAt.After(b.CapturedAt) || p.CapturedAt.Before(b.CapturedAt) {
		t.Fatal("metadata observation and source capture time confused")
	}
	var found bool
	for _, entry := range p.Tree.Entries {
		if entry.Path == "main.go" {
			found = entry.Mode == "100755" && entry.SHA == strings.Repeat("b", 40)
		}
	}
	if !found {
		t.Fatal("actual executable mode or SHA lost")
	}
	wire, _ := json.Marshal(b)
	b.provenance = nil
	without, _ := json.Marshal(b)
	if string(wire) != string(without) {
		t.Fatal("private provenance changed prompt/wire")
	}
	g.repo.Topics[0] = "changed"
	g.repo.Metadata["description"] = githubclient.MetadataField{Value: "changed"}
	g.entries[0].SHA = "changed"
	if p.Repo.Topics[0] != "original" || p.Repo.Metadata["description"].Value != "original" || s.Snapshot().provenance.Tree.Entries[0].SHA == "changed" {
		t.Fatal("provider-owned metadata/listing aliases provenance")
	}
	p.Tree.Entries[0].SHA = "mutated"
	p.OriginalSizes["main.go"] = 1
	if s.Snapshot().provenance.Tree.Entries[0].SHA == "mutated" || s.Snapshot().provenance.OriginalSizes["main.go"] == 1 {
		t.Fatal("snapshot provenance aliases investigation")
	}
	s.withhold()
	if s.Snapshot().provenance != nil {
		t.Fatal("withheld snapshot retains provenance")
	}
}
