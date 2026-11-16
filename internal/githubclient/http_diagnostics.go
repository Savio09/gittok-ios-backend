package githubclient

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"log/slog"
	"sync"
	"time"
)

// WithHTTPDiagnostics enables physical HTTP observations, never logical request
// or execution attribution. The trusted handler must be concurrency-safe and
// return promptly. It runs synchronously outside domain locks, after lease
// release; a blocked handler can still delay the enclosing operation's owner.
func WithHTTPDiagnostics(logger *slog.Logger) Option {
	return func(c *Client) {
		c.diagnostics = nil
		if logger != nil {
			c.diagnostics = &httpDiagnostics{logger: logger}
		}
	}
}

type httpDiagnostics struct {
	logger *slog.Logger
	now    func() time.Time // private deterministic-test seam
}

func (d *httpDiagnostics) clock() time.Time {
	if d == nil {
		return time.Time{}
	}
	if d.now != nil {
		return d.now()
	}
	return time.Now()
}
func (d *httpDiagnostics) elapsed(start time.Time) time.Duration {
	return max(d.clock().Sub(start), 0)
}
func (d *httpDiagnostics) begin(wait time.Duration) *httpAttempt {
	if d == nil {
		return nil
	}
	var id [16]byte
	rand.Read(id[:])
	return &httpAttempt{sink: d, id: hex.EncodeToString(id[:]), wait: wait, status: "none"}
}

type httpAttempt struct {
	sink                    *httpDiagnostics
	id, status, completion  string
	wait, transport, read   time.Duration
	bytes                   int64
	readFailed, closeFailed bool
}

func (a *httpAttempt) emit() {
	if a == nil {
		return
	}
	a.sink.logger.InfoContext(context.Background(), "github_http_attempt_observed",
		"github_attempt_id", a.id, "scheduler_wait_ms", float64(a.wait)/float64(time.Millisecond),
		"transport_ms", float64(a.transport)/float64(time.Millisecond), "body_read_ms", float64(a.read)/float64(time.Millisecond),
		"body_bytes_read", a.bytes, "status_class", a.status, "completion", a.completion,
		"read_failed", a.readFailed, "close_failed", a.closeFailed)
}
func httpStatusClass(code int) string {
	if code >= 100 && code < 600 {
		return []string{"1xx", "2xx", "3xx", "4xx", "5xx"}[code/100-1]
	}
	return "other"
}

// This wrapper is outside scheduledBody, below capResponse. It observes the
// detection byte and existing redirect reads, without adding reads or drains.
type diagnosticBody struct {
	io.ReadCloser
	mu              sync.Mutex
	attempt         httpAttempt
	active          int
	closed, emitted bool
}

func (b *diagnosticBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	if b.closed { // Reads after the first completed Close cannot reopen its event.
		b.mu.Unlock()
		return b.ReadCloser.Read(p)
	}
	b.active++
	b.mu.Unlock()
	started := b.attempt.sink.clock()
	n, err := b.ReadCloser.Read(p)
	elapsed := b.attempt.sink.elapsed(started)
	b.mu.Lock()
	b.active--
	b.attempt.bytes += int64(n)
	b.attempt.read += elapsed
	b.attempt.readFailed = b.attempt.readFailed || err != nil && err != io.EOF
	observation := b.claimLocked()
	b.mu.Unlock()
	observation.emit()
	return n, err
}
func (b *diagnosticBody) Close() error {
	err := b.ReadCloser.Close() // Preserve every delegation and lease release.
	b.mu.Lock()
	if !b.closed { // The first completed Close owns close_failed, not later calls.
		b.closed = true
		b.attempt.closeFailed = err != nil
	}
	observation := b.claimLocked()
	b.mu.Unlock()
	observation.emit()
	return err
}
func (b *diagnosticBody) claimLocked() *httpAttempt {
	if !b.closed || b.active != 0 || b.emitted {
		return nil
	}
	b.emitted = true
	snapshot := b.attempt
	return &snapshot
}
