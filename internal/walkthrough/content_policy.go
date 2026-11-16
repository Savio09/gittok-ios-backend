package walkthrough

import (
	"encoding/json"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/crawler"
	"github.com/Savio09/gittok-ios-backend/internal/preview"
)

// Version these implementation policies when changing behavior not represented
// by typed settings, prompts or schemas below. Reuse is conservative: changing
// any component invalidates the whole content key, never an accounting barrier.
const (
	acquisitionPolicyVersion  = 1 // selection, UTF-8 clipping, secret filtering, component scope
	analysisPolicyVersion     = 2 // inspection/witness schema; builder version is also included
	generationPolicyVersion   = 4 // fitting, tools, grounding, revision, validation and pricing algorithm
	presentationPolicyVersion = 5 // acceptance rendering, citations, visuals and complete receipt metadata bounds
)

// contentDescriptor is a pure compatibility builder, not cache or dispatch
// authority. e must be a configured Engine. operatorRevision is mandatory:
// operators must change it when a mutable model alias's behavior changes. An
// alias is never represented as an immutable model snapshot by this function.
// sourcePolicySHA256 must come from the configured source-analysis service
// policy, including on cache misses; narrative limits cannot substitute for it.
// Runtime admission must bind this descriptor BEFORE acquiring a reusable key.
func (e *Engine) contentDescriptor(identity Identity, limits analysis.Limits, sourcePolicySHA256, operatorRevision string) (contentIdentityDescriptor, error) {
	if e == nil || e.ledger == nil || e.client == nil || e.origin == "" || !idPattern.MatchString(operatorRevision) || limits.Validate() != nil {
		return contentIdentityDescriptor{}, errJobIdentity
	}
	analyzer, err := analysisPolicyDigest(sourcePolicySHA256)
	if err != nil {
		return contentIdentityDescriptor{}, err
	}
	settings := e.cfg
	settings.APIKey = "" // Credential rotation cannot change public content identity.
	acquisition := struct {
		Version   int
		Limits    analysis.Limits
		Selection crawler.SelectionBudget
	}{acquisitionPolicyVersion, limits, crawler.DefaultSelectionBudget()}
	generation := struct {
		Version                                                       int
		OperatorRevision                                              string
		Provider                                                      string
		Origin                                                        string
		ServiceTier                                                   string
		Settings                                                      EngineConfig
		Writer                                                        string
		Reviewer                                                      string
		WriterBudget, WriterReserve, WriterFinal                      string
		Revision                                                      string
		Tools                                                         []responseTool
		Submission                                                    responseTool
		ReviewSchema                                                  any
		ExplorationTokens, WriterTokens, ToolBytes, ContinuationBytes int
		NextWriterGrowth, FinalReviewBytes, MinimumFinalReviewBytes   int
	}{
		generationPolicyVersion, operatorRevision, "openai-responses-v1", e.origin, "default", settings,
		writerInstructions, reviewerInstructions, writerBudgetInstructions, writerReserveInstructions, writerFinalInstructions, revisionInstructions,
		writerTools(), storySubmissionTool(), reviewSchema(),
		explorationOutputTokens, finalWriterOutputTokens, maxToolResultBytes, maxContinuationBytes,
		maxNextWriterGrowthBytes, finalReviewBodyCap, minimumFinalReviewBodyBytes,
	}
	presentation := struct {
		Version, ArtifactSchema, Scenes, Statements, StatementChars                int
		QuoteChars, SpanLines, ProseChars, Sources, EvidenceBytes, SourcePathBytes int
		PublicResponseBytes, RenderedSectionsBytes, PublicRemainderBytes           int
	}{presentationPolicyVersion, artifactSchemaVersion, maxScenes, maxStatements, maxStatementChars,
		maxQuoteChars, maxSpanLines, maxProseChars, maxSources, maxEvidenceBytes, maxSourcePathBytes,
		maxPublicResponseBytes, maxRenderedSectionsBytes, maxPublicRemainderBytes}
	// Only these four typed policy records enter the canonical descriptor. Maps
	// occur solely inside the actual provider schemas and encoding/json sorts
	// their string keys. No clock, profile, ledger state or credential is included.
	var digests [3]string
	for index, value := range []any{acquisition, generation, presentation} {
		data, err := json.Marshal(value)
		if err != nil {
			return contentIdentityDescriptor{}, errJobIdentity
		}
		digests[index] = sha256Digest(data)
	}
	descriptor := contentIdentityDescriptor{
		Version: 1, Identity: identity, ArtifactSchema: artifactSchemaVersion,
		AcquisitionSHA256: digests[0], AnalysisSHA256: analyzer,
		GenerationSHA256: digests[1], PresentationSHA256: digests[2],
	}
	if _, err := contentIdentityKey(descriptor); err != nil {
		return contentIdentityDescriptor{}, err
	}
	return descriptor, nil
}

// analysisPolicyDigest is shared by the configured compatibility builder and
// snapshot-state artifact validation. An absent artifact has no stored policy
// preimage and instead requires exact comparison with its trusted descriptor.
func analysisPolicyDigest(sourcePolicySHA256 string) (string, error) {
	if !validSHA256Digest(sourcePolicySHA256) {
		return "", errJobIdentity
	}
	raw, err := json.Marshal(struct {
		Version            int
		BuilderVersion     int
		SourcePolicySHA256 string
	}{analysisPolicyVersion, preview.BuilderVersion, sourcePolicySHA256})
	if err != nil {
		return "", errJobIdentity
	}
	return sha256Digest(raw), nil
}
