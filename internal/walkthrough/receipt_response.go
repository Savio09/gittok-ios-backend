package walkthrough

import (
	"encoding/json"
	"errors"
)

const receiptPayloadDigestHeader = "GitTok-Receipt-SHA256"

var errReceiptResponseBounds = errors.New("walkthrough: receipt exceeds decoded response bounds")

// Serialize once before success headers. The complete public envelope shares
// the native byte, nesting, token and collection limits; fitting an artifact
// alone does not establish that its rendered receipt fits those same limits.
func encodeReceiptResponse(job Job) ([]byte, error) {
	var encoded []byte
	var err error
	if job.State == "ready" {
		encoded, err = encodeReadyJob(job)
	} else {
		encoded, err = json.Marshal(job)
		if err == nil {
			encoded = append(encoded, '\n')
		}
	}
	if err != nil {
		return nil, err
	}
	if len(encoded) > maxPublicResponseBytes || !boundedArtifactJSON(encoded) {
		return nil, errReceiptResponseBounds
	}
	return encoded, nil
}
