package recording

import (
	"crypto/ed25519"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/sandbox"
)

func TestReviewedMediaIsBoundToItsIdentityBytesAndMove(t *testing.T) {
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	store := Store{dir: t.TempDir(), key: public}
	r := review{Kind: "gittok.capture-review.v1", RepoID: 7, Slug: "demo/game", Scenario: "2048-arrow-v1",
		CapturedAt: "2026-12-02T21:52:05Z", DurationMS: 3400, ReceiptSHA256: strings.Repeat("f", 64)}
	o := &r.Observation
	o.Attempt = strings.Repeat("1", 32)
	o.Commit = strings.Repeat("c", 40)
	o.Key = sandbox.Right
	o.Before[0][0] = 2
	o.Control = o.Before
	o.After[0][3] = 2
	o.After[1][0] = 2
	o.Settled = o.After
	o.Millis = []int{20, 330, 345, 600, 910}
	video := []byte("verified fixture bytes")
	o.MediaBytes = len(video)
	o.MediaSHA256 = digest(video)
	path := filepath.Join(store.dir, "7-"+o.Commit+".json")
	persist := func(a artifact) {
		t.Helper()
		b, err := json.Marshal(a)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	signed := func() artifact {
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		return artifact{Review: b, Signature: ed25519.Sign(private, b), Video: video}
	}
	a := signed()
	persist(a)
	ref, bytes := store.Read(7, r.Slug, o.Commit)
	if ref == nil || ref.ID != digest(a.Review) || string(bytes) != string(video) {
		t.Fatal("verified clip unavailable")
	}
	if mismatch, _ := store.Read(7, "another/game", o.Commit); mismatch != nil {
		t.Fatal("recording crossed repository identity")
	}
	if mismatch, _ := store.Read(7, r.Slug, strings.Repeat("d", 40)); mismatch != nil {
		t.Fatal("recording crossed revision")
	}
	reject := func() {
		t.Helper()
		if ref, _ := store.Read(7, r.Slug, o.Commit); ref != nil {
			t.Fatal("invalid recording accepted")
		}
	}
	a.Signature[0] ^= 1
	persist(a)
	reject()
	a = signed()
	a.Video = []byte("different")
	persist(a)
	reject()
	o.Settled = o.Before
	persist(signed())
	reject()
	r.Scenario = "todo-persistence-v1"
	o.InitialLoader, o.ReloadedLoader = strings.Repeat("3", 32), strings.Repeat("4", 32)
	o.TodoStates = []todoState{{State: "empty"}, {State: "empty"}, {State: "added", Text: "Review the repository"},
		{State: "complete", Text: "Review the repository"}, {State: "complete", Text: "Review the repository"}}
	persist(signed())
	if todo, _ := store.Read(7, r.Slug, o.Commit); todo == nil || todo.Scenario != r.Scenario {
		t.Fatal("verified to-do persistence unavailable")
	}
	o.ReloadedLoader = o.InitialLoader
	persist(signed())
	reject()
	o.ReloadedLoader = strings.Repeat("4", 32)
	o.TodoStates[4].Text = "different task"
	persist(signed())
	reject()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	reject()
}
