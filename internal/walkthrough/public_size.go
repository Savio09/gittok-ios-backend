package walkthrough

import (
	"encoding/json"
	"errors"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
)

const (
	maxPublicResponseBytes   = 8 << 20
	maxRenderedSectionsBytes = 7 << 20
	// Reserved for context, metadata, duplicated description and the Job envelope.
	// This reservation alone does not enforce the complete response limit.
	maxPublicRemainderBytes = maxPublicResponseBytes - maxRenderedSectionsBytes
)

var errRenderedSectionsSize = errors.New("walkthrough: rendered sections byte limit exceeded")

// addRenderedSectionBytes measures the real JSON escaping and framing. The
// caller validates structural limits first, so at most one bounded scene is
// encoded beyond the budget; an oversized whole story is never materialized.
func addRenderedSectionBytes(used, preceding int, section apimodel.Section) (int, error) {
	raw, err := json.Marshal(section)
	if err != nil {
		return 0, err
	}
	comma := 0
	if preceding > 0 {
		comma = 1
	}
	if len(raw) > maxRenderedSectionsBytes-used-comma {
		return 0, errRenderedSectionsSize
	}
	return used + comma + len(raw), nil
}
