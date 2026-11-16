package analysis

import (
	"context"
	"log/slog"
)

// UseCacheDiagnostics configures lookup observations before the service is used.
// The trusted handler must be concurrency-safe and return promptly. Calls are
// synchronous outside domain locks; a blocked handler delays the owning request
// or work slot. No source, caller identity or shared-work attribution is logged.
func (s *Service) UseCacheDiagnostics(logger *slog.Logger) *Service {
	s.cacheDiagnostics = logger
	return s
}

type cacheLookupPhase bool

const (
	requestCacheLookup cacheLookupPhase = false
	workCacheLookup    cacheLookupPhase = true
)

func (s *Service) observeCacheLookup(phase cacheLookupPhase, hit bool) {
	if s.cacheDiagnostics == nil {
		return
	}
	label, result := "request", "miss"
	if phase == workCacheLookup {
		label = "work"
	}
	if hit {
		result = "hit"
	}
	s.cacheDiagnostics.InfoContext(context.Background(), "preview_cache_lookup", "phase", label, "result", result)
}
