package walkthrough

import "time"

// One owned Engine copy updates these scalars on the queue runner. Do entries
// are not proof of transmission/billing; body bytes are offered/read, not wire
// bytes. Only Do and bounded ReadAll time contributes, not accounting or Close.
type providerHTTPStats struct {
	attempts, requestBytes, readBytes int64
	elapsed                           time.Duration
	now                               func() time.Time // Private deterministic-test seam; production uses time.Now.
}

func (s *providerHTTPStats) start() time.Time {
	if s == nil {
		return time.Time{}
	}
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}
func (s *providerHTTPStats) beginAttempt(bodyBytes int) time.Time {
	if s == nil {
		return time.Time{}
	}
	s.attempts++
	s.requestBytes += int64(bodyBytes)
	return s.start()
}
func (s *providerHTTPStats) endWait(started time.Time) {
	if s != nil {
		s.elapsed += max(s.start().Sub(started), 0)
	}
}
func (s *providerHTTPStats) endRead(started time.Time, bytes int) {
	if s == nil {
		return
	}
	s.endWait(started)
	s.readBytes += int64(bytes)
}
func (d *workerDiagnostics) providerStats() *providerHTTPStats {
	if d == nil {
		return nil
	}
	return &d.provider
}
