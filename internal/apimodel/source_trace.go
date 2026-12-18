package apimodel

// SourceTrace cites a reading path at one verified Git revision. Origin distinguishes
// documented examples from indexed calls.
type SourceTrace struct {
	Origin               string       `json:"origin,omitempty"`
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
	CallName    string        `json:"call_name,omitempty"`
	CallerCount *int          `json:"caller_count,omitempty"`
	Example     *TraceExample `json:"example,omitempty"`

	Title        string     `json:"title"`
	Explanation  string     `json:"explanation"`
	Symbol       string     `json:"symbol"`
	Path         string     `json:"path"`
	Start        int        `json:"start"`
	End          int        `json:"end"`
	Code         string     `json:"code"`
	FocusStart   int        `json:"focus_start,omitempty"`
	FocusEnd     int        `json:"focus_end,omitempty"`
	Contribution string     `json:"contribution,omitempty"`
	Test         *TraceTest `json:"test,omitempty"`
}

// TraceTest points to an indexed test that directly calls the block at this revision.
// It is a reading suggestion, not a test run.
type TraceTest struct {
	Symbol   string `json:"symbol"`
	Path     string `json:"path"`
	Start    int    `json:"start"`
	End      int    `json:"end"`
	CallLine int    `json:"call_line,omitempty"`
	Code     string `json:"code,omitempty"`
}

// TraceExample is one assertion in the linked test or two adjacent lines
// in the function's docstring. Neither represents a runtime observation.
type TraceExample struct {
	Kind        string `json:"kind"`
	Line        int    `json:"line"`
	Expression  string `json:"expression"`
	Expected    string `json:"expected"`
	Alternative string `json:"alternative"`
	Code        string `json:"code,omitempty"`
}
