package apimodel

import "time"

// RepoKind is the normalized shape of a repository, so the app can badge it and
// choose a layout. The GitHub API and the designs use looser labels ("Web app",
// "Backend service"); the backend maps them onto this small set.
type RepoKind string

const (
	KindFrontend RepoKind = "frontend"
	KindBackend  RepoKind = "backend"
	KindLibrary  RepoKind = "library"
	KindCLI      RepoKind = "cli"
	KindMobile   RepoKind = "mobile"
	KindOther    RepoKind = "other"
)

// Valid reports whether k is a known repo kind.
func (k RepoKind) Valid() bool {
	switch k {
	case KindFrontend, KindBackend, KindLibrary, KindCLI, KindMobile, KindOther:
		return true
	default:
		return false
	}
}

// EvidenceMode marks whether an artifact reflects the repo actually running or
// was only inferred from its source. It is the schema's firmest promise: the
// app can always tell a watched demo from a diagram drawn out of the code.
type EvidenceMode string

const (
	// ObservedRunning: captured from the software actually executing.
	ObservedRunning EvidenceMode = "observed_running"
	// NotExecuted: built from source and docs; never run.
	NotExecuted EvidenceMode = "not_executed"
)

// Valid reports whether m is a known evidence mode. Empty is valid: the
// artifact makes no runtime claim at all.
func (m EvidenceMode) Valid() bool {
	switch m {
	case "", ObservedRunning, NotExecuted:
		return true
	default:
		return false
	}
}

// Media is a preview artifact — a narrated video, a muted clip, a demo. Kind is
// a free label the app maps to a player; EvidenceMode is the runtime guarantee.
type Media struct {
	Kind         string       `json:"kind"`
	EvidenceMode EvidenceMode `json:"evidence_mode,omitempty"`
	Caption      string       `json:"caption,omitempty"`
	URL          string       `json:"url,omitempty"`
}

// SignalReason explains why a repo surfaced for this reader, tying a repo
// attribute back to their profile. It drives the "Why you're seeing this" chips.
type SignalReason string

const (
	ReasonYouKnow        SignalReason = "you_know"
	ReasonYouWantToLearn SignalReason = "you_want_to_learn"
	ReasonDomainMatch    SignalReason = "domain_match"
	ReasonPopular        SignalReason = "popular"
)

// Valid reports whether r is a known signal reason.
func (r SignalReason) Valid() bool {
	switch r {
	case ReasonYouKnow, ReasonYouWantToLearn, ReasonDomainMatch, ReasonPopular:
		return true
	default:
		return false
	}
}

// Signal is one "Why you're seeing this" chip: a repo attribute (Value) and the
// profile reason it matched.
type Signal struct {
	Value  string       `json:"value"`
	Reason SignalReason `json:"reason"`
}

// Metric is a single repo health/activity fact shown in the stat grid, e.g.
// good first issues, days since last commit, contributing guide present. It is
// evidence-backed like a claim: Value may be "Unclear" with Confidence
// uncertain when the backend could not determine it.
type Metric struct {
	Key            string         `json:"key"`
	Label          string         `json:"label"`
	Value          string         `json:"value"`
	Source         *Source        `json:"source,omitempty"`
	Confidence     Confidence     `json:"confidence,omitempty"`
	EvidenceStatus EvidenceStatus `json:"evidence_status,omitempty"`
}

// FitDimension is one axis of the fit scorecard: a named dimension scored on a
// coarse 1-3 scale with a short word. The scale is intentionally blunt — the
// signal is an estimate from repo files, not a measurement.
type FitDimension struct {
	Name  string `json:"name"`
	Level int    `json:"level"` // 1-3
	Word  string `json:"word"`
}

// Fit is how a repo lines up with the reader. Summary is the one-line human
// version; Dimensions is the optional structured scorecard. Both are carried so
// each layout can use whichever it renders.
type Fit struct {
	Summary    string         `json:"summary,omitempty"`
	Dimensions []FitDimension `json:"dimensions,omitempty"`
}

// SectionKind tags a walkthrough section so the app can switch on it. The list
// of sections is variable-length (three in one design, five in another); the
// backend emits the chunks and the app lays them out.
type SectionKind string

const (
	SectionIdea     SectionKind = "idea"     // what it does
	SectionHow      SectionKind = "how"      // how it works
	SectionStack    SectionKind = "stack"    // architecture / components
	SectionActivity SectionKind = "activity" // maintenance / health
	SectionSetup    SectionKind = "setup"    // getting started
	SectionHandoff  SectionKind = "handoff"  // source-based next investigation
	SectionDecision SectionKind = "decision" // your call / fit
)

// Valid reports whether k is a known section kind.
func (k SectionKind) Valid() bool {
	switch k {
	case SectionIdea, SectionHow, SectionStack, SectionActivity, SectionSetup, SectionHandoff, SectionDecision:
		return true
	default:
		return false
	}
}

// Section is one chunk of the walkthrough. Body holds prose; Claims holds the
// evidence shown in the section. EvidenceMode lets a whole section (e.g. an
// architecture diagram inferred from code) carry the runtime guarantee, not
// just Media.
type Section struct {
	// ID identifies a validated scene; legacy source reports may omit it.
	ID string `json:"id,omitempty"`
	// Media is an optional artifact for this ordered content item. Its execution
	// provenance is independent of source claims and other captures.
	Media        *Media       `json:"media,omitempty"`
	Kind         SectionKind  `json:"kind"`
	Title        string       `json:"title"`
	Body         string       `json:"body,omitempty"`
	Claims       []Claim      `json:"claims,omitempty"`
	Storyboard   *Storyboard  `json:"storyboard,omitempty"`
	EvidenceMode EvidenceMode `json:"evidence_mode,omitempty"`
}

// SourceContextScope describes the evidence selection behind deterministic
// context. Completing a bounded read never means the whole repository was read.
type SourceContextScope string

const (
	SourceScopeSelected SourceContextScope = "selected_source"
	SourceScopeStory    SourceContextScope = "story_sources"
	SourceScopeMetadata SourceContextScope = "metadata_only"
)

// SourceContext keeps source-derived facts separate from accepted narrative
// scenes. Absent observation times remain absent rather than being refreshed.
type SourceContext struct {
	Scope              SourceContextScope `json:"scope"`
	Commit             string             `json:"commit,omitempty"`
	CapturedAt         *time.Time         `json:"captured_at,omitempty"`
	MetadataObservedAt *time.Time         `json:"metadata_observed_at,omitempty"`
	Sections           []Section          `json:"sections"`
}

// RepoPreview is everything the app needs to show one repository. The top-level
// fields render the card face (identity, one-liner, media, fit, metrics,
// signals); Sections carry the deeper walkthrough. No field says where anything
// is drawn.
type RepoPreview struct {
	RepositoryNotes []RepositoryNote `json:"repository_notes,omitempty"`
	ReaderPending   bool             `json:"reader_pending,omitempty"`
	SetupGuide      []SetupStep      `json:"setup_guide,omitempty"`
	Recording       *Recording       `json:"recording,omitempty"`
	IndexRevision   string           `json:"index_revision,omitempty"`
	SourceTrace     *SourceTrace     `json:"source_trace,omitempty"`
	SourceContext   *SourceContext   `json:"source_context,omitempty"`
	// Presentation marks an accepted story separately from a source report.
	Presentation string   `json:"presentation,omitempty"`
	ID           string   `json:"id"`
	GitHubID     int64    `json:"github_id,omitempty"`
	Owner        string   `json:"owner"`
	Name         string   `json:"name"`
	Slug         string   `json:"slug"` // "owner/name"
	Kind         RepoKind `json:"kind"`
	// KindEvidenceStatus marks a classification as inferred or undecided.
	KindEvidenceStatus EvidenceStatus `json:"kind_evidence_status,omitempty"`
	// EvidenceMode is the execution guarantee for the preview as a whole.
	EvidenceMode EvidenceMode `json:"evidence_mode,omitempty"`
	Language     string       `json:"language,omitempty"`
	Headline     string       `json:"headline,omitempty"`
	Description  string       `json:"description"`
	GitHubURL    string       `json:"github_url"`
	License      string       `json:"license,omitempty"`

	Media               *Media                 `json:"media,omitempty"`
	Signals             []Signal               `json:"signals,omitempty"`
	Metrics             []Metric               `json:"metrics,omitempty"`
	Fit                 *Fit                   `json:"fit,omitempty"`
	Readiness           *ContributionReadiness `json:"readiness,omitempty"`
	SetupSummary        *SetupSummary          `json:"setup_summary,omitempty"`
	Architecture        *CodeArchitecture      `json:"architecture,omitempty"`
	NarratedWalkthrough *NarratedWalkthrough   `json:"narrated_walkthrough,omitempty"`
	Sandbox             *SandboxStatus         `json:"sandbox,omitempty"`
	Sections            []Section              `json:"sections,omitempty"`
}

// RuntimeObservation is a verified, commit-pinned execution transcript captured
// inside an ephemeral, network-isolated container sandbox.
type RuntimeObservation struct {
	ObservationID string       `json:"observation_id"`
	RepoID        int64        `json:"repo_id"`
	Slug          string       `json:"slug"`
	Commit        string       `json:"commit"`
	Recipe        string       `json:"recipe"`
	Command       string       `json:"command"`
	ExitCode      int          `json:"exit_code"`
	Stdout        string       `json:"stdout,omitempty"`
	Stderr        string       `json:"stderr,omitempty"`
	DurationMS    int          `json:"duration_ms"`
	Isolation     string       `json:"isolation"`
	ObservedAt    string       `json:"observed_at"`
	EvidenceMode  EvidenceMode `json:"evidence_mode"`
}

// SandboxStatus reports honest sandbox eligibility and any commit-matched
// observed runtime transcript for a repository preview.
type SandboxStatus struct {
	Eligibility  string              `json:"eligibility"` // eligible_cli | eligible_library | eligible_web | static_only
	Recipe       string              `json:"recipe,omitempty"`
	Reason       string              `json:"reason"`
	Status       string              `json:"status"`        // observed_running | queued | not_executed
	EvidenceMode EvidenceMode        `json:"evidence_mode"` // observed_running | not_executed
	Observation  *RuntimeObservation `json:"observation,omitempty"`
}

// NarratedWalkthrough is a structured, commit-pinned multi-beat audio/visual
// orientation storyboard that renders alongside RepoPreview's adaptive preview.
type NarratedWalkthrough struct {
	Tier         string       `json:"tier"` // "code_derived" | "ai_enhanced"
	Provider     string       `json:"provider,omitempty"`
	Model        string       `json:"model,omitempty"`
	Commit       string       `json:"commit,omitempty"`
	EvidenceMode EvidenceMode `json:"evidence_mode"` // always "not_executed"
	Sections     []Section    `json:"sections"`
}

// ArchitectureModule summarizes a primary code directory or workspace package
// derived from the commit-pinned Git tree (never from README prose).
type ArchitectureModule struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	Role      string `json:"role"`
	FileCount int    `json:"file_count"`
	URL       string `json:"url,omitempty"`
}

// CodeSurface is a single code-derived entry point, route, export, command,
// platform target, or stack highlight tied to commit-pinned source evidence.
type CodeSurface struct {
	Kind   string `json:"kind"`
	Label  string `json:"label"`
	Detail string `json:"detail,omitempty"`
	Path   string `json:"path,omitempty"`
	Lines  string `json:"lines,omitempty"`
	URL    string `json:"url,omitempty"`
}

// CodeArchitecture is a deterministic, README-independent technical blueprint
// assembled from the Git tree, manifests, and inspected source files.
type CodeArchitecture struct {
	Lens              RepoKind             `json:"lens"`
	Summary           string               `json:"summary"`
	ReadmeIndependent bool                 `json:"readme_independent"`
	EvidenceMode      EvidenceMode         `json:"evidence_mode"`
	Commit            string               `json:"commit,omitempty"`
	Modules           []ArchitectureModule `json:"modules,omitempty"`
	EntryPoints       []CodeSurface        `json:"entry_points,omitempty"`
	Highlights        []CodeSurface        `json:"highlights,omitempty"`
}

// ReadinessStatus summarizes whether a repository appears contributor-ready
// based strictly on observed metadata and/or source evidence.
type ReadinessStatus string

const (
	ReadinessReady      ReadinessStatus = "ready"
	ReadinessPartial    ReadinessStatus = "partial"
	ReadinessUnverified ReadinessStatus = "unverified"
)

// ReadinessState is the evidence outcome for a single readiness signal.
type ReadinessState string

const (
	ReadinessPass    ReadinessState = "pass"
	ReadinessCaution ReadinessState = "caution"
	ReadinessUnknown ReadinessState = "unknown"
)

// ReadinessBasis records whether a readiness signal came from GitHub metadata
// or from commit-pinned source inspection.
type ReadinessBasis string

const (
	ReadinessBasisMetadata ReadinessBasis = "metadata"
	ReadinessBasisSource   ReadinessBasis = "source"
)

// ReadinessSignal is a single "Ready to Contribute?" indicator rendered on a card.
type ReadinessSignal struct {
	Key   string         `json:"key"`
	Label string         `json:"label"`
	State ReadinessState `json:"state"`
	Basis ReadinessBasis `json:"basis"`
}

// ContributionReadiness aggregates honest contributor-readiness cues for a repo.
type ContributionReadiness struct {
	Status  ReadinessStatus   `json:"status"`
	Signals []ReadinessSignal `json:"signals"`
}

// SetupSummary is a compact, evidence-backed summary of how to get started
// locally, derived strictly from commit-pinned setup steps or manifest claims.
type SetupSummary struct {
	Runtime      string       `json:"runtime,omitempty"`
	Command      string       `json:"command,omitempty"`
	Burden       string       `json:"burden,omitempty"`
	EvidenceMode EvidenceMode `json:"evidence_mode"`
	SourceRef    string       `json:"source_ref,omitempty"`
}

// SetupStep is a specific upstream declaration, never a result of execution.
// Paired Windows and Linux commands must come from the same documented table row.
type SetupStep struct {
	Origin  string `json:"origin,omitempty"`
	Kind    string `json:"kind"`
	Text    string `json:"text"`
	Windows string `json:"windows,omitempty"`
	Source  Source `json:"source"`
}

// RepositoryNote is a model interpretation, independent of deterministic claims.
type RepositoryNote struct {
	Kind    string `json:"kind"`
	Summary string `json:"summary"`
	Model   string `json:"model"`
	Source  Source `json:"source"`
}
