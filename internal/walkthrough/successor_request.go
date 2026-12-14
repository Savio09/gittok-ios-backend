package walkthrough

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"

	"github.com/Savio09/gittok-ios-backend/internal/preview"
)

// Only the immutable request enters the keyed fingerprint; advice and current
// source/policy observations are never durable authorization inputs.
type intentRequest struct {
	Version              int
	PredecessorReceiptID string
	ExpectedGitHubID     int64
}

func (r intentRequest) fingerprint(owner, name string) (string, error) {
	if r.Version == 1 && r.PredecessorReceiptID == "" && r.ExpectedGitHubID == 0 {
		return intentRequestFingerprint(owner, name)
	}
	if r.Version != 2 || !validArtifactID(r.PredecessorReceiptID) || r.ExpectedGitHubID <= 0 || !preview.ValidIdentity(owner, name) {
		return "", errIntentRequest
	}
	raw, err := json.Marshal(struct {
		Version              int    `json:"version"`
		Method               string `json:"method"`
		Route                string `json:"route"`
		Owner                string `json:"owner"`
		Name                 string `json:"name"`
		PredecessorReceiptID string `json:"predecessor_receipt_id"`
		ExpectedGitHubID     int64  `json:"expected_github_id"`
	}{2, "POST", "repository-walkthrough", strings.ToLower(owner), strings.ToLower(name), r.PredecessorReceiptID, r.ExpectedGitHubID})
	if err != nil {
		return "", errIntentRequest
	}
	return sha256Digest(raw), nil
}
func (i controlIntent) request() intentRequest {
	return intentRequest{i.RequestHashVersion, i.PredecessorReceiptID, i.ExpectedGitHubID}
}
func readDurableIntentBody(body io.ReadCloser) (intentRequest, error) {
	v1 := intentRequest{Version: 1}
	if body == nil {
		return v1, nil
	}
	raw, err := io.ReadAll(io.LimitReader(body, 1025))
	closed := body.Close()
	if err != nil {
		return intentRequest{}, err
	}
	if closed != nil {
		return intentRequest{}, closed
	}
	if len(raw) > 1024 {
		return intentRequest{}, errIntentRequest
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return v1, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	opening, err := decoder.Token()
	if err != nil || opening != json.Delim('{') {
		return intentRequest{}, errIntentRequest
	}
	var request intentRequest
	seen := map[string]bool{}
	for decoder.More() {
		token, err := decoder.Token()
		key, ok := token.(string)
		if err != nil || !ok || seen[key] {
			return intentRequest{}, errIntentRequest
		}
		seen[key] = true
		switch key {
		case "request_version":
			err = decoder.Decode(&request.Version)
		case "predecessor_receipt_id":
			err = decoder.Decode(&request.PredecessorReceiptID)
		case "expected_github_id":
			err = decoder.Decode(&request.ExpectedGitHubID)
		default:
			return intentRequest{}, errIntentRequest
		}
		if err != nil {
			return intentRequest{}, errIntentRequest
		}
	}
	closing, err := decoder.Token()
	if err != nil || closing != json.Delim('}') {
		return intentRequest{}, errIntentRequest
	}
	if _, err = decoder.Token(); err != io.EOF {
		return intentRequest{}, errIntentRequest
	}
	if len(seen) == 0 {
		return v1, nil
	}
	if len(seen) != 3 || request.Version != 2 || !validArtifactID(request.PredecessorReceiptID) || request.ExpectedGitHubID <= 0 {
		return intentRequest{}, errIntentRequest
	}
	return request, nil
}

func validateSuccessorLinks(intents []controlIntent) error {
	index := make(map[string]int, len(intents))
	for n, i := range intents {
		index[i.ID] = n
	}
	children := map[string]bool{}
	for _, i := range intents {
		if i.RequestHashVersion != 2 {
			continue
		}
		n, ok := index[i.PredecessorReceiptID]
		if !ok || i.PredecessorReceiptID == i.ID || children[i.PredecessorReceiptID] {
			return errControlSnapshot
		}
		parent := intents[n]
		if parent.LegacyVersion != 0 || parent.Principal != i.Principal || admissionTarget(parent.RequestedOwner, parent.RequestedName) != admissionTarget(i.RequestedOwner, i.RequestedName) || i.Created.Before(parent.Created) {
			return errControlSnapshot
		}
		children[i.PredecessorReceiptID] = true
	}
	state := make([]uint8, len(intents))
	var visit func(int) bool
	visit = func(n int) bool {
		if state[n] != 0 {
			return state[n] == 2
		}
		state[n] = 1
		if p := intents[n].PredecessorReceiptID; p != "" && !visit(index[p]) {
			return false
		}
		state[n] = 2
		return true
	}
	for n := range intents {
		if !visit(n) {
			return errControlSnapshot
		}
	}
	return nil
}
