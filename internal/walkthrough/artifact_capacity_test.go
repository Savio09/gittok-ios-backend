package walkthrough

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

func TestArtifactCapacityFitsActualEligibleListing(t *testing.T) {
	for _, large := range []bool{false, true} {
		g := investigationFixture()
		limits := analysis.DefaultLimits()
		if large {
			limits.MaxFiles = 40
			limits.MaxFileBytes = 256 << 10
			limits.MaxTotalBytes = 2 << 20
		}
		s, err := BeginInvestigation(context.Background(), g, "owner", "project", limits)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		listed := s.Snapshot()
		descriptor := capacityDescriptor(t, listed.Identity, nil)
		bound, err := proveArtifactCapacity(listed, descriptor, nil)
		// The small fixture has too few eligible paths for a full 2MiB read, so
		// increasing the configured cap alone must not invent future source paths.
		if err != nil {
			t.Fatalf("listed acquisition should fit (large=%v): %v", large, err)
		}
		if bound.EncodedBytes == 0 || bound.EncodedBytes > maxArtifactEncodedBytes || bound.Tokens == 0 || bound.Tokens > 200000 || bound.Collection > 10000 || bound.Depth > 24 {
			t.Fatalf("invalid admitted bound: %+v", bound)
		}
	}
}

func capacityDescriptor(t testing.TB, identity Identity, snapshot *analysis.SourceSnapshot) contentIdentityDescriptor {
	t.Helper()
	b, d, r := artifactInputsFixture()
	a, err := Accept(b, d, r)
	if err != nil {
		t.Fatal(err)
	}
	descriptor := artifactOptionsFixture(a).Descriptor
	descriptor.Identity = identity
	policy, err := analysis.SourceSnapshotPolicySHA256(analysis.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	if snapshot != nil {
		policy = snapshot.PolicySHA256()
	}
	descriptor.AnalysisSHA256, err = analysisPolicyDigest(policy)
	if err != nil {
		t.Fatal(err)
	}
	return descriptor
}

func capacityInvestigation(t testing.TB, count int, limits analysis.Limits, content string) *Investigation {
	t.Helper()
	g := investigationFixture()
	g.entries = nil
	g.files = map[string]string{}
	for i := 0; i < count; i++ {
		name := fmt.Sprintf("f%04d.go", i)
		g.entries = append(g.entries, githubclient.TreeEntry{Path: name, Type: "blob"})
		g.files[name] = content
	}
	s, err := BeginInvestigation(context.Background(), g, "owner", "project", limits)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func capacityAccepted(t testing.TB, s *Investigation, visuals bool) Accepted {
	t.Helper()
	b := s.Snapshot()
	if len(b.Files) == 0 {
		t.Fatal("fixture needs retained files")
	}
	_, d, r := artifactInputsFixture()
	d.Statements = nil
	d.Scenes = []Scene{{ID: "workflow", Role: "workflow"}}
	r.Reason = strings.Repeat("<", 1600)
	r.Decisions = nil
	for i := 0; i < maxStatements; i++ {
		kind := "design"
		if i < 4 {
			kind = []string{"purpose", "action", "mechanism", "result"}[i]
		}
		id := fmt.Sprintf("s%03d", i) + strings.Repeat("x", 124)
		statement := Statement{ID: id, Kind: kind, Text: "<" + fmt.Sprint(i), Limit: strings.Repeat("<", 10)}
		if visuals {
			statement.Visual = &apimodel.StoryVisual{Kind: "terminal", Title: "<", Lines: []string{"<", "<", "<", "<"}, Cue: "<", Focus: 4}
		}
		for range maxSources {
			statement.Sources = append(statement.Sources, Citation{FileID: b.Files[0].ID, StartLine: 1, EndLine: 1, Quote: "<"})
		}
		d.Statements = append(d.Statements, statement)
		if i < 4 {
			d.Scenes[0].StatementIDs = append(d.Scenes[0].StatementIDs, id)
		}
		r.Decisions = append(r.Decisions, Decision{StatementID: id, Accepted: true, Reason: strings.Repeat("<", 1600)})
	}
	// Full scene count with separate visual claims, avoiding duplicate rendering.
	for i := 1; i < maxScenes; i++ {
		d.Scenes = append(d.Scenes, Scene{ID: fmt.Sprintf("scene%d", i), Role: "design", StatementIDs: []string{d.Statements[i+3].ID}})
	}
	accepted, err := Accept(b, d, r)
	if err != nil {
		t.Fatal(err)
	}
	return accepted
}

func assertCapacityDominates(t testing.TB, bound artifactCapacity, encoded []byte) {
	t.Helper()
	actual, err := measureArtifactCapacity(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if actual.EncodedBytes > bound.EncodedBytes || actual.Tokens > bound.Tokens || actual.Collection > bound.Collection || actual.Depth > bound.Depth {
		t.Fatalf("actual %+v exceeds proof %+v", actual, bound)
	}
	if !boundedArtifactJSON(encoded) {
		t.Fatal("admitted actual artifact violates decoder bounds")
	}
}

func TestArtifactCapacityBoundsRealCodecAndStoreProfiles(t *testing.T) {
	for _, profile := range []struct {
		name                    string
		files, fileBytes, total int
		context, visual         bool
	}{
		{"small", 1, 1024, 1024, false, false},
		{"default all source escaping", 16, 64 << 10, 512 << 10, false, true},
		{"maximum file count with frozen context", 40, 1024, 40 << 10, true, true},
	} {
		t.Run(profile.name, func(t *testing.T) {
			var snapshot *analysis.SourceSnapshot
			if profile.context {
				value := artifactContextFixture(t, analysis.DefaultLimits())
				snapshot = &value
			}
			limits := analysis.DefaultLimits()
			limits.MaxFiles = profile.files
			limits.MaxFileBytes = profile.fileBytes
			limits.MaxTotalBytes = profile.total
			s := capacityInvestigation(t, profile.files, limits, strings.Repeat("<", profile.fileBytes))
			listed := s.Snapshot()
			descriptor := capacityDescriptor(t, listed.Identity, snapshot)
			before, _ := json.Marshal(listed)
			bound, err := proveArtifactCapacity(listed, descriptor, snapshot)
			if err != nil {
				t.Fatal(err)
			}
			after, _ := json.Marshal(listed)
			if !bytes.Equal(before, after) {
				t.Fatal("proof changed source input")
			}
			// Reserve the proved bound before future reads/acceptance. This exercises
			// real byte ownership, not a new runner/provider/accounting integration.
			store, _ := artifactStoreFixture(t)
			key, err := contentIdentityKey(descriptor)
			if err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(time.Minute)
			lease, err := store.Reserve(artifactReservationRequest{ExecutionID: "capacity", Generation: 1, ContentKey: key, MaximumBytes: int64(bound.EncodedBytes), Deadline: deadline})
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range listed.Paths {
				if s.used >= limits.MaxTotalBytes {
					break
				}
				if _, err = s.Read(name); err != nil {
					t.Fatal(err)
				}
			}
			if err = s.Verify(); err != nil {
				t.Fatal(err)
			}
			accepted := capacityAccepted(t, s, profile.visual)
			options := artifactOptionsFixture(accepted)
			options.Descriptor = descriptor
			options.SourceSnapshot = snapshot
			options.Reusable = true
			options.Publication.ArtifactID = lease.artifactID
			options.Publication.ExecutionID = "capacity"
			options.Publication.Deadline = deadline
			encoded, ref, err := encodeAcceptedArtifact(accepted, options)
			if err != nil {
				t.Fatal(err)
			}
			assertCapacityDominates(t, bound, encoded)
			if err = store.Put(lease, encoded, ref, descriptor); err != nil {
				t.Fatal(err)
			}
			restored, err := store.Read(ref, descriptor)
			if err != nil || restored.Accepted.ID() != accepted.ID() || (snapshot != nil) != (restored.SourceSnapshot != nil) {
				t.Fatal("proved artifact failed storage restore", err)
			}
			t.Logf("actual bytes=%d proof=%+v", len(encoded), bound)
		})
	}
}

func TestArtifactCapacityRejectsTwoMiBEscapingBeforeReservation(t *testing.T) {
	limits := analysis.DefaultLimits()
	limits.MaxFiles = 8
	limits.MaxFileBytes = 256 << 10
	limits.MaxTotalBytes = 2 << 20
	s := capacityInvestigation(t, 8, limits, strings.Repeat("<", 256<<10))
	listed := s.Snapshot()
	bound, err := proveArtifactCapacity(listed, capacityDescriptor(t, listed.Identity, nil), nil)
	if !errors.Is(err, errArtifactCapacity) || bound.EncodedBytes <= maxArtifactEncodedBytes {
		t.Fatalf("2MiB escaping budget admitted: %+v %v", bound, err)
	}
	if s.used != 0 || len(s.attempted) != 0 {
		t.Fatal("proof acquired future sources")
	}
	// Real accepted bytes violate the unchanged 8MiB codec cap, confirming that
	// this is prospective incompatibility, not an invented reduced source limit.
	for _, name := range listed.Paths {
		if _, err = s.Read(name); err != nil {
			t.Fatal(err)
		}
	}
	if err = s.Verify(); err != nil {
		t.Fatal(err)
	}
	accepted := capacityAccepted(t, s, false)
	if _, _, err = encodeAcceptedArtifact(accepted, artifactOptionsFixture(accepted)); err == nil {
		t.Fatal("expected all-escaping artifact exceeded cap without refusal")
	}
}

func TestArtifactCapacityRejectsUnsealedChangedAndUnlistedInputs(t *testing.T) {
	limits := analysis.DefaultLimits()
	s := capacityInvestigation(t, 2, limits, "<")
	listed := s.Snapshot()
	descriptor := capacityDescriptor(t, listed.Identity, nil)
	cases := map[string]func(*Bundle, *contentIdentityDescriptor){
		"unsealed":                   func(b *Bundle, _ *contentIdentityDescriptor) { b.provenance = nil },
		"changed listing":            func(b *Bundle, _ *contentIdentityDescriptor) { b.Paths[0] = "other.go" },
		"changed acquisition limits": func(b *Bundle, _ *contentIdentityDescriptor) { b.provenance.Limits.MaxFiles = 0 },
		"unlisted":                   func(b *Bundle, _ *contentIdentityDescriptor) { b.provenance.Listed = false },
		"wrong identity":             func(_ *Bundle, d *contentIdentityDescriptor) { d.Identity.RepoID++ },
		"wrong schema":               func(_ *Bundle, d *contentIdentityDescriptor) { d.ArtifactSchema++ },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			b := copyAcceptanceInputs(listed, Draft{}, Review{}).Bundle
			d := descriptor
			change(&b, &d)
			if _, err := proveArtifactCapacity(b, d, nil); !errors.Is(err, errArtifactCapacity) {
				t.Fatal("unsafe input admitted", err)
			}
		})
	}
	zero := analysis.SourceSnapshot{}
	if _, err := proveArtifactCapacity(listed, descriptor, &zero); !errors.Is(err, errArtifactCapacity) {
		t.Fatal("invalid selected context dropped")
	}
}

// Start with actual acquisition, then form a canonical test-only expanded
// observation through the strict public decoder. Extra tree nodes preserve the
// original selected/read file set; no production sealing API is introduced.
func capacityLargeContext(t *testing.T, count int) analysis.SourceSnapshot {
	t.Helper()
	snapshot := artifactContextFixture(t, analysis.DefaultLimits())
	raw, err := snapshot.Encode()
	if err != nil {
		t.Fatal(err)
	}
	limits := analysis.DefaultLimits()
	limits.MaxTreeEntries = 10000
	policy, err := analysis.SourceSnapshotPolicySHA256(limits)
	if err != nil {
		t.Fatal(err)
	}
	raw = rewriteArtifactSourcePayload(t, raw, func(payload []byte) []byte {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(payload, &fields); err != nil {
			t.Fatal(err)
		}
		var tree githubclient.FileTree
		if err := json.Unmarshal(fields["tree"], &tree); err != nil {
			t.Fatal(err)
		}
		for i := len(tree.Entries); i < count; i++ {
			tree.Entries = append(tree.Entries, githubclient.TreeEntry{Path: fmt.Sprintf("d%04d", i), Type: "tree"})
		}
		for name, value := range map[string]any{"tree": tree, "limits": limits, "policy_sha256": policy} {
			replacement, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			prefix := []byte(`"` + name + `":`)
			payload = bytes.Replace(payload, append(append([]byte{}, prefix...), fields[name]...), append(append([]byte{}, prefix...), replacement...), 1)
		}
		return payload
	})
	snapshot, err = analysis.DecodeSourceSnapshot(raw, snapshot.Identity(), policy)
	if err != nil {
		t.Fatalf("large canonical source fixture rejected (%d bytes): %v", len(raw), err)
	}
	if len(raw) > 512<<10 {
		t.Fatal("context exceeds unchanged nested cap")
	}
	t.Logf("frozen P1 listing=%d canonical bytes=%d", count, len(raw))
	return snapshot
}

func TestArtifactCapacityCombinedListingsStructuralRefusalAndFit(t *testing.T) {
	snapshot := capacityLargeContext(t, 6500)
	for _, count := range []int{10000, 7500} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			limits := analysis.DefaultLimits()
			limits.MaxTreeEntries = 10000
			limits.MaxFiles = 1
			limits.MaxFileBytes = 64
			limits.MaxTotalBytes = 64
			s := capacityInvestigation(t, count, limits, "<")
			listed := s.Snapshot()
			descriptor := capacityDescriptor(t, listed.Identity, &snapshot)
			bound, err := proveArtifactCapacity(listed, descriptor, &snapshot)
			if count == 10000 {
				if !errors.Is(err, errArtifactCapacity) || !strings.Contains(err.Error(), "structure") || bound.EncodedBytes > maxArtifactEncodedBytes || bound.Tokens <= 200000 {
					t.Fatalf("expected fitting-byte excessive-token refusal: %+v %v", bound, err)
				}
				if s.used != 0 || len(s.attempted) != 0 {
					t.Fatal("structural preflight read sources")
				}
				t.Logf("structural refusal: %+v", bound)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err = s.Read(listed.Paths[0]); err != nil {
				t.Fatal(err)
			}
			if err = s.Verify(); err != nil {
				t.Fatal(err)
			}
			a := capacityAccepted(t, s, true)
			options := artifactOptionsFixture(a)
			options.Descriptor = descriptor
			options.SourceSnapshot = &snapshot
			options.Reusable = true
			store, _ := artifactStoreFixture(t)
			key, err := contentIdentityKey(descriptor)
			if err != nil {
				t.Fatal(err)
			}
			lease, err := store.Reserve(artifactReservationRequest{ExecutionID: options.Publication.ExecutionID, Generation: 1, ContentKey: key, MaximumBytes: int64(bound.EncodedBytes), Deadline: options.Publication.Deadline})
			if err != nil {
				t.Fatal(err)
			}
			options.Publication.ArtifactID = lease.artifactID
			encoded, ref, err := encodeAcceptedArtifact(a, options)
			if err != nil {
				t.Fatal(err)
			}
			assertCapacityDominates(t, bound, encoded)
			if err = store.Put(lease, encoded, ref, descriptor); err != nil {
				t.Fatal(err)
			}
			if restored, err := store.Read(ref, descriptor); err != nil || restored.SourceSnapshot == nil || restored.Accepted.ID() != a.ID() {
				t.Fatal("near structural bound failed restore", err)
			}
			t.Logf("combined listings actual bytes=%d proof=%+v", len(encoded), bound)
		})
	}
}

func TestArtifactCapacityArithmeticAndDecoderAccounting(t *testing.T) {
	for _, tc := range []struct {
		a, b          uint64
		add, multiply bool
	}{{0, math.MaxUint64, true, true}, {math.MaxUint64, 1, false, true}, {math.MaxUint64, 2, false, false}, {math.MaxUint64 - 1, 1, true, true}} {
		if _, ok := capacityAdd(tc.a, tc.b); ok != tc.add {
			t.Fatalf("incorrect checked add %d+%d", tc.a, tc.b)
		}
		if _, ok := capacityMultiply(tc.a, tc.b); ok != tc.multiply {
			t.Fatalf("incorrect checked multiply %d*%d", tc.a, tc.b)
		}
	}
	for _, raw := range []string{
		`{}`, `{"child":[1,2,{"leaf":"<"}]}`, strings.Repeat("[", 24) + "0" + strings.Repeat("]", 24), strings.Repeat("[", 25) + "0" + strings.Repeat("]", 25),
		"[" + strings.Repeat("0,", 9999) + "0]", "[" + strings.Repeat("0,", 10000) + "0]",
		"[" + strings.Repeat("["+strings.Repeat("0,", 999)+"0],", 199) + "0]",
		"[" + strings.Repeat("["+strings.Repeat("0,", 999)+"0],", 200) + "0]",
	} {
		measured, err := measureArtifactCapacity([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		fits := measured.EncodedBytes <= maxArtifactEncodedBytes && measured.Tokens <= 200000 && measured.Collection <= 10000 && measured.Depth <= 24
		if fits != boundedArtifactJSON([]byte(raw)) {
			t.Fatalf("accounting diverged from decoder: %+v", measured)
		}
	}
}

func TestArtifactCapacityVariableSchemaCoverage(t *testing.T) {
	// This inventory deliberately fails on a new variable serialized field.
	// Frozen descriptor/repo/tree/limits/snapshot data are measured in full, so
	// their fields need no variable budget. Reviewed schema bumps also fail closed.
	if artifactSchemaVersion != 3 {
		t.Fatal("re-review capacity maxima for new schema")
	}
	for _, tc := range []struct {
		value  any
		fields string
	}{
		{artifactEnvelope{}, "Version Payload SHA256"},
		{artifactPayload{}, "Publication Descriptor ContentKey AcceptedAt ExpiresAt Reusable StoryID Inputs Acquisition SourceSHA256 Analysis EvidenceMode"},
		{artifactPublication{}, "ArtifactID ExecutionID Generation Deadline VisibilityGeneration"},
		{artifactAnalysis{}, "State PolicySHA256 Snapshot"},
		{artifactAcquisition{}, "State Source"},
		{artifactInputs{}, "Bundle Draft Review"},
		{Bundle{}, "Identity Files Paths Limitations Complete CapturedAt"},
		{EvidenceFile{}, "ID Path Component Content Truncated"},
		{sourceProvenance{}, "BundleSHA256 Repo MetadataObservedAt CapturedAt Tree Listed Limits Outcome Verified Attempts ConsumedBytes OriginalSizes"},
		{artifactDraft{}, "Statements Scenes"},
		{artifactStatement{}, "ID Kind Text Sources Limit Visual"},
		{artifactCitation{}, "FileID StartLine EndLine ByteOffset ByteLength"},
		{Scene{}, "ID Role StatementIDs"},
		{Review{}, "Accepted Reason Decisions"},
		{Decision{}, "StatementID Accepted Reason"},
		{apimodel.StoryVisual{}, "Kind Title Lines Focus Cue"},
	} {
		typ := reflect.TypeOf(tc.value)
		var actual []string
		for i := 0; i < typ.NumField(); i++ {
			field := typ.Field(i)
			if field.IsExported() {
				actual = append(actual, field.Name)
			}
		}
		if strings.Join(actual, " ") != tc.fields {
			t.Fatalf("update size witness for %s fields: %v", typ.Name(), actual)
		}
	}
	if !idPattern.MatchString(strings.Repeat("x", 128)) || idPattern.MatchString(strings.Repeat("x", 129)) {
		t.Fatal("identifier capacity assumption changed")
	}
}

func FuzzArtifactCapacityBoundsValidEnvelopes(f *testing.F) {
	f.Add(uint8(1), uint16(64), uint8(0))
	f.Add(uint8(40), uint16(4096), uint8(1))
	f.Add(uint8(16), uint16(65535), uint8(2))
	f.Fuzz(func(t *testing.T, fileSelector uint8, bytesSelector uint16, alphabetSelector uint8) {
		count := int(fileSelector)%40 + 1
		perFile := int(bytesSelector) + 1
		limits := analysis.DefaultLimits()
		limits.MaxFiles = count
		limits.MaxFileBytes = perFile
		limits.MaxTotalBytes = min(512<<10, count*perFile)
		alphabet := []string{"<", "\"\\\t\r\n<>&", "猫🙂\u2028\u2029<"}[int(alphabetSelector)%3]
		// Ensure every accepted file starts with a usable exact citation, then fill
		// the allowance with varied Unicode/JSON escaping without secretish content.
		content := "<" + strings.Repeat(alphabet, perFile)
		s := capacityInvestigation(t, count, limits, content)
		listed := s.Snapshot()
		descriptor := capacityDescriptor(t, listed.Identity, nil)
		bound, err := proveArtifactCapacity(listed, descriptor, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range listed.Paths {
			if s.used >= limits.MaxTotalBytes {
				break
			}
			if _, err = s.Read(name); err != nil {
				t.Fatal(err)
			}
		}
		if err = s.Verify(); err != nil {
			t.Fatal(err)
		}
		accepted := capacityAccepted(t, s, alphabetSelector%2 == 0)
		options := artifactOptionsFixture(accepted)
		options.Descriptor = descriptor
		options.Reusable = true
		encoded, ref, err := encodeAcceptedArtifact(accepted, options)
		if err != nil {
			t.Fatal(err)
		}
		assertCapacityDominates(t, bound, encoded)
		restored, err := restoreAcceptedArtifact(encoded, ref, descriptor, accepted.capsule.acceptedAt)
		if err != nil || restored.Accepted.ID() != accepted.ID() {
			t.Fatal("valid bounded envelope failed strict restore", err)
		}
	})
}

// Contents may report a much larger original file than the retained prefix,
// including when the listing did not supply a size. This is acquired test data,
// not a mutation of the acquisition seal or provenance after Snapshot.
type capacityOriginalSizeGitHub struct{ *investigationFake }

func (g capacityOriginalSizeGitHub) GetFileContents(ctx context.Context, owner, name, ref string, paths []string, limits githubclient.ContentLimits) (githubclient.FetchedContents, error) {
	fetched, err := g.investigationFake.GetFileContents(ctx, owner, name, ref, paths, limits)
	for i := range fetched.Files {
		fetched.Files[i].Size = math.MaxInt
		fetched.Files[i].Truncated = true
	}
	return fetched, err
}

func TestArtifactCapacityCoversEscapedComponentsOriginalSizesAndFailedAttempts(t *testing.T) {
	limits := analysis.DefaultLimits()
	limits.MaxFiles = 40
	limits.MaxFileBytes = 64
	limits.MaxTotalBytes = 40 * 64
	g := investigationFixture()
	g.entries = nil
	g.files = map[string]string{}
	component := strings.Repeat("<", 490)
	for i := 0; i < 40; i++ {
		name := component + "/" + fmt.Sprintf("f%04d.go", i)
		if i == 0 {
			name = component + "/go.mod"
		}
		g.entries = append(g.entries, githubclient.TreeEntry{Path: name, Type: "blob"})
		if i < 20 {
			g.files[name] = strings.Repeat("<", 65)
		} // remaining reads fail with 404.
	}
	s, err := BeginInvestigation(context.Background(), capacityOriginalSizeGitHub{g}, "owner", "project", limits)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	listed := s.Snapshot()
	descriptor := capacityDescriptor(t, listed.Identity, nil)
	bound, err := proveArtifactCapacity(listed, descriptor, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range listed.Paths {
		_, _ = s.Read(name)
	}
	if err = s.Verify(); err != nil {
		t.Fatal(err)
	}
	acquired := s.Snapshot()
	if len(acquired.provenance.Attempts) != 40 || len(acquired.Files) != 20 || len(acquired.provenance.OriginalSizes) != 20 {
		t.Fatal("fixture lost failed acquisition attempts")
	}
	for _, file := range acquired.Files {
		if file.Component != component || acquired.provenance.OriginalSizes[file.Path] != math.MaxInt || !file.Truncated {
			t.Fatal("fixture lost actual maximum-width metadata")
		}
	}
	after, err := proveArtifactCapacity(acquired, descriptor, nil)
	if err != nil || after != bound {
		t.Fatalf("read/failed attempts changed absolute allowance: %+v %+v %v", bound, after, err)
	}
	_, draft, review := artifactInputsFixture()
	for i := range draft.Statements {
		draft.Statements[i].Sources = []Citation{{FileID: acquired.Files[0].ID, StartLine: 1, EndLine: 1, Quote: "<"}}
	}
	a, err := Accept(acquired, draft, review)
	if err != nil {
		t.Fatal(err)
	}
	options := artifactOptionsFixture(a)
	options.Descriptor = descriptor
	encoded, ref, err := encodeAcceptedArtifact(a, options)
	if err != nil {
		t.Fatal(err)
	}
	assertCapacityDominates(t, bound, encoded)
	if restored, err := restoreAcceptedArtifact(encoded, ref, descriptor, a.capsule.acceptedAt); err != nil || restored.Accepted.ID() != a.ID() {
		t.Fatal("wide acquisition failed restore", err)
	}
}
