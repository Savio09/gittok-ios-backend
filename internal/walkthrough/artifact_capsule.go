package walkthrough

import "time"

// acceptanceCapsule retains exactly the inputs reviewed by Accept, separately
// from its rendered sections. Nothing here grants publication or cache reuse.
type acceptanceCapsule struct {
	inputs     acceptanceInputs
	acceptedAt time.Time
}

type acceptanceInputs struct {
	Bundle Bundle `json:"bundle"`
	Draft  Draft  `json:"draft"`
	Review Review `json:"review"`
}

func copyAcceptanceInputs(b Bundle, d Draft, r Review) acceptanceInputs {
	b.Files = append([]EvidenceFile(nil), b.Files...)
	b.Paths = append([]string(nil), b.Paths...)
	b.Limitations = append([]string(nil), b.Limitations...)
	b.provenance = copySourceProvenance(b.provenance)
	d.Statements = append([]Statement(nil), d.Statements...)
	for i := range d.Statements {
		d.Statements[i].Sources = append([]Citation(nil), d.Statements[i].Sources...)
		d.Statements[i].Visual = copyVisual(d.Statements[i].Visual)
	}
	d.Scenes = append([]Scene(nil), d.Scenes...)
	for i := range d.Scenes {
		d.Scenes[i].StatementIDs = append([]string(nil), d.Scenes[i].StatementIDs...)
	}
	r.Decisions = append([]Decision(nil), r.Decisions...)
	return acceptanceInputs{Bundle: b, Draft: d, Review: r}
}
