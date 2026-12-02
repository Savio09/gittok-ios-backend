package main

import (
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
