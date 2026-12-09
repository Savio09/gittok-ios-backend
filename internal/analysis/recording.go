package analysis

import (
	"net/http"
	"strconv"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/auth"
	"github.com/Savio09/gittok-ios-backend/internal/preview"
	"github.com/Savio09/gittok-ios-backend/internal/recording"
)

func (s *Service) UseRecordings(store *recording.Store, localReview bool) {
	s.recordings, s.localRecordingReview = store, localReview
}
func (s *Service) LocalRecordingReview() bool { return s.localRecordingReview }
func (s *Service) mayReadRecording(r *http.Request) bool {
	if s.localRecordingReview {
		return loopbackHost(r.Host) && loopbackHost(r.RemoteAddr)
	}
	_, ok := auth.FromContext(r.Context())
	return ok
}
func (s *Service) RecordingsEnabled() bool { return s != nil && s.publicOnly && s.recordings != nil }

func (s *Service) attachEvidence(p *apimodel.RepoPreview, commit string) {
	s.attachTrace(p, commit)
	p.Recording = nil
	if s.RecordingsEnabled() {
		p.Recording, _ = s.recordings.Read(p.GitHubID, p.Slug, commit)
	}
}

// The native reader requests a complete, size-bounded clip for verified playback.
// Recheck visibility and the selected revision for each read, including a Saved reopen.
func (s *Service) RecordingHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		owner, name, id := r.PathValue("owner"), r.PathValue("name"), r.PathValue("id")
		if !s.RecordingsEnabled() || !s.mayReadRecording(r) || r.Header.Get("Origin") != "" || r.Header.Get("X-GitTok-Playback") != "1" || !preview.ValidIdentity(owner, name) || len(id) != 64 {
			http.NotFound(w, r)
			return
		}
		p, err := s.Preview(r.Context(), owner, name)
		if err != nil || p.Recording == nil || p.Recording.ID != id {
			http.NotFound(w, r)
			return
		}
		ref, clip := s.recordings.Read(p.GitHubID, p.Slug, p.Recording.Commit)
		if ref == nil || *ref != *p.Recording {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Length", strconv.Itoa(len(clip)))
		if r.Method != http.MethodHead {
			_, _ = w.Write(clip)
		}
	})
}
