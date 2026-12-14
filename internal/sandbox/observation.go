package sandbox

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"

	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

// CaptureBinding is assigned outside the guest. The observer key must come
// from the attempt's authenticated controller session, never from the report.
type CaptureBinding struct {
	Attempt        string `json:"attempt"`
	RepoID         int64  `json:"repo_id"`
	Commit         string `json:"commit"`
	Recipe         string `json:"recipe"`
	Scenario       string `json:"scenario"`
	ScenarioSHA256 string `json:"scenario_sha256"`
	ImageSHA256    string `json:"image_sha256"`
	PolicySHA256   string `json:"policy_sha256"`
}

// MoveObservation contains one control window, one arrow input and one
// settled response. Millis are observer monotonic offsets from attempt start,
// in control/before/input/after/settled order.
type MoveObservation struct {
	Binding     CaptureBinding    `json:"binding"`
	Key         Direction         `json:"key"`
	Control     Board             `json:"control"`
	Before      Board             `json:"before"`
	After       Board             `json:"after"`
	Settled     Board             `json:"settled"`
	Millis      [5]int            `json:"millis"`
	MediaBytes  int64             `json:"media_bytes"`
	MediaSHA256 [sha256.Size]byte `json:"media_sha256"`
}

func canonicalHex(s string, n int) bool {
	if len(s) != 2*n || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

var errObservation = errors.New("invalid_move_observation")

// VerifyMoveObservation checks observer attribution, action semantics and
// association with finalized bytes. Media decoding, teardown and publication
// are separate controller operations. The signed wire format is the compact
// JSON encoding of MoveObservation in declaration order.
func VerifyMoveObservation(expected CaptureBinding, observer ed25519.PublicKey, report, signature, media []byte) error {
	if !canonicalHex(expected.Attempt, 16) || expected.RepoID <= 0 || !githubclient.ValidCommitID(expected.Commit) || expected.Commit != strings.ToLower(expected.Commit) ||
		expected.Recipe != "static-web-v1" || expected.Scenario != "2048-arrow-v1" ||
		!canonicalHex(expected.ScenarioSHA256, 32) || !canonicalHex(expected.ImageSHA256, 32) || !canonicalHex(expected.PolicySHA256, 32) {
		return errObservation
	}
	if len(report) > 16<<10 || len(media) == 0 || len(media) > 50<<20 || len(observer) != ed25519.PublicKeySize || !ed25519.Verify(observer, report, signature) {
		return errObservation
	}
	var obs MoveObservation
	if err := json.Unmarshal(report, &obs); err != nil {
		return errObservation
	}
	canonical, err := json.Marshal(obs)
	if err != nil || !bytes.Equal(canonical, report) || obs.Binding != expected {
		return errObservation
	}
	t := obs.Millis
	for i, v := range t {
		if v < 0 || v > 60000 || (i > 0 && v <= t[i-1]) {
			return errObservation
		}
	}
	if t[1]-t[0] < 250 || t[4]-t[3] < 250 || !ObservedMove(obs.Control, obs.Before, obs.Key, obs.After, obs.Settled) {
		return errObservation
	}
	if obs.MediaBytes != int64(len(media)) || obs.MediaSHA256 != sha256.Sum256(media) {
		return errObservation
	}
	return nil
}
