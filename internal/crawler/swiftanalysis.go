package crawler

import (
	"regexp"
	"strings"
)

// swiftPackageSummary captures static, regex-bounded declarations from
// Package.swift without executing Swift.
type swiftPackageSummary struct {
	name      string
	libStart  int
	libEnd    int
	execStart int
	execEnd   int
	hasIOS    bool
}

var (
	reSwiftPackageName = regexp.MustCompile(`(?m)\bname\s*:\s*"([^"]+)"`)
	reSwiftLibrary     = regexp.MustCompile(`\.library\s*\(`)
	reSwiftExecutable  = regexp.MustCompile(`\.(?:executable|executableTarget)\s*\(`)
	reSwiftIOS         = regexp.MustCompile(`(?:\.iOS\s*\(|\bSwiftUI\b)`)
	reAndroidAppTag    = regexp.MustCompile(`<application\b[^>]*>`)
)

func parseSwiftPackage(content string) swiftPackageSummary {
	var out swiftPackageSummary
	if m := reSwiftPackageName.FindStringSubmatch(content); len(m) == 2 {
		out.name = strings.TrimSpace(m[1])
	}
	if loc := reSwiftLibrary.FindStringIndex(content); loc != nil {
		out.libStart, out.libEnd = loc[0], loc[1]
	}
	if loc := reSwiftExecutable.FindStringIndex(content); loc != nil {
		out.execStart, out.execEnd = loc[0], loc[1]
	}
	out.hasIOS = reSwiftIOS.MatchString(content)
	return out
}

func (s swiftPackageSummary) hasLibrary() bool    { return s.libEnd > s.libStart }
func (s swiftPackageSummary) hasExecutable() bool { return s.execEnd > s.execStart }

// androidApplicationSpan returns the byte range of the first <application ...>
// tag in an AndroidManifest.xml file, or (0, 0) when absent.
func androidApplicationSpan(content string) (start, end int) {
	loc := reAndroidAppTag.FindStringIndex(content)
	if loc == nil {
		return 0, 0
	}
	return loc[0], loc[1]
}
