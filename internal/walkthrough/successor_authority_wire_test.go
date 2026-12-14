package walkthrough

import (
	"bytes"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Fixed synthetic control records pass the actual codec before the production
// projection/encoder emits bodies for the later native contract consumer.
func successorAuthorityWire(t *testing.T) map[string][]byte {
	t.Helper()
	parent := controlIntentFixture(7)
	parent.RequestedName = "project"
	parent.RequestHash, _ = parent.request().fingerprint(parent.RequestedOwner, parent.RequestedName)
	parent.State, parent.Reason, parent.Terminal = "cancelled", "cancelled", parent.Created
	child := controlIntentFixture(8)
	child.RequestedName = "project"
	child.RequestHashVersion, child.PredecessorReceiptID, child.ExpectedGitHubID = 2, parent.ID, 43
	child.RequestHash, _ = child.request().fingerprint(child.RequestedOwner, child.RequestedName)
	child.State, child.Reason, child.Terminal = "failed", "target_identity_changed", child.Created
	snapshot := controlSnapshotFixture()
	snapshot.Intents = []controlIntent{parent, child}
	if _, err := encodeControlSnapshot(snapshot); err != nil {
		t.Fatal(err)
	}
	request := []byte(fmt.Sprintf(`{"request_version":2,"predecessor_receipt_id":%q,"expected_github_id":43}`, parent.ID))
	parsed, err := readDurableIntentBody(io.NopCloser(bytes.NewReader(request)))
	if err != nil || parsed != child.request() {
		t.Fatal("request fixture is not the exact child request", err)
	}
	now := child.Created.Add(time.Hour)
	receipt, err := encodeDurableReceipt(receiptProjection(child, now))
	if err != nil {
		t.Fatal(err)
	}
	changed, err := encodeSuccessorAdvice(projectSuccessorAdvice(child, 44, now, "eligible"))
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := encodeSuccessorAdvice(projectSuccessorAdvice(parent, 43, now, "successor_exists"))
	if err != nil {
		t.Fatal(err)
	}
	conflict := httptest.NewRecorder()
	writeDurableError(conflict, errSuccessorExists)
	if conflict.Code != 409 {
		t.Fatal("conflict status")
	}
	return map[string][]byte{"request.json": request, "target_changed_receipt.json": receipt.body, "target_changed_advice.json": changed, "successor_exists_advice.json": claimed, "successor_exists_error.json": conflict.Body.Bytes()}
}
func TestSuccessorAuthorityFrozenWire(t *testing.T) {
	for name, got := range successorAuthorityWire(t) {
		want, err := os.ReadFile(filepath.Join("testdata", "successor_authority", name))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("successor wire fixture %s changed", name)
		}
		if len(got) > 2048 {
			t.Fatal("source-free wire exceeded native advice bound")
		}
	}
}
