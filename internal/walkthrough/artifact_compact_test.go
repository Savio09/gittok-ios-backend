package walkthrough

import (
	"bytes"
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
)

func TestArtifactCompactQuotesPreserveExactAcceptance(t *testing.T) {
	cases := []struct {
		name, content, quote string
		start, end           int
		truncated, visual    bool
		offset               int64
		secondQuote          string
		secondOffset         int64
	}{
		{name: "substring", offset: 7, content: "prefix needle suffix\n", quote: "needle", start: 1, end: 1},
		{name: "repeated first occurrence", content: "needle needle needle\n", quote: "needle", start: 1, end: 1},
		{name: "overlapping occurrences", secondQuote: "bab", secondOffset: 1, content: "ababa\n", quote: "aba", start: 1, end: 1},
		{name: "unicode bytes", offset: 10, content: "α before 猫🙂 after\n", quote: "猫🙂", start: 1, end: 1},
		{name: "cross line substring", offset: 7, content: "prefix needle\nnext suffix\n", quote: "needle\nnext", start: 1, end: 2},
		{name: "span excludes earlier match", offset: 14, content: "needle\nprefix needle suffix\n", quote: "needle", start: 2, end: 2},
		{name: "retained clipped prefix", offset: 7, content: "prefix needle clipped", quote: "needle", start: 1, end: 1, truncated: true},
		{name: "CRLF exact source visual", content: "\tpackage main\r\nfunc main() {}\r\n", quote: "\tpackage main\r", start: 1, end: 1, visual: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, d, r := artifactInputsFixture()
			b.Files[0].Content = tc.content
			b.Files[0].Truncated = tc.truncated
			for i := range d.Statements {
				c := Citation{FileID: b.Files[0].ID, StartLine: tc.start, EndLine: tc.end, Quote: tc.quote}
				d.Statements[i].Sources = []Citation{c, c}
				if tc.secondQuote != "" {
					d.Statements[i].Sources[1].Quote = tc.secondQuote
				}
				if tc.visual {
					d.Statements[i].Visual = &apimodel.StoryVisual{Kind: "source", Cue: "Fixture"}
				}
			}
			d.Statements[0].Limit = "Within the retained source."
			unused := d.Statements[0]
			unused.ID = "unused"
			unused.Kind = "design"
			unused.Visual = nil
			d.Statements = append(d.Statements, unused)
			r.Decisions = append(r.Decisions, Decision{StatementID: "unused", Accepted: false, Reason: "Not selected."})
			a, err := Accept(b, d, r)
			if err != nil {
				t.Fatal(err)
			}
			original, _ := json.Marshal(a.capsule.inputs)
			options := artifactOptionsFixture(a)
			encoded, ref, err := encodeAcceptedArtifact(a, options)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(encoded, []byte(`"quote":`)) {
				t.Fatal("artifact still duplicates exact quote strings")
			}
			if !bytes.Contains(encoded, []byte(`"byte_offset":`)) || !bytes.Contains(encoded, []byte(`"byte_length":`)) {
				t.Fatal("compact source reference absent")
			}
			var envelope artifactEnvelope
			if err := json.Unmarshal(encoded, &envelope); err != nil {
				t.Fatal(err)
			}
			for _, statement := range envelope.Payload.Inputs.Draft.Statements {
				for i, citation := range statement.Sources {
					offset, quote := tc.offset, tc.quote
					if i == 1 && tc.secondQuote != "" {
						offset, quote = tc.secondOffset, tc.secondQuote
					}
					if citation.ByteOffset != offset || citation.ByteLength != int64(len(quote)) {
						t.Fatalf("not the exact first span-local byte match: %+v", citation)
					}
				}
			}
			restored, err := restoreAcceptedArtifact(encoded, ref, options.Descriptor, a.capsule.acceptedAt)
			if err != nil {
				t.Fatal(err)
			}
			got, _ := json.Marshal(restored.Accepted.capsule.inputs)
			if !bytes.Equal(got, original) || restored.Accepted.ID() != a.ID() || !reflect.DeepEqual(restored.Accepted.Sections(), a.Sections()) {
				t.Fatal("compact storage changed quote, reviewed inputs, visual or story ID")
			}
			unchanged, _ := json.Marshal(a.capsule.inputs)
			if !bytes.Equal(unchanged, original) {
				t.Fatal("encoding mutated public acceptance capsule")
			}
			again, againRef, err := encodeAcceptedArtifact(restored.Accepted, options)
			if err != nil || !bytes.Equal(again, encoded) || againRef != ref {
				t.Fatal("compact encoding is not deterministic", err)
			}
		})
	}
}

func TestArtifactCompactEncodingRemovesRepeatedQuoteBytes(t *testing.T) {
	b, d, r := artifactInputsFixture()
	quote := strings.Repeat("<", 1000)
	b.Files[0].Content = "prefix " + quote + " suffix\n"
	for i := range d.Statements {
		d.Statements[i].Sources = nil
		for j := 0; j < maxSources; j++ {
			d.Statements[i].Sources = append(d.Statements[i].Sources, Citation{FileID: "src", StartLine: 1, EndLine: 1, Quote: quote})
		}
	}
	a, err := Accept(b, d, r)
	if err != nil {
		t.Fatal(err)
	}
	full, _ := json.Marshal(a.capsule.inputs)
	options := artifactOptionsFixture(a)
	encoded, ref, err := encodeAcceptedArtifact(a, options)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded)*4 >= len(full) {
		t.Fatalf("compact envelope did not remove repeated quote bytes: envelope=%d full inputs=%d", len(encoded), len(full))
	}
	restored, err := restoreAcceptedArtifact(encoded, ref, options.Descriptor, a.capsule.acceptedAt)
	if err != nil || restored.Accepted.ID() != a.ID() {
		t.Fatal("size reduction changed acceptance", err)
	}
	t.Logf("compact complete envelope %d bytes; original full captured inputs %d bytes", len(encoded), len(full))
}

func TestArtifactCompactRejectsInvalidReferencesAfterRecomputedChecksum(t *testing.T) {
	b, d, r := artifactInputsFixture()
	b.Files[0].Content = "before 猫🙂 after\nnext needle\n"
	for i := range d.Statements {
		d.Statements[i].Sources[0] = Citation{FileID: "src", StartLine: 1, EndLine: 1, Quote: "猫🙂"}
	}
	a, err := Accept(b, d, r)
	if err != nil {
		t.Fatal(err)
	}
	options := artifactOptionsFixture(a)
	encoded, ref, err := encodeAcceptedArtifact(a, options)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(*artifactCitation){
		"unknown file":        func(c *artifactCitation) { c.FileID = "unknown" },
		"negative offset":     func(c *artifactCitation) { c.ByteOffset = -1 },
		"zero length":         func(c *artifactCitation) { c.ByteLength = 0 },
		"negative length":     func(c *artifactCitation) { c.ByteLength = -1 },
		"overflow offset":     func(c *artifactCitation) { c.ByteOffset = math.MaxInt64 },
		"overflow length":     func(c *artifactCitation) { c.ByteLength = math.MaxInt64 },
		"offset at EOF":       func(c *artifactCitation) { c.ByteOffset = int64(len(b.Files[0].Content)); c.ByteLength = 1 },
		"end beyond EOF":      func(c *artifactCitation) { c.ByteOffset = int64(len(b.Files[0].Content) - 1); c.ByteLength = 2 },
		"UTF8 start split":    func(c *artifactCitation) { c.ByteOffset++; c.ByteLength-- },
		"UTF8 end split":      func(c *artifactCitation) { c.ByteLength = 1 },
		"outside span before": func(c *artifactCitation) { c.StartLine = 2; c.EndLine = 2 },
		"outside span after": func(c *artifactCitation) {
			c.ByteOffset = int64(strings.Index(b.Files[0].Content, "needle"))
			c.ByteLength = 6
		},
		"zero start line":      func(c *artifactCitation) { c.StartLine = 0 },
		"negative end line":    func(c *artifactCitation) { c.EndLine = -1 },
		"end before start":     func(c *artifactCitation) { c.StartLine = 2 },
		"end beyond lines":     func(c *artifactCitation) { c.EndLine = 3 },
		"maximum line integer": func(c *artifactCitation) { c.StartLine = math.MaxInt; c.EndLine = math.MaxInt },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			var envelope artifactEnvelope
			if err := json.Unmarshal(encoded, &envelope); err != nil {
				t.Fatal(err)
			}
			mutate(&envelope.Payload.Inputs.Draft.Statements[0].Sources[0])
			if _, err := expandArtifactInputs(envelope.Payload.Inputs); err == nil {
				t.Fatal("invalid source reference reconstructed")
			}
			raw, _ := json.Marshal(envelope.Payload)
			envelope.SHA256 = sha256Digest(raw)
			expected := ref
			expected.PayloadSHA256 = envelope.SHA256
			forged, _ := json.Marshal(envelope)
			if _, err := restoreAcceptedArtifact(forged, expected, options.Descriptor, a.capsule.acceptedAt); err == nil {
				t.Fatal("invalid source reference bypassed restore")
			}
		})
	}
	// A different valid substring still changes the original accepted story.
	var changed artifactEnvelope
	_ = json.Unmarshal(encoded, &changed)
	changed.Payload.Inputs.Draft.Statements[0].Sources[0].ByteOffset = 0
	changed.Payload.Inputs.Draft.Statements[0].Sources[0].ByteLength = 1
	raw, _ := json.Marshal(changed.Payload)
	changed.SHA256 = sha256Digest(raw)
	expected := ref
	expected.PayloadSHA256 = changed.SHA256
	forged, _ := json.Marshal(changed)
	if _, err := restoreAcceptedArtifact(forged, expected, options.Descriptor, a.capsule.acceptedAt); err == nil {
		t.Fatal("different valid quote retained the old story identity")
	}
}

func TestArtifactCompactRejectsLegacySchemaAndNonIntegerEncoding(t *testing.T) {
	b, d, r := artifactInputsFixture()
	a, err := Accept(b, d, r)
	if err != nil {
		t.Fatal(err)
	}
	options := artifactOptionsFixture(a)
	data, ref, err := encodeAcceptedArtifact(a, options)
	if err != nil {
		t.Fatal(err)
	}
	if artifactSchemaVersion != 3 {
		t.Fatal("schema-1 full-quote encoding must have an explicit versioned successor")
	}
	var rawEnvelope struct {
		Version int             `json:"version"`
		Payload json.RawMessage `json:"payload"`
		SHA256  string          `json:"sha256"`
	}
	if err := json.Unmarshal(data, &rawEnvelope); err != nil {
		t.Fatal(err)
	}
	control, _ := json.Marshal(rawEnvelope)
	if !bytes.Equal(control, data) {
		t.Fatal("raw-number fixture changed canonical order")
	}
	for _, field := range []string{"byte_offset", "byte_length"} {
		for _, value := range []string{"1.0", "1e0", "9223372036854775808", "-9223372036854775809", "null", "\"1\""} {
			t.Run(field+"="+value, func(t *testing.T) {
				// Preserve the original canonical field order while changing only this raw
				// number token, so rejection cannot be attributed to map key reordering.
				forged := rawEnvelope
				prefix := []byte(`"` + field + `":`)
				pos := bytes.Index(forged.Payload, prefix)
				if pos < 0 {
					t.Fatal("missing compact field")
				}
				start := pos + len(prefix)
				end := start
				for end < len(forged.Payload) && forged.Payload[end] >= '0' && forged.Payload[end] <= '9' {
					end++
				}
				payload := append([]byte(nil), forged.Payload[:start]...)
				payload = append(payload, []byte(value)...)
				payload = append(payload, forged.Payload[end:]...)
				forged.Payload = payload
				forged.SHA256 = sha256Digest(payload)
				encoded, err := json.Marshal(forged)
				if err != nil {
					t.Fatal(err)
				}
				expected := ref
				expected.PayloadSHA256 = forged.SHA256
				if _, err := restoreAcceptedArtifact(encoded, expected, options.Descriptor, a.capsule.acceptedAt); err == nil {
					t.Fatal("non-integer compact reference accepted")
				}
			})
		}
	}

	var legacy artifactEnvelope
	_ = json.Unmarshal(data, &legacy)
	legacy.Version = 1
	old, _ := json.Marshal(legacy)
	if _, err := restoreAcceptedArtifact(old, ref, options.Descriptor, a.capsule.acceptedAt); err == nil {
		t.Fatal("old schema silently reinterpreted")
	}
	oldOptions := options
	oldOptions.Descriptor.ArtifactSchema = 1
	if _, _, err := encodeAcceptedArtifact(a, oldOptions); err == nil {
		t.Fatal("new encoding accepted old compatibility descriptor")
	}
	oldKey, _ := contentIdentityKey(oldOptions.Descriptor)
	if oldKey == ref.ContentKey {
		t.Fatal("schema bump did not change the compatibility key")
	}
	mixedEnvelope := rawEnvelope
	mixedEnvelope.Payload = bytes.Replace(rawEnvelope.Payload, []byte(`"byte_offset":0`), []byte(`"quote":"package main","byte_offset":0`), 1)
	if bytes.Equal(mixedEnvelope.Payload, rawEnvelope.Payload) {
		t.Fatal("legacy quote probe did not change payload")
	}
	mixedEnvelope.SHA256 = sha256Digest(mixedEnvelope.Payload)
	mixed, _ := json.Marshal(mixedEnvelope)
	expected := ref
	expected.PayloadSHA256 = mixedEnvelope.SHA256
	if _, err := restoreAcceptedArtifact(mixed, expected, options.Descriptor, a.capsule.acceptedAt); err == nil {
		t.Fatal("legacy quote field accepted in compact schema")
	}

}

func TestArtifactCompactSpanAndQuoteLimitsRemainUnchanged(t *testing.T) {
	b, d, r := artifactInputsFixture()
	b.Files[0].Content = strings.Repeat("needle\n", 31)
	for i := range d.Statements {
		d.Statements[i].Sources[0] = Citation{FileID: "src", StartLine: 1, EndLine: maxSpanLines, Quote: "needle"}
	}
	a, err := Accept(b, d, r)
	if err != nil {
		t.Fatal(err)
	}
	options := artifactOptionsFixture(a)
	encoded, ref, err := encodeAcceptedArtifact(a, options)
	if err != nil {
		t.Fatal(err)
	}
	var envelope artifactEnvelope
	_ = json.Unmarshal(encoded, &envelope)
	envelope.Payload.Inputs.Draft.Statements[0].Sources[0].EndLine = maxSpanLines + 1
	if _, err := expandArtifactInputs(envelope.Payload.Inputs); err == nil {
		t.Fatal("compact reference enlarged the accepted span ceiling")
	}
	if _, err := restoreAcceptedArtifact(encoded, ref, options.Descriptor, a.capsule.acceptedAt); err != nil {
		t.Fatal("maximum valid span refused", err)
	}
	b.Files[0].Content = strings.Repeat("x", maxQuoteChars+1)
	for i := range d.Statements {
		d.Statements[i].Sources[0] = Citation{FileID: "src", StartLine: 1, EndLine: 1, Quote: "x"}
	}
	a, err = Accept(b, d, r)
	if err != nil {
		t.Fatal(err)
	}
	options = artifactOptionsFixture(a)
	encoded, _, err = encodeAcceptedArtifact(a, options)
	if err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(encoded, &envelope)
	envelope.Payload.Inputs.Draft.Statements[0].Sources[0].ByteLength = maxQuoteChars + 1
	if _, err := expandArtifactInputs(envelope.Payload.Inputs); err == nil {
		t.Fatal("compact reference bypassed quote size ceiling")
	}
}
