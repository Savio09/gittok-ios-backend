package sandbox

import (
	"path"
	"strings"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
)

// EvaluateEligibility deterministically classifies whether a repository is
// eligible for a zero-network, non-destructive container probe or must remain
// static-only. It never reads README prose and never executes repository code.
func EvaluateEligibility(p *apimodel.RepoPreview, arch *apimodel.CodeArchitecture, paths []string) apimodel.SandboxStatus {
	base := apimodel.SandboxStatus{
		Eligibility:  "static_only",
		Status:       "not_executed",
		EvidenceMode: apimodel.NotExecuted,
	}
	if p == nil {
		base.Reason = "Repository metadata unavailable for sandbox evaluation"
		return base
	}

	kind := p.Kind
	if arch != nil && arch.Lens.Valid() && arch.Lens != "" {
		kind = arch.Lens
	}

	var hasPyManifest, hasNodeManifest, hasGoMod, hasRootHTML bool
	var hasMobileArtifact, hasExternalServiceSignal bool

	for _, raw := range paths {
		clean := strings.ToLower(strings.TrimSpace(raw))
		if clean == "" {
			continue
		}
		file := path.Base(clean)
		switch {
		case strings.Contains(clean, ".xcodeproj/") || strings.HasSuffix(clean, ".xcodeproj") || file == "androidmanifest.xml" || file == "podfile":
			hasMobileArtifact = true
		case file == "docker-compose.yml" || file == "docker-compose.yaml" || file == "compose.yml" || file == "compose.yaml" ||
			file == ".env.example" || file == ".env.sample" || file == "alembic.ini" || strings.HasSuffix(clean, "prisma/schema.prisma"):
			hasExternalServiceSignal = true
		case file == "pyproject.toml" || file == "setup.py" || file == "setup.cfg":
			hasPyManifest = true
		case file == "package.json":
			hasNodeManifest = true
		case file == "go.mod":
			hasGoMod = true
		case clean == "index.html":
			hasRootHTML = true
		}
	}

	// 1. Disqualifiers first — honest static_only explanations.
	if kind == apimodel.KindMobile || hasMobileArtifact {
		base.Reason = "Mobile / native platform build (Xcode/Android SDK)"
		return base
	}
	if hasExternalServiceSignal {
		base.Reason = "Requires external services, database, or environment secrets"
		return base
	}
	if len(paths) > 2500 || (arch != nil && len(arch.Modules) >= 6 && len(paths) > 400) {
		base.Reason = "Large monorepo / heavy multi-package build graph"
		return base
	}

	lang := strings.ToLower(strings.TrimSpace(p.Language))

	// 2. Generalized non-destructive container recipes.
	if lang == "python" || hasPyManifest {
		elig := "eligible_library"
		if kind == apimodel.KindCLI {
			elig = "eligible_cli"
		}
		return apimodel.SandboxStatus{
			Eligibility:  elig,
			Recipe:       "python-import-probe-v1",
			Reason:       "Self-contained Python source eligible for isolated --network=none import probe",
			Status:       "not_executed",
			EvidenceMode: apimodel.NotExecuted,
		}
	}
	if (lang == "javascript" || lang == "typescript" || hasNodeManifest) && (kind == apimodel.KindLibrary || kind == apimodel.KindCLI) {
		elig := "eligible_library"
		if kind == apimodel.KindCLI {
			elig = "eligible_cli"
		}
		return apimodel.SandboxStatus{
			Eligibility:  elig,
			Recipe:       "node-cli-probe-v1",
			Reason:       "Self-contained Node.js source eligible for isolated --network=none probe",
			Status:       "not_executed",
			EvidenceMode: apimodel.NotExecuted,
		}
	}
	if lang == "go" || hasGoMod {
		elig := "eligible_library"
		if kind == apimodel.KindCLI {
			elig = "eligible_cli"
		}
		return apimodel.SandboxStatus{
			Eligibility:  elig,
			Recipe:       "go-inspect-probe-v1",
			Reason:       "Self-contained Go source eligible for isolated --network=none inspect probe",
			Status:       "not_executed",
			EvidenceMode: apimodel.NotExecuted,
		}
	}
	if kind == apimodel.KindFrontend && hasRootHTML {
		return apimodel.SandboxStatus{
			Eligibility:  "eligible_web",
			Recipe:       "static-web-v1",
			Reason:       "Static web bundle eligible for isolated offline browser check",
			Status:       "not_executed",
			EvidenceMode: apimodel.NotExecuted,
		}
	}

	base.Reason = "No self-contained zero-network sandbox recipe for this stack"
	return base
}
