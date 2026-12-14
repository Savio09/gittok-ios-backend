package walkthrough

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/preview"
)

var (
	errPublicReadyJob      = errors.New("walkthrough: invalid ready response")
	errPublicRemainderSize = errors.New("walkthrough: public response remainder byte limit exceeded")
	errPublicResponseSize  = errors.New("walkthrough: public response byte limit exceeded")
)

type publicResponseSize struct {
	SectionsBytes  int
	RemainderBytes int
	ResponseBytes  int
}

// projectPreviewFrame selects the intended source frame before semantic review.
// A present selected snapshot or acquisition record must validate; invalid
// context cannot shrink into metadata-only. The projection grants no acceptance,
// verification, freshness or publication authority. Callers must freeze the
// selection and render-affecting inputs and independently enforce policy/expiry.
func projectPreviewFrame(b Bundle, selected *analysis.SourceSnapshot, observedAt time.Time) (apimodel.RepoPreview, compositionDisposition, error) {
	if observedAt.IsZero() {
		return apimodel.RepoPreview{}, "", errArtifact
	}
	var input preview.Input
	disposition := compositionMetadataOnly
	if selected == nil && b.provenance != nil {
		in, err := sourceFromBundle(b, observedAt)
		if err != nil {
			return apimodel.RepoPreview{}, "", err
		}
		input, disposition = in, compositionLimitedStorySource
	} else {
		if _, err := validateBundle(b); err != nil {
			return apimodel.RepoPreview{}, "", err
		}
		if p := b.provenance; p != nil {
			if !p.Listed {
				return apimodel.RepoPreview{}, "", errArtifact
			}
			if err := validateSourceProvenance(p, b, observedAt, false); err != nil {
				return apimodel.RepoPreview{}, "", err
			}
		}
		if selected != nil {
			in, err := selectedPreviewInput(selected, b.Identity, observedAt)
			if err != nil {
				return apimodel.RepoPreview{}, "", err
			}
			input, disposition = in, compositionMatchedSource
		}
	}
	return composeFrame(b.Identity, input, disposition), disposition, nil
}

// measureReadyJob counts the actual ready-response schema, escaping and newline.
// Narrative and context come from their bounded builders; this measures bytes,
// not semantic validity or publication authority. Concurrent mutation is unsupported.
func measureReadyJob(job Job) (publicResponseSize, error) {
	if !validArtifactID(job.ID) || job.State != "ready" || job.PollAfterMS != 0 || job.Stage != "" || job.Message != "" || job.Preview == nil || len(job.Preview.Sections) == 0 || len(job.Preview.Sections) > maxScenes {
		return publicResponseSize{}, errPublicReadyJob
	}
	sectionsBytes := 2
	for i, section := range job.Preview.Sections {
		next, err := addRenderedSectionBytes(sectionsBytes, i, section)
		if err != nil {
			return publicResponseSize{}, err
		}
		sectionsBytes = next
	}
	// A nonempty size witness preserves the real omitempty behavior and field
	// framing. Subtract its actual encoded array, leaving exactly the remainder.
	// No Accepted, Review, or hand-maintained JSON schema is fabricated.
	frame := *job.Preview
	frame.Sections = []apimodel.Section{{}}
	witness := job
	witness.Preview = &frame
	raw, err := json.Marshal(witness)
	if err != nil {
		return publicResponseSize{}, err
	}
	array, err := json.Marshal(frame.Sections)
	if err != nil {
		return publicResponseSize{}, err
	}
	remainder := len(raw) - len(array) + 1 // json.Encoder.Encode terminates with '\n'.
	size := publicResponseSize{SectionsBytes: sectionsBytes, RemainderBytes: remainder, ResponseBytes: sectionsBytes + remainder}
	if size.ResponseBytes > maxPublicResponseBytes {
		return size, errPublicResponseSize
	}
	if remainder > maxPublicRemainderBytes {
		return size, errPublicRemainderSize
	}
	return size, nil
}

// encodeReadyJob returns complete checked bytes for use before writing headers
// or granting publication. A refused response returns no partial bytes.
func encodeReadyJob(job Job) ([]byte, error) {
	size, err := measureReadyJob(job)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(job)
	if err != nil {
		return nil, err
	}
	if len(raw)+1 != size.ResponseBytes || len(raw)+1 > maxPublicResponseBytes {
		return nil, errPublicResponseSize
	}
	return append(raw, '\n'), nil
}
