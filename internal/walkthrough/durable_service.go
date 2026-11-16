package walkthrough

import (
	"context"
	"net/http"
)

// The durable consumer is private until migration and production activation
// have been qualified. It shares the sole worker owner; it owns no job registry.
type durableService struct{ owner *offlineAdmissionOwner }

func newDurableService(owner *offlineAdmissionOwner) (*durableService, error) {
	if !owner.registeredLifecycle() || owner.workers == nil {
		return nil, errProbeOwner
	}
	return &durableService{owner: owner}, nil
}
func (s *durableService) Close(ctx context.Context) error {
	if s == nil || !s.owner.registeredLifecycle() {
		return errProbeOwner
	}
	return s.owner.Close(ctx)
}
func (s *durableService) Handler() http.Handler { return http.HandlerFunc(s.serveHTTP) }
