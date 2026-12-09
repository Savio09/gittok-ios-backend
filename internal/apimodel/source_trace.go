package apimodel

// SourceTrace cites repository code in call order at one verified Git revision.
type SourceTrace struct {
	RepoID               int64        `json:"repo_id"`
	Slug                 string       `json:"slug"`
	Commit               string       `json:"commit"`
	Title                string       `json:"title"`
	Tracked              int          `json:"tracked"`
	Indexed              int          `json:"indexed"`
	Partial              bool         `json:"partial"`
	UnresolvedOrExternal int          `json:"unresolved_or_external"`
	Blocks               []TraceBlock `json:"blocks"`
}

type TraceBlock struct {
	Title       string `json:"title"`
	Explanation string `json:"explanation"`
	Symbol      string `json:"symbol"`
	Path        string `json:"path"`
	Start       int    `json:"start"`
	End         int    `json:"end"`
	Code        string `json:"code"`
}
