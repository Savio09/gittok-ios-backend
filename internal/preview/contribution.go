package preview

import (
	"context"
	"fmt"
	"path"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/crawler"
)

const contributionUnavailable = "Contribution guidance is unavailable in the inspected sources."
const maxContributionDocuments = 2
const maxContributionExcerptBytes = 512

func contributionPriority(p string) int {
	switch {
	case path.Dir(p) == ".":
		return 0
	case strings.HasPrefix(p, ".github/"):
		return 1
	case strings.HasPrefix(p, "docs/"):
		return 2
	default:
		return 3
	}
}

// Acquired bytes are the authority, not a tree listing or a guessed link.
// Canonical selection/fetch excludes symlinks and non-files before acquisition;
// Inspection has no mode metadata with which to reconstruct that decision.
func contributionCandidates(ctx context.Context, in Input) []candidate {
	if ctx.Err() != nil || in.Coverage.IdentityUnverified || in.Coverage.AnalysisIncomplete {
		return nil
	}
	counts := map[string]int{}
	for _, f := range in.Inspection.Files {
		counts[f.Path]++
	}
	for _, u := range in.Inspection.Unavailable {
		counts[u.Path]++
	}
	var files []crawler.SourceFile
	for _, f := range in.Inspection.Files {
		if ctx.Err() != nil {
			return nil
		}
		if counts[f.Path] == 1 && crawler.InstructionDocument(f.Path) != crawler.DocumentNone {
			files = append(files, f)
		}
	}
	sort.Slice(files, func(i, j int) bool {
		a, b := files[i].Path, files[j].Path
		if contributionPriority(a) != contributionPriority(b) {
			return contributionPriority(a) < contributionPriority(b)
		}
		if strings.Count(a, "/") != strings.Count(b, "/") {
			return strings.Count(a, "/") < strings.Count(b, "/")
		}
		return a < b
	})
	var out []candidate
	for _, f := range files {
		if ctx.Err() != nil {
			return nil
		}
		// A whole-file reference deliberately has no span; empty documents cannot
		// supply a zero-length quote. fileSource also checks path/ref, unique read evidence and content refusal.
		source, _, err := fileSource(in, crawler.Witness{Path: f.Path})
		if err != nil {
			continue
		}
		excerpt := ""
		if witness, ok := contributionParagraph(ctx, f); ok {
			source, excerpt, err = fileSource(in, witness)
			if err != nil {
				continue
			}
		}
		label := "Contribution document"
		switch crawler.InstructionDocument(f.Path) {
		case crawler.DocumentArchitecture:
			label = "Architecture document"
		case crawler.DocumentSetup:
			label = "Setup document"
		case crawler.DocumentTesting:
			label = "Testing document"
		}
		claim := apimodel.Claim{Label: label, Source: source, Excerpt: excerpt, EvidenceStatus: apimodel.EvidenceSupported, Confidence: apimodel.Confident, Explanation: fmt.Sprintf("The document %q was present in the inspected source.", f.Path), Supports: "The presence of this named document at the cited revision.", Limit: "Its instructions were not executed or verified; this document's path does not establish repository-wide applicability."}
		if excerpt != "" {
			claim.Explanation = fmt.Sprintf("The inspected document %q states: %q.", f.Path, excerpt)
			claim.Supports = "An attributed passage from this document at the cited revision."
		} else {
			claim.Limit += " No guidance passage was retained from the inspected content."
		}
		if !contributionReadConsistent(f) {
			claim.Limit += " The retained size/read state is inconsistent; no complete passage is established."
		}
		if f.Truncated {
			claim.Limit += " This is a partial read; the unread remainder was not inspected."
		}
		out = append(out, candidate{section: apimodel.SectionDecision, claim: claim, tier: tierPurpose, round: len(out), contribution: true})
	}
	// Validate before choosing: refused content must not consume a document slot.
	var selected []candidate
	used := make([]bool, len(out))
	families := map[crawler.InstructionDocumentFamily]bool{}
	take := func(i int) {
		c := out[i]
		c.round = len(selected)
		selected = append(selected, c)
		used[i] = true
		families[crawler.InstructionDocument(c.claim.Source.Ref)] = true
	}
	for i, c := range out {
		if crawler.IsContributionDocument(c.claim.Source.Ref) {
			take(i)
			break
		}
	}
	for i, c := range out {
		family := crawler.InstructionDocument(c.claim.Source.Ref)
		if len(selected) < maxContributionDocuments && !families[family] && family != crawler.DocumentContribution {
			take(i)
		}
	}
	for i := range out {
		if len(selected) < maxContributionDocuments && !used[i] {
			take(i)
		}
	}
	return selected
}

func contributionReadConsistent(f crawler.SourceFile) bool {
	return f.Size >= len(f.Content) && (!f.Truncated && f.Size == len(f.Content) || f.Truncated && f.Size > len(f.Content))
}

// Quote only a complete paragraph of retained author prose. A newline or a
// sentence-ending punctuation mark cannot close a truncated paragraph. This
// bounded extractor does not interpret commands, links, or Markdown semantics.
func contributionParagraph(ctx context.Context, f crawler.SourceFile) (crawler.Witness, bool) {
	if !contributionReadConsistent(f) || !utf8.ValidString(f.Content) {
		return crawler.Witness{}, false
	}
	start, end := -1, 0
	finish := func() (crawler.Witness, bool) {
		if start < 0 || end <= start || end-start > maxContributionExcerptBytes {
			return crawler.Witness{}, false
		}
		return crawler.Witness{Kind: crawler.WitnessSpan, Path: f.Path, Start: start, End: end, Quote: f.Content[start:end]}, true
	}
	var fence byte
	fenceLength := 0
	for offset := 0; offset < len(f.Content); {
		if ctx.Err() != nil {
			return crawler.Witness{}, false
		}
		stop := len(f.Content)
		if n := strings.IndexByte(f.Content[offset:], '\n'); n >= 0 {
			stop = offset + n + 1
		}
		line := f.Content[offset:stop]
		text := strings.TrimSpace(line)
		marker := byte(0)
		n := 0
		if len(text) > 0 && (text[0] == '`' || text[0] == '~') {
			marker = text[0]
			for n < len(text) && text[n] == marker {
				n++
			}
			if n < 3 {
				marker = 0
			}
		}
		// Prefixed/container fences need Markdown parsing we do not perform.
		// Keep the document link, without treating their contents as prose.
		if marker == 0 && (strings.Contains(text, "```") || strings.Contains(text, "~~~")) {
			return crawler.Witness{}, false
		}
		if fence != 0 {
			if marker == fence && n >= fenceLength && strings.TrimSpace(text[n:]) == "" {
				fence = 0
			}
			offset = stop
			continue
		}
		// HTML blocks and RST directives can contain unindented or lightly
		// indented non-prose. Without parsing their extent, retain only the link.
		if strings.HasPrefix(text, "<") || strings.HasPrefix(text, ".. ") {
			return crawler.Witness{}, false
		}
		// Setext underlines make the preceding line a heading, not a paragraph.
		underline := text != "" && (strings.Trim(text, "=") == "" || strings.Trim(text, "-") == "")
		if underline {
			start, end = -1, 0
			offset = stop
			continue
		}
		hashes := 0
		for hashes < len(text) && text[hashes] == '#' {
			hashes++
		}
		completeLine := !f.Truncated || strings.HasSuffix(line, "\n")
		heading := hashes > 0 && hashes <= 6 && (hashes < len(text) && (text[hashes] == ' ' || text[hashes] == '\t') || hashes == len(text) && completeLine)
		boundary := text == "" && completeLine || heading || marker != 0
		excluded := strings.HasPrefix(line, "    ") || strings.HasPrefix(line, "\t") || strings.HasPrefix(text, "[!") || strings.HasPrefix(text, "![")
		if boundary || excluded {
			if w, ok := finish(); boundary && ok {
				return w, true
			}
			start, end = -1, 0
			if marker != 0 {
				fence, fenceLength = marker, n
			}
		} else {
			if start < 0 {
				start = offset
			}
			end = offset + len(strings.TrimRight(line, "\r\n"))
		}
		offset = stop
	}
	if !f.Truncated {
		return finish()
	}
	return crawler.Witness{}, false
}

// Availability follows the validated claims that survived the shared budget,
// never filenames or candidates that failed source validation or selection.
func contributionSection(selected []candidate) apimodel.Section {
	section := apimodel.Section{Kind: apimodel.SectionDecision, Title: "Contribution documents", Body: contributionUnavailable, EvidenceMode: apimodel.NotExecuted}
	passage := false
	for _, c := range selected {
		if c.contribution {
			section.Claims = append(section.Claims, c.claim)
			passage = passage || c.claim.Excerpt != ""
		}
	}
	if len(section.Claims) > 0 {
		section.Body = "The linked documents are source evidence. Their guidance and applicability have not been verified."
		if !passage {
			section.Body = "The documents are linked, but no guidance passage was retained from the inspected content."
		}
	}
	return section
}
