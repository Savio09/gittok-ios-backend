package preview

import (
	"fmt"
	"path"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

var (
	speechCodeSpan = regexp.MustCompile("`([^`]+)`")
	speechMultiSp  = regexp.MustCompile(`\s+`)
)

// SanitizeForSpeech converts technical strings into natural spoken English
// suitable for native TTS (no raw file slashes, backticks, or symbol noise).
// Exact paths remain visually on the stage card.
func SanitizeForSpeech(text string) string {
	if text == "" {
		return ""
	}
	s := speechCodeSpan.ReplaceAllString(text, "$1")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.IsControl(r) {
			b.WriteByte(' ')
			continue
		}
		switch r {
		case '/', '\\', '_', '`', '|', '<', '>', '{', '}', '[', ']':
			b.WriteByte(' ')
		default:
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(speechMultiSp.ReplaceAllString(b.String(), " "))
}

func validVisualText(text string, maxRunes int) bool {
	if text == "" || utf8.RuneCountInString(text) > maxRunes {
		return false
	}
	hasNonSpace := false
	for _, r := range text {
		if unicode.IsControl(r) {
			return false
		}
		if !unicode.IsSpace(r) {
			hasNonSpace = true
		}
	}
	return hasNonSpace
}

// ValidateStoryVisual mirrors iOS Storyboard.swift's strict contract so every
// emitted beat is guaranteed to render cleanly in StoryboardPlayer.
func ValidateStoryVisual(v *apimodel.StoryVisual, claim apimodel.Claim) bool {
	if v == nil || strings.TrimSpace(claim.Supports) == "" {
		return false
	}
	if !validVisualText(v.Cue, 40) || !strings.Contains(claim.Supports, v.Cue) {
		return false
	}
	if v.Focus < 0 || v.Focus > len(v.Lines) {
		return false
	}
	if v.Kind == "source" {
		if v.Title != claim.Source.Ref || len(v.Lines) < 1 || len(v.Lines) > 6 {
			return false
		}
		if len(strings.Join(v.Lines, "\n")) > 2400 || claim.Excerpt == "" {
			return false
		}
		excerptLines := strings.Split(claim.Excerpt, "\n")
		if len(excerptLines) < len(v.Lines) {
			return false
		}
		for i, line := range v.Lines {
			if excerptLines[i] != line {
				return false
			}
		}
		return true
	}
	if !validVisualText(v.Title, 56) {
		return false
	}
	for _, line := range v.Lines {
		if !validVisualText(line, 80) {
			return false
		}
	}
	switch v.Kind {
	case "concept":
		return len(v.Lines) >= 1 && len(v.Lines) <= 3
	case "terminal":
		return len(v.Lines) >= 1 && len(v.Lines) <= 4
	case "flow":
		return len(v.Lines) >= 2 && len(v.Lines) <= 4
	case "comparison":
		return len(v.Lines) == 2
	case "request":
		return len(v.Lines) >= 1 && len(v.Lines) <= 4
	case "browser":
		return len(v.Lines) >= 1 && len(v.Lines) <= 3
	default:
		return false
	}
}

func clipRunes(s string, max int) string {
	s = strings.TrimSpace(speechMultiSp.ReplaceAllString(s, " "))
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	if max <= 1 {
		return string(r[:max])
	}
	return strings.TrimSpace(string(r[:max-1])) + "…"
}

func pickCue(narration string, preferred ...string) string {
	for _, cand := range preferred {
		cand = strings.TrimSpace(cand)
		if cand != "" && utf8.RuneCountInString(cand) <= 40 && strings.Contains(narration, cand) {
			return cand
		}
	}
	words := strings.Fields(narration)
	if len(words) == 0 {
		return ""
	}
	end := min(len(words), 3)
	cue := strings.Join(words[:end], " ")
	if utf8.RuneCountInString(cue) > 40 {
		cue = words[0]
	}
	if utf8.RuneCountInString(cue) > 40 {
		cue = string([]rune(cue)[:32])
	}
	return cue
}

func blobURL(slug, commit, filePath string) string {
	if slug == "" || !githubclient.ValidCommitID(commit) || filePath == "" {
		return ""
	}
	return fmt.Sprintf("https://github.com/%s/blob/%s/%s", slug, commit, filePath)
}

func makeBeatSection(id string, kind apimodel.SectionKind, title string, claim apimodel.Claim) (apimodel.Section, bool) {
	if !ValidateStoryVisual(claim.Visual, claim) {
		return apimodel.Section{}, false
	}
	return apimodel.Section{
		ID:           id,
		Kind:         kind,
		Title:        title,
		EvidenceMode: apimodel.NotExecuted,
		Claims:       []apimodel.Claim{claim},
		Storyboard: &apimodel.Storyboard{
			Version: 1,
			Beats: []apimodel.StoryboardBeat{
				{ID: id + "-beat", ClaimID: claim.ID},
			},
		},
	}, true
}

// BuildCodeWalkthrough synthesizes a deterministic, practical-first, 4–5 beat
// narrated storyboard at $0 LLM cost strictly from commit-pinned code evidence
// (never reading README files from Input).
func BuildCodeWalkthrough(p *apimodel.RepoPreview, arch *apimodel.CodeArchitecture, in *Input) *apimodel.NarratedWalkthrough {
	if p == nil || p.Owner == "" || p.Name == "" {
		return nil
	}
	commit := ""
	if arch != nil && githubclient.ValidCommitID(arch.Commit) {
		commit = arch.Commit
	} else if p.SourceContext != nil && githubclient.ValidCommitID(p.SourceContext.Commit) {
		commit = p.SourceContext.Commit
	} else if in != nil && in.Inspection.Revision.Resolved && githubclient.ValidCommitID(in.Inspection.Revision.Ref) {
		commit = in.Inspection.Revision.Ref
	}

	kind := p.Kind
	if arch != nil && arch.Lens.Valid() && arch.Lens != "" {
		kind = arch.Lens
	}
	if !kind.Valid() || kind == "" {
		kind = apimodel.KindOther
	}

	var sections []apimodel.Section

	// Beat 1 — Practical Use (concept)
	if sec, ok := buildPracticalUseBeat(p, arch, kind, commit); ok {
		sections = append(sections, sec)
	}
	// Beat 2 — Product Surface (repo-type-adaptive: terminal / request / browser / comparison)
	if sec, ok := buildSurfaceBeat(p, arch, kind, commit); ok {
		sections = append(sections, sec)
	}
	// Beat 3 — How It Works (flow)
	if sec, ok := buildFlowBeat(p, arch, commit); ok {
		sections = append(sections, sec)
	}
	// Beat 4 — Under the Hood (verbatim source excerpt or grounded concept fallback)
	if sec, ok := buildUnderTheHoodBeat(p, arch, in, commit); ok {
		sections = append(sections, sec)
	}
	// Beat 5 — Contributor Readiness (terminal or concept)
	if sec, ok := buildReadinessBeat(p, commit); ok {
		sections = append(sections, sec)
	}

	if len(sections) == 0 {
		return nil
	}
	return &apimodel.NarratedWalkthrough{
		Tier:         "code_derived",
		Provider:     "deterministic",
		Model:        "code-walkthrough-v1",
		Commit:       commit,
		EvidenceMode: apimodel.NotExecuted,
		Sections:     sections,
	}
}

func kindSpokenNoun(k apimodel.RepoKind) string {
	switch k {
	case apimodel.KindCLI:
		return "command line tool"
	case apimodel.KindBackend:
		return "backend service"
	case apimodel.KindFrontend:
		return "frontend web app"
	case apimodel.KindMobile:
		return "mobile app"
	case apimodel.KindLibrary:
		return "reusable library"
	default:
		return "open source project"
	}
}

func buildPracticalUseBeat(p *apimodel.RepoPreview, arch *apimodel.CodeArchitecture, kind apimodel.RepoKind, commit string) (apimodel.Section, bool) {
	spokenName := SanitizeForSpeech(p.Name)
	purpose := ""
	src := apimodel.Source{Kind: apimodel.SourceMetadata, Ref: "description", URL: p.GitHubURL}

	// Prefer a verified non-README behavior note from persisted AI reader if present.
	for _, note := range p.RepositoryNotes {
		if note.Kind == "behavior" && !isReadmeFilename(note.Source.Ref) && strings.TrimSpace(note.Summary) != "" {
			purpose = SanitizeForSpeech(note.Summary)
			src = note.Source
			break
		}
	}
	if purpose == "" && strings.TrimSpace(p.Description) != "" {
		purpose = SanitizeForSpeech(p.Description)
	}
	if purpose == "" && arch != nil && strings.TrimSpace(arch.Summary) != "" {
		purpose = SanitizeForSpeech(arch.Summary)
		if len(arch.EntryPoints) > 0 && arch.EntryPoints[0].Path != "" {
			src = apimodel.Source{Kind: apimodel.SourceFile, Ref: arch.EntryPoints[0].Path, Lines: arch.EntryPoints[0].Lines, URL: arch.EntryPoints[0].URL}
		}
	}
	if purpose == "" {
		lang := SanitizeForSpeech(p.Language)
		if lang != "" {
			purpose = fmt.Sprintf("a %s %s", lang, kindSpokenNoun(kind))
		} else {
			purpose = fmt.Sprintf("an %s", kindSpokenNoun(kind))
		}
	}
	purpose = strings.TrimSuffix(purpose, ".")

	narration := SanitizeForSpeech(fmt.Sprintf("%s is a %s built to help developers with %s.", spokenName, kindSpokenNoun(kind), purpose))
	if strings.HasPrefix(strings.ToLower(purpose), strings.ToLower(spokenName)) || strings.HasPrefix(strings.ToLower(purpose), "a ") || strings.HasPrefix(strings.ToLower(purpose), "an ") {
		narration = SanitizeForSpeech(fmt.Sprintf("%s is %s.", spokenName, purpose))
	}

	line1 := clipRunes(purpose, 76)
	lines := []string{line1}
	if p.Language != "" {
		lines = append(lines, clipRunes(fmt.Sprintf("%s · %s", p.Language, kindSpokenNoun(kind)), 76))
	}
	cue := pickCue(narration, spokenName)

	claim := apimodel.Claim{
		ID:             "nw-use",
		Label:          "What it does in practice",
		Source:         src,
		Explanation:    clipRunes(purpose, 180),
		Supports:       narration,
		Limit:          "Derived from repository metadata and inspected code without running the project.",
		Confidence:     apimodel.Confident,
		EvidenceStatus: apimodel.EvidenceSupported,
		Visual: &apimodel.StoryVisual{
			Kind:  "concept",
			Title: clipRunes(p.Name, 52),
			Lines: lines,
			Focus: 1,
			Cue:   cue,
		},
	}
	return makeBeatSection("nw-sec-use", apimodel.SectionIdea, "What it does", claim)
}

func buildSurfaceBeat(p *apimodel.RepoPreview, arch *apimodel.CodeArchitecture, kind apimodel.RepoKind, commit string) (apimodel.Section, bool) {
	spokenName := SanitizeForSpeech(p.Name)
	src := primaryCodeSource(p, arch, commit)

	switch kind {
	case apimodel.KindCLI:
		var lines []string
		cmd := p.Name
		if arch != nil {
			for _, ep := range arch.EntryPoints {
				if ep.Kind == "command" && ep.Label != "" {
					cmd = ep.Label
					break
				}
			}
		}
		lines = append(lines, clipRunes("$ "+strings.TrimPrefix(cmd, "$ "), 76))
		if arch != nil {
			for _, ep := range arch.EntryPoints {
				if len(lines) >= 3 {
					break
				}
				if ep.Path != "" {
					lines = append(lines, clipRunes("Entry: "+ep.Path, 76))
				}
			}
		}
		if len(lines) == 1 {
			lines = append(lines, clipRunes("CLI entrypoint declared in repository manifests", 76))
		}
		narration := SanitizeForSpeech(fmt.Sprintf("You interact with %s from the terminal using the %s command. Its declared entry points wire command flags directly into the core logic.", spokenName, SanitizeForSpeech(cmd)))
		claim := apimodel.Claim{
			ID:             "nw-surface",
			Label:          "Command-line interface",
			Source:         src,
			Explanation:    "Declared CLI command and entry files observed in the repository source.",
			Supports:       narration,
			Limit:          "Command declarations are read from source; GitTok did not execute the binary.",
			Confidence:     apimodel.Confident,
			EvidenceStatus: apimodel.EvidenceSupported,
			Visual: &apimodel.StoryVisual{
				Kind:  "terminal",
				Title: clipRunes("Command surface", 52),
				Lines: lines,
				Focus: 1,
				Cue:   pickCue(narration, "terminal", spokenName),
			},
		}
		return makeBeatSection("nw-sec-surface", apimodel.SectionHow, "Command surface", claim)

	case apimodel.KindBackend:
		var lines []string
		routeLabel := "HTTP / Service API"
		if arch != nil {
			for _, h := range arch.Highlights {
				if h.Label != "" && len(lines) < 3 {
					line := h.Label
					if h.Detail != "" {
						line = h.Label + " · " + h.Detail
					}
					lines = append(lines, clipRunes(line, 76))
				}
			}
			for _, ep := range arch.EntryPoints {
				if len(lines) < 4 && ep.Label != "" {
					lines = append(lines, clipRunes(ep.Label, 76))
				}
			}
		}
		if len(lines) == 0 {
			lines = []string{"POST / GET service handlers", clipRunes("Server codebase in "+fallbackLang(p.Language), 76)}
		} else {
			routeLabel = lines[0]
		}
		narration := SanitizeForSpeech(fmt.Sprintf("%s exposes a backend service surface starting around %s. Requests flow through its declared handlers without needing external documentation to trace.", spokenName, SanitizeForSpeech(routeLabel)))
		claim := apimodel.Claim{
			ID:             "nw-surface",
			Label:          "Service request surface",
			Source:         src,
			Explanation:    "Server routes, entry points, and backend stack derived from inspected source.",
			Supports:       narration,
			Limit:          "Derived from static source inspection; no server was started.",
			Confidence:     apimodel.Confident,
			EvidenceStatus: apimodel.EvidenceSupported,
			Visual: &apimodel.StoryVisual{
				Kind:  "request",
				Title: clipRunes("Request surface", 52),
				Lines: lines,
				Focus: 1,
				Cue:   pickCue(narration, "backend service", spokenName),
			},
		}
		return makeBeatSection("nw-sec-surface", apimodel.SectionHow, "Request surface", claim)

	case apimodel.KindFrontend, apimodel.KindMobile:
		var lines []string
		if arch != nil {
			for _, h := range arch.Highlights {
				if h.Label != "" && len(lines) < 2 {
					line := h.Label
					if h.Detail != "" {
						line += " · " + h.Detail
					}
					lines = append(lines, clipRunes(line, 76))
				}
			}
			for _, ep := range arch.EntryPoints {
				if ep.Path != "" && len(lines) < 3 {
					lines = append(lines, clipRunes("App entry: "+ep.Path, 76))
				}
			}
		}
		if len(lines) == 0 {
			lines = []string{clipRunes(fmt.Sprintf("%s interface in %s", kindSpokenNoun(kind), fallbackLang(p.Language)), 76)}
		}
		narration := SanitizeForSpeech(fmt.Sprintf("%s renders a %s interface driven by its inspected UI components and entry files.", spokenName, kindSpokenNoun(kind)))
		claim := apimodel.Claim{
			ID:             "nw-surface",
			Label:          "Application surface",
			Source:         src,
			Explanation:    "UI framework, platform targets, and application entry files from source.",
			Supports:       narration,
			Limit:          "UI structure is read from source files; no live app was rendered.",
			Confidence:     apimodel.Confident,
			EvidenceStatus: apimodel.EvidenceSupported,
			Visual: &apimodel.StoryVisual{
				Kind:  "browser",
				Title: clipRunes(p.Name+" interface", 52),
				Lines: lines,
				Focus: 1,
				Cue:   pickCue(narration, "interface", spokenName),
			},
		}
		return makeBeatSection("nw-sec-surface", apimodel.SectionHow, "App surface", claim)

	default: // library / other -> comparison (exact 2 lines)
		inputLine := fmt.Sprintf("Import %s (%s)", p.Name, fallbackLang(p.Language))
		outputLine := "Exports reusable modules and public symbols"
		if arch != nil {
			if len(arch.EntryPoints) > 0 && arch.EntryPoints[0].Path != "" {
				inputLine = fmt.Sprintf("Package entry: %s", arch.EntryPoints[0].Path)
			}
			if len(arch.Highlights) > 0 && arch.Highlights[0].Label != "" {
				outputLine = arch.Highlights[0].Label
				if arch.Highlights[0].Detail != "" {
					outputLine += " · " + arch.Highlights[0].Detail
				}
			}
		}
		narration := SanitizeForSpeech(fmt.Sprintf("You pull %s into your own %s codebase as a dependency, calling its exported package entry point directly.", spokenName, fallbackLang(p.Language)))
		claim := apimodel.Claim{
			ID:             "nw-surface",
			Label:          "Package interface",
			Source:         src,
			Explanation:    "Library entry point and exported surface declared in package files.",
			Supports:       narration,
			Limit:          "Derived from package manifests and source exports without execution.",
			Confidence:     apimodel.Confident,
			EvidenceStatus: apimodel.EvidenceSupported,
			Visual: &apimodel.StoryVisual{
				Kind:  "comparison",
				Title: clipRunes("How you call it", 52),
				Lines: []string{clipRunes(inputLine, 76), clipRunes(outputLine, 76)},
				Focus: 2,
				Cue:   pickCue(narration, "dependency", spokenName),
			},
		}
		return makeBeatSection("nw-sec-surface", apimodel.SectionHow, "Package interface", claim)
	}
}

func buildFlowBeat(p *apimodel.RepoPreview, arch *apimodel.CodeArchitecture, commit string) (apimodel.Section, bool) {
	var lines []string
	var spokenParts []string
	src := primaryCodeSource(p, arch, commit)

	if arch != nil {
		for i, mod := range arch.Modules {
			if len(lines) >= 4 {
				break
			}
			label := mod.Path
			if mod.Role != "" {
				label = fmt.Sprintf("%s — %s", mod.Path, mod.Role)
			}
			lines = append(lines, clipRunes(label, 76))
			if i == 0 && mod.Path != "" {
				src = apimodel.Source{Kind: apimodel.SourceFile, Ref: mod.Path, URL: mod.URL}
			}
			if len(spokenParts) < 3 {
				name := SanitizeForSpeech(mod.Name)
				if name != "" {
					spokenParts = append(spokenParts, name)
				}
			}
		}
		if len(lines) < 2 {
			for _, ep := range arch.EntryPoints {
				if len(lines) >= 3 {
					break
				}
				if ep.Path != "" {
					lines = append(lines, clipRunes(ep.Path+" — "+ep.Label, 76))
					if len(spokenParts) < 3 {
						spokenParts = append(spokenParts, SanitizeForSpeech(path.Base(ep.Path)))
					}
				}
			}
		}
	}
	if len(lines) < 2 {
		lines = []string{
			clipRunes("Entry manifest & package configuration", 76),
			clipRunes("Core "+fallbackLang(p.Language)+" implementation modules", 76),
		}
		spokenParts = []string{"the package configuration", "the core implementation"}
	}

	pathDesc := strings.Join(spokenParts, ", then ")
	narration := SanitizeForSpeech(fmt.Sprintf("Inside the repository, work moves through %s. Each stage maps directly to commit pinned source folders.", pathDesc))
	claim := apimodel.Claim{
		ID:             "nw-flow",
		Label:          "How the pieces connect",
		Source:         src,
		Explanation:    "Primary code modules and entry points observed in the commit tree.",
		Supports:       narration,
		Limit:          "Module order reflects static repository layout; runtime call graphs were not executed.",
		Confidence:     apimodel.Confident,
		EvidenceStatus: apimodel.EvidenceSupported,
		Visual: &apimodel.StoryVisual{
			Kind:  "flow",
			Title: clipRunes("How it fits together", 52),
			Lines: lines,
			Focus: 2,
			Cue:   pickCue(narration, "moves through", "Inside"),
		},
	}
	return makeBeatSection("nw-sec-flow", apimodel.SectionStack, "How it works", claim)
}

func buildUnderTheHoodBeat(p *apimodel.RepoPreview, arch *apimodel.CodeArchitecture, in *Input, commit string) (apimodel.Section, bool) {
	// 1. Prefer verbatim non-README source file from sealed Input matching an entry point.
	if in != nil && len(in.Inspection.Files) > 0 {
		preferred := map[string]bool{}
		if arch != nil {
			for _, ep := range arch.EntryPoints {
				if ep.Path != "" {
					preferred[ep.Path] = true
				}
			}
		}
		var chosenPath, chosenContent string
		for _, f := range in.Inspection.Files {
			if isReadmeFilename(f.Path) || strings.TrimSpace(f.Content) == "" {
				continue
			}
			if preferred[f.Path] {
				chosenPath, chosenContent = f.Path, f.Content
				break
			}
			if chosenPath == "" {
				chosenPath, chosenContent = f.Path, f.Content
			}
		}
		if chosenPath != "" {
			if sec, ok := buildVerbatimSourceBeat(p.Slug, commit, chosenPath, chosenContent); ok {
				return sec, true
			}
		}
	}

	// 2. Next prefer non-README SourceTrace first block excerpt.
	if p.SourceTrace != nil && len(p.SourceTrace.Blocks) > 0 {
		blk := p.SourceTrace.Blocks[0]
		if !isReadmeFilename(blk.Path) && strings.TrimSpace(blk.Code) != "" {
			if sec, ok := buildVerbatimSourceBeat(p.Slug, commit, blk.Path, blk.Code); ok {
				return sec, true
			}
		}
	}

	// 3. Next prefer any non-README file claim with an excerpt already in RepoPreview.
	for _, s := range p.Sections {
		for _, c := range s.Claims {
			if c.Source.Kind == apimodel.SourceFile && !isReadmeFilename(c.Source.Ref) && strings.TrimSpace(c.Excerpt) != "" {
				if sec, ok := buildVerbatimSourceBeat(p.Slug, commit, c.Source.Ref, c.Excerpt); ok {
					return sec, true
				}
			}
		}
	}

	// 4. Grounded concept fallback citing the primary inspected file.
	src := primaryCodeSource(p, arch, commit)
	base := SanitizeForSpeech(path.Base(src.Ref))
	if base == "" || base == "." {
		base = "the main source file"
	}
	narration := SanitizeForSpeech(fmt.Sprintf("To inspect the implementation directly, start in %s. Every link in this walkthrough opens the exact commit pinned file on GitHub.", base))
	claim := apimodel.Claim{
		ID:             "nw-hood",
		Label:          "Where to read first",
		Source:         src,
		Explanation:    "Primary inspected entry file for reading the codebase.",
		Supports:       narration,
		Limit:          "Full file body was not embedded in this cached snapshot; open the source link to read it.",
		Confidence:     apimodel.Confident,
		EvidenceStatus: apimodel.EvidenceSupported,
		Visual: &apimodel.StoryVisual{
			Kind:  "concept",
			Title: clipRunes("Start reading here", 52),
			Lines: []string{clipRunes(src.Ref, 76), clipRunes("Commit-pinned source link ready below", 76)},
			Focus: 1,
			Cue:   pickCue(narration, "start in", "inspect"),
		},
	}
	return makeBeatSection("nw-sec-hood", apimodel.SectionHow, "Under the hood", claim)
}

func buildVerbatimSourceBeat(slug, commit, filePath, content string) (apimodel.Section, bool) {
	rawLines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	// Skip leading blank lines while tracking 1-based line numbers.
	startIdx := 0
	for startIdx < len(rawLines) && strings.TrimSpace(rawLines[startIdx]) == "" {
		startIdx++
	}
	if startIdx >= len(rawLines) {
		return apimodel.Section{}, false
	}
	var snippet []string
	totalBytes := 0
	for i := startIdx; i < len(rawLines) && len(snippet) < 5; i++ {
		line := rawLines[i]
		if totalBytes+len(line)+1 > 2000 {
			break
		}
		snippet = append(snippet, line)
		totalBytes += len(line) + 1
	}
	if len(snippet) == 0 {
		return apimodel.Section{}, false
	}
	excerpt := strings.Join(snippet, "\n")
	startLine := startIdx + 1
	endLine := startIdx + len(snippet)
	url := blobURL(slug, commit, filePath)
	if url != "" {
		url = fmt.Sprintf("%s#L%d-L%d", url, startLine, endLine)
	}
	spokenFile := SanitizeForSpeech(path.Base(filePath))
	narration := SanitizeForSpeech(fmt.Sprintf("Under the hood, here is a verbatim excerpt from %s. Tap read supporting source to jump straight to these exact lines on GitHub.", spokenFile))
	claim := apimodel.Claim{
		ID:             "nw-hood",
		Label:          "Under the hood: " + path.Base(filePath),
		Source:         apimodel.Source{Kind: apimodel.SourceFile, Ref: filePath, Lines: fmt.Sprintf("%d-%d", startLine, endLine), URL: url},
		Excerpt:        excerpt,
		Explanation:    "Verbatim lines taken from the inspected commit without modification.",
		Supports:       narration,
		Limit:          "Shown verbatim from static source inspection; code was not executed.",
		Confidence:     apimodel.Confident,
		EvidenceStatus: apimodel.EvidenceSupported,
		Visual: &apimodel.StoryVisual{
			Kind:  "source",
			Title: filePath,
			Lines: snippet,
			Focus: 1,
			Cue:   pickCue(narration, "verbatim excerpt", "Under the hood"),
		},
	}
	return makeBeatSection("nw-sec-hood", apimodel.SectionHow, "Under the hood", claim)
}

func buildReadinessBeat(p *apimodel.RepoPreview, commit string) (apimodel.Section, bool) {
	var lines []string
	var spokenCues []string

	if p.SetupSummary != nil {
		if p.SetupSummary.Command != "" {
			lines = append(lines, clipRunes(p.SetupSummary.Command, 76))
			spokenCues = append(spokenCues, "a declared setup command")
		}
		if p.SetupSummary.Runtime != "" {
			lines = append(lines, clipRunes("Runtime: "+p.SetupSummary.Runtime, 76))
			spokenCues = append(spokenCues, SanitizeForSpeech(p.SetupSummary.Runtime))
		}
	}
	if p.Readiness != nil {
		for _, sig := range p.Readiness.Signals {
			if sig.State == apimodel.ReadinessPass && len(lines) < 3 {
				lines = append(lines, clipRunes("✓ "+sig.Label, 76))
				if len(spokenCues) < 3 {
					spokenCues = append(spokenCues, SanitizeForSpeech(sig.Label))
				}
			}
		}
	}
	if len(lines) == 0 {
		lines = []string{"Inspect open issues and tests before cloning", "Commands are never auto-run by GitTok"}
		spokenCues = []string{"open issues and tests"}
	}

	visualKind := "concept"
	if p.SetupSummary != nil && p.SetupSummary.Command != "" {
		visualKind = "terminal"
	}

	summary := strings.Join(spokenCues, ", ")
	narration := SanitizeForSpeech(fmt.Sprintf("Before contributing, review %s. Commands were not run by GitTok, so verify local setup after cloning.", summary))

	src := apimodel.Source{Kind: apimodel.SourceMetadata, Ref: "readiness", URL: p.GitHubURL}
	if p.SetupSummary != nil && p.SetupSummary.SourceRef != "" {
		src = apimodel.Source{Kind: apimodel.SourceFile, Ref: p.SetupSummary.SourceRef, URL: blobURL(p.Slug, commit, p.SetupSummary.SourceRef)}
	}

	claim := apimodel.Claim{
		ID:             "nw-ready",
		Label:          "Contributor readiness",
		Source:         src,
		Explanation:    "Setup declarations and contributor readiness cues observed in metadata and source.",
		Supports:       narration,
		Limit:          "Commands and tests were not executed by GitTok.",
		Confidence:     apimodel.Confident,
		EvidenceStatus: apimodel.EvidenceSupported,
		Visual: &apimodel.StoryVisual{
			Kind:  visualKind,
			Title: clipRunes("Ready to contribute?", 52),
			Lines: lines,
			Focus: 1,
			Cue:   pickCue(narration, "Before contributing", "verify local setup"),
		},
	}
	return makeBeatSection("nw-sec-ready", apimodel.SectionSetup, "Ready to contribute?", claim)
}

func primaryCodeSource(p *apimodel.RepoPreview, arch *apimodel.CodeArchitecture, commit string) apimodel.Source {
	if arch != nil {
		if len(arch.EntryPoints) > 0 && arch.EntryPoints[0].Path != "" {
			ep := arch.EntryPoints[0]
			u := ep.URL
			if u == "" {
				u = blobURL(p.Slug, commit, ep.Path)
			}
			return apimodel.Source{Kind: apimodel.SourceFile, Ref: ep.Path, Lines: ep.Lines, URL: u}
		}
		if len(arch.Modules) > 0 && arch.Modules[0].Path != "" {
			m := arch.Modules[0]
			u := m.URL
			if u == "" {
				u = blobURL(p.Slug, commit, m.Path)
			}
			return apimodel.Source{Kind: apimodel.SourceFile, Ref: m.Path, URL: u}
		}
	}
	return apimodel.Source{Kind: apimodel.SourceMetadata, Ref: "repository", URL: p.GitHubURL}
}

func fallbackLang(lang string) string {
	if strings.TrimSpace(lang) == "" {
		return "source"
	}
	return lang
}
