package sandbox

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"strings"
	"testing"
)

func TestSigned2048Observation(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	binding := CaptureBinding{
		Attempt: "0123456789abcdef0123456789abcdef", RepoID: 7, Commit: strings.Repeat("a", 40),
		Recipe: "static-web-v1", Scenario: "2048-arrow-v1", ScenarioSHA256: strings.Repeat("1", 64),
		ImageSHA256: strings.Repeat("2", 64), PolicySHA256: strings.Repeat("3", 64),
	}
	b := Board{{0, 2, 2}}
	end := Board{{4, 0, 0, 2}}
	media := []byte("synthetic clip bytes")
	base := MoveObservation{Binding: binding, Key: Left, Control: b, Before: b, After: end, Settled: end, Millis: [5]int{0, 300, 350, 600, 900}, MediaSHA256: sha256.Sum256(media), MediaBytes: int64(len(media))}
	for _, tc := range []struct {
		name   string
		edit   func(*MoveObservation)
		forged bool
		good   bool
	}{
		{"accepted", func(*MoveObservation) {}, false, true},
		{"other attempt", func(v *MoveObservation) { v.Binding.Attempt = strings.Repeat("9", 32) }, false, false},
		{"other revision", func(v *MoveObservation) { v.Binding.Commit = strings.Repeat("c", 40) }, false, false},
		{"other environment", func(v *MoveObservation) { v.Binding.PolicySHA256 = strings.Repeat("7", 64) }, false, false},
		{"wrong media", func(v *MoveObservation) { v.MediaSHA256 = sha256.Sum256(nil) }, false, false},
		{"input ignored", func(v *MoveObservation) { v.After = v.Before; v.Settled = v.Before }, false, false},
		{"unordered", func(v *MoveObservation) { v.Millis[2] = 250 }, false, false},
		{"short control", func(v *MoveObservation) { v.Millis[1] = 1 }, false, false},
		{"timed out", func(v *MoveObservation) { v.Millis[4] = 61000 }, false, false},
		{"target signature", func(*MoveObservation) {}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := base
			tc.edit(&v)
			data, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			key := priv
			if tc.forged {
				_, key, err = ed25519.GenerateKey(rand.Reader)
				if err != nil {
					t.Fatal(err)
				}
			}
			err = VerifyMoveObservation(binding, pub, data, ed25519.Sign(key, data), media)
			if (err == nil) != tc.good {
				t.Fatalf("unexpected result: %v", err)
			}
		})
	}
	for _, data := range [][]byte{[]byte("{"), []byte(strings.Repeat(" ", 16385))} {
		if VerifyMoveObservation(binding, pub, data, ed25519.Sign(priv, data), media) == nil {
			t.Fatal("accepted malformed or oversized observation")
		}
	}
}
