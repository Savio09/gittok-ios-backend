package githubclient

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestRequestBudgetAttemptsUsesEffectiveLimitsAndPhysicalFailures(t *testing.T) {
	for _, maximum := range []int{-1, 0, 1, 128, 129, math.MaxInt} {
		t.Run(strconv.Itoa(maximum), func(t *testing.T) {
			b := NewRequestBudget(maximum, 1024)
			limit := maximum
			if limit <= 0 || limit > 128 {
				limit = 80
			}
			ctx := b.Context(context.Background())
			if requestBudget(ctx) != b || b.AttemptsUsed() != 0 {
				t.Fatal("constructing a context changed budget or usage")
			}
			physical := 0
			failed := errors.New("physical transport failure")
			transport := budgetTransport{base: testBudgetTransport(func(*http.Request) (*http.Response, error) {
				physical++
				return nil, failed
			})}
			request, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.invalid", nil)
			for used := 1; used <= limit; used++ {
				if _, err := transport.RoundTrip(request); !errors.Is(err, failed) || b.AttemptsUsed() != used {
					t.Fatalf("attempt %d: err=%v usage=%d", used, err, b.AttemptsUsed())
				}
			}
			if _, err := transport.RoundTrip(request); !errors.Is(err, ErrCallBudget) || physical != limit || b.AttemptsUsed() != limit {
				t.Fatal("refused request consumed another attempt")
			}
			cancelled, cancel := context.WithCancel(b.Context(context.Background()))
			cancel()
			if _, err := transport.RoundTrip(request.WithContext(cancelled)); !errors.Is(err, context.Canceled) || b.AttemptsUsed() != limit {
				t.Fatal("cancelled request consumed another attempt")
			}
		})
	}
}

func TestRequestBudgetAttemptsIncludesRedirectsAcrossContexts(t *testing.T) {
	b := NewRequestBudget(2, 1024)
	if b.AttemptsUsed() != 0 {
		t.Fatal("new budget already consumed")
	}
	physical := 0
	c := New("", WithMaxRetries(0), WithHTTPClient(&http.Client{Transport: testBudgetTransport(func(r *http.Request) (*http.Response, error) {
		physical++
		if physical == 1 {
			return &http.Response{StatusCode: 302, Header: http.Header{"Location": {"/redirect"}}, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"id":1,"private":false}`)), Request: r}, nil
	})}))
	first, second := b.Context(context.Background()), b.Context(context.Background())
	if _, err := c.GetRepo(first, "o", "r"); err != nil || b.AttemptsUsed() != 2 {
		t.Fatalf("redirect usage=%d err=%v", b.AttemptsUsed(), err)
	}
	if requestBudget(second) != b {
		t.Fatal("context acquired replacement budget")
	}
	if _, err := c.GetRepo(second, "o", "r"); !errors.Is(err, ErrCallBudget) || physical != 2 || b.AttemptsUsed() != 2 {
		t.Fatal("new context renewed the budget")
	}
}

func TestRequestBudgetAttemptsConcurrentSnapshots(t *testing.T) {
	b := NewRequestBudget(128, 1024)
	if b.AttemptsUsed() != 0 {
		t.Fatal("new budget already consumed")
	}
	var physical atomic.Int32
	transport := budgetTransport{base: testBudgetTransport(func(*http.Request) (*http.Response, error) {
		physical.Add(1)
		return nil, io.EOF
	})}
	request, _ := http.NewRequestWithContext(b.Context(context.Background()), http.MethodGet, "https://example.invalid", nil)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for n := 0; n < 8; n++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			for k := 0; k < 32; k++ {
				_, _ = transport.RoundTrip(request)
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			last := 0
			for k := 0; k < 128; k++ {
				got := b.AttemptsUsed()
				if got < last || got > 128 {
					t.Errorf("usage regressed/overflowed: last=%d got=%d", last, got)
				}
				last = got
			}
		}()
	}
	close(start)
	wg.Wait()
	if physical.Load() != 128 || b.AttemptsUsed() != 128 {
		t.Fatal("snapshot lost physical attempts")
	}
}
