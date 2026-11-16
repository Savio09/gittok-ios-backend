package walkthrough

import (
	"bytes"
	"encoding/json"
	"io"
)

const successorAdviceDigestHeader = "GitTok-Action-Advice-SHA256"

func readSuccessorAdviceBody(body io.ReadCloser) (int64, error) {
	if body == nil {
		return 0, errIntentRequest
	}
	raw, err := io.ReadAll(io.LimitReader(body, 1025))
	closed := body.Close()
	if err != nil {
		return 0, err
	}
	if closed != nil {
		return 0, closed
	}
	if len(raw) > 1024 {
		return 0, errIntentRequest
	}
	// Exact token shape rejects duplicate and unknown members, fractional IDs,
	// null, overflow and a second JSON document without a permissive map decode.
	decoder := json.NewDecoder(bytes.NewReader(raw))
	opening, err := decoder.Token()
	if err != nil || opening != json.Delim('{') {
		return 0, errIntentRequest
	}
	key, err := decoder.Token()
	if err != nil || key != "expected_github_id" {
		return 0, errIntentRequest
	}
	var target int64
	if decoder.Decode(&target) != nil || target <= 0 {
		return 0, errIntentRequest
	}
	closing, err := decoder.Token()
	if err != nil || closing != json.Delim('}') {
		return 0, errIntentRequest
	}
	if _, err := decoder.Token(); err != io.EOF {
		return 0, errIntentRequest
	}
	return target, nil
}
func encodeSuccessorAdvice(advice successorAdvice) ([]byte, error) {
	raw, err := json.Marshal(advice)
	if err != nil {
		return nil, err
	}
	raw = append(raw, '\n')
	if len(raw) > 2048 {
		return nil, errReceiptResponseBounds
	}
	return raw, nil
}
