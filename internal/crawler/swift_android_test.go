package crawler

import (
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
)

func TestSwiftPMClassification(t *testing.T) {
	t.Run("library package", func(t *testing.T) {
		pkg := `// swift-tools-version: 5.9
import PackageDescription
let package = Package(
    name: "ComposableArchitecture",
    platforms: [.iOS(.v16), .macOS(.v13)],
    products: [
        .library(name: "ComposableArchitecture", targets: ["ComposableArchitecture"])
    ],
    targets: [
        .target(name: "ComposableArchitecture")
    ]
)`
		insp := InspectionFromSources("Swift", []string{"Package.swift", "Sources/ComposableArchitecture/Store.swift"}, map[string]string{
			"Package.swift": pkg,
		})
		got := Classify(insp)
		if got.Status != VerdictResolved || got.Kind != apimodel.KindLibrary {
			t.Fatalf("got %s/%s, want library/resolved; limits=%v", got.Kind, got.Status, got.Limitations)
		}
	})

	t.Run("executable CLI package", func(t *testing.T) {
		pkg := `// swift-tools-version: 5.9
import PackageDescription
let package = Package(
    name: "SwiftTool",
    products: [
        .executable(name: "swift-tool", targets: ["SwiftTool"])
    ],
    targets: [
        .executableTarget(name: "SwiftTool")
    ]
)`
		insp := InspectionFromSources("Swift", []string{"Package.swift", "Sources/SwiftTool/main.swift"}, map[string]string{
			"Package.swift": pkg,
		})
		got := Classify(insp)
		if got.Status != VerdictResolved || got.Kind != apimodel.KindCLI {
			t.Fatalf("got %s/%s, want cli/resolved; limits=%v", got.Kind, got.Status, got.Limitations)
		}
	})
}

func TestAndroidManifestClassification(t *testing.T) {
	manifest := `<?xml version="1.0" encoding="utf-8"?>
<manifest xmlns:android="http://schemas.android.com/apk/res/android">
    <application android:label="SampleApp">
        <activity android:name=".MainActivity" />
    </application>
</manifest>`
	insp := InspectionFromSources("Kotlin", []string{
		"build.gradle",
		"app/src/main/AndroidManifest.xml",
		"app/src/main/java/com/example/MainActivity.kt",
	}, map[string]string{
		"app/src/main/AndroidManifest.xml": manifest,
	})
	got := Classify(insp)
	if got.Status != VerdictResolved || got.Kind != apimodel.KindMobile {
		t.Fatalf("got %s/%s, want mobile/resolved; limits=%v", got.Kind, got.Status, got.Limitations)
	}
}

func TestWorkspaceProductManifestSelectionPriority(t *testing.T) {
	names := []string{"package.json", "README.md"}
	for _, pkg := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l", "m", "n", "o", "p"} {
		names = append(names, "packages/"+pkg+"/package.json")
	}
	names = append(names, "excalidraw-app/package.json")
	selected := SelectFiles(blobs(names...), DefaultSelectionBudget())
	if !contains(selected, "excalidraw-app/package.json") {
		t.Fatalf("expected excalidraw-app/package.json to be prioritized in selection: %v", paths(selected))
	}
}
