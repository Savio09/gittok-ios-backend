package apimodel

// Recording identifies a reviewed capture. Clients construct delivery requests
// against their own backend and verify the content hash before local playback.
type Recording struct {
	ID          string `json:"id"`
	RepoID      int64  `json:"repo_id"`
	Slug        string `json:"slug"`
	Commit      string `json:"commit"`
	Scenario    string `json:"scenario"`
	CapturedAt  string `json:"captured_at"`
	DurationMS  int    `json:"duration_ms"`
	MediaBytes  int    `json:"media_bytes"`
	MediaSHA256 string `json:"media_sha256"`
}
