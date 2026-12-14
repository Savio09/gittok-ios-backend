package analysis

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"github.com/Savio09/gittok-ios-backend/internal/preview"
)

func (s *Service) UseIndexSocket(path string) { s.indexSocket = path }
func (s *Service) IndexEnabled() bool         { return s != nil && s.publicOnly && s.indexSocket != "" }

type indexSelection struct {
	Operation string `json:"operation"`
	ID        int64  `json:"id"`
	Slug      string `json:"slug"`
	Commit    string `json:"commit"`
}

func loopbackHost(address string) bool {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		host = address
	}
	return host == "localhost" || net.ParseIP(host).IsLoopback()
}

// Starting real work requires an explicit native selection of the verified preview.
// Polls read scheduling state only. Opening the finished trace rechecks public visibility.
func (s *Service) IndexHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		if !s.IndexEnabled() || !loopbackHost(r.Host) || !loopbackHost(r.RemoteAddr) ||
			r.Header.Get("Origin") != "" || r.Header.Get("X-GitTok-Selection") != "1" {
			http.NotFound(w, r)
			return
		}
		owner, name := r.PathValue("owner"), r.PathValue("name")
		id, err := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
		job := indexSelection{"check", id, owner + "/" + name, r.URL.Query().Get("commit")}
		if err != nil || id <= 0 || !preview.ValidIdentity(owner, name) || !githubclient.ValidCommitID(job.Commit) {
			http.Error(w, "invalid selection", http.StatusBadRequest)
			return
		}
		if r.Method == http.MethodPost {
			p, err := s.Preview(r.Context(), owner, name)
			if err != nil || p.GitHubID != id || !strings.EqualFold(p.Slug, job.Slug) {
				http.NotFound(w, r)
				return
			}
			if p.SourceTrace != nil && p.SourceTrace.Commit == job.Commit {
				_ = json.NewEncoder(w).Encode(map[string]string{"state": "ready"})
				return
			}
			if p.IndexRevision != job.Commit {
				http.Error(w, "selection changed", http.StatusConflict)
				return
			}
			job.Operation, job.Slug = "start", p.Slug
		}
		status := "unavailable"
		d := net.Dialer{Timeout: time.Second}
		conn, err := d.DialContext(r.Context(), "unix", s.indexSocket)
		if err == nil {
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
			var result struct {
				State string `json:"state"`
			}
			if json.NewEncoder(conn).Encode(job) == nil && json.NewDecoder(io.LimitReader(conn, 256)).Decode(&result) == nil {
				switch result.State {
				case "ready", "preparing", "failed", "unsupported":
					status = result.State
				}
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"state": status})
	})
}
