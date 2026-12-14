package analysis

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
)

func TestIndexRequiresNativeLocalSelection(t *testing.T) {
	s := &Service{publicOnly: true, indexSocket: "/unused"}
	for _, tc := range []struct{ host, peer, origin, marker string }{
		{"127.0.0.1", "192.0.2.3:1234", "", "1"},
		{"example.org", "127.0.0.1:1234", "", "1"},
		{"localhost", "127.0.0.1:1234", "https://example.org", "1"},
		{"localhost", "127.0.0.1:1234", "", ""},
	} {
		r := httptest.NewRequest(http.MethodPost, "/v1/repos/o/r/source-index", nil)
		r.Host, r.RemoteAddr = tc.host, tc.peer
		r.Header.Set("Origin", tc.origin)
		r.Header.Set("X-GitTok-Selection", tc.marker)
		w := httptest.NewRecorder()
		s.IndexHandler().ServeHTTP(w, r)
		if w.Code != http.StatusNotFound {
			t.Fatalf("unexpected selection response: %d", w.Code)
		}
	}
}

func TestIndexOfferNeedsPublicPythonRevision(t *testing.T) {
	commit := strings.Repeat("d", 40)
	for _, tc := range []struct {
		public              bool
		language, sha, want string
	}{
		{true, "Python", commit, commit}, {false, "Python", commit, ""},
		{true, "Swift", commit, ""}, {true, "Python", "main", ""},
	} {
		s := &Service{publicOnly: tc.public, indexSocket: "/unused"}
		p := apimodel.RepoPreview{GitHubID: 9, Language: tc.language}
		s.attachTrace(&p, tc.sha)
		if p.IndexRevision != tc.want {
			t.Fatalf("unexpected revision %q", p.IndexRevision)
		}
	}
}
