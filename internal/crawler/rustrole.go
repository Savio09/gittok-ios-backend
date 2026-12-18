package crawler

import (
	"strings"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
)

// Rust role evidence consumes parsed Cargo declarations and the acquired
// component's read/listing scope. Parsing and target-discovery predicates stay
// in rustanalysis.go; shared detector ordering and selection stay in classify.go.
var (
	rustServerDeps = []string{"axum", "actix-web", "rocket", "warp", "salvo", "poem", "tonic"}
	rustCLIDeps    = []string{"clap", "structopt", "argh", "bpaf", "lexopt"}
)

// rustBinTarget reports whether the crate has a binary target: yes, with the
// witnessed observation, from an explicit [[bin]] table or Cargo's implicit
// src/main.rs, src/bin/<name>.rs or src/bin/<name>/main.rs; no only when the full
// Cargo.toml was read and the listing covers those locations; unknown otherwise.
func (ix *repoIndex) rustBinTarget() (tristate, Observation, string) {
	if !ix.cargo.readable() || !ix.cargoOK {
		return unknown, Observation{}, "Cargo.toml was not read and parsed"
	}
	if len(ix.cargoM.Bin) > 0 {
		return yes, fieldObs(ix.cargo.path, []string{"bin"}, "", "declares a [[bin]] target"), ""
	}
	if !cargoBinDiscoveryKnown(ix.cargoM, ix.cargo.complete()) {
		return unknown, Observation{}, ix.st.describe(ix.cargo.path) + "; binary autodiscovery settings are unknown"
	}
	auto := cargoAutobins(ix.cargoM)
	if auto {
		for _, p := range ix.paths {
			if cargoImplicitBin(ix.comp.rel(p)) {
				o := listingObs([]string{p}, constructRustBinTarget, p+" (Cargo's implicit binary target)")
				o.Witness.Path = ix.cargo.path
				return yes, o, ""
			}
		}
	}
	if !ix.cargo.complete() {
		return unknown, Observation{}, ix.st.describe(ix.cargo.path) + "; a [[bin]] table may lie in the unread remainder"
	}
	if auto && !ix.covers(4) {
		return unknown, Observation{}, "the listing does not cover src/main.rs and src/bin/, so a binary target cannot be ruled out"
	}
	return no, Observation{}, ""
}

// rustLibTarget returns the crate's library target, witnessed by an explicit
// [lib] table or — when autolib is on — Cargo's implicit src/lib.rs.
func (ix *repoIndex) rustLibTarget() (Observation, bool) {
	if !ix.cargoOK {
		return Observation{}, false
	}
	if ix.cargoM.Lib != nil {
		return fieldObs(ix.cargo.path, []string{"lib"}, "", "declares a [lib] target"), true
	}
	if !cargoLibDiscoveryKnown(ix.cargoM, ix.cargo.complete()) || !cargoAutolib(ix.cargoM) {
		return Observation{}, false
	}
	if p, ok := ix.firstPrimaryPath(func(lp string) bool { return lp == "src/lib.rs" }); ok {
		o := listingObs([]string{p}, constructRustLibTarget, p+" (Cargo's implicit library target)")
		o.Witness.Path = ix.cargo.path
		return o, true
	}
	return Observation{}, false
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
