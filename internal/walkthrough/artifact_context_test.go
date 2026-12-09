package walkthrough

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

// Acquire through the public source service and fake HTTP responses. Production
// acquisition creates the opaque seal; tests do not construct arbitrary sealed
// SourceSnapshot values or call a live provider.
func artifactContextFixture(t *testing.T, limits analysis.Limits) analysis.SourceSnapshot {
	t.Helper()
	files := map[string]string{"README.md": "# Project\nA useful source library.\n", "go.mod": "module example.com/project\n\ngo 1.26\n", "main.go": "package main\nfunc main() {}\n"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var response any
		switch {
		case r.URL.Path == "/repos/owner/project":
			response = map[string]any{"id": 12, "name": "project", "full_name": "owner/project", "owner": map[string]string{"login": "owner"}, "default_branch": "main", "private": false, "description": "Original acquired metadata"}
		case r.URL.Path == "/repos/owner/project/commits/main":
			response = map[string]string{"sha": strings.Repeat("a", 40)}
		case r.URL.Path == "/repos/owner/project/git/trees/"+strings.Repeat("a", 40):
			var entries []map[string]any
			for _, path := range []string{"README.md", "go.mod", "main.go"} {
				entries = append(entries, map[string]any{"path": path, "type": "blob", "mode": "100644", "sha": strings.Repeat("b", 40), "size": len(files[path])})
			}
			response = map[string]any{"tree": entries, "truncated": false}
		case strings.HasPrefix(r.URL.Path, "/repos/owner/project/contents/"):
			path := strings.TrimPrefix(r.URL.Path, "/repos/owner/project/contents/")
			content, ok := files[path]
			if !ok {
				http.NotFound(w, r)
				return
			}
			response = map[string]any{"path": path, "type": "file", "encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(content)), "size": len(content)}
		default:
			t.Errorf("unexpected acquisition request: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if err := json.NewEncoder(w).Encode(response); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	service := analysis.NewPublicService(githubclient.WithBaseURL(server.URL), githubclient.WithMaxRetries(0))
	if err := service.UseLimits(limits); err != nil {
		t.Fatal(err)
	}
	acquired, err := service.Acquire(context.Background(), "owner", "project")
	if err != nil {
		t.Fatal(err)
	}
	snapshot, ok := acquired.SourceSnapshot()
	if !ok {
		t.Fatalf("public acquisition did not preserve a complete source snapshot: outcome=%v limitations=%v", acquired.Outcome, acquired.Limitations)
	}
	input, err := snapshot.PreviewInput()
	if err != nil || len(input.Inspection.Files) < 2 {
		t.Fatal("fixture must be richer than the narrative seed", err)
	}
	return snapshot
}

func artifactContextDescriptor(t *testing.T, a Accepted, snapshot analysis.SourceSnapshot) contentIdentityDescriptor {
	t.Helper()
	descriptor := artifactOptionsFixture(a).Descriptor
	digest, err := analysisPolicyDigest(snapshot.PolicySHA256())
	if err != nil {
		t.Fatal(err)
	}
	descriptor.AnalysisSHA256 = digest
	return descriptor
}

func TestArtifactContextHelperPreservesFrozenSnapshot(t *testing.T) {
	snapshot := artifactContextFixture(t, analysis.DefaultLimits())
	b, d, r := artifactInputsFixture()
	accepted, err := Accept(b, d, r)
	if err != nil {
		t.Fatal(err)
	}
	descriptor := artifactContextDescriptor(t, accepted, snapshot)
	context, err := makeArtifactAnalysis(&snapshot, accepted.Identity(), descriptor, accepted.capsule.acceptedAt)
	if err != nil {
		t.Fatal(err)
	}
	original, err := snapshot.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if context.State != "snapshot" || context.PolicySHA256 != snapshot.PolicySHA256() || !bytes.Equal(context.Snapshot, original) {
		t.Fatal("selected context changed or silently dropped")
	}
	restored, err := decodeArtifactAnalysis(context, accepted.Identity(), descriptor, accepted.capsule.acceptedAt)
	if err != nil || restored == nil {
		t.Fatal("context did not restore", err)
	}
	encoded, err := restored.Encode()
	if err != nil || !bytes.Equal(encoded, original) {
		t.Fatal("snapshot bytes or timestamps changed", err)
	}
	encoded[0] = '!'
	context.Snapshot[0] = '!'
	again, _ := snapshot.Encode()
	other, _ := restored.Encode()
	if !bytes.Equal(again, original) || !bytes.Equal(other, original) {
		t.Fatal("frozen source snapshot aliases mutable bytes")
	}
	absent, err := makeArtifactAnalysis(nil, accepted.Identity(), descriptor, accepted.capsule.acceptedAt)
	if err != nil || absent.State != "absent" || absent.PolicySHA256 != "" || len(absent.Snapshot) != 0 {
		t.Fatal("absence is not explicit", err)
	}
	if decoded, err := decodeArtifactAnalysis(absent, accepted.Identity(), descriptor, accepted.capsule.acceptedAt); err != nil || decoded != nil {
		t.Fatal("absence invented context", err)
	}
	zero := analysis.SourceSnapshot{}
	if _, err := makeArtifactAnalysis(&zero, accepted.Identity(), descriptor, accepted.capsule.acceptedAt); err == nil {
		t.Fatal("provided invalid context silently dropped")
	}
}

func TestArtifactContextHelperChecksTrustedPolicyIdentityAndTimes(t *testing.T) {
	snapshot := artifactContextFixture(t, analysis.DefaultLimits())
	b, d, r := artifactInputsFixture()
	accepted, err := Accept(b, d, r)
	if err != nil {
		t.Fatal(err)
	}
	descriptor := artifactContextDescriptor(t, accepted, snapshot)
	for _, mutate := range []func(*Identity){func(i *Identity) { i.RepoID++ }, func(i *Identity) { i.Owner = "other" }, func(i *Identity) { i.Name = "other" }, func(i *Identity) { i.Commit = strings.Repeat("c", 40) }} {
		identity := accepted.Identity()
		mutate(&identity)
		expected := descriptor
		expected.Identity = identity
		if _, err := makeArtifactAnalysis(&snapshot, identity, expected, accepted.capsule.acceptedAt); err == nil {
			t.Fatal("source identity mismatch accepted")
		}
	}
	wrong := descriptor
	wrong.AnalysisSHA256 = strings.Repeat("c", 64)
	if _, err := makeArtifactAnalysis(&snapshot, accepted.Identity(), wrong, accepted.capsule.acceptedAt); err == nil {
		t.Fatal("stored policy bypassed trusted descriptor")
	}
	sourceInput, _ := snapshot.PreviewInput()
	if _, err := makeArtifactAnalysis(&snapshot, accepted.Identity(), descriptor, sourceInput.MetadataObservedAt.Add(-time.Nanosecond)); err == nil {
		t.Fatal("future source observation accepted")
	}
	good, err := makeArtifactAnalysis(&snapshot, accepted.Identity(), descriptor, accepted.capsule.acceptedAt)
	if err != nil {
		t.Fatal(err)
	}
	for name, analysis := range map[string]artifactAnalysis{
		"absent policy":    {State: "absent", PolicySHA256: good.PolicySHA256},
		"absent snapshot":  {State: "absent", Snapshot: good.Snapshot},
		"missing policy":   {State: "snapshot", Snapshot: good.Snapshot},
		"missing snapshot": {State: "snapshot", PolicySHA256: good.PolicySHA256},
		"unknown state":    {State: "other"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeArtifactAnalysis(analysis, accepted.Identity(), descriptor, accepted.capsule.acceptedAt); err == nil {
				t.Fatal("invalid analysis state accepted")
			}
		})
	}
}

func TestArtifactSelectedContextIsNeverDropped(t *testing.T) {
	snapshot := artifactContextFixture(t, analysis.DefaultLimits())
	b, d, r := artifactInputsFixture()
	accepted, err := Accept(b, d, r)
	if err != nil {
		t.Fatal(err)
	}
	options := artifactOptionsFixture(accepted)
	options.Descriptor = artifactContextDescriptor(t, accepted, snapshot)
	options.SourceSnapshot = &snapshot
	encoded, _, err := encodeAcceptedArtifact(accepted, options)
	if err != nil {
		t.Fatal(err)
	}
	var envelope artifactEnvelope
	if err = json.Unmarshal(encoded, &envelope); err != nil {
		t.Fatal(err)
	}
	original, _ := snapshot.Encode()
	if envelope.Payload.Analysis.State != "snapshot" || !bytes.Equal(envelope.Payload.Analysis.Snapshot, original) {
		t.Fatal("encoding silently dropped selected frozen context")
	}
	if envelope.Version != 3 || options.Descriptor.ArtifactSchema != 3 {
		t.Fatal("context shape reused an older artifact schema")
	}
	zero := analysis.SourceSnapshot{}
	options.SourceSnapshot = &zero
	if _, _, err = encodeAcceptedArtifact(accepted, options); err == nil {
		t.Fatal("invalid selected context fell back to absence")
	}
}

func TestArtifactContextRoundTripAndStoreReopen(t *testing.T) {
	snapshot := artifactContextFixture(t, analysis.DefaultLimits())
	b, d, r := artifactInputsFixture()
	accepted, err := Accept(b, d, r)
	if err != nil {
		t.Fatal(err)
	}
	options := artifactOptionsFixture(accepted)
	options.Descriptor = artifactContextDescriptor(t, accepted, snapshot)
	options.SourceSnapshot = &snapshot
	s, dir := artifactStoreFixture(t)
	key, err := contentIdentityKey(options.Descriptor)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := s.Reserve(artifactReservationRequest{ExecutionID: options.Publication.ExecutionID, Generation: options.Publication.Generation, ContentKey: key, MaximumBytes: maxArtifactEncodedBytes, Deadline: options.Publication.Deadline})
	if err != nil {
		t.Fatal(err)
	}
	options.Publication.ArtifactID = lease.artifactID
	encoded, ref, err := encodeAcceptedArtifact(accepted, options)
	if err != nil {
		t.Fatal(err)
	}
	original, _ := snapshot.Encode()
	narrative, _ := json.Marshal(accepted.capsule.inputs)
	check := func(restored restoredArtifact, err error) {
		t.Helper()
		if err != nil || restored.SourceSnapshot == nil {
			t.Fatalf("missing restored context: %v", err)
		}
		actual, err := restored.SourceSnapshot.Encode()
		if err != nil || !bytes.Equal(actual, original) {
			t.Fatal("source bytes/observation times changed", err)
		}
		inputs, _ := json.Marshal(restored.Accepted.capsule.inputs)
		if restored.Accepted.ID() != accepted.ID() || !bytes.Equal(inputs, narrative) || !reflect.DeepEqual(restored.Accepted.Sections(), accepted.Sections()) {
			t.Fatal("separate context changed accepted narrative")
		}
		// Returned decoded data and the optional pointer belong to this read only.
		input, _ := restored.SourceSnapshot.PreviewInput()
		input.Repo.Description = "caller mutation"
		actual[0] = '!'
		*restored.SourceSnapshot = analysis.SourceSnapshot{}
	}
	restored, err := restoreAcceptedArtifact(encoded, ref, options.Descriptor, accepted.capsule.acceptedAt)
	if err != nil {
		t.Fatal(err)
	}
	againOptions := options
	againOptions.SourceSnapshot = restored.SourceSnapshot
	again, againRef, err := encodeAcceptedArtifact(restored.Accepted, againOptions)
	if err != nil || !bytes.Equal(again, encoded) || againRef != ref {
		t.Fatal("historical round trip changed bytes", err)
	}
	check(restored, nil)
	if err = s.Put(lease, encoded, ref, options.Descriptor); err != nil {
		t.Fatal(err)
	}
	check(s.Read(ref, options.Descriptor))
	check(s.Read(ref, options.Descriptor))
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := openArtifactStore(dir, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	check(reopened.Read(ref, options.Descriptor))
}

// Recompute the nested checksum without changing JSON field order. This proves
// rejection is semantic, rather than merely the old checksum or map ordering.
func rewriteArtifactSourcePayload(t *testing.T, raw []byte, change func([]byte) []byte) json.RawMessage {
	t.Helper()
	var envelope struct {
		Payload json.RawMessage `json:"payload"`
		SHA256  string          `json:"sha256"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatal(err)
	}
	envelope.Payload = change(envelope.Payload)
	envelope.SHA256 = sha256Digest(envelope.Payload)
	encoded, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func TestArtifactContextRejectsTamperingWithRecomputedChecksums(t *testing.T) {
	snapshot := artifactContextFixture(t, analysis.DefaultLimits())
	b, d, r := artifactInputsFixture()
	accepted, err := Accept(b, d, r)
	if err != nil {
		t.Fatal(err)
	}
	options := artifactOptionsFixture(accepted)
	options.Descriptor = artifactContextDescriptor(t, accepted, snapshot)
	options.SourceSnapshot = &snapshot
	encoded, ref, err := encodeAcceptedArtifact(accepted, options)
	if err != nil {
		t.Fatal(err)
	}
	original, _ := snapshot.Encode()
	replaceSource := func(old, new string) func(*artifactEnvelope) {
		return func(e *artifactEnvelope) {
			e.Payload.Analysis.Snapshot = rewriteArtifactSourcePayload(t, original, func(raw []byte) []byte {
				if !bytes.Contains(raw, []byte(old)) {
					t.Fatalf("missing fixture token %s", old)
				}
				return bytes.Replace(raw, []byte(old), []byte(new), 1)
			})
		}
	}
	future, _ := json.Marshal(accepted.capsule.acceptedAt.Add(time.Hour))
	cases := map[string]func(*artifactEnvelope){
		"old schema": func(e *artifactEnvelope) { e.Version = 2 },
		"absent policy": func(e *artifactEnvelope) {
			e.Payload.Analysis = artifactAnalysis{State: "absent", PolicySHA256: snapshot.PolicySHA256()}
		},
		"absent snapshot":      func(e *artifactEnvelope) { e.Payload.Analysis = artifactAnalysis{State: "absent", Snapshot: original} },
		"missing policy":       func(e *artifactEnvelope) { e.Payload.Analysis.PolicySHA256 = "" },
		"missing snapshot":     func(e *artifactEnvelope) { e.Payload.Analysis.Snapshot = nil },
		"null snapshot":        func(e *artifactEnvelope) { e.Payload.Analysis.Snapshot = json.RawMessage("null") },
		"wrong policy":         func(e *artifactEnvelope) { e.Payload.Analysis.PolicySHA256 = strings.Repeat("c", 64) },
		"wrong id":             replaceSource(`"ID":12`, `"ID":13`),
		"wrong owner":          replaceSource(`"Owner":"owner"`, `"Owner":"other"`),
		"wrong name":           replaceSource(`"Name":"project"`, `"Name":"other"`),
		"wrong commit":         replaceSource(`"commit":"`+strings.Repeat("a", 40)+`"`, `"commit":"`+strings.Repeat("c", 40)+`"`),
		"unknown nested field": replaceSource(`"version":1`, `"version":1,"unknown":true`),
		"nested checksum": func(e *artifactEnvelope) {
			e.Payload.Analysis.Snapshot = bytes.Replace(original, []byte("Original acquired metadata"), []byte("Replaced acquired metadata"), 1)
		},
		"future capture": func(e *artifactEnvelope) {
			e.Payload.Analysis.Snapshot = rewriteArtifactSourcePayload(t, original, func(raw []byte) []byte {
				var values map[string]json.RawMessage
				if err := json.Unmarshal(raw, &values); err != nil {
					t.Fatal(err)
				}
				return bytes.Replace(raw, append([]byte(`"captured_at":`), values["captured_at"]...), append([]byte(`"captured_at":`), future...), 1)
			})
		},
		"future metadata and capture": func(e *artifactEnvelope) {
			e.Payload.Analysis.Snapshot = rewriteArtifactSourcePayload(t, original, func(raw []byte) []byte {
				var values map[string]json.RawMessage
				if err := json.Unmarshal(raw, &values); err != nil {
					t.Fatal(err)
				}
				for _, field := range []string{"captured_at", "metadata_observed_at"} {
					raw = bytes.Replace(raw, append([]byte(`"`+field+`":`), values[field]...), append([]byte(`"`+field+`":`), future...), 1)
				}
				return raw
			})
		},
		"nested byte cap": func(e *artifactEnvelope) {
			e.Payload.Analysis.Snapshot = rewriteArtifactSourcePayload(t, original, func(raw []byte) []byte {
				return bytes.Replace(raw, []byte("Original acquired metadata"), []byte(strings.Repeat("x", 512<<10)), 1)
			})
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			var envelope artifactEnvelope
			if err := json.Unmarshal(encoded, &envelope); err != nil {
				t.Fatal(err)
			}
			mutate(&envelope)
			payload, err := json.Marshal(envelope.Payload)
			if err != nil {
				t.Fatal(err)
			}
			envelope.SHA256 = sha256Digest(payload)
			forged, err := json.Marshal(envelope)
			if err != nil {
				t.Fatal(err)
			}
			expected := ref
			expected.PayloadSHA256 = envelope.SHA256
			if _, err := restoreAcceptedArtifact(forged, expected, options.Descriptor, accepted.capsule.acceptedAt); err == nil {
				t.Fatal("tampered context restored")
			}
		})
	}
	// Absence retains the trusted configured source policy even on a cache miss.
	options.SourceSnapshot = nil
	absent, absentRef, err := encodeAcceptedArtifact(accepted, options)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := restoreAcceptedArtifact(absent, absentRef, options.Descriptor, accepted.capsule.acceptedAt)
	if err != nil || restored.SourceSnapshot != nil {
		t.Fatal("absence invented context", err)
	}
	changed := options.Descriptor
	changed.AnalysisSHA256 = strings.Repeat("c", 64)
	for _, fixture := range []struct {
		data []byte
		ref  artifactReference
	}{{encoded, ref}, {absent, absentRef}} {
		if _, err := restoreAcceptedArtifact(fixture.data, fixture.ref, changed, accepted.capsule.acceptedAt); err == nil {
			t.Fatal("changed configured source policy reused artifact")
		}
	}
}
