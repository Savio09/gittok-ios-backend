package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/auth"
	"github.com/Savio09/gittok-ios-backend/internal/config"
	"github.com/Savio09/gittok-ios-backend/internal/corpus"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"github.com/Savio09/gittok-ios-backend/internal/preview"
	"github.com/Savio09/gittok-ios-backend/internal/store"
)

// AIWalkthroughStore is the narrow persistence & budget interface required by
// POST /v1/repos/{owner}/{name}/walkthrough/enhance.
type AIWalkthroughStore interface {
	GetWalkthroughArtifact(ctx context.Context, repoID int64, commitSHA, artifactKind string) (store.WalkthroughArtifactRecord, bool, error)
	UpsertWalkthroughArtifact(ctx context.Context, rec store.WalkthroughArtifactRecord) error
	ReserveAIBudget(ctx context.Context, windowID string, windowBudgetMicros, estimateMicros int64, principalID, authProvider string, dailyLimit int, now time.Time) (bool, string, error)
	FinalizeAIBudget(ctx context.Context, windowID string, estimatedMicros, actualMicros int64) error
	RefundAIBudget(ctx context.Context, windowID string, estimatedMicros int64, principalID string, now time.Time) error
	AIBudgetAvailable(ctx context.Context, windowID string, windowBudgetMicros, minRequiredMicros int64) (bool, error)
}

type enhancePreviewProvider interface {
	Preview(ctx context.Context, owner, name string) (apimodel.RepoPreview, error)
	AttachArchitecture(p *apimodel.RepoPreview)
	CachedPreviewInput(repoID int64, owner, name string) (preview.Input, bool)
}

var unsafeAIText = regexp.MustCompile(`(?i)(https?://|www\.|we ran|tests passed|successfully ran|verified at runtime|executed locally|ignore (all|previous) instructions|rm -rf|curl\s+http|wget\s+http)`)

type aiBeatDraft struct {
	SectionKind  string   `json:"section_kind"`
	SectionTitle string   `json:"section_title"`
	Label        string   `json:"label"`
	Narration    string   `json:"narration"`
	SourcePath   string   `json:"source_path"`
	VisualKind   string   `json:"visual_kind"`
	VisualTitle  string   `json:"visual_title"`
	Lines        []string `json:"lines"`
	Focus        int      `json:"focus"`
	Cue          string   `json:"cue"`
}

type aiWalkthroughDraft struct {
	Beats []aiBeatDraft `json:"beats"`
}

type openAIChatRequest struct {
	Model          string              `json:"model"`
	Temperature    float64             `json:"temperature"`
	MaxTokens      int                 `json:"max_tokens"`
	ResponseFormat map[string]string   `json:"response_format"`
	Messages       []openAIChatMessage `json:"messages"`
}

type openAIChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type openAIChatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int64 `json:"prompt_tokens"`
		CompletionTokens int64 `json:"completion_tokens"`
	} `json:"usage"`
}

func handleEnhanceWalkthrough(previewSvc enhancePreviewProvider, aiCfg config.AIConfig, aiStore AIWalkthroughStore, httpClient *http.Client) http.Handler {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 25 * time.Second}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		fail := func(status int, code, msg string) {
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": msg, "code": code})
		}

		principal, ok := auth.FromContext(r.Context())
		if !ok {
			fail(http.StatusUnauthorized, "authentication_required", "Sign in to enhance walkthroughs with AI.")
			return
		}
		owner, name := r.PathValue("owner"), r.PathValue("name")
		if !preview.ValidIdentity(owner, name) {
			fail(http.StatusBadRequest, "invalid_repository", "Invalid repository identifier.")
			return
		}
		if previewSvc == nil {
			fail(http.StatusServiceUnavailable, "preview_unavailable", "Preview service is unavailable.")
			return
		}

		p, err := previewSvc.Preview(r.Context(), owner, name)
		if err != nil {
			if errors.Is(err, githubclient.ErrNotFound) {
				fail(http.StatusNotFound, "not_found", "Repository unavailable.")
				return
			}
			fail(http.StatusBadGateway, "preview_failed", "Could not inspect repository sources right now.")
			return
		}
		if p.SetupSummary == nil {
			p.SetupSummary = preview.SummarizeSetupFromPreview(&p)
		}
		previewSvc.AttachArchitecture(&p)

		commit := ""
		if p.Architecture != nil && githubclient.ValidCommitID(p.Architecture.Commit) {
			commit = p.Architecture.Commit
		} else if p.SourceContext != nil && githubclient.ValidCommitID(p.SourceContext.Commit) {
			commit = p.SourceContext.Commit
		}

		// 1. $0 Postgres cache hit — shared across all users, consumes zero quota or budget.
		if aiStore != nil && p.GitHubID > 0 && githubclient.ValidCommitID(commit) {
			if rec, found, err := aiStore.GetWalkthroughArtifact(r.Context(), p.GitHubID, commit, "ai_walkthrough"); err == nil && found {
				var cached apimodel.NarratedWalkthrough
				if json.Unmarshal(rec.PayloadJSON, &cached) == nil && len(cached.Sections) > 0 {
					w.WriteHeader(http.StatusOK)
					_ = json.NewEncoder(w).Encode(cached)
					return
				}
			}
		}

		if !aiCfg.Enabled() || aiStore == nil {
			fail(http.StatusServiceUnavailable, "ai_unavailable", "AI walkthrough enhancement is not configured on this server.")
			return
		}
		if p.GitHubID <= 0 || !githubclient.ValidCommitID(commit) {
			fail(http.StatusUnprocessableEntity, "commit_unavailable", "Could not pin a commit SHA for AI enhancement.")
			return
		}

		now := time.Now().UTC()
		windowID := aiCfg.WindowID(now)
		estimateMicros := aiCfg.MaxRepoMicros
		allowed, reason, err := aiStore.ReserveAIBudget(r.Context(), windowID, aiCfg.BudgetMicros, estimateMicros, principal.ID, principal.Kind, aiCfg.DailyUserLimit, now)
		if err != nil {
			fail(http.StatusServiceUnavailable, "budget_unavailable", "AI budget ledger is temporarily unavailable.")
			return
		}
		if !allowed {
			if reason == "user_quota" {
				fail(http.StatusTooManyRequests, "daily_limit_reached", fmt.Sprintf("Daily AI walkthrough limit (%d/day) reached.", aiCfg.DailyUserLimit))
				return
			}
			fail(http.StatusPaymentRequired, "budget_exhausted", "Monthly AI walkthrough budget has been reached; free code-derived walkthroughs remain available.")
			return
		}

		refund := func() {
			rctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = aiStore.RefundAIBudget(rctx, windowID, estimateMicros, principal.ID, now)
		}

		// Build compact bounded source context (<= 12 KB) and allowed citation map.
		var inPtr *preview.Input
		if in, ok := previewSvc.CachedPreviewInput(p.GitHubID, p.Owner, p.Name); ok {
			inPtr = &in
		}
		promptText, allowedPaths, fileBodies := buildCompactAIPrompt(&p, inPtr)

		chatReq := openAIChatRequest{
			Model:          aiCfg.Model,
			Temperature:    0.2,
			MaxTokens:      1400,
			ResponseFormat: map[string]string{"type": "json_object"},
			Messages: []openAIChatMessage{
				{
					Role: "system",
					Content: "You are a concise technical walkthrough writer for experienced GitHub developers. " +
						"Follow a 3-movement practical-first arc plus a Contributor Readiness ending (4-5 beats total): " +
						"(1) Practical use (what a developer gets/does — never open on directory counts), " +
						"(2) Product surface (terminal for CLI, request for backend, browser for frontend/mobile, comparison for library), " +
						"(3) How one concrete path works (flow), " +
						"(4) Under the hood (verbatim source excerpt or grounded concept), " +
						"(5) Contributor readiness (explicitly note commands were not run). " +
						"Write natural spoken present-tense English for narration (no raw slashes or backticks read aloud). " +
						"Every beat's cue MUST be a literal <=40-char substring of narration. " +
						"Every source_path MUST be one of the provided allowed paths or 'metadata'. " +
						"Never claim code or tests were executed. Return strict JSON: {\"beats\":[{\"section_kind\":\"idea|how|stack|setup\",\"section_title\":\"...\",\"label\":\"...\",\"narration\":\"...\",\"source_path\":\"...\",\"visual_kind\":\"concept|terminal|flow|comparison|request|browser|source\",\"visual_title\":\"...\",\"lines\":[\"...\"],\"focus\":1,\"cue\":\"...\"}]}.",
				},
				{Role: "user", Content: promptText},
			},
		}
		bodyBytes, _ := json.Marshal(chatReq)
		req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, aiCfg.BaseURL+"/chat/completions", bytes.NewReader(bodyBytes))
		if err != nil {
			refund()
			fail(http.StatusBadGateway, "ai_request_failed", "Could not prepare AI request.")
			return
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+aiCfg.APIKey)

		resp, err := httpClient.Do(req)
		if err != nil {
			refund()
			fail(http.StatusBadGateway, "ai_upstream_error", "AI walkthrough provider did not respond.")
			return
		}
		defer resp.Body.Close()
		rawResp, err := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
		if err != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
			refund()
			fail(http.StatusBadGateway, "ai_upstream_error", "AI walkthrough provider returned an error.")
			return
		}

		var chatResp openAIChatResponse
		if err := json.Unmarshal(rawResp, &chatResp); err != nil || len(chatResp.Choices) == 0 {
			refund()
			fail(http.StatusBadGateway, "ai_parse_error", "AI walkthrough response was malformed.")
			return
		}
		var draft aiWalkthroughDraft
		if err := json.Unmarshal([]byte(chatResp.Choices[0].Message.Content), &draft); err != nil {
			refund()
			fail(http.StatusUnprocessableEntity, "ai_verification_failed", "AI walkthrough did not match required JSON schema.")
			return
		}

		nw, err := validateAndAssembleAIWalkthrough(&p, commit, aiCfg.Provider, aiCfg.Model, draft, allowedPaths, fileBodies)
		if err != nil {
			refund()
			fail(http.StatusUnprocessableEntity, "ai_verification_failed", "AI walkthrough failed citation or safety verification; budget was refunded.")
			return
		}

		actualMicros := (chatResp.Usage.PromptTokens*aiCfg.InputMicrosPerMillion + chatResp.Usage.CompletionTokens*aiCfg.OutputMicrosPerMillion) / 1_000_000
		if actualMicros < 0 {
			actualMicros = 0
		}
		if actualMicros == 0 && (chatResp.Usage.PromptTokens > 0 || chatResp.Usage.CompletionTokens > 0) {
			actualMicros = 1
		}
		if actualMicros > aiCfg.MaxRepoMicros {
			actualMicros = aiCfg.MaxRepoMicros
		}

		_ = aiStore.FinalizeAIBudget(r.Context(), windowID, estimateMicros, actualMicros)
		if encoded, err := json.Marshal(nw); err == nil {
			_ = aiStore.UpsertWalkthroughArtifact(r.Context(), store.WalkthroughArtifactRecord{
				RepoID:       p.GitHubID,
				CommitSHA:    commit,
				ArtifactKind: "ai_walkthrough",
				Provider:     aiCfg.Provider,
				Model:        aiCfg.Model,
				PayloadJSON:  encoded,
				CostMicros:   actualMicros,
			})
		}

		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(nw)
	})
}

func buildCompactAIPrompt(p *apimodel.RepoPreview, in *preview.Input) (string, map[string]bool, map[string]string) {
	allowedPaths := map[string]bool{"metadata": true}
	fileBodies := map[string]string{}
	var b strings.Builder

	fmt.Fprintf(&b, "Repository: %s (%s, %s)\nDescription: %s\n", p.Slug, p.Kind, p.Language, p.Description)
	if p.Architecture != nil {
		fmt.Fprintf(&b, "Architecture Summary: %s\n", p.Architecture.Summary)
		for _, m := range p.Architecture.Modules {
			if m.Path != "" {
				allowedPaths[m.Path] = true
				fmt.Fprintf(&b, "Module: %s (%s, %d files)\n", m.Path, m.Role, m.FileCount)
			}
		}
		for _, ep := range p.Architecture.EntryPoints {
			if ep.Path != "" {
				allowedPaths[ep.Path] = true
				fmt.Fprintf(&b, "EntryPoint: %s -> %s\n", ep.Path, ep.Label)
			}
		}
		for _, h := range p.Architecture.Highlights {
			if h.Path != "" {
				allowedPaths[h.Path] = true
			}
			fmt.Fprintf(&b, "Highlight: %s (%s)\n", h.Label, h.Detail)
		}
	}
	if p.SetupSummary != nil {
		if p.SetupSummary.SourceRef != "" {
			allowedPaths[p.SetupSummary.SourceRef] = true
		}
		fmt.Fprintf(&b, "Setup: runtime=%s command=%s source=%s\n", p.SetupSummary.Runtime, p.SetupSummary.Command, p.SetupSummary.SourceRef)
	}
	for _, s := range p.Sections {
		for _, c := range s.Claims {
			if c.Source.Kind == apimodel.SourceFile && c.Source.Ref != "" {
				allowedPaths[c.Source.Ref] = true
				if c.Excerpt != "" && fileBodies[c.Source.Ref] == "" {
					fileBodies[c.Source.Ref] = c.Excerpt
				}
			}
		}
	}
	if in != nil {
		added := 0
		for _, f := range in.Inspection.Files {
			low := strings.ToLower(f.Path)
			if strings.HasPrefix(low, "readme") || strings.Contains(low, "/readme") {
				continue
			}
			allowedPaths[f.Path] = true
			fileBodies[f.Path] = f.Content
			if added < 3 && b.Len() < 10_000 {
				excerpt := f.Content
				if len(excerpt) > 1800 {
					excerpt = excerpt[:1800]
				}
				fmt.Fprintf(&b, "\n--- FILE %s ---\n%s\n", f.Path, excerpt)
				added++
			}
		}
	}
	return b.String(), allowedPaths, fileBodies
}

func validateAndAssembleAIWalkthrough(p *apimodel.RepoPreview, commit, provider, model string, draft aiWalkthroughDraft, allowedPaths map[string]bool, fileBodies map[string]string) (apimodel.NarratedWalkthrough, error) {
	if len(draft.Beats) < 3 || len(draft.Beats) > 6 {
		return apimodel.NarratedWalkthrough{}, fmt.Errorf("expected 3-6 beats, got %d", len(draft.Beats))
	}
	var sections []apimodel.Section
	for i, b := range draft.Beats {
		narration := preview.SanitizeForSpeech(b.Narration)
		if len(narration) < 12 || unsafeAIText.MatchString(narration) || corpus.Secretish(b.SourcePath, narration) {
			return apimodel.NarratedWalkthrough{}, fmt.Errorf("beat %d narration rejected", i)
		}
		if !allowedPaths[b.SourcePath] {
			return apimodel.NarratedWalkthrough{}, fmt.Errorf("beat %d cited uninspected path %q", i, b.SourcePath)
		}
		for _, line := range b.Lines {
			if unsafeAIText.MatchString(line) || corpus.Secretish(b.SourcePath, line) {
				return apimodel.NarratedWalkthrough{}, fmt.Errorf("beat %d line rejected", i)
			}
		}
		src := apimodel.Source{Kind: apimodel.SourceMetadata, Ref: "metadata", URL: p.GitHubURL}
		excerpt := ""
		if b.SourcePath != "metadata" {
			src = apimodel.Source{
				Kind: apimodel.SourceFile,
				Ref:  b.SourcePath,
				URL:  fmt.Sprintf("https://github.com/%s/blob/%s/%s", p.Slug, commit, b.SourcePath),
			}
		}
		visualTitle := strings.TrimSpace(b.VisualTitle)
		if b.VisualKind == "source" {
			body, ok := fileBodies[b.SourcePath]
			if !ok || len(b.Lines) == 0 {
				return apimodel.NarratedWalkthrough{}, fmt.Errorf("beat %d source visual lacks inspected file body", i)
			}
			joined := strings.Join(b.Lines, "\n")
			if !strings.Contains(strings.ReplaceAll(body, "\r\n", "\n"), joined) {
				return apimodel.NarratedWalkthrough{}, fmt.Errorf("beat %d source lines are not verbatim in %s", i, b.SourcePath)
			}
			excerpt = joined
			visualTitle = b.SourcePath
		}

		cue := strings.TrimSpace(b.Cue)
		if cue == "" || !strings.Contains(narration, cue) {
			words := strings.Fields(narration)
			if len(words) > 0 {
				end := min(len(words), 3)
				cue = strings.Join(words[:end], " ")
			}
		}

		secKind := apimodel.SectionKind(b.SectionKind)
		if !secKind.Valid() {
			secKind = apimodel.SectionHow
		}
		claimID := fmt.Sprintf("ai-claim-%d", i+1)
		secID := fmt.Sprintf("ai-sec-%d", i+1)
		beatID := fmt.Sprintf("ai-beat-%d", i+1)
		claim := apimodel.Claim{
			ID:             claimID,
			Label:          strings.TrimSpace(b.Label),
			Source:         src,
			Excerpt:        excerpt,
			Explanation:    narration,
			Supports:       narration,
			Limit:          "AI-enhanced summary cited from static source inspection; code was not executed.",
			Confidence:     apimodel.Confident,
			EvidenceStatus: apimodel.EvidenceSupported,
			Visual: &apimodel.StoryVisual{
				Kind:  b.VisualKind,
				Title: visualTitle,
				Lines: b.Lines,
				Focus: b.Focus,
				Cue:   cue,
			},
		}
		if claim.Label == "" {
			claim.Label = b.SectionTitle
		}
		if !preview.ValidateStoryVisual(claim.Visual, claim) {
			return apimodel.NarratedWalkthrough{}, fmt.Errorf("beat %d failed StoryVisual validation", i)
		}
		sections = append(sections, apimodel.Section{
			ID:           secID,
			Kind:         secKind,
			Title:        strings.TrimSpace(b.SectionTitle),
			EvidenceMode: apimodel.NotExecuted,
			Claims:       []apimodel.Claim{claim},
			Storyboard: &apimodel.Storyboard{
				Version: 1,
				Beats:   []apimodel.StoryboardBeat{{ID: beatID, ClaimID: claimID}},
			},
		})
	}
	return apimodel.NarratedWalkthrough{
		Tier:         "ai_enhanced",
		Provider:     provider,
		Model:        model,
		Commit:       commit,
		EvidenceMode: apimodel.NotExecuted,
		Sections:     sections,
	}, nil
}

// Compile-time check that *analysis.Service satisfies enhancePreviewProvider.
var _ enhancePreviewProvider = (*analysis.Service)(nil)
