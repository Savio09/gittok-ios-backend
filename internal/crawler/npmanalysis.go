package crawler

import (
	"encoding/json"
	"strings"
)

type packageJSON struct {
	Name                 string            `json:"name"`
	Private              bool              `json:"private"`
	Main                 string            `json:"main"`
	Module               string            `json:"module"`
	Exports              json.RawMessage   `json:"exports"`
	Bin                  json.RawMessage   `json:"bin"`
	Workspaces           json.RawMessage   `json:"workspaces"`
	Scripts              map[string]string `json:"scripts"`
	Dependencies         map[string]string `json:"dependencies"`
	DevDependencies      map[string]string `json:"devDependencies"`
	PeerDependencies     map[string]string `json:"peerDependencies"`
	OptionalDependencies map[string]string `json:"optionalDependencies"`
}

// parsePackageJSON decodes package.json best-effort; malformed JSON yields nil
// so callers record a parse limitation rather than reading absent content as a
// negative fact.
func parsePackageJSON(content string) *packageJSON {
	var p packageJSON
	if err := json.Unmarshal([]byte(content), &p); err != nil {
		return nil
	}
	return &p
}

// depCategory names which dependency table a package was declared in, kept
// distinct so a role decision can tell a runtime dependency (evidence of what
// the product uses) from a build-time dev dependency (evidence of how it is
// built) — the two must not be conflated.
type depCategory string

const (
	depRuntime depCategory = "dependencies"
	depDev     depCategory = "devDependencies"
	depPeer    depCategory = "peerDependencies"
)

// lookupDep returns the declared version and the category a dependency was found
// in, checking runtime, then dev, then peer. ok is false when the name is absent.
func (p *packageJSON) lookupDep(name string) (version string, cat depCategory, ok bool) {
	for _, e := range []struct {
		m   map[string]string
		cat depCategory
	}{
		{p.Dependencies, depRuntime},
		{p.DevDependencies, depDev},
		{p.PeerDependencies, depPeer},
	} {
		if v, found := e.m[name]; found {
			return v, e.cat, true
		}
	}
	return "", "", false
}

type npmCommand struct {
	field  []string
	target string
}

// commandEntry interprets npm's executable string or command-to-file map. Empty
// declarations install no command; unsupported shapes cannot prove absence.
// https://docs.npmjs.com/cli/v11/configuring-npm/package-json/#bin
func (p *packageJSON) commandEntry() (npmCommand, tristate) {
	if len(p.Bin) == 0 || string(p.Bin) == "null" {
		return npmCommand{}, no
	}
	var target string
	if err := json.Unmarshal(p.Bin, &target); err == nil {
		if target == "" {
			return npmCommand{}, no
		}
		if strings.TrimSpace(target) == "" {
			return npmCommand{}, unknown
		}
		return npmCommand{field: []string{"bin"}, target: target}, yes
	}
	var commands map[string]string
	if err := json.Unmarshal(p.Bin, &commands); err != nil {
		return npmCommand{}, unknown
	}
	if len(commands) == 0 {
		return npmCommand{}, no
	}
	names := sortedKeys(commands)
	for _, name := range names {
		if strings.TrimSpace(name) == "" || strings.TrimSpace(commands[name]) == "" {
			return npmCommand{}, unknown
		}
	}
	name := names[0]
	return npmCommand{field: []string{"bin", name}, target: commands[name]}, yes
}
