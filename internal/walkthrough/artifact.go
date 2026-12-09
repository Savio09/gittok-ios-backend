package walkthrough

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"time"
	"unicode/utf8"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
)

const (
	artifactSchemaVersion   = 3
	maxArtifactEncodedBytes = 8 << 20
	maxArtifactTTL          = 24 * time.Hour
)

var errArtifact = errors.New("walkthrough: invalid or incompatible artifact")

// artifactPublication binds bytes to the existing publicationPermit tuple.
// It is not a permit: only the control store and fresh visibility gate can
// authorize a ready transaction. The digest lives outside the hashed payload.
type artifactPublication struct {
	ArtifactID           string    `json:"artifact_id"`
	ExecutionID          string    `json:"execution_id"`
	Generation           uint64    `json:"generation"`
	Deadline             time.Time `json:"deadline"`
	VisibilityGeneration uint64    `json:"visibility_generation"`
}

type artifactReference struct {
	Publication   artifactPublication
	ContentKey    string
	PayloadSHA256 string
}

type artifactOptions struct {
	Publication artifactPublication
	Descriptor  contentIdentityDescriptor
	ExpiresAt   time.Time
	Reusable    bool
	// Later dispatch must freeze optional context before paid work. A selected
	// invalid snapshot is an error, never an implicit fallback to absence.
	SourceSnapshot *analysis.SourceSnapshot
}

type artifactAnalysis struct {
	State        string          `json:"state"`
	PolicySHA256 string          `json:"policy_sha256,omitempty"`
	Snapshot     json.RawMessage `json:"snapshot,omitempty"`
}
type artifactAcquisition struct {
	State  string            `json:"state"`
	Source *sourceProvenance `json:"source,omitempty"`
}

type artifactPayload struct {
	Publication  artifactPublication       `json:"publication"`
	Descriptor   contentIdentityDescriptor `json:"descriptor"`
	ContentKey   string                    `json:"content_key"`
	AcceptedAt   time.Time                 `json:"accepted_at"`
	ExpiresAt    time.Time                 `json:"expires_at"`
	Reusable     bool                      `json:"reusable"`
	StoryID      string                    `json:"story_id"`
	Inputs       artifactInputs            `json:"inputs"`
	Acquisition  artifactAcquisition       `json:"acquisition"`
	SourceSHA256 string                    `json:"source_sha256"`
	Analysis     artifactAnalysis          `json:"analysis"`
	EvidenceMode string                    `json:"evidence_mode"`
}

type artifactEnvelope struct {
	Version int             `json:"version"`
	Payload artifactPayload `json:"payload"`
	SHA256  string          `json:"sha256"`
}

// encodeAcceptedArtifact prepares bounded bytes, without writing or publishing.
// J2b must reserve their worst-case encoded size BEFORE paid dispatch, including
// future source/draft growth. The post-acceptance cap here is defense in depth,
// not an admission policy or a promise that all current source limits fit.
func encodeAcceptedArtifact(a Accepted, options artifactOptions) ([]byte, artifactReference, error) {
	if a.id == "" || a.capsule == nil {
		return nil, artifactReference{}, errArtifact
	}
	key, err := contentIdentityKey(options.Descriptor)
	if err != nil {
		return nil, artifactReference{}, errArtifact
	}
	inputs := copyAcceptanceInputs(a.capsule.inputs.Bundle, a.capsule.inputs.Draft, a.capsule.inputs.Review)
	rechecked, err := Accept(inputs.Bundle, inputs.Draft, inputs.Review)
	if err != nil || rechecked.ID() != a.ID() {
		return nil, artifactReference{}, errArtifact
	}
	compact, err := compactArtifactInputs(inputs)
	if err != nil {
		return nil, artifactReference{}, err
	}
	acquisition := artifactAcquisition{State: "absent"}
	if inputs.Bundle.provenance != nil {
		acquisition = artifactAcquisition{State: "observed", Source: inputs.Bundle.provenance}
	}
	analysisContext, err := makeArtifactAnalysis(options.SourceSnapshot, a.Identity(), options.Descriptor, a.capsule.acceptedAt)
	if err != nil {
		return nil, artifactReference{}, err
	}
	payload := artifactPayload{Publication: options.Publication, Descriptor: options.Descriptor, ContentKey: key, AcceptedAt: a.capsule.acceptedAt, ExpiresAt: options.ExpiresAt, Reusable: options.Reusable, StoryID: a.id, Inputs: compact, Acquisition: acquisition, Analysis: analysisContext, EvidenceMode: "not_executed"}
	payload.SourceSHA256 = artifactSourceDigest(payload)
	if _, err := validateArtifactPayload(payload, options.Descriptor, a.capsule.acceptedAt); err != nil {
		return nil, artifactReference{}, err
	}
	raw, err := json.Marshal(payload)
	if err != nil || len(raw) > maxArtifactEncodedBytes {
		return nil, artifactReference{}, errArtifact
	}
	digest := sha256Digest(raw)
	encoded, err := json.Marshal(artifactEnvelope{Version: artifactSchemaVersion, Payload: payload, SHA256: digest})
	// Individually bounded narrative and source context must also fit the
	// combined decoder structure limits; byte size alone is insufficient.
	if err != nil || !boundedArtifactJSON(encoded) {
		return nil, artifactReference{}, errArtifact
	}
	return encoded, artifactReference{Publication: payload.Publication, ContentKey: key, PayloadSHA256: digest}, nil
}

// restoreAcceptedArtifact must receive a reference selected by an already
// committed ready attachment, never one discovered by scanning artifact files.
// It restores mechanical acceptance and optional source observations only.
// Caller ownership, current visibility,
// accounting and control-state eligibility remain separate mandatory gates.
// SHA256 detects corruption; it does not authenticate a compromised host.
func restoreAcceptedArtifact(encoded []byte, expected artifactReference, descriptor contentIdentityDescriptor, now time.Time) (restoredArtifact, error) {
	return validateEncodedArtifact(encoded, expected, descriptor, now)
}

// validateEncodedArtifact checks bytes only. Store Put supplies the prepared
// publication reference; restore supplies a committed ready reference. Neither
// path can grant control-state, caller, accounting or visibility authority.
func validateEncodedArtifact(encoded []byte, expected artifactReference, descriptor contentIdentityDescriptor, now time.Time) (restoredArtifact, error) {
	if !boundedArtifactJSON(encoded) {
		return restoredArtifact{}, errArtifact
	}
	var envelope artifactEnvelope
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&envelope); err != nil {
		return restoredArtifact{}, errArtifact
	}
	canonical, err := json.Marshal(envelope)
	// Requiring our one canonical encoding rejects duplicate/omitted keys,
	// trailing data, case-insensitive field aliases and unknown-field ambiguity.
	if err != nil || !bytes.Equal(canonical, encoded) || envelope.Version != artifactSchemaVersion {
		return restoredArtifact{}, errArtifact
	}
	raw, err := json.Marshal(envelope.Payload)
	if err != nil || !validSHA256Digest(envelope.SHA256) || sha256Digest(raw) != envelope.SHA256 || envelope.SHA256 != expected.PayloadSHA256 || !sameArtifactPublication(envelope.Payload.Publication, expected.Publication) || envelope.Payload.ContentKey != expected.ContentKey {
		return restoredArtifact{}, errArtifact
	}
	return validateArtifactPayload(envelope.Payload, descriptor, now)
}

// JSON drops monotonic clock readings and does not preserve time.Location
// identity. Publication fencing compares the deadline instant, not Go's
// internal clock representation.
func sameArtifactPublication(a, b artifactPublication) bool {
	return a.ArtifactID == b.ArtifactID && a.ExecutionID == b.ExecutionID &&
		a.Generation == b.Generation && a.VisibilityGeneration == b.VisibilityGeneration &&
		a.Deadline.Equal(b.Deadline)
}

func artifactSourceDigest(payload artifactPayload) string {
	raw, err := json.Marshal(struct {
		Bundle      Bundle              `json:"bundle"`
		Acquisition artifactAcquisition `json:"acquisition"`
	}{payload.Inputs.Bundle, payload.Acquisition})
	if err != nil {
		return ""
	}
	return sha256Digest(raw)
}

func validateArtifactPayload(p artifactPayload, descriptor contentIdentityDescriptor, now time.Time) (restoredArtifact, error) {
	key, err := contentIdentityKey(p.Descriptor)
	if err != nil || p.Descriptor != descriptor || p.Descriptor.ArtifactSchema != artifactSchemaVersion || p.Descriptor.Identity != p.Inputs.Bundle.Identity || key != p.ContentKey {
		return restoredArtifact{}, errArtifact
	}
	binding := p.Publication
	if !validArtifactID(binding.ArtifactID) || !idPattern.MatchString(binding.ExecutionID) || binding.Generation == 0 || binding.VisibilityGeneration == 0 {
		return restoredArtifact{}, errArtifact
	}
	if p.AcceptedAt.IsZero() || p.Inputs.Bundle.CapturedAt.IsZero() || p.Inputs.Bundle.CapturedAt.After(p.AcceptedAt) || p.AcceptedAt.After(now) || !p.ExpiresAt.After(p.AcceptedAt) || p.ExpiresAt.Sub(p.AcceptedAt) > maxArtifactTTL || !now.Before(p.ExpiresAt) || !binding.Deadline.After(p.AcceptedAt) || binding.Deadline.After(p.ExpiresAt) {
		return restoredArtifact{}, errArtifact
	}
	sourceSnapshot, err := decodeArtifactAnalysis(p.Analysis, p.Inputs.Bundle.Identity, descriptor, p.AcceptedAt)
	if err != nil {
		return restoredArtifact{}, err
	}
	if p.EvidenceMode != "not_executed" || !validSHA256Digest(p.SourceSHA256) || p.SourceSHA256 != artifactSourceDigest(p) {
		return restoredArtifact{}, errArtifact
	}
	switch p.Acquisition.State {
	case "absent":
		if p.Acquisition.Source != nil || p.Reusable {
			return restoredArtifact{}, errArtifact
		}
	case "observed":
		if err := validateSourceProvenance(p.Acquisition.Source, p.Inputs.Bundle, p.AcceptedAt, p.Reusable); err != nil {
			return restoredArtifact{}, err
		}
	default:
		return restoredArtifact{}, errArtifact
	}
	// Restoration cannot construct Accepted directly from serialized prose or
	// a positive flag: rerun all deterministic citation, review and render gates.
	inputs, err := expandArtifactInputs(p.Inputs)
	if err != nil {
		return restoredArtifact{}, err
	}
	inputs.Bundle.provenance = p.Acquisition.Source
	accepted, err := Accept(inputs.Bundle, inputs.Draft, inputs.Review)
	if err != nil || accepted.ID() != p.StoryID {
		return restoredArtifact{}, errArtifact
	}
	accepted.capsule.acceptedAt = p.AcceptedAt
	return restoredArtifact{Accepted: accepted, SourceSnapshot: sourceSnapshot, reusable: p.Reusable, expiresAt: p.ExpiresAt}, nil
}

func validArtifactID(id string) bool {
	// Opaque IDs are supplied by the server's admission layer, never paths.
	if len(id) != 32 {
		return false
	}
	for _, c := range id {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// Before typed decoding, bound collection allocation and nesting within the
// serialized-byte cap. At most 10k listing entries (13 tokens each) fit the
// schema; other arrays/maps have tighter semantic checks after decoding.
func boundedArtifactJSON(data []byte) bool {
	if len(data) == 0 || len(data) > maxArtifactEncodedBytes || !utf8.Valid(data) {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var counts []int
	tokens := 0
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			return len(counts) == 0 && tokens > 0
		}
		if err != nil {
			return false
		}
		tokens++
		if tokens > 200000 {
			return false
		}
		if delimiter, ok := token.(json.Delim); ok && (delimiter == '}' || delimiter == ']') {
			if len(counts) == 0 {
				return false
			}
			counts = counts[:len(counts)-1]
			continue
		}
		if len(counts) > 0 {
			counts[len(counts)-1]++
			if counts[len(counts)-1] > 10000 {
				return false
			}
		}
		if delimiter, ok := token.(json.Delim); ok && (delimiter == '{' || delimiter == '[') {
			counts = append(counts, 0)
			if len(counts) > 24 {
				return false
			}
		}
	}
}
