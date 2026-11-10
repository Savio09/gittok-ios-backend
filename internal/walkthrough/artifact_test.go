package walkthrough

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"reflect"
	"strings"
	"testing"
	"time"
)

func artifactOptionsFixture(a Accepted) artifactOptions {
	digest := strings.Repeat("c", 64)
	return artifactOptions{Publication: artifactPublication{ArtifactID: strings.Repeat("d", 32), ExecutionID: "execution-1", Generation: 1, VisibilityGeneration: 1, Deadline: a.capsule.acceptedAt.Add(time.Minute)}, Descriptor: contentIdentityDescriptor{Version: 1, Identity: a.Identity(), ArtifactSchema: artifactSchemaVersion, AcquisitionSHA256: digest, AnalysisSHA256: digest, GenerationSHA256: digest, PresentationSHA256: digest}, ExpiresAt: a.capsule.acceptedAt.Add(time.Hour)}
}

func TestArtifactRoundTripUsesAcceptanceAndExplicitAbsentAnalysis(t *testing.T) {
	b, d, r := artifactInputsFixture()
	a, err := Accept(b, d, r)
	if err != nil {
		t.Fatal(err)
	}
	options := artifactOptionsFixture(a)
	encoded, ref, err := encodeAcceptedArtifact(a, options)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(encoded, []byte(`"analysis":{"state":"absent"}`)) || !bytes.Contains(encoded, []byte(`"acquisition":{"state":"absent"}`)) || !bytes.Contains(encoded, []byte(`"evidence_mode":"not_executed"`)) {
		t.Fatal("absence or execution status is implicit")
	}
	restored, err := restoreAcceptedArtifact(encoded, ref, options.Descriptor, a.capsule.acceptedAt.Add(time.Second))
	if err != nil || restored.Accepted.ID() != a.ID() || !reflect.DeepEqual(restored.Accepted.Sections(), a.Sections()) {
		t.Fatalf("round trip: %v", err)
	}
	again, againRef, err := encodeAcceptedArtifact(restored.Accepted, options)
	if err != nil || !bytes.Equal(encoded, again) || ref != againRef {
		t.Fatalf("restore changed historical acceptance: %v", err)
	}
	options.Reusable = true
	if _, _, err := encodeAcceptedArtifact(a, options); err == nil {
		t.Fatal("absent acquisition became reusable")
	}
	if _, _, err := encodeAcceptedArtifact(Accepted{}, options); err == nil {
		t.Fatal("zero Accepted encoded")
	}
}

func TestArtifactRejectsMalformedEvenWithRecomputedChecksum(t *testing.T) {
	b, d, r := artifactInputsFixture()
	a, err := Accept(b, d, r)
	if err != nil {
		t.Fatal(err)
	}
	options := artifactOptionsFixture(a)
	encoded, ref, err := encodeAcceptedArtifact(a, options)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(*artifactEnvelope){
		"schema":                   func(e *artifactEnvelope) { e.Version++ },
		"story":                    func(e *artifactEnvelope) { e.Payload.StoryID = "story-changed" },
		"identity":                 func(e *artifactEnvelope) { e.Payload.Inputs.Bundle.Identity.RepoID++ },
		"citation":                 func(e *artifactEnvelope) { e.Payload.Inputs.Draft.Statements[0].Sources[0].ByteOffset = -1 },
		"review":                   func(e *artifactEnvelope) { e.Payload.Inputs.Review.Decisions[0].Accepted = false },
		"analysis":                 func(e *artifactEnvelope) { e.Payload.Analysis.State = "complete" },
		"executed":                 func(e *artifactEnvelope) { e.Payload.EvidenceMode = "executed" },
		"source digest":            func(e *artifactEnvelope) { e.Payload.SourceSHA256 = strings.Repeat("0", 64) },
		"policy digest":            func(e *artifactEnvelope) { e.Payload.Descriptor.AcquisitionSHA256 = strings.Repeat("0", 64) },
		"reusable":                 func(e *artifactEnvelope) { e.Payload.Reusable = true },
		"capture after acceptance": func(e *artifactEnvelope) { e.Payload.Inputs.Bundle.CapturedAt = e.Payload.AcceptedAt.Add(time.Second) },
		"excess ttl":               func(e *artifactEnvelope) { e.Payload.ExpiresAt = e.Payload.AcceptedAt.Add(25 * time.Hour) },
		"zero generation":          func(e *artifactEnvelope) { e.Payload.Publication.Generation = 0 },
		"path artifact id":         func(e *artifactEnvelope) { e.Payload.Publication.ArtifactID = "../artifact" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			var envelope artifactEnvelope
			if err := json.Unmarshal(encoded, &envelope); err != nil {
				t.Fatal(err)
			}
			mutate(&envelope)
			payload, _ := json.Marshal(envelope.Payload)
			envelope.SHA256 = sha256Digest(payload)
			forged, _ := json.Marshal(envelope)
			expected := ref
			expected.PayloadSHA256 = envelope.SHA256
			expected.Publication = envelope.Payload.Publication
			if _, err := restoreAcceptedArtifact(forged, expected, options.Descriptor, a.capsule.acceptedAt.Add(time.Second)); err == nil {
				t.Fatal("malformed artifact restored")
			}
		})
	}
	for name, mutate := range map[string]func(artifactReference) artifactReference{
		"digest":                func(r artifactReference) artifactReference { r.PayloadSHA256 = strings.Repeat("0", 64); return r },
		"execution":             func(r artifactReference) artifactReference { r.Publication.ExecutionID = "other"; return r },
		"visibility generation": func(r artifactReference) artifactReference { r.Publication.VisibilityGeneration++; return r },
		"content key":           func(r artifactReference) artifactReference { r.ContentKey = strings.Repeat("0", 64); return r },
	} {
		t.Run("reference "+name, func(t *testing.T) {
			if _, err := restoreAcceptedArtifact(encoded, mutate(ref), options.Descriptor, a.capsule.acceptedAt); err == nil {
				t.Fatal("wrong control reference restored")
			}
		})
	}
	if _, err := restoreAcceptedArtifact(encoded, ref, options.Descriptor, options.ExpiresAt); err == nil {
		t.Fatal("expired artifact restored")
	}
	// Publication deadlines govern the ready transaction; already committed ready
	// artifacts may restore after that deadline, until their own expiry.
	if _, err := restoreAcceptedArtifact(encoded, ref, options.Descriptor, options.Publication.Deadline.Add(time.Second)); err != nil {
		t.Fatalf("historical permit deadline treated as artifact TTL: %v", err)
	}
}

func TestArtifactStrictSerializedBounds(t *testing.T) {
	b, d, r := artifactInputsFixture()
	a, _ := Accept(b, d, r)
	options := artifactOptionsFixture(a)
	encoded, ref, err := encodeAcceptedArtifact(a, options)
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"oversized":     bytes.Repeat([]byte(" "), maxArtifactEncodedBytes+1),
		"unknown":       bytes.Replace(encoded, []byte(fmt.Sprintf(`"version":%d`, artifactSchemaVersion)), []byte(fmt.Sprintf(`"version":%d,"unknown":1`, artifactSchemaVersion)), 1),
		"duplicate":     bytes.Replace(encoded, []byte(fmt.Sprintf(`"version":%d`, artifactSchemaVersion)), []byte(fmt.Sprintf(`"version":%d,"version":%d`, artifactSchemaVersion, artifactSchemaVersion)), 1),
		"trailing":      append(append([]byte(nil), encoded...), []byte(" {}")...),
		"invalid utf8":  append(append([]byte(nil), encoded...), 0xff),
		"deep":          []byte(strings.Repeat("[", 64) + "0" + strings.Repeat("]", 64)),
		"many elements": []byte("[" + strings.Repeat("0,", 10001) + "0]"),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := restoreAcceptedArtifact(data, ref, options.Descriptor, a.capsule.acceptedAt); err == nil {
				t.Fatal("invalid serialization restored")
			}
		})
	}
	// Source is valid and below the existing evidence limit, but JSON escaping
	// exceeds the artifact limit. This must never silently raise that limit.
	b.Files[0].Content += strings.Repeat("<", 2<<20)
	a, err = Accept(b, d, r)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = encodeAcceptedArtifact(a, artifactOptionsFixture(a)); err == nil {
		t.Fatal("oversized encoded artifact accepted")
	}
}

func TestArtifactObservedProvenanceRoundTripAndGates(t *testing.T) {
	g := investigationFixture()
	g.repo.Metadata = map[string]githubclient.MetadataField{"description": {Null: true}, "stargazers_count": {Value: "0"}}
	for i := range g.entries {
		g.entries[i].SHA = strings.Repeat("b", 40)
		g.entries[i].Size = len(g.files[g.entries[i].Path])
		if g.entries[i].Path == "main.go" {
			g.entries[i].Mode = "100755"
		}
	}
	limits := analysis.DefaultLimits()
	limits.MaxFileBytes = 15
	inv, err := BeginInvestigation(context.Background(), g, "owner", "project", limits)
	if err != nil {
		t.Fatal(err)
	}
	defer inv.Close()
	if _, err = inv.Read("main.go"); err != nil {
		t.Fatal(err)
	}
	if err = inv.Verify(); err != nil {
		t.Fatal(err)
	}
	b := inv.Snapshot()
	_, d, r := artifactInputsFixture()
	for i := range d.Statements {
		d.Statements[i].Sources[0].FileID = b.Files[0].ID
	}
	a, err := Accept(b, d, r)
	if err != nil {
		t.Fatal(err)
	}
	options := artifactOptionsFixture(a)
	options.Reusable = true
	encoded, ref, err := encodeAcceptedArtifact(a, options)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := restoreAcceptedArtifact(encoded, ref, options.Descriptor, a.capsule.acceptedAt)
	if err != nil {
		t.Fatal(err)
	}
	original := a.capsule.inputs.Bundle.provenance
	if !reflect.DeepEqual(restored.Accepted.capsule.inputs.Bundle.provenance, original) {
		t.Fatal("source provenance changed during restore")
	}
	b.provenance.Repo.Metadata["description"] = githubclient.MetadataField{Value: "mutated"}
	b.provenance.Tree.Entries[0].Mode = "120000"
	b.provenance.OriginalSizes["main.go"] = 0
	if !a.capsule.inputs.Bundle.provenance.Repo.Metadata["description"].Null || a.capsule.inputs.Bundle.provenance.OriginalSizes["main.go"] == 0 {
		t.Fatal("accepted provenance aliases input")
	}
	cases := map[string]func(*sourceProvenance){
		"missing provenance":      func(p *sourceProvenance) { p.Listed = false },
		"unknown outcome":         func(p *sourceProvenance) { p.Outcome = analysis.OutcomeUnknown },
		"partial marked reusable": func(p *sourceProvenance) { p.Outcome = analysis.OutcomePartial },
		"unverified":              func(p *sourceProvenance) { p.Verified = false },
		"observation time":        func(p *sourceProvenance) { p.MetadataObservedAt = a.capsule.acceptedAt.Add(time.Hour) },
		"capture time":            func(p *sourceProvenance) { p.CapturedAt = a.capsule.acceptedAt.Add(time.Hour) },
		"wrong repo":              func(p *sourceProvenance) { p.Repo.ID++ },
		"private repo":            func(p *sourceProvenance) { p.Repo.Public = false },
		"original size":           func(p *sourceProvenance) { p.OriginalSizes["main.go"] = 1 },
		"unlisted original size":  func(p *sourceProvenance) { p.OriginalSizes["other.go"] = 1 },
		"consumed bytes":          func(p *sourceProvenance) { p.ConsumedBytes = 1 },
		"unbounded limits":        func(p *sourceProvenance) { p.Limits.MaxTotalBytes = 0 },
		"false tree request":      func(p *sourceProvenance) { p.Tree.Request = "/repos/other/project/git/trees/main" },
		"invalid sha":             func(p *sourceProvenance) { p.Tree.Entries[0].SHA = "invented" },
		"symlink source": func(p *sourceProvenance) {
			for i := range p.Tree.Entries {
				if p.Tree.Entries[i].Path == "main.go" {
					p.Tree.Entries[i].Mode = "120000"
				}
			}
		},
		"duplicate tree path": func(p *sourceProvenance) { p.Tree.Entries = append(p.Tree.Entries, p.Tree.Entries[0]) },
		"duplicate attempt":   func(p *sourceProvenance) { p.Attempts = append(p.Attempts, p.Attempts[0]) },
		"unknown metadata":    func(p *sourceProvenance) { p.Repo.Metadata["raw_payload"] = githubclient.MetadataField{Value: "extra"} },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			var envelope artifactEnvelope
			if err := json.Unmarshal(encoded, &envelope); err != nil {
				t.Fatal(err)
			}
			mutate(envelope.Payload.Acquisition.Source)
			envelope.Payload.SourceSHA256 = artifactSourceDigest(envelope.Payload)
			raw, _ := json.Marshal(envelope.Payload)
			envelope.SHA256 = sha256Digest(raw)
			forged, _ := json.Marshal(envelope)
			expected := ref
			expected.PayloadSHA256 = envelope.SHA256
			if _, err := restoreAcceptedArtifact(forged, expected, options.Descriptor, a.capsule.acceptedAt); err == nil {
				t.Fatal("inconsistent provenance restored")
			}
		})
	}
	// Truthful partial work may remain readable by its attached receipt, while
	// never gaining cross-intent reuse merely because Accept succeeded.
	inv.outcome = analysis.OutcomePartial
	partial, err := Accept(inv.Snapshot(), d, r)
	if err != nil {
		t.Fatal(err)
	}
	partialOptions := artifactOptionsFixture(partial)
	partialBytes, partialRef, err := encodeAcceptedArtifact(partial, partialOptions)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restoreAcceptedArtifact(partialBytes, partialRef, partialOptions.Descriptor, partial.capsule.acceptedAt); err != nil {
		t.Fatal(err)
	}
	partialOptions.Reusable = true
	if _, _, err := encodeAcceptedArtifact(partial, partialOptions); err == nil {
		t.Fatal("partial acquisition marked reusable")
	}
}

func TestArtifactPublicationDeadlineComparesInstants(t *testing.T) {
	b, d, r := artifactInputsFixture()
	a, err := Accept(b, d, r)
	if err != nil {
		t.Fatal(err)
	}
	options := artifactOptionsFixture(a)
	// time.Now carries a monotonic component that JSON necessarily omits.
	options.Publication.Deadline = time.Now().Add(time.Minute)
	encoded, ref, err := encodeAcceptedArtifact(a, options)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restoreAcceptedArtifact(encoded, ref, options.Descriptor, a.capsule.acceptedAt); err != nil {
		t.Fatal("monotonic clock made the newly encoded reference unrestorable:", err)
	}
	ref.Publication.Deadline = ref.Publication.Deadline.In(time.FixedZone("offset", 3600))
	if _, err := restoreAcceptedArtifact(encoded, ref, options.Descriptor, a.capsule.acceptedAt); err != nil {
		t.Fatal("equivalent publication deadline rejected:", err)
	}
}

func TestArtifactRejectsChangedAcquiredBundle(t *testing.T) {
	g := investigationFixture()
	for i := range g.entries {
		g.entries[i].SHA = strings.Repeat("c", 40)
		g.entries[i].Size = len(g.files[g.entries[i].Path])
	}
	inv, err := BeginInvestigation(context.Background(), g, "owner", "project", analysis.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	defer inv.Close()
	if _, err = inv.Read("main.go"); err != nil {
		t.Fatal(err)
	}
	if err = inv.Verify(); err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(*Bundle, *Draft){
		"same length source content": func(b *Bundle, d *Draft) {
			b.Files[0].Content = strings.ReplaceAll(b.Files[0].Content, "main", "evil")
			for i := range d.Statements {
				d.Statements[i].Sources[0].Quote = "package evil"
			}
		},
		"component scope":                    func(b *Bundle, d *Draft) { b.Files[0].Component = "imaginary-component" },
		"pinned commit without tree request": func(b *Bundle, d *Draft) { b.Identity.Commit = strings.Repeat("b", 40) },
		"source ID": func(b *Bundle, d *Draft) {
			b.Files[0].ID = "substituted"
			for i := range d.Statements {
				d.Statements[i].Sources[0].FileID = "substituted"
			}
		},
		"truncation":   func(b *Bundle, d *Draft) { b.Files[0].Truncated = true },
		"limitations":  func(b *Bundle, d *Draft) { b.Limitations = append(b.Limitations, "Invented acquisition limitation.") },
		"capture time": func(b *Bundle, d *Draft) { b.CapturedAt = b.CapturedAt.Add(time.Nanosecond) },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			b := inv.Snapshot()
			_, d, r := artifactInputsFixture()
			for i := range d.Statements {
				d.Statements[i].Sources[0].FileID = b.Files[0].ID
			}
			if b.provenance.Tree.Request != "" {
				t.Fatal("test must exercise absent request metadata")
			}
			mutate(&b, &d)
			// Accept keeps its existing public source/review judgment semantics. It
			// cannot by itself attest that a Bundle came from this Investigation.
			a, err := Accept(b, d, r)
			if err != nil {
				t.Fatal(err)
			}
			for _, reusable := range []bool{false, true} {
				options := artifactOptionsFixture(a)
				options.Reusable = reusable
				if _, _, err := encodeAcceptedArtifact(a, options); err == nil {
					t.Fatalf("changed acquired bundle retained observed provenance (reusable=%v)", reusable)
				}
			}
		})
	}
}

func TestArtifactRestoreChecksAcquisitionSealAfterRecomputedDigests(t *testing.T) {
	g := investigationFixture()
	inv, err := BeginInvestigation(context.Background(), g, "owner", "project", analysis.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	defer inv.Close()
	if _, err = inv.Read("main.go"); err != nil {
		t.Fatal(err)
	}
	if err = inv.Verify(); err != nil {
		t.Fatal(err)
	}
	b := inv.Snapshot()
	_, d, r := artifactInputsFixture()
	for i := range d.Statements {
		d.Statements[i].Sources[0].FileID = b.Files[0].ID
	}
	a, err := Accept(b, d, r)
	if err != nil {
		t.Fatal(err)
	}
	options := artifactOptionsFixture(a)
	options.Reusable = true
	data, ref, err := encodeAcceptedArtifact(a, options)
	if err != nil {
		t.Fatal(err)
	}
	var envelope artifactEnvelope
	if err = json.Unmarshal(data, &envelope); err != nil {
		t.Fatal(err)
	}
	envelope.Payload.Inputs.Bundle.Files[0].Component = "imaginary-component"
	expanded, err := expandArtifactInputs(envelope.Payload.Inputs)
	if err != nil {
		t.Fatal(err)
	}
	changed, err := Accept(expanded.Bundle, expanded.Draft, expanded.Review)
	if err != nil {
		t.Fatal(err)
	}
	envelope.Payload.StoryID = changed.ID()
	envelope.Payload.SourceSHA256 = artifactSourceDigest(envelope.Payload)
	raw, _ := json.Marshal(envelope.Payload)
	envelope.SHA256 = sha256Digest(raw)
	ref.PayloadSHA256 = envelope.SHA256
	forged, _ := json.Marshal(envelope)
	if _, err = restoreAcceptedArtifact(forged, ref, options.Descriptor, a.capsule.acceptedAt); err == nil {
		t.Fatal("restore accepted a source bundle detached from its acquired seal")
	}
}
