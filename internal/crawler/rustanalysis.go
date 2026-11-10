package crawler

import (
	"strings"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	toml "github.com/pelletier/go-toml/v2"
)

// This file parses Cargo.toml so Rust targets are recognised by Cargo's own
// conventions (the classification review, Slice 6). The old substring checks for
// "[[bin]]" / "[lib]" missed the implicit targets Cargo infers from the file
// layout — src/main.rs, src/bin/*.rs and src/lib.rs — so an ordinary binary or
// library crate fell through to "other".

// cargoManifest is the slice of Cargo.toml the classifier reads: the package
// autodiscovery switches, explicit target tables, and dependency names.
type cargoManifest struct {
	Package *struct {
		Name     string `toml:"name"`
		Edition  string `toml:"edition"`
		Autobins *bool  `toml:"autobins"`
		Autolib  *bool  `toml:"autolib"`
	} `toml:"package"`
	Lib               *struct{}      `toml:"lib"`
	Bin               []struct{}     `toml:"bin"`
	Dependencies      map[string]any `toml:"dependencies"`
	DevDependencies   map[string]any `toml:"dev-dependencies"`
	BuildDependencies map[string]any `toml:"build-dependencies"`
	Target            map[string]struct {
		Dependencies map[string]any `toml:"dependencies"`
	} `toml:"target"`
	Workspace *struct {
		Members []string `toml:"members"`
	} `toml:"workspace"`
}

// parseCargo parses Cargo.toml; parsed is false when the TOML is malformed.
func parseCargo(content string) (m cargoManifest, parsed bool) {
	if err := toml.Unmarshal([]byte(content), &m); err != nil {
		return cargoManifest{}, false
	}
	return m, true
}

// cargoAutobins / cargoAutolib report whether Cargo discovers binary / library
// targets from the file layout. Per the Cargo book (Target auto-discovery): an
// explicit autobins / autolib setting wins; otherwise discovery is on, except
// that in the 2015 edition — the edition Cargo assumes when none is declared —
// it is off as soon as any target is declared manually.
func cargoAutobins(m cargoManifest) bool {
	if m.Package == nil {
		return false // a virtual workspace has no root package to discover targets for
	}
	if m.Package != nil && m.Package.Autobins != nil {
		return *m.Package.Autobins
	}
	return cargoAutoDefault(m)
}

func cargoAutolib(m cargoManifest) bool {
	if m.Package == nil {
		return false
	}
	if m.Package != nil && m.Package.Autolib != nil {
		return *m.Package.Autolib
	}
	return cargoAutoDefault(m)
}

func cargoAutoDefault(m cargoManifest) bool {
	edition := ""
	if m.Package != nil {
		edition = m.Package.Edition
	}
	manual := m.Lib != nil || len(m.Bin) > 0
	return !(manual && (edition == "" || edition == "2015"))
}

// cargoDependency preserves the local key separately from Cargo's package name.
// Target and optional dependencies cannot establish unconditional runtime roles.
// Workspace inheritance is deliberately unresolved: the owning workspace and
// inherited declaration must be established before its package identity is known.
// https://doc.rust-lang.org/cargo/reference/specifying-dependencies.html
// https://doc.rust-lang.org/cargo/reference/workspaces.html#the-dependencies-table
type cargoDependency struct {
	key, name                         string
	field                             []string
	conditional, inherited, malformed bool
}

func cargoRuntimeDependencies(m cargoManifest) []cargoDependency {
	var deps []cargoDependency
	add := func(table map[string]any, prefix []string, conditional bool) {
		for _, key := range sortedKeys(table) {
			d := cargoDependency{key: key, name: key, field: append(append([]string(nil), prefix...), key), conditional: conditional}
			switch value := table[key].(type) {
			case string:
				d.malformed = value == ""
			case map[string]any:
				if alias, exists := value["package"]; exists {
					name, ok := alias.(string)
					d.name, d.malformed = name, !ok || name == ""
				}
				if optional, exists := value["optional"]; exists {
					enabled, ok := optional.(bool)
					d.conditional = d.conditional || enabled
					d.malformed = d.malformed || !ok
				}
				if inherited, exists := value["workspace"]; exists {
					enabled, ok := inherited.(bool)
					d.inherited = enabled
					d.malformed = d.malformed || !ok || !enabled
				}
			default:
				d.malformed = true
			}
			deps = append(deps, d)
		}
	}
	add(m.Dependencies, []string{"dependencies"}, false)
	for _, target := range sortedKeys(m.Target) {
		add(m.Target[target].Dependencies, []string{"target", target, "dependencies"}, true)
	}
	return deps
}

func cargoDep(m cargoManifest, wants []string) (cargoDependency, bool) {
	for _, want := range wants {
		for _, d := range cargoRuntimeDependencies(m) {
			if !d.conditional && !d.inherited && !d.malformed && strings.EqualFold(d.name, want) {
				return d, true
			}
		}
	}
	return cargoDependency{}, false
}

func (d cargoDependency) observation(manifest, role string) Observation {
	field, value := d.field, ""
	if d.name != d.key {
		field = append(append([]string(nil), field...), "package")
		value = d.name
	}
	return fieldObs(manifest, field, value, "a binary target depends on \""+d.name+"\" ("+role+")")
}

func (ix *repoIndex) cargoRuntimeUncertainty() bool {
	unresolved := false
	for _, d := range cargoRuntimeDependencies(ix.cargoM) {
		reason := ""
		switch {
		case d.malformed:
			reason = "has an unsupported runtime dependency declaration"
		case d.inherited:
			reason = "inherits a workspace dependency whose package identity was not resolved"
		case d.conditional:
			for _, want := range rustServerDeps {
				if strings.EqualFold(d.name, want) {
					reason = "declares a conditional web-framework dependency whose target or feature activation was not evaluated"
				}
			}
		}
		if reason != "" {
			unresolved = true
			ix.block(apimodel.KindBackend, ix.cargo.path+" "+reason+" ("+strings.Join(d.field, ".")+")")
		}
	}
	return unresolved
}

// Cargo's implicit binary entries are direct files or main.rs in one named
// subdirectory, never arbitrary helper modules below src/bin/.
// https://doc.rust-lang.org/cargo/guide/project-layout.html
func cargoImplicitBin(p string) bool {
	parts := strings.Split(p, "/")
	return p == "src/main.rs" ||
		(len(parts) == 3 && parts[0] == "src" && parts[1] == "bin" && strings.HasSuffix(parts[2], ".rs")) ||
		(len(parts) == 4 && parts[0] == "src" && parts[1] == "bin" && parts[3] == "main.rs")
}

func cargoBinDiscoveryKnown(m cargoManifest, complete bool) bool {
	return complete || (m.Package != nil && m.Package.Autobins != nil)
}

func cargoLibDiscoveryKnown(m cargoManifest, complete bool) bool {
	return complete || (m.Package != nil && m.Package.Autolib != nil)
}
