package telemetry

import (
	"math"
	"sort"
	"sync"
	"time"
)

// RouteMetric summarizes bounded in-memory HTTP traffic for a single registered route.
type RouteMetric struct {
	Route         string  `json:"route"`
	Requests      int64   `json:"requests"`
	Errors4xx     int64   `json:"errors_4xx"`
	Errors5xx     int64   `json:"errors_5xx"`
	AvgDurationMS float64 `json:"avg_duration_ms"`
}

// HTTPMetricsSnapshot is the point-in-time JSON summary returned by /v1/internal/metrics.
type HTTPMetricsSnapshot struct {
	UptimeSeconds int64         `json:"uptime_seconds"`
	TotalRequests int64         `json:"total_requests"`
	Routes        []RouteMetric `json:"routes"`
}

type routeAccumulator struct {
	requests      int64
	errors4xx     int64
	errors5xx     int64
	totalDuration time.Duration
}

// Collector tracks bounded, source-free per-route request counts and latencies.
type Collector struct {
	startedAt time.Time
	mu        sync.Mutex
	routes    map[string]*routeAccumulator
	total     int64
}

// NewCollector returns an initialized in-memory HTTP metrics collector.
func NewCollector() *Collector {
	return &Collector{
		startedAt: time.Now().UTC(),
		routes:    map[string]*routeAccumulator{},
	}
}

// Record adds one completed HTTP request observation to the collector.
func (c *Collector) Record(route string, status int, dur time.Duration) {
	if c == nil {
		return
	}
	if route == "" {
		route = "unmatched"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.total++
	acc := c.routes[route]
	if acc == nil {
		acc = &routeAccumulator{}
		c.routes[route] = acc
	}
	acc.requests++
	if status >= 400 && status < 500 {
		acc.errors4xx++
	} else if status >= 500 {
		acc.errors5xx++
	}
	acc.totalDuration += dur
}

// Snapshot returns a stable, sorted copy of accumulated HTTP metrics.
func (c *Collector) Snapshot() HTTPMetricsSnapshot {
	if c == nil {
		return HTTPMetricsSnapshot{Routes: []RouteMetric{}}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]RouteMetric, 0, len(c.routes))
	for route, acc := range c.routes {
		avgMS := 0.0
		if acc.requests > 0 {
			avgMS = math.Round((float64(acc.totalDuration)/float64(time.Millisecond)/float64(acc.requests))*100) / 100
		}
		out = append(out, RouteMetric{
			Route:         route,
			Requests:      acc.requests,
			Errors4xx:     acc.errors4xx,
			Errors5xx:     acc.errors5xx,
			AvgDurationMS: avgMS,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Route < out[j].Route })
	uptime := int64(time.Since(c.startedAt).Seconds())
	if uptime < 0 {
		uptime = 0
	}
	return HTTPMetricsSnapshot{
		UptimeSeconds: uptime,
		TotalRequests: c.total,
		Routes:        out,
	}
}
