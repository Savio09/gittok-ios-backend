package walkthrough

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
)

var errArtifactCapacity = errors.New("walkthrough: artifact storage incompatible")

// artifactCapacity is a pure upper bound, not storage ownership or authority to
// dispatch. Runtime integration must reserve it before the first paid request,
// retaining this exact listing, acquisition configuration and optional context.
type artifactCapacity struct {
	EncodedBytes uint64
	Tokens       uint64
	Collection   uint64
	Depth        uint64
}

// proveArtifactCapacity covers every future accepted artifact from this listed
// investigation. It consumes the acquisition-sealed snapshot and its private
// original limits, rather than trusting a caller's estimated remaining budget.
// Repeated calls do not renew acquisition quotas. Concurrent input mutation is
// unsupported, as for Accept. No provider, clock, storage or accounting is used.
func proveArtifactCapacity(listed Bundle, descriptor contentIdentityDescriptor, snapshot *analysis.SourceSnapshot) (artifactCapacity, error) {
	// The typed maxima below are reviewed against this exact storage schema.
	if artifactSchemaVersion != 3 || descriptor.ArtifactSchema != 3 || descriptor.Identity != listed.Identity {
		return artifactCapacity{}, errArtifactCapacity
	}
	if _, err := contentIdentityKey(descriptor); err != nil {
		return artifactCapacity{}, errArtifactCapacity
	}
	p := listed.provenance
	if p == nil || !p.Listed || validateSourceProvenance(p, listed, p.CapturedAt, false) != nil || len(listed.Paths) == 0 || len(listed.Paths) > 10000 {
		return artifactCapacity{}, errArtifactCapacity
	}
	// validateBundle requires at least one read; an unpaid listed investigation
	// can legitimately have none. Validate its already retained files when present.
	if len(listed.Files) > 0 {
		if _, err := validateBundle(listed); err != nil {
			return artifactCapacity{}, errArtifactCapacity
		}
	}
	paths := append([]string(nil), listed.Paths...)
	lengths := make(map[string]int, len(paths))
	for _, p := range paths {
		if !safeReadPath(p) {
			return artifactCapacity{}, errArtifactCapacity
		}
		if _, duplicate := lengths[p]; duplicate {
			return artifactCapacity{}, errArtifactCapacity
		}
		raw, err := json.Marshal(p)
		if err != nil {
			return artifactCapacity{}, errArtifactCapacity
		}
		lengths[p] = len(raw)
	}
	// Actual encoded paths include HTML escaping and UTF-8. The longest complete
	// path also bounds every possible component prefix chosen by readSource.
	sort.Slice(paths, func(i, j int) bool { return lengths[paths[i]] > lengths[paths[j]] })
	maximumFiles := min(p.Limits.MaxFiles, len(paths))
	fileAllowance, ok := capacityMultiply(uint64(maximumFiles), uint64(p.Limits.MaxFileBytes))
	if !ok {
		return artifactCapacity{}, errArtifactCapacity
	}
	contentBytes := min(uint64(p.Limits.MaxTotalBytes), fileAllowance)
	escapedBytes, ok := capacityMultiply(contentBytes, 6)
	if !ok {
		return artifactCapacity{}, errArtifactCapacity
	}
	// Maximal RFC3339Nano JSON width, including a numeric time-zone offset.
	// Acquisition currently emits UTC, but the proof need not rely on that.
	latest := time.Date(9999, 12, 31, 23, 59, 59, 999999999, time.FixedZone("", 23*3600+59*60))
	context, err := makeArtifactAnalysis(snapshot, listed.Identity, descriptor, latest)
	if err != nil {
		return artifactCapacity{}, errArtifactCapacity
	}
	skeleton := maximalArtifactEnvelope(listed, descriptor, context, paths, maximumFiles, latest)
	raw, err := json.Marshal(skeleton)
	if err != nil {
		return artifactCapacity{}, errArtifactCapacity
	}
	bound, err := measureArtifactCapacity(raw)
	if err != nil {
		return artifactCapacity{}, errArtifactCapacity
	}
	bound.EncodedBytes, ok = capacityAdd(bound.EncodedBytes, escapedBytes)
	if !ok {
		return artifactCapacity{}, errArtifactCapacity
	}
	if bound.EncodedBytes > maxArtifactEncodedBytes {
		return bound, fmt.Errorf("%w: encoded bytes", errArtifactCapacity)
	}
	if bound.Tokens > 200000 || bound.Collection > 10000 || bound.Depth > 24 {
		return bound, fmt.Errorf("%w: decoder structure", errArtifactCapacity)
	}
	return bound, nil
}

// maximalArtifactEnvelope is a size witness, not an accepted artifact. Its
// mutually exclusive maxima intentionally overestimate: all optional visuals,
// all text ceilings (even when prose budgets prevent their coexistence), all
// attempts plus all retained files, and false (five bytes) for variable bools.
// Empty Content strings supply their quotes/tokens; six bytes per future source
// byte are added separately, avoiding an allocation of the full escaped budget.
func maximalArtifactEnvelope(listed Bundle, descriptor contentIdentityDescriptor, context artifactAnalysis, paths []string, maximumFiles int, latest time.Time) artifactEnvelope {
	digest := strings.Repeat("f", 64)
	identifier := strings.Repeat("x", 128) // idPattern applies to every model/session ID.
	escaped := func(n int) string { return strings.Repeat("<", n) }
	p := copySourceProvenance(listed.provenance)
	p.BundleSHA256 = digest
	p.CapturedAt = latest
	p.Outcome = analysis.OutcomePartial
	p.Verified = false
	p.ConsumedBytes = p.Limits.MaxTotalBytes
	p.Attempts = append([]string(nil), paths[:maximumFiles]...)
	p.OriginalSizes = make(map[string]int, maximumFiles)
	b := Bundle{Identity: listed.Identity, Paths: append([]string(nil), listed.Paths...), CapturedAt: listed.CapturedAt}
	for _, name := range paths[:maximumFiles] {
		// A zero listing size does not bound a future contents response's original
		// size; cover the full nonnegative int width, not merely retained bytes.
		p.OriginalSizes[name] = math.MaxInt
		b.Files = append(b.Files, EvidenceFile{ID: identifier, Path: paths[0], Component: paths[0]})
	}
	for range 128 {
		b.Limitations = append(b.Limitations, escaped(maxStatementChars))
	}
	draft := artifactDraft{}
	review := Review{Reason: escaped(1600)}
	for range maxStatements {
		statement := artifactStatement{
			ID: identifier, Kind: "mechanism", Text: escaped(maxStatementChars), Limit: escaped(maxStatementChars),
			Visual: &apimodel.StoryVisual{
				Kind: "comparison", Title: escaped(56), Cue: escaped(40), Focus: math.MaxInt,
				Lines: []string{escaped(80), escaped(80), escaped(80), escaped(80)},
			},
		}
		for range maxSources {
			statement.Sources = append(statement.Sources, artifactCitation{FileID: identifier, StartLine: math.MaxInt, EndLine: math.MaxInt, ByteOffset: math.MaxInt64, ByteLength: math.MaxInt64})
		}
		draft.Statements = append(draft.Statements, statement)
		review.Decisions = append(review.Decisions, Decision{StatementID: identifier, Reason: escaped(1600)})
	}
	for range maxScenes {
		scene := Scene{ID: identifier, Role: "workflow"}
		for range maxStatements {
			scene.StatementIDs = append(scene.StatementIDs, identifier)
		}
		draft.Scenes = append(draft.Scenes, scene)
	}
	return artifactEnvelope{Version: artifactSchemaVersion, SHA256: digest, Payload: artifactPayload{
		Publication: artifactPublication{ArtifactID: strings.Repeat("f", 32), ExecutionID: identifier, Generation: math.MaxUint64, Deadline: latest, VisibilityGeneration: math.MaxUint64},
		Descriptor:  descriptor, ContentKey: digest, AcceptedAt: latest, ExpiresAt: latest, StoryID: identifier,
		Inputs: artifactInputs{Bundle: b, Draft: draft, Review: review}, Acquisition: artifactAcquisition{State: "observed", Source: p}, SourceSHA256: digest, Analysis: context, EvidenceMode: "not_executed",
	}}
}

// measureArtifactCapacity mirrors boundedArtifactJSON's token accounting:
// object keys count as tokens, opening a child counts once in its parent, and
// closing delimiters count globally but not in the parent's immediate count.
// It reports the maxima without stopping at the limits so a refusal is explicit.
func measureArtifactCapacity(raw []byte) (artifactCapacity, error) {
	bound := artifactCapacity{EncodedBytes: uint64(len(raw))}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var counts []uint64
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			if len(counts) != 0 || bound.Tokens == 0 {
				return artifactCapacity{}, errArtifactCapacity
			}
			return bound, nil
		}
		if err != nil {
			return artifactCapacity{}, errArtifactCapacity
		}
		var ok bool
		bound.Tokens, ok = capacityAdd(bound.Tokens, 1)
		if !ok {
			return artifactCapacity{}, errArtifactCapacity
		}
		if delimiter, ok := token.(json.Delim); ok && (delimiter == '}' || delimiter == ']') {
			if len(counts) == 0 {
				return artifactCapacity{}, errArtifactCapacity
			}
			counts = counts[:len(counts)-1]
			continue
		}
		if len(counts) > 0 {
			index := len(counts) - 1
			counts[index], ok = capacityAdd(counts[index], 1)
			if !ok {
				return artifactCapacity{}, errArtifactCapacity
			}
			bound.Collection = max(bound.Collection, counts[index])
		}
		if delimiter, ok := token.(json.Delim); ok && (delimiter == '{' || delimiter == '[') {
			counts = append(counts, 0)
			bound.Depth = max(bound.Depth, uint64(len(counts)))
		}
	}
}

func capacityAdd(a, b uint64) (uint64, bool) {
	if a > math.MaxUint64-b {
		return 0, false
	}
	return a + b, true
}
func capacityMultiply(a, b uint64) (uint64, bool) {
	if b != 0 && a > math.MaxUint64/b {
		return 0, false
	}
	return a * b, true
}
