package crawler

import (
	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"testing"
)

func TestFlutterSDKAndApplicationBoundary(t *testing.T) {
	for _, tc := range []struct {
		name, manifest string
		paths          []string
		mobile         bool
	}{
		{"runtime app", "dependencies:\n  flutter:\n    sdk: flutter\n", []string{"lib/main.dart"}, true},
		{"dev SDK", "dev_dependencies:\n  flutter:\n    sdk: flutter\n", []string{"lib/main.dart"}, false},
		{"runtime library", "dependencies:\n  flutter:\n    sdk: flutter\n", []string{"lib/widget.dart"}, false},
		{"plugin with platform sources", "dependencies:\n  flutter:\n    sdk: flutter\n", []string{"lib/plugin.dart", "android/src/Plugin.kt", "ios/Classes/Plugin.swift"}, false},
		{"wrong SDK", "dependencies:\n  flutter:\n    sdk: dart\n", []string{"lib/main.dart"}, false},
		{"hosted misleading key", "dependencies:\n  flutter: ^1.0.0\n", []string{"lib/main.dart"}, false},
		{"path misleading key", "dependencies:\n  flutter:\n    path: ../fake\n", []string{"lib/main.dart"}, false},
		{"example entry", "dependencies:\n  flutter:\n    sdk: flutter\n", []string{"example/lib/main.dart"}, false},
		{"malformed YAML", "dependencies: [\n", []string{"lib/main.dart"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			insp := InspectionFromSources("Dart", append([]string{"pubspec.yaml"}, tc.paths...), map[string]string{"pubspec.yaml": "name: renamed_package\n" + tc.manifest})
			got := Classify(insp)
			if (got.Kind == apimodel.KindMobile) != tc.mobile {
				t.Fatalf("got %s/%s, mobile=%v: %v", got.Kind, got.Status, tc.mobile, got.Limitations)
			}
			if got.Basis != nil {
				basisPremisesValidate(t, insp, got.Basis)
			}
		})
	}
}
