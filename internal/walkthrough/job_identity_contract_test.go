package walkthrough

import (
	"strings"
	"testing"
)

func contentIdentityFixture() contentIdentityDescriptor {
	return contentIdentityDescriptor{Version: 1, Identity: Identity{RepoID: 12, Owner: "owner", Name: "repo", Commit: strings.Repeat("a", 40)}, ArtifactSchema: 1, AcquisitionSHA256: strings.Repeat("b", 64), AnalysisSHA256: strings.Repeat("c", 64), GenerationSHA256: strings.Repeat("d", 64), PresentationSHA256: strings.Repeat("e", 64)}
}

func TestContentIdentitySeparatesCompatibilityFromUnknownAccounting(t *testing.T) {
	original := contentIdentityFixture()
	key, err := contentIdentityKey(original)
	if err != nil {
		t.Fatal(err)
	}
	if key != "bb095e0edef2f522b4d02baa572cb8909fb5a4ebfb2a9068fd0df47121f1fc4f" {
		t.Fatalf("descriptor v1 encoding changed: %s", key)
	}
	again, err := contentIdentityKey(original)
	if err != nil || key != again || len(key) != 64 {
		t.Fatal("identity is not a stable digest")
	}
	source, err := sourceIdentityFor(original.Identity)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name       string
		mutate     func(*contentIdentityDescriptor)
		sameSource bool
	}{
		{"rename owner", func(d *contentIdentityDescriptor) { d.Identity.Owner = "new-owner" }, true},
		{"rename repo", func(d *contentIdentityDescriptor) { d.Identity.Name = "new-repo" }, true},
		{"new repository", func(d *contentIdentityDescriptor) { d.Identity.RepoID++ }, false},
		{"new commit", func(d *contentIdentityDescriptor) { d.Identity.Commit = strings.Repeat("f", 40) }, false},
		{"artifact schema", func(d *contentIdentityDescriptor) { d.ArtifactSchema++ }, true},
		{"acquisition policy", func(d *contentIdentityDescriptor) { d.AcquisitionSHA256 = strings.Repeat("f", 64) }, true},
		{"analysis policy", func(d *contentIdentityDescriptor) { d.AnalysisSHA256 = strings.Repeat("f", 64) }, true},
		{"generation policy", func(d *contentIdentityDescriptor) { d.GenerationSHA256 = strings.Repeat("f", 64) }, true},
		{"presentation policy", func(d *contentIdentityDescriptor) { d.PresentationSHA256 = strings.Repeat("f", 64) }, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			changed := original
			tc.mutate(&changed)
			next, err := contentIdentityKey(changed)
			if err != nil || next == key {
				t.Fatalf("compatibility change did not change key: %v", err)
			}
			nextSource, err := sourceIdentityFor(changed.Identity)
			if err != nil || (nextSource == source) != tc.sameSource {
				t.Fatalf("wrong stable-source barrier identity: %+v, %v", nextSource, err)
			}
		})
	}
}

func TestContentIdentityRejectsMissingOrMalformedProvenance(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*contentIdentityDescriptor)
	}{
		{"missing version", func(d *contentIdentityDescriptor) { d.Version = 0 }},
		{"unknown version", func(d *contentIdentityDescriptor) { d.Version = 2 }},
		{"missing artifact schema", func(d *contentIdentityDescriptor) { d.ArtifactSchema = 0 }},
		{"negative artifact schema", func(d *contentIdentityDescriptor) { d.ArtifactSchema = -1 }},
		{"zero repo ID", func(d *contentIdentityDescriptor) { d.Identity.RepoID = 0 }},
		{"negative repo ID", func(d *contentIdentityDescriptor) { d.Identity.RepoID = -1 }},
		{"unknown commit", func(d *contentIdentityDescriptor) { d.Identity.Commit = "main" }},
		{"uppercase commit", func(d *contentIdentityDescriptor) { d.Identity.Commit = strings.Repeat("A", 40) }},
		{"empty owner", func(d *contentIdentityDescriptor) { d.Identity.Owner = "" }},
		{"path owner", func(d *contentIdentityDescriptor) { d.Identity.Owner = "../owner" }},
		{"empty repo", func(d *contentIdentityDescriptor) { d.Identity.Name = "" }},
		{"dot repo", func(d *contentIdentityDescriptor) { d.Identity.Name = ".." }},
		{"missing acquisition", func(d *contentIdentityDescriptor) { d.AcquisitionSHA256 = "" }},
		{"missing analysis", func(d *contentIdentityDescriptor) { d.AnalysisSHA256 = "" }},
		{"missing generation", func(d *contentIdentityDescriptor) { d.GenerationSHA256 = "" }},
		{"missing presentation", func(d *contentIdentityDescriptor) { d.PresentationSHA256 = "" }},
		{"uppercase digest", func(d *contentIdentityDescriptor) { d.GenerationSHA256 = strings.Repeat("F", 64) }},
		{"nonhex digest", func(d *contentIdentityDescriptor) { d.GenerationSHA256 = strings.Repeat("z", 64) }},
		{"short digest", func(d *contentIdentityDescriptor) { d.GenerationSHA256 = strings.Repeat("a", 63) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := contentIdentityFixture()
			tc.mutate(&d)
			if _, err := contentIdentityKey(d); err == nil {
				t.Fatal("invalid descriptor accepted")
			}
		})
	}
	for _, i := range []Identity{{RepoID: 0, Commit: strings.Repeat("a", 40)}, {RepoID: -1, Commit: strings.Repeat("a", 40)}, {RepoID: 12, Commit: "main"}, {RepoID: 12, Commit: strings.Repeat("A", 40)}} {
		if _, err := sourceIdentityFor(i); err == nil {
			t.Fatalf("invalid source barrier accepted: %+v", i)
		}
	}
	// Unknown historical slugs cannot erase the barrier when stable identity exists.
	if _, err := sourceIdentityFor(Identity{RepoID: 12, Commit: strings.Repeat("a", 40)}); err != nil {
		t.Fatal(err)
	}
}

func TestIntentFingerprintNormalizesOnlyRequestIdentity(t *testing.T) {
	lower, err := intentRequestFingerprint("owner", "repo")
	if err != nil {
		t.Fatal(err)
	}
	upper, err := intentRequestFingerprint("OWNER", "REPO")
	if err != nil || lower != upper {
		t.Fatal("case-equivalent request changed identity")
	}
	other, err := intentRequestFingerprint("owner", "other")
	if err != nil || lower == other {
		t.Fatal("different payload collapsed")
	}
	for _, target := range [][2]string{{" owner", "repo"}, {"owner", "repo "}, {"", "repo"}, {"owner", ".."}, {"owner", "repo/other"}} {
		if _, err := intentRequestFingerprint(target[0], target[1]); err == nil {
			t.Fatalf("invalid target accepted: %v", target)
		}
	}

}

func TestIntentKeyLimitsAndLiteralIdentity(t *testing.T) {
	for _, key := range []string{strings.Repeat("a", 16), strings.Repeat("Z", 128), "abcXYZ0123-_:.abc"} {
		got, err := intentKeyDigest(key)
		if err != nil || len(got) != 64 {
			t.Fatalf("valid key rejected: %v", err)
		}
		again, _ := intentKeyDigest(key)
		if got != again {
			t.Fatal("digest changed across retry")
		}
	}
	for _, key := range []string{"", strings.Repeat("a", 15), strings.Repeat("a", 129), " intent-once-123456", "intent-once-123456 ", "intent-once-123456\n", "intent-once-12345/", "intent-once-12345é"} {
		if _, err := intentKeyDigest(key); err == nil {
			t.Fatalf("invalid key accepted: %q", key)
		}
	}
	lower, _ := intentKeyDigest("intent-once-123456")
	upper, _ := intentKeyDigest("INTENT-ONCE-123456")
	if lower == upper {
		t.Fatal("opaque keys were case folded")
	}
}
