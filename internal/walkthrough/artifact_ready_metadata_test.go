package walkthrough

import (
	"bytes"
	"testing"
)

func TestArtifactRestoreRetainsValidatedReuseAndExpiryWithoutEncodingChange(t *testing.T) {
	b, d, r := artifactInputsFixture()
	a, err := Accept(b, d, r)
	if err != nil {
		t.Fatal(err)
	}
	options := artifactOptionsFixture(a)
	encoded, ref, err := encodeAcceptedArtifact(a, options)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := restoreAcceptedArtifact(encoded, ref, options.Descriptor, a.capsule.acceptedAt)
	if err != nil {
		t.Fatal(err)
	}
	if restored.reusable || !restored.expiresAt.Equal(options.ExpiresAt) {
		t.Fatal("validated artifact admission metadata was discarded")
	}
	again, againRef, err := encodeAcceptedArtifact(restored.Accepted, options)
	if err != nil || !bytes.Equal(encoded, again) || ref != againRef {
		t.Fatal("runtime metadata changed canonical artifact")
	}
}
