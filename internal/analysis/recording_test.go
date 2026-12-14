package analysis

import (
	"github.com/Savio09/gittok-ios-backend/internal/auth"
	"net/http/httptest"
	"testing"
)

func TestRecordingReadAuthority(t *testing.T) {
	s := Service{}
	r := httptest.NewRequest("GET", "https://example.org/v1/repos/o/r/recordings/id", nil)
	r.Header.Set("Authorization", "Bearer unverified")
	if s.mayReadRecording(r) {
		t.Fatal("accepted caller-supplied credentials")
	}
	verified := r.WithContext(auth.WithPrincipal(r.Context(), auth.Principal{ID: "user-1"}))
	if !s.mayReadRecording(verified) {
		t.Fatal("lost verified account")
	}
	s.localRecordingReview = true
	if s.mayReadRecording(verified) {
		t.Fatal("local review exposed outside loopback")
	}
	r.RemoteAddr = "127.0.0.1:3000"
	r.Host = "127.0.0.1:18080"
	if !s.mayReadRecording(r) {
		t.Fatal("local review unavailable")
	}
	s.localRecordingReview = false
	if s.mayReadRecording(r) {
		t.Fatal("hosted mode trusted loopback request")
	}
}
