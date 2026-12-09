package walkthrough

import (
	"reflect"
	"strings"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
)

func TestContentPolicyTracksEveryGenerationSettingExceptCredential(t *testing.T) {
	engine, err := NewEngine(engineConfig(), engineLedger(t))
	if err != nil {
		t.Fatal(err)
	}
	identity := Identity{RepoID: 1, Owner: "o", Name: "r", Commit: strings.Repeat("a", 40)}
	limits := analysis.DefaultLimits()
	sourcePolicy, err := analysis.SourceSnapshotPolicySHA256(analysis.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	baseline, err := engine.contentDescriptor(identity, limits, sourcePolicy, "release-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := contentIdentityKey(baseline); err != nil {
		t.Fatal(err)
	}
	for index := 0; index < reflect.TypeFor[EngineConfig]().NumField(); index++ {
		name := reflect.TypeFor[EngineConfig]().Field(index).Name
		t.Run(name, func(t *testing.T) {
			changed := *engine
			field := reflect.ValueOf(&changed.cfg).Elem().Field(index)
			switch field.Kind() {
			case reflect.String:
				field.SetString(field.String() + "-changed")
			case reflect.Int, reflect.Int64:
				field.SetInt(field.Int() + 1)
			default:
				t.Fatalf("new policy field needs a sensitivity case: %s", name)
			}
			after, err := changed.contentDescriptor(identity, limits, sourcePolicy, "release-1")
			if err != nil {
				t.Fatal(err)
			}
			if name == "APIKey" {
				if baseline != after {
					t.Fatal("credential rotation changed content identity")
				}
			} else if baseline.GenerationSHA256 == after.GenerationSHA256 {
				t.Fatal("generation setting omitted from policy")
			}
		})
	}
	changed := *engine
	changed.origin = "https://another-provider.example"
	after, err := changed.contentDescriptor(identity, limits, sourcePolicy, "release-1")
	if err != nil || after.GenerationSHA256 == baseline.GenerationSHA256 {
		t.Fatal("provider origin omitted")
	}
	after, err = engine.contentDescriptor(identity, limits, sourcePolicy, "release-2")
	if err != nil || after.GenerationSHA256 == baseline.GenerationSHA256 {
		t.Fatal("operator policy revision omitted")
	}
	if _, err := engine.contentDescriptor(identity, limits, sourcePolicy, ""); err == nil {
		t.Fatal("policy revision silently defaulted")
	}
}

func TestContentPolicyTracksAllAcquisitionLimits(t *testing.T) {
	engine, err := NewEngine(engineConfig(), engineLedger(t))
	if err != nil {
		t.Fatal(err)
	}
	identity := Identity{RepoID: 1, Owner: "o", Name: "r", Commit: strings.Repeat("a", 40)}
	limits := analysis.DefaultLimits()
	sourcePolicy, err := analysis.SourceSnapshotPolicySHA256(analysis.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	baseline, err := engine.contentDescriptor(identity, limits, sourcePolicy, "release-1")
	if err != nil {
		t.Fatal(err)
	}
	for index := 0; index < reflect.TypeFor[analysis.Limits]().NumField(); index++ {
		changed := limits
		field := reflect.ValueOf(&changed).Elem().Field(index)
		if field.Kind() != reflect.Int && field.Kind() != reflect.Int64 {
			t.Fatal("new limit requires sensitivity test")
		}
		field.SetInt(field.Int() + 1)
		after, err := engine.contentDescriptor(identity, changed, sourcePolicy, "release-1")
		if err != nil || after.AcquisitionSHA256 == baseline.AcquisitionSHA256 {
			t.Fatalf("limit omitted: %s %v", reflect.TypeFor[analysis.Limits]().Field(index).Name, err)
		}
	}
	if _, err := engine.contentDescriptor(identity, analysis.Limits{}, sourcePolicy, "release-1"); err == nil {
		t.Fatal("invalid limits accepted")
	}
	if _, err := (*Engine)(nil).contentDescriptor(identity, limits, sourcePolicy, "release-1"); err == nil {
		t.Fatal("nil engine accepted")
	}
	if _, err := new(Engine).contentDescriptor(identity, limits, sourcePolicy, "release-1"); err == nil {
		t.Fatal("unconfigured engine accepted")
	}
}

func TestContentPolicySeparatesStoryAndSourceAnalysisLimits(t *testing.T) {
	engine, err := NewEngine(engineConfig(), engineLedger(t))
	if err != nil {
		t.Fatal(err)
	}
	identity := Identity{RepoID: 1, Owner: "o", Name: "r", Commit: strings.Repeat("a", 40)}
	storyLimits := analysis.DefaultLimits()
	sourceLimits := analysis.DefaultLimits()
	sourceLimits.MaxFiles++
	sourcePolicy, err := analysis.SourceSnapshotPolicySHA256(sourceLimits)
	if err != nil {
		t.Fatal(err)
	}
	baseline, err := engine.contentDescriptor(identity, storyLimits, sourcePolicy, "release-1")
	if err != nil {
		t.Fatal(err)
	}
	digest, err := analysisPolicyDigest(sourcePolicy)
	if err != nil || digest != baseline.AnalysisSHA256 {
		t.Fatal("builder does not share the restore policy digest", err)
	}
	again, err := engine.contentDescriptor(identity, storyLimits, sourcePolicy, "release-1")
	if err != nil || again != baseline {
		t.Fatal("policy builder is not deterministic", err)
	}
	storyLimits.MaxTotalBytes++
	changedStory, err := engine.contentDescriptor(identity, storyLimits, sourcePolicy, "release-1")
	if err != nil {
		t.Fatal(err)
	}
	if changedStory.AcquisitionSHA256 == baseline.AcquisitionSHA256 || changedStory.AnalysisSHA256 != baseline.AnalysisSHA256 {
		t.Fatal("story acquisition limits substituted for source-analysis policy")
	}
	for i := 0; i < reflect.TypeFor[analysis.Limits]().NumField(); i++ {
		changed := sourceLimits
		field := reflect.ValueOf(&changed).Elem().Field(i)
		field.SetInt(field.Int() + 1)
		policy, err := analysis.SourceSnapshotPolicySHA256(changed)
		if err != nil {
			t.Fatal(err)
		}
		next, err := engine.contentDescriptor(identity, analysis.DefaultLimits(), policy, "release-1")
		if err != nil {
			t.Fatal(err)
		}
		if next.AnalysisSHA256 == baseline.AnalysisSHA256 || next.AcquisitionSHA256 != baseline.AcquisitionSHA256 || next.GenerationSHA256 != baseline.GenerationSHA256 || next.PresentationSHA256 != baseline.PresentationSHA256 {
			t.Fatalf("source-analysis limit not independently bound: %s", reflect.TypeFor[analysis.Limits]().Field(i).Name)
		}
	}
	for _, invalid := range []string{"", strings.Repeat("A", 64), strings.Repeat("a", 63), strings.Repeat("g", 64)} {
		if _, err := analysisPolicyDigest(invalid); err == nil {
			t.Fatal("malformed source policy accepted")
		}
		if _, err := engine.contentDescriptor(identity, storyLimits, invalid, "release-1"); err == nil {
			t.Fatal("builder defaulted malformed source policy")
		}
	}
}
