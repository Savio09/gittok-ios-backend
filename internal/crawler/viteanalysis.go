package crawler

import (
	"encoding/json"
	"regexp"
	"strings"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
)

// This intentionally small, non-executing subset accepts literal configuration
// objects, optionally wrapped in Vite's defineConfig. Expressions, plugins,
// spreads, templates, escaped strings and computed keys remain unresolved.
// https://vite.dev/guide/build.html#library-mode
var viteLiteralToken = regexp.MustCompile(`^(?:\s+|//[^\n]*(?:\n|$)|/\*(?:[^*]|\*+[^*/])*\*+/|'[^'\\\r\n]*'|"[^"\\\r\n]*"|[A-Za-z_$][A-Za-z0-9_$]*|-?[0-9]+(?:\.[0-9]+)?|[{}\[\]:,();])`)

func staticViteObject(content string) (map[string]any, bool) {
	var tokens []string
	for len(content) > 0 {
		token := viteLiteralToken.FindString(content)
		if token == "" {
			return nil, false
		}
		content = content[len(token):]
		if strings.TrimSpace(token) == "" || strings.HasPrefix(token, "//") || strings.HasPrefix(token, "/*") {
			continue
		}
		tokens = append(tokens, token)
	}
	// Only this exact import binds the supported helper. A local function named
	// defineConfig is not trusted to return the object unchanged.
	helper := false
	if len(tokens) >= 7 && strings.Join(tokens[:6], " ") == "import { defineConfig } from 'vite'" {
		helper = true
		tokens = tokens[6:]
	} else if len(tokens) >= 7 && strings.Join(tokens[:6], " ") == `import { defineConfig } from "vite"` {
		helper = true
		tokens = tokens[6:]
	}
	if helper && len(tokens) > 0 && tokens[0] == ";" {
		tokens = tokens[1:]
	}
	if len(tokens) < 3 || tokens[0] != "export" || tokens[1] != "default" {
		return nil, false
	}
	tokens = tokens[2:]
	if len(tokens) > 0 && tokens[len(tokens)-1] == ";" {
		tokens = tokens[:len(tokens)-1]
	}
	if helper && len(tokens) >= 4 && tokens[0] == "defineConfig" && tokens[1] == "(" && tokens[len(tokens)-1] == ")" {
		tokens = tokens[2 : len(tokens)-1]
	}
	if len(tokens) < 2 || tokens[0] != "{" || tokens[len(tokens)-1] != "}" {
		return nil, false
	}
	var normalized strings.Builder
	for i, token := range tokens {
		if token == "," && i+1 < len(tokens) && (tokens[i+1] == "}" || tokens[i+1] == "]") {
			continue
		}
		normalized.WriteByte(' ')
		switch {
		case token[0] == '\'' || token[0] == '"':
			encoded, _ := json.Marshal(token[1 : len(token)-1])
			normalized.Write(encoded)
		case i+1 < len(tokens) && tokens[i+1] == ":" && token != "__proto__":
			encoded, _ := json.Marshal(token)
			normalized.Write(encoded)
		default:
			normalized.WriteString(token)
		}
	}
	var config map[string]any
	if json.Unmarshal([]byte(normalized.String()), &config) != nil {
		return nil, false
	}
	return config, true
}

func staticViteLibrary(content string) bool {
	config, ok := staticViteObject(content)
	if !ok {
		return false
	}
	build, ok := config["build"].(map[string]any)
	if !ok {
		return false
	}
	lib, ok := build["lib"].(map[string]any)
	if !ok {
		return false
	}
	entry, ok := lib["entry"].(string)
	return ok && strings.TrimSpace(entry) != ""
}

func isViteConfig(p string) bool {
	switch p {
	case "vite.config.ts", "vite.config.js", "vite.config.mts", "vite.config.mjs", "vite.config.cts", "vite.config.cjs":
		return true
	}
	return false
}

func (ix *repoIndex) viteLibraryEvidence(reportUnknown bool) []Observation {
	var observations []Observation
	for _, p := range ix.paths {
		if ix.scope(p) > 1 || !isViteConfig(ix.comp.rel(p)) {
			continue
		}
		f, ok := ix.st.files[p]
		if !ok || !ix.st.complete(p) || !staticViteLibrary(f.Content) {
			if reportUnknown {
				ix.block(apimodel.KindFrontend, p+" does not establish a supported static library configuration; configuration was not executed and app entry settings remain unresolved")
			}
			continue
		}
		observations = append(observations, spanObs(p, 0, len(f.Content), f.Content, constructViteLibrary, "declares a static Vite library build entry"))
	}
	return observations
}

// A read dynamic config can switch between a library and an application even
// when a demonstration HTML/bootstrap file exists beside it.
func (ix *repoIndex) viteFrontendUncertain() bool {
	uncertain := false
	for _, p := range ix.paths {
		if !isViteConfig(ix.comp.rel(p)) {
			continue
		}
		f, read := ix.st.files[p]
		if !read {
			continue
		} // Independent listed app entries retain their own evidence.
		config, known := staticViteObject(f.Content)
		if build, ok := config["build"].(map[string]any); ok {
			if lib, present := build["lib"]; present && lib != false {
				known = false
			}
		}
		if !known || !ix.st.complete(p) {
			ix.block(apimodel.KindFrontend, p+" has dynamic, clipped or unsupported configuration; library versus application mode was not established")
			uncertain = true
		}
	}
	return uncertain
}
