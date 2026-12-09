package walkthrough

import (
	"strings"
	"unicode/utf8"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
)

// artifactInputs is the schema-2 storage shape, not the public reviewed draft.
// Exact quote bytes already occur in Bundle; offsets avoid persisting them for
// every citation. Any change to these fields needs an artifact schema review.
type artifactInputs struct {
	Bundle Bundle        `json:"bundle"`
	Draft  artifactDraft `json:"draft"`
	Review Review        `json:"review"`
}
type artifactDraft struct {
	Statements []artifactStatement `json:"statements"`
	Scenes     []Scene             `json:"scenes"`
}
type artifactStatement struct {
	ID      string                `json:"id"`
	Kind    string                `json:"kind"`
	Text    string                `json:"text"`
	Sources []artifactCitation    `json:"sources"`
	Limit   string                `json:"limit"`
	Visual  *apimodel.StoryVisual `json:"visual,omitempty"`
}
type artifactCitation struct {
	FileID     string `json:"file_id"`
	StartLine  int    `json:"start_line"`
	EndLine    int    `json:"end_line"`
	ByteOffset int64  `json:"byte_offset"`
	ByteLength int64  `json:"byte_length"`
}

// compactArtifactInputs is called only after rerunning Accept. Record the first
// match within the original validated span; do not replace a substring quote
// with whole lines or reinterpret byte offsets as Unicode character offsets.
func compactArtifactInputs(inputs acceptanceInputs) (artifactInputs, error) {
	files, err := validateBundle(inputs.Bundle)
	if err != nil {
		return artifactInputs{}, errArtifact
	}
	out := artifactInputs{Bundle: inputs.Bundle, Review: inputs.Review, Draft: artifactDraft{Scenes: inputs.Draft.Scenes}}
	starts := make(map[string][]int)
	for _, statement := range inputs.Draft.Statements {
		stored := artifactStatement{ID: statement.ID, Kind: statement.Kind, Text: statement.Text, Limit: statement.Limit, Visual: statement.Visual}
		for _, citation := range statement.Sources {
			file, ok := files[citation.FileID]
			if !ok {
				return artifactInputs{}, errArtifact
			}
			lines, ok := starts[file.ID]
			if !ok {
				lines = sourceLineStarts(file.Content)
				starts[file.ID] = lines
			}
			if !validCitation(file.Content, citation, lines) {
				return artifactInputs{}, errArtifact
			}
			start, end, ok := artifactCitationSpan(file.Content, citation.StartLine, citation.EndLine, lines)
			if !ok {
				return artifactInputs{}, errArtifact
			}
			offset := strings.Index(file.Content[start:end], citation.Quote)
			if offset < 0 {
				return artifactInputs{}, errArtifact
			}
			stored.Sources = append(stored.Sources, artifactCitation{FileID: citation.FileID, StartLine: citation.StartLine, EndLine: citation.EndLine, ByteOffset: int64(start + offset), ByteLength: int64(len(citation.Quote))})
		}
		out.Draft.Statements = append(out.Draft.Statements, stored)
	}
	return out, nil
}

// expandArtifactInputs validates references before slicing. It never searches
// for alternative text, repairs offsets or changes the recorded line span.
// The reconstructed public inputs must still pass all unchanged Accept gates.
func expandArtifactInputs(stored artifactInputs) (acceptanceInputs, error) {
	files, err := validateBundle(stored.Bundle)
	if err != nil {
		return acceptanceInputs{}, errArtifact
	}
	if len(stored.Draft.Statements) == 0 || len(stored.Draft.Statements) > maxStatements || len(stored.Draft.Scenes) == 0 || len(stored.Draft.Scenes) > maxScenes || len(stored.Review.Decisions) > maxStatements {
		return acceptanceInputs{}, errArtifact
	}
	inputs := acceptanceInputs{Bundle: stored.Bundle, Review: stored.Review, Draft: Draft{Scenes: stored.Draft.Scenes}}
	starts := make(map[string][]int)
	for _, statement := range stored.Draft.Statements {
		if len(statement.Sources) == 0 || len(statement.Sources) > maxSources {
			return acceptanceInputs{}, errArtifact
		}
		expanded := Statement{ID: statement.ID, Kind: statement.Kind, Text: statement.Text, Limit: statement.Limit, Visual: statement.Visual}
		for _, ref := range statement.Sources {
			file, ok := files[ref.FileID]
			if !ok {
				return acceptanceInputs{}, errArtifact
			}
			lines, ok := starts[file.ID]
			if !ok {
				lines = sourceLineStarts(file.Content)
				starts[file.ID] = lines
			}
			spanStart, spanEnd, ok := artifactCitationSpan(file.Content, ref.StartLine, ref.EndLine, lines)
			if !ok {
				return acceptanceInputs{}, errArtifact
			}
			// Subtract before adding: even hostile MaxInt64 values cannot overflow.
			size := int64(len(file.Content))
			if ref.ByteOffset < 0 || ref.ByteLength <= 0 || ref.ByteLength > size || ref.ByteOffset > size-ref.ByteLength {
				return acceptanceInputs{}, errArtifact
			}
			end := ref.ByteOffset + ref.ByteLength
			if ref.ByteOffset < int64(spanStart) || end > int64(spanEnd) {
				return acceptanceInputs{}, errArtifact
			}
			if !utf8.RuneStart(file.Content[int(ref.ByteOffset)]) || (end < size && !utf8.RuneStart(file.Content[int(end)])) {
				return acceptanceInputs{}, errArtifact
			}
			citation := Citation{FileID: ref.FileID, StartLine: ref.StartLine, EndLine: ref.EndLine, Quote: file.Content[int(ref.ByteOffset):int(end)]}
			if !validCitation(file.Content, citation, lines) {
				return acceptanceInputs{}, errArtifact
			}
			expanded.Sources = append(expanded.Sources, citation)
		}
		inputs.Draft.Statements = append(inputs.Draft.Statements, expanded)
	}
	return inputs, nil
}

func artifactCitationSpan(content string, startLine, endLine int, starts []int) (int, int, bool) {
	if startLine < 1 || endLine < startLine || endLine-startLine >= maxSpanLines || endLine > len(starts) {
		return 0, 0, false
	}
	end := len(content)
	if endLine < len(starts) {
		end = starts[endLine]
	}
	return starts[startLine-1], end, true
}
