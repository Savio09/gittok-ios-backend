package preview

import (
	"strconv"
	"strings"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

// SummarizeSetup distills commit-pinned SetupGuide steps into a compact,
// scannable card summary. It never invents commands or runtime requirements.
func SummarizeSetup(steps []apimodel.SetupStep) *apimodel.SetupSummary {
	if len(steps) == 0 {
		return nil
	}
	var runtimeText, runtimeRef string
	var commandText, commandRef string
	bestRank := 999
	commandPriority := map[string]int{
		"test":        1,
		"ci":          2,
		"prepare":     3,
		"install":     4,
		"environment": 5,
		"suite":       6,
	}
	for _, s := range steps {
		text := strings.TrimSpace(s.Text)
		if text == "" {
			continue
		}
		if s.Kind == "runtime" && runtimeText == "" {
			runtimeText = text
			runtimeRef = s.Source.Ref
			continue
		}
		if rank, ok := commandPriority[s.Kind]; ok && rank < bestRank {
			bestRank = rank
			commandText = text
			commandRef = s.Source.Ref
		}
	}
	if runtimeText == "" && commandText == "" {
		return nil
	}
	sourceRef := commandRef
	if sourceRef == "" {
		sourceRef = runtimeRef
	}
	return &apimodel.SetupSummary{
		Runtime:      runtimeText,
		Command:      commandText,
		Burden:       classifySetupBurden(steps),
		EvidenceMode: apimodel.NotExecuted,
		SourceRef:    sourceRef,
	}
}

func classifySetupBurden(steps []apimodel.SetupStep) string {
	hasReqs := false
	hasEnvOrPrep := false
	for _, s := range steps {
		switch s.Kind {
		case "requirements":
			hasReqs = true
		case "environment", "prepare":
			hasEnvOrPrep = true
		}
	}
	switch {
	case len(steps) >= 5 || hasReqs:
		return "heavy"
	case len(steps) >= 3 || hasEnvOrPrep:
		return "moderate"
	case len(steps) > 0:
		return "low"
	default:
		return "unknown"
	}
}

// SummarizeSetupFromPreview derives a compact SetupSummary from an analyzed
// preview. It prefers commit-pinned SetupGuide steps and only falls back to
// verified file-backed SectionSetup command declarations.
func SummarizeSetupFromPreview(p *apimodel.RepoPreview) *apimodel.SetupSummary {
	if p == nil {
		return nil
	}
	if summary := SummarizeSetup(p.SetupGuide); summary != nil {
		return summary
	}
	var command, sourceRef string
	bestRank := 999
	for _, sec := range p.Sections {
		if sec.Kind != apimodel.SectionSetup {
			continue
		}
		for _, c := range sec.Claims {
			if c.Source.Kind != apimodel.SourceFile || c.Source.Ref == "" {
				continue
			}
			cmd := extractDeclaredCommand(c)
			if cmd == "" {
				continue
			}
			rank := declaredCommandRank(c.Label, cmd)
			if rank < bestRank {
				bestRank = rank
				command = cmd
				sourceRef = c.Source.Ref
			}
		}
	}
	if command == "" {
		return nil
	}
	return &apimodel.SetupSummary{
		Command:      command,
		Burden:       "moderate",
		EvidenceMode: apimodel.NotExecuted,
		SourceRef:    sourceRef,
	}
}

func extractDeclaredCommand(c apimodel.Claim) string {
	// Claims from internal/preview/claims.go look like:
	// `"package.json" declares field "scripts → test" as "vitest run".`
	if idx := strings.LastIndex(c.Explanation, " as \""); idx >= 0 {
		rest := c.Explanation[idx+5:]
		if end := strings.LastIndex(rest, "\"."); end > 0 {
			cmd := strings.TrimSpace(rest[:end])
			if cmd != "" && len(cmd) <= 120 {
				return cmd
			}
		}
	}
	if s := strings.TrimSpace(c.Excerpt); s != "" && len(s) <= 100 && !strings.Contains(s, "\n") {
		return s
	}
	return ""
}

func declaredCommandRank(label, cmd string) int {
	lower := strings.ToLower(label + " " + cmd)
	switch {
	case strings.Contains(lower, "test"):
		return 1
	case strings.Contains(lower, "dev") || strings.Contains(lower, "start"):
		return 2
	case strings.Contains(lower, "build"):
		return 3
	default:
		return 4
	}
}

// BuildReadiness derives honest "Ready to Contribute?" signals strictly from
// observed GitHub metadata and, when available, an analyzed source preview.
func BuildReadiness(repo githubclient.Repo, analyzed *apimodel.RepoPreview, now time.Time) *apimodel.ContributionReadiness {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var signals []apimodel.ReadinessSignal

	// 1. Push recency (metadata)
	activePass := false
	if !repo.PushedAt.IsZero() {
		age := now.Sub(repo.PushedAt)
		if age < 0 {
			age = 0
		}
		dur := humanizeDuration(age)
		switch {
		case age <= 30*24*time.Hour:
			activePass = true
			label := "Active today"
			if dur != "today" {
				label = "Active " + dur + " ago"
			}
			signals = append(signals, apimodel.ReadinessSignal{
				Key: "active_push", Label: label, State: apimodel.ReadinessPass, Basis: apimodel.ReadinessBasisMetadata,
			})
		case age <= 90*24*time.Hour:
			signals = append(signals, apimodel.ReadinessSignal{
				Key: "active_push", Label: "Updated " + dur + " ago", State: apimodel.ReadinessCaution, Basis: apimodel.ReadinessBasisMetadata,
			})
		default:
			signals = append(signals, apimodel.ReadinessSignal{
				Key: "active_push", Label: "Stale (" + dur + ")", State: apimodel.ReadinessCaution, Basis: apimodel.ReadinessBasisMetadata,
			})
		}
	} else {
		signals = append(signals, apimodel.ReadinessSignal{
			Key: "active_push", Label: "Activity unknown", State: apimodel.ReadinessUnknown, Basis: apimodel.ReadinessBasisMetadata,
		})
	}

	// 2. License (metadata)
	licensePass := false
	if repo.License != "" && repo.License != "NOASSERTION" {
		licensePass = true
		signals = append(signals, apimodel.ReadinessSignal{
			Key: "license", Label: repo.License, State: apimodel.ReadinessPass, Basis: apimodel.ReadinessBasisMetadata,
		})
	} else {
		signals = append(signals, apimodel.ReadinessSignal{
			Key: "license", Label: "No SPDX license", State: apimodel.ReadinessCaution, Basis: apimodel.ReadinessBasisMetadata,
		})
	}

	// 3. Issue tracker (metadata)
	issuesPass := false
	if repo.HasIssues {
		issuesPass = true
		label := "Issues open"
		if repo.OpenIssues > 0 {
			label = formatCount(repo.OpenIssues) + " issues"
		}
		signals = append(signals, apimodel.ReadinessSignal{
			Key: "open_issues", Label: label, State: apimodel.ReadinessPass, Basis: apimodel.ReadinessBasisMetadata,
		})
	} else if f, ok := repo.Metadata["has_issues"]; ok && !f.Null && f.Value == "false" {
		signals = append(signals, apimodel.ReadinessSignal{
			Key: "open_issues", Label: "Issues disabled", State: apimodel.ReadinessCaution, Basis: apimodel.ReadinessBasisMetadata,
		})
	}

	// 4. Source-backed signals (ONLY when analyzed preview is present — never fabricated)
	contribPass := false
	testsPass := false
	if analyzed != nil {
		if hasContributingEvidence(analyzed) {
			contribPass = true
			signals = append(signals, apimodel.ReadinessSignal{
				Key: "contributing_guide", Label: "CONTRIBUTING", State: apimodel.ReadinessPass, Basis: apimodel.ReadinessBasisSource,
			})
		}
		if hasTestOrCIEvidence(analyzed) {
			testsPass = true
			signals = append(signals, apimodel.ReadinessSignal{
				Key: "tests_or_ci", Label: "Tests & CI", State: apimodel.ReadinessPass, Basis: apimodel.ReadinessBasisSource,
			})
		}
	}

	status := apimodel.ReadinessUnverified
	if activePass && licensePass && issuesPass {
		if contribPass || testsPass {
			status = apimodel.ReadinessReady
		} else {
			status = apimodel.ReadinessPartial
		}
	}
	return &apimodel.ContributionReadiness{
		Status:  status,
		Signals: signals,
	}
}

func hasContributingEvidence(p *apimodel.RepoPreview) bool {
	for _, s := range p.SetupGuide {
		if s.Kind == "contribution" && s.Source.Kind == apimodel.SourceFile {
			return true
		}
	}
	for _, sec := range p.Sections {
		if sec.Kind != apimodel.SectionDecision || !strings.EqualFold(sec.Title, "Contribution documents") {
			continue
		}
		for _, c := range sec.Claims {
			if c.Source.Kind == apimodel.SourceFile && c.Source.Ref != "" {
				return true
			}
		}
	}
	return false
}

func hasTestOrCIEvidence(p *apimodel.RepoPreview) bool {
	for _, s := range p.SetupGuide {
		if (s.Kind == "test" || s.Kind == "ci" || s.Kind == "suite") && s.Source.Kind == apimodel.SourceFile {
			return true
		}
	}
	for _, sec := range p.Sections {
		if sec.Kind != apimodel.SectionSetup {
			continue
		}
		for _, c := range sec.Claims {
			if c.Source.Kind != apimodel.SourceFile {
				continue
			}
			lower := strings.ToLower(c.Label + " " + c.Explanation)
			if strings.Contains(lower, "test") || strings.Contains(lower, "ci") || strings.Contains(lower, "check") || strings.Contains(lower, "pytest") || strings.Contains(lower, "vitest") {
				return true
			}
		}
	}
	return false
}

// HydrateCard enriches a metadata-derived feed card with open-issue metrics,
// honest readiness signals, and (when a cached analyzed preview exists) its
// source-verified kind and setup_summary.
func HydrateCard(card *apimodel.RepoPreview, repo githubclient.Repo, analyzed *apimodel.RepoPreview, now time.Time) {
	if card == nil {
		return
	}
	if repo.HasIssues && reportedMetadataValue(repo, "open_issues_count", strconv.Itoa(repo.OpenIssues)) {
		hasMetric := false
		for _, m := range card.Metrics {
			if m.Key == "open_issues" {
				hasMetric = true
				break
			}
		}
		if !hasMetric {
			card.Metrics = append(card.Metrics, apimodel.Metric{
				Key:            "open_issues",
				Label:          "open issues",
				Value:          formatCount(repo.OpenIssues),
				Source:         &apimodel.Source{Kind: apimodel.SourceMetadata, Ref: "open_issues_count"},
				Confidence:     apimodel.Confident,
				EvidenceStatus: apimodel.EvidenceSupported,
			})
		}
	}
	if analyzed != nil {
		if analyzed.Kind != "" && analyzed.Kind != apimodel.KindOther {
			card.Kind = analyzed.Kind
			card.KindEvidenceStatus = analyzed.KindEvidenceStatus
		}
		card.SetupSummary = SummarizeSetupFromPreview(analyzed)
	}
	card.Readiness = BuildReadiness(repo, analyzed, now)
}
