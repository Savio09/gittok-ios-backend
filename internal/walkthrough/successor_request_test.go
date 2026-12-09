package walkthrough

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"os"
	"strings"
	"testing"
)

func TestSuccessorRequestStrictVersionAndFingerprint(t *testing.T) {
	parent := strings.Repeat("a", 32)
	for _, raw := range []string{"", " ", "{}"} {
		r, err := readDurableIntentBody(io.NopCloser(strings.NewReader(raw)))
		if err != nil || r != (intentRequest{Version: 1}) {
			t.Fatal("v1 body changed", err)
		}
	}
	good := `{"request_version":2,"predecessor_receipt_id":"` + parent + `","expected_github_id":43}`
	reordered := `{"expected_github_id":43,"predecessor_receipt_id":"` + parent + `","request_version":2}`
	r, err := readDurableIntentBody(io.NopCloser(strings.NewReader(good)))
	if err != nil {
		t.Fatal(err)
	}
	other, err := readDurableIntentBody(io.NopCloser(strings.NewReader(reordered)))
	if err != nil || other != r {
		t.Fatal("field order affected request")
	}
	original, err := r.fingerprint("Owner", "Repo")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := r.fingerprint("owner", "repo"); got != original {
		t.Fatal("normalized route hash")
	}
	for _, changed := range []intentRequest{{Version: 1}, {Version: 2, PredecessorReceiptID: strings.Repeat("b", 32), ExpectedGitHubID: 43}, {Version: 2, PredecessorReceiptID: parent, ExpectedGitHubID: 44}} {
		if got, err := changed.fingerprint("owner", "repo"); err != nil || got == original {
			t.Fatal("request fields unbound")
		}
	}
	for _, bad := range []string{"null", "[]", `{"request_version":1}`, strings.Replace(good, `"request_version":2`, `"request_version":2,"request_version":2`, 1), strings.Replace(good, `43`, `43.0`, 1), strings.Replace(good, `43`, `1e2`, 1), strings.Replace(good, `43`, `9223372036854775808`, 1), strings.Replace(good, `43`, `0`, 1), strings.Replace(good, `43`, `-1`, 1), strings.Replace(good, parent, strings.ToUpper(parent), 1), strings.Replace(good, `2,`, `3,`, 1), strings.Replace(good, `43}`, `43,"other":true}`, 1), good + " {}", good + strings.Repeat(" ", 1024)} {
		if _, err := readDurableIntentBody(io.NopCloser(strings.NewReader(bad))); err == nil {
			t.Fatal("accepted malformed v2 body")
		}
	}
}
func TestSuccessorCodecRetainsLiteralV1Bytes(t *testing.T) {
	for _, file := range []string{"mixed.json", "ready.json"} {
		raw, err := os.ReadFile("testdata/successor_v1/" + file)
		if err != nil {
			t.Fatal(err)
		}
		s, err := decodeControlSnapshot(raw)
		if err != nil {
			t.Fatal(err)
		}
		after, err := encodeControlSnapshot(s)
		if err != nil || !bytes.Equal(raw, after) {
			t.Fatal("literal v1 bytes changed")
		}
	}
	raw, err := os.ReadFile("testdata/successor_v1/fingerprints.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases map[string]string
	if json.Unmarshal(raw, &cases) != nil {
		t.Fatal("fingerprints")
	}
	for route, want := range cases {
		owner, name, _ := strings.Cut(route, "/")
		got, err := (intentRequest{Version: 1}).fingerprint(owner, name)
		if err != nil || got != want {
			t.Fatal("v1 fingerprint changed")
		}
	}
}
func successorSnapshotFixture() controlSnapshot {
	s := controlSnapshotFixture()
	parent := controlIntentFixture(2)
	parent.State, parent.Reason, parent.Interest, parent.Terminal = "cancelled", "cancelled", "cancelled", parent.Created
	child := controlIntentFixture(1)
	child.RequestHashVersion = 2
	child.PredecessorReceiptID = parent.ID
	child.ExpectedGitHubID = 43
	child.RequestHash, _ = child.request().fingerprint(child.RequestedOwner, child.RequestedName)
	s.Intents = []controlIntent{child, parent}
	return s
}
func TestSuccessorSnapshotGraphAndGrowth(t *testing.T) {
	s := successorSnapshotFixture()
	raw, err := encodeControlSnapshot(s)
	if err != nil {
		t.Fatal("equal clock/random ID ancestry rejected", err)
	}
	if _, err = decodeControlSnapshot(raw); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*controlSnapshot){
		"parent absent": func(s *controlSnapshot) { s.Intents = s.Intents[:1] }, "cross principal": func(s *controlSnapshot) { s.Intents[0].Principal = "other" }, "cross route": func(s *controlSnapshot) {
			s.Intents[0].RequestedName = "other"
			s.Intents[0].RequestHash, _ = s.Intents[0].request().fingerprint("owner", "other")
		}, "self": func(s *controlSnapshot) {
			s.Intents[0].PredecessorReceiptID = s.Intents[0].ID
			s.Intents[0].RequestHash, _ = s.Intents[0].request().fingerprint("owner", "repo")
		}, "cycle": func(s *controlSnapshot) {
			p := &s.Intents[1]
			p.RequestHashVersion = 2
			p.PredecessorReceiptID = s.Intents[0].ID
			p.ExpectedGitHubID = 42
			p.RequestHash, _ = p.request().fingerprint("owner", "repo")
		}, "fork": func(s *controlSnapshot) {
			c := s.Intents[0]
			c.ID = strings.Repeat("c", 32)
			c.KeyDigest = strings.Repeat("d", 64)
			s.Intents = append(s.Intents, c)
		}, "v1 fields": func(s *controlSnapshot) { s.Intents[1].ExpectedGitHubID = 43 }, "wrong hash": func(s *controlSnapshot) { s.Intents[0].ExpectedGitHubID = 44 }, "rollback": func(s *controlSnapshot) { s.Intents[0].Created = s.Intents[0].Created.Add(-1) },
	} {
		t.Run(name, func(t *testing.T) {
			bad := successorSnapshotFixture()
			change(&bad)
			if _, err := encodeControlSnapshot(bad); err == nil {
				t.Fatal("accepted malformed successor graph")
			}
		})
	}
	c := &s.Intents[0]
	c.Principal = strings.Repeat("<", 512)
	s.Intents[1].Principal = c.Principal
	c.ExpectedGitHubID = math.MaxInt64
	c.RequestHash, _ = c.request().fingerprint(c.RequestedOwner, c.RequestedName)
	if raw, err := json.Marshal(*c); err != nil || len(raw) > maxControlIntentBytes {
		t.Fatal("v2 fields exceed existing row bound")
	}
	if _, err := encodeControlSnapshot(s); err != nil {
		t.Fatal("v2 growth reservation", err)
	}
}
