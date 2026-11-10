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
	baseline, err := engine.contentDescriptor(identity, limits, "release-1")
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
			after, err := changed.contentDescriptor(identity, limits, "release-1")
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
	after, err := changed.contentDescriptor(identity, limits, "release-1")
	if err != nil || after.GenerationSHA256 == baseline.GenerationSHA256 {
		t.Fatal("provider origin omitted")
	}
	after, err = engine.contentDescriptor(identity, limits, "release-2")
	if err != nil || after.GenerationSHA256 == baseline.GenerationSHA256 {
		t.Fatal("operator policy revision omitted")
	}
	if _, err := engine.contentDescriptor(identity, limits, ""); err == nil {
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
	baseline, err := engine.contentDescriptor(identity, limits, "release-1")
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
		after, err := engine.contentDescriptor(identity, changed, "release-1")
		if err != nil || after.AcquisitionSHA256 == baseline.AcquisitionSHA256 {
			t.Fatalf("limit omitted: %s %v", reflect.TypeFor[analysis.Limits]().Field(index).Name, err)
		}
	}
	if _, err := engine.contentDescriptor(identity, analysis.Limits{}, "release-1"); err == nil {
		t.Fatal("invalid limits accepted")
	}
	if _, err := (*Engine)(nil).contentDescriptor(identity, limits, "release-1"); err == nil {
		t.Fatal("nil engine accepted")
	}
	if _, err := new(Engine).contentDescriptor(identity, limits, "release-1"); err == nil {
		t.Fatal("unconfigured engine accepted")
	}
}
