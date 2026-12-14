package main

import (
	"archive/zip"
	"github.com/Savio09/gittok-ios-backend/internal/sandbox"
	"path/filepath"
	"strings"
	"testing"
)

func TestReviewInput(t *testing.T) {
	for _, input := range []string{`{"max_dollars":99}`, `{"entry":"index.html"} {}`, strings.Repeat(" ", 65537)} {
		if _, err := readReview(strings.NewReader(input)); err == nil {
			t.Fatal("accepted unknown field, trailing input, or oversized document")
		}
	}
	if r, err := readReview(strings.NewReader(`{"entry":"index.html"}`)); err != nil || r.Entry != "index.html" {
		t.Fatalf("review: %v %v", r, err)
	}
}

func TestExportOnlyVerifiedBytesAndKeepPreviousBundle(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "source.zip")
	bundle := &sandbox.StaticSource{Files: map[string]string{"index.html": "body", "js/app.js": "app"}}
	if err := exportBundle(dest, bundle); err != nil {
		t.Fatal(err)
	}
	r, err := zip.OpenReader(dest)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if len(r.File) != 2 || r.File[0].Name != "index.html" || r.File[1].Name != "js/app.js" {
		t.Fatal("wrong archive")
	}
	if err := exportBundle(dest, bundle); err == nil {
		t.Fatal("overwrote existing bundle")
	}
}
