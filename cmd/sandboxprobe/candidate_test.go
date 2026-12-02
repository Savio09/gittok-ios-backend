package main

import (
	"crypto/sha256"
	"fmt"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/sandbox"
)

func TestObservedClipMustMatchTheMoveAndMedia(t *testing.T) {
	sample := []byte("sample")
	before := sandbox.Board{{0, 2, 0, 0}, {}, {}, {2, 0, 0, 0}}
	after := sandbox.Board{{0, 0, 0, 2}, {0, 0, 0, 2}, {}, {0, 0, 0, 2}}
	o := clipObservation{Attempt: "first", Commit: firstCommit, Key: sandbox.Right, Before: before, Control: before, After: after, Settled: after, Millis: [5]int{20, 430, 460, 850, 1500}, MediaBytes: len(sample), Digest: fmt.Sprintf("%x", sha256.Sum256(sample))}
	if !o.verify("first", sample) {
		t.Fatal("valid sample refused")
	}
	if o.verify("first", []byte("swapped")) || o.verify("other", sample) {
		t.Fatal("accepted unrelated evidence")
	}
	o.After[1][3] = 16
	o.Settled = o.After
	if o.verify("first", sample) {
		t.Fatal("accepted an impossible spawn")
	}
}
