package feed

import (
	"context"
	"sort"
	"strings"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/store"
)

// PersonalizationReader is the minimal read boundary needed by DiscoveryService
// to personalize GET /v1/feed?mode=for_you for authenticated users.
type PersonalizationReader interface {
	GetUserProfile(ctx context.Context, principalID string) ([]byte, bool, error)
	ListRecentTriageEvents(ctx context.Context, principalID string, limit int) ([]store.TriageEventRecord, error)
}

type feedbackSignals struct {
	skippedSlugs     map[string]bool
	setupTooHeavy    int
	tooComplex       int
	downweightedLang map[string]int
	downweightedKind map[apimodel.RepoKind]int
	boostedLang      map[string]int
	boostedKind      map[apimodel.RepoKind]int
}

func buildFeedbackSignals(items []apimodel.RepoPreview, events []store.TriageEventRecord) feedbackSignals {
	fb := feedbackSignals{
		skippedSlugs:     map[string]bool{},
		downweightedLang: map[string]int{},
		downweightedKind: map[apimodel.RepoKind]int{},
		boostedLang:      map[string]int{},
		boostedKind:      map[apimodel.RepoKind]int{},
	}
	bySlug := make(map[string]apimodel.RepoPreview, len(items))
	for _, it := range items {
		bySlug[strings.ToLower(it.Slug)] = it
	}
	latestAction := map[string]string{}
	// events are ordered newest-first; first seen per slug is the latest decision.
	for _, ev := range events {
		slug := strings.ToLower(strings.TrimSpace(ev.Slug))
		if slug == "" {
			continue
		}
		if _, seen := latestAction[slug]; !seen {
			latestAction[slug] = ev.Action
			if ev.Action == string(apimodel.ActionSkip) {
				fb.skippedSlugs[slug] = true
			}
		}
		repo, hasRepo := bySlug[slug]
		switch ev.Action {
		case string(apimodel.ActionSkip):
			for _, reason := range ev.Reasons {
				switch reason {
				case "setup_too_heavy":
					fb.setupTooHeavy++
				case "too_complex":
					fb.tooComplex++
				case "wrong_stack":
					if hasRepo && repo.Language != "" {
						fb.downweightedLang[strings.ToLower(repo.Language)]++
					}
				case "not_my_domain":
					if hasRepo && repo.Kind != "" && repo.Kind != apimodel.KindOther {
						fb.downweightedKind[repo.Kind]++
					}
				}
			}
		case string(apimodel.ActionSave), string(apimodel.ActionInspect):
			if hasRepo {
				if repo.Language != "" {
					fb.boostedLang[strings.ToLower(repo.Language)]++
				}
				if repo.Kind != "" && repo.Kind != apimodel.KindOther {
					fb.boostedKind[repo.Kind]++
				}
			}
		}
	}
	return fb
}

// RankForUser deterministically suppresses skipped repositories and ranks the
// remaining candidates against the user's 6-axis developer profile and tiered
// behavioral feedback, attaching truthful Signals and a concise Fit.Summary.
func RankForUser(items []apimodel.RepoPreview, profile *apimodel.Profile, events []store.TriageEventRecord) []apimodel.RepoPreview {
	if len(items) == 0 {
		return []apimodel.RepoPreview{}
	}
	fb := buildFeedbackSignals(items, events)

	type scored struct {
		repo    apimodel.RepoPreview
		score   int
		ordinal int
	}
	candidates := make([]scored, 0, len(items))
	for idx, item := range items {
		if fb.skippedSlugs[strings.ToLower(item.Slug)] {
			continue
		}
		copyItem := item
		score, signals, fitSummary := scoreCandidate(copyItem, profile, fb)
		if len(signals) > 0 {
			copyItem.Signals = signals
		}
		if fitSummary != "" {
			copyItem.Fit = &apimodel.Fit{Summary: fitSummary}
		}
		candidates = append(candidates, scored{repo: copyItem, score: score, ordinal: idx})
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].score != candidates[j].score {
			return candidates[i].score > candidates[j].score
		}
		return candidates[i].ordinal < candidates[j].ordinal
	})
	out := make([]apimodel.RepoPreview, len(candidates))
	for i, c := range candidates {
		out[i] = c.repo
	}
	return out
}

func scoreCandidate(repo apimodel.RepoPreview, p *apimodel.Profile, fb feedbackSignals) (int, []apimodel.Signal, string) {
	score := 0
	var signals []apimodel.Signal
	var notes []string

	if p != nil {
		// 1. Known vs Learning language weighted by LearnMix
		knownW, learnW := 9, 9
		switch p.Mix {
		case apimodel.MixMostlyFamiliar:
			knownW, learnW = 12, 4
		case apimodel.MixMostlyNew:
			knownW, learnW = 4, 12
		}
		lang := strings.TrimSpace(repo.Language)
		if lang != "" {
			if containsFold(p.Known, lang) {
				score += knownW
				signals = append(signals, apimodel.Signal{Value: lang, Reason: apimodel.ReasonYouKnow})
				notes = append(notes, lang+" (you know)")
			} else if containsFold(p.Learning, lang) {
				score += learnW
				signals = append(signals, apimodel.Signal{Value: lang, Reason: apimodel.ReasonYouWantToLearn})
				notes = append(notes, lang+" (exploring)")
			}
		}

		// 2. Project types (frontend, backend, library, cli, mobile)
		if repo.Kind != "" && repo.Kind != apimodel.KindOther && containsFold(p.ProjectTypes, string(repo.Kind)) {
			score += 8
			label := kindDisplayLabel(repo.Kind)
			signals = append(signals, apimodel.Signal{Value: label, Reason: apimodel.ReasonDomainMatch})
			notes = append(notes, label)
		}

		// 3. Domain topics
		haystack := strings.ToLower(repo.Slug + " " + repo.Description + " " + string(repo.Kind))
		for _, dom := range p.Domains {
			d := strings.TrimSpace(dom)
			if d == "" {
				continue
			}
			if strings.Contains(haystack, strings.ToLower(d)) {
				score += 5
				signals = append(signals, apimodel.Signal{Value: d, Reason: apimodel.ReasonDomainMatch})
				notes = append(notes, d)
				break
			}
		}

		// 4. Experience & Weekly Time Budget x Readiness & Setup Burden
		wantsLightSetup := p.TimePerWeek == apimodel.TimeUnder2h || p.Experience == apimodel.ExpNever || p.Experience == apimodel.ExpSmallPRs
		if repo.Readiness != nil && repo.Readiness.Status == apimodel.ReadinessReady {
			if wantsLightSetup {
				score += 5
			} else {
				score += 2
			}
		}
		if repo.SetupSummary != nil {
			switch repo.SetupSummary.Burden {
			case "low":
				if wantsLightSetup {
					score += 6
					notes = append(notes, "low setup")
				} else {
					score += 2
				}
			case "heavy":
				if wantsLightSetup {
					score -= 6
				}
			}
		}
	}

	// 5. Tier 2 Behavioral Feedback tuning
	if fb.setupTooHeavy > 0 && repo.SetupSummary != nil {
		switch repo.SetupSummary.Burden {
		case "heavy":
			score -= 8
		case "low":
			score += 5
		}
	}
	if fb.tooComplex > 0 && repo.Readiness != nil && repo.Readiness.Status == apimodel.ReadinessReady {
		score += 5
	}
	if langLower := strings.ToLower(repo.Language); langLower != "" {
		if fb.downweightedLang[langLower] > 0 {
			score -= 6
		}
		if fb.boostedLang[langLower] > 0 {
			score += 3
		}
	}
	if repo.Kind != "" && repo.Kind != apimodel.KindOther {
		if fb.downweightedKind[repo.Kind] > 0 {
			score -= 6
		}
		if fb.boostedKind[repo.Kind] > 0 {
			score += 3
		}
	}

	summary := ""
	if len(notes) > 0 {
		if len(notes) > 3 {
			notes = notes[:3]
		}
		summary = "Matches " + strings.Join(notes, " · ")
	}
	return score, signals, summary
}

func containsFold(values []string, target string) bool {
	for _, v := range values {
		if strings.EqualFold(strings.TrimSpace(v), target) {
			return true
		}
	}
	return false
}

func kindDisplayLabel(k apimodel.RepoKind) string {
	switch k {
	case apimodel.KindFrontend:
		return "Frontend"
	case apimodel.KindBackend:
		return "Backend"
	case apimodel.KindLibrary:
		return "Library"
	case apimodel.KindCLI:
		return "CLI"
	case apimodel.KindMobile:
		return "Mobile"
	default:
		return "Open source"
	}
}
