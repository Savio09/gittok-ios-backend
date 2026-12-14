package crawler

import "gopkg.in/yaml.v3"

// This file holds the Dart/pubspec parsing the classifier relies on. The
// classification review (Slice 3d) showed the old substring match turning the
// word "flutter" in a pubspec comment into a Flutter SDK declaration; parsing
// the actual dependency tables closes that. A comment is not a dependency.

// pubspec is the slice of pubspec.yaml the classifier reads: the dependency
// tables, so a real Flutter SDK dependency can be told from an incidental
// mention of the word "flutter".
type pubspec struct {
	Name            string         `yaml:"name"`
	Dependencies    map[string]any `yaml:"dependencies"`
	DevDependencies map[string]any `yaml:"dev_dependencies"`
}

// pubspecFlutterTable returns the table ("dependencies" or "dev_dependencies")
// in which a pubspec.yaml declares the Flutter SDK, or "" when it does not —
// parsed from YAML, so a comment mentioning flutter never counts.
func pubspecFlutterTable(content string) string {
	var p pubspec
	if err := yaml.Unmarshal([]byte(content), &p); err != nil {
		return ""
	}
	if flutterSDK(p.Dependencies["flutter"]) {
		return "dependencies"
	}
	if flutterSDK(p.DevDependencies["flutter"]) {
		return "dev_dependencies"
	}
	return ""
}

// pubspecUsesFlutter reports whether a pubspec.yaml declares a Flutter SDK
// dependency in either table.
func pubspecUsesFlutter(content string) bool { return pubspecFlutterTable(content) != "" }

// SDK sources are explicit maps; a hosted/path dependency named flutter is not
// a declaration of the Flutter SDK. https://dart.dev/tools/pub/dependencies#sdk
func flutterSDK(value any) bool {
	declaration, ok := value.(map[string]any)
	if !ok || declaration["sdk"] != "flutter" {
		return false
	}
	for key := range declaration {
		if key != "sdk" && key != "version" {
			return false
		}
	}
	return true
}

func pubspecParsed(content string) bool {
	var p pubspec
	return yaml.Unmarshal([]byte(content), &p) == nil
}
