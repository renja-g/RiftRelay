package metrics

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/renja-g/RiftRelay/internal/httputil"
	"github.com/renja-g/RiftRelay/internal/limiter"
	"github.com/renja-g/RiftRelay/internal/router"
)

// Collector holds all Prometheus metrics for RiftRelay.
type Collector struct {
	totalRequests  *prometheus.CounterVec
	inflight       *prometheus.GaugeVec
	admissionTotal *prometheus.CounterVec
	queueDepth     *prometheus.GaugeVec
	upstreamTotal  *prometheus.CounterVec

	requestDuration  *prometheus.HistogramVec
	queueWaitSeconds *prometheus.HistogramVec
	upstreamDuration *prometheus.HistogramVec
	retryAfter       *prometheus.HistogramVec

	handler http.Handler
}

// responseRecorder wraps http.ResponseWriter to capture the status code.
type responseRecorder struct {
	http.ResponseWriter
	statusCode  int
	wroteHeader bool
}

func (rr *responseRecorder) WriteHeader(code int) {
	if rr.wroteHeader {
		return
	}
	rr.wroteHeader = true
	rr.statusCode = code
	rr.ResponseWriter.WriteHeader(code)
}

func (rr *responseRecorder) Unwrap() http.ResponseWriter {
	return rr.ResponseWriter
}

// NewCollector creates a new metrics collector with all Prometheus metrics registered.
func NewCollector() *Collector {
	registry := prometheus.NewRegistry()

	registry.MustRegister(collectors.NewGoCollector())
	registry.MustRegister(collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))

	c := &Collector{
		totalRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "riftrelay_http_requests_total",
			Help: "Total number of HTTP requests received",
		}, []string{"region", "endpoint", "priority"}),
		inflight: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "riftrelay_http_inflight",
			Help: "Number of requests currently being processed",
		}, []string{"region", "endpoint", "priority"}),
		admissionTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "riftrelay_admission_total",
			Help: "Total number of admission control decisions",
		}, []string{"outcome", "region", "endpoint", "priority", "budget_id"}),
		queueDepth: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "riftrelay_queue_depth",
			Help: "Current queue depth per bucket and priority",
		}, []string{"bucket", "priority"}),
		upstreamTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "riftrelay_upstream_responses_total",
			Help: "Total number of upstream responses by status code",
		}, []string{"code", "region", "endpoint", "priority"}),
		requestDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "riftrelay_request_duration_seconds",
			Help:    "HTTP request duration in seconds",
			Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60, 120, 300},
		}, []string{"region", "priority", "status_code"}),
		queueWaitSeconds: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "riftrelay_queue_wait_seconds",
			Help:    "Time spent waiting in admission queue",
			Buckets: []float64{.001, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60, 120, 300},
		}, []string{"bucket", "priority", "budget_id"}),
		upstreamDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "riftrelay_upstream_duration_seconds",
			Help:    "Upstream request duration in seconds",
			Buckets: []float64{.01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60, 120, 300},
		}, []string{"region", "bucket"}),
		retryAfter: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "riftrelay_upstream_retry_after_seconds",
			Help:    "Retry-After of upstream 429 responses by the Riot limit that rejected them",
			Buckets: []float64{0, 1, 2, 5, 10, 30, 60, 120, 600},
		}, []string{"region", "endpoint", "limit_type"}),
	}

	registry.MustRegister(
		c.totalRequests,
		c.inflight,
		c.admissionTotal,
		c.queueDepth,
		c.upstreamTotal,
		c.requestDuration,
		c.queueWaitSeconds,
		c.upstreamDuration,
		c.retryAfter,
	)

	c.handler = promhttp.HandlerFor(registry, promhttp.HandlerOpts{
		Registry: registry,
	})

	return c
}

// Middleware returns an HTTP middleware that tracks request metrics.
// It records total requests, inflight requests, and request duration with labels.
func (c *Collector) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		priority := "normal"
		if strings.EqualFold(r.Header.Get("X-Priority"), "high") {
			priority = "high"
		}

		var region, endpoint string
		if info, ok := router.PathFromContext(r.Context()); ok {
			region = info.Region
			endpoint = endpointFromBucket(info.Bucket)
		} else {
			region, endpoint = "unknown", "unknown"
		}

		c.totalRequests.WithLabelValues(region, endpoint, priority).Inc()
		c.inflight.WithLabelValues(region, endpoint, priority).Inc()
		defer c.inflight.WithLabelValues(region, endpoint, priority).Dec()

		recorder := &responseRecorder{ResponseWriter: w, statusCode: http.StatusOK}

		start := time.Now()
		next.ServeHTTP(recorder, r)
		duration := time.Since(start)

		c.requestDuration.WithLabelValues(region, priority, statusCodeStr(recorder.statusCode)).Observe(duration.Seconds())
	})
}

// ObserveQueueDepth records the current queue depth for a bucket and priority.
func (c *Collector) ObserveQueueDepth(bucket string, priority limiter.Priority, depth int) {
	c.queueDepth.WithLabelValues(bucket, priority.String()).Set(float64(depth))
}

// ObserveQueueWait records the time spent waiting for admission.
func (c *Collector) ObserveQueueWait(bucket string, priority limiter.Priority, budgetID string, wait time.Duration) {
	c.queueWaitSeconds.WithLabelValues(bucket, priority.String(), budgetID).Observe(wait.Seconds())
}

// ObserveAdmissionResult records the outcome of an admission decision.
func (c *Collector) ObserveAdmissionResult(outcome, region, bucket, priority string, budgetID string) {
	c.admissionTotal.WithLabelValues(outcome, region, endpointFromBucket(bucket), priority, budgetID).Inc()
}

// ObserveUpstream records upstream response metrics.
func (c *Collector) ObserveUpstream(statusCode int, region, bucket, priority string) {
	c.upstreamTotal.WithLabelValues(statusCodeStr(statusCode), region, endpointFromBucket(bucket), priority).Inc()
}

// ObserveRateLimited records an upstream 429 with the limit Riot names in
// X-Rate-Limit-Type and the Retry-After it asks for. Without Retry-After the
// limiter does not pause, so the observation is zero seconds.
func (c *Collector) ObserveRateLimited(region, bucket string, header http.Header) {
	retryAfter, _ := httputil.ParseRetryAfter(header.Get("Retry-After"))
	c.retryAfter.WithLabelValues(region, endpointFromBucket(bucket), rateLimitType(header.Get("X-Rate-Limit-Type"))).Observe(retryAfter.Seconds())
}

// rateLimitType bounds the limit_type label to the types Riot is known to send.
// Riot sends "server" although its documentation does not list it.
func rateLimitType(value string) string {
	switch limitType := strings.ToLower(strings.TrimSpace(value)); limitType {
	case "application", "method", "service", "server":
		return limitType
	case "":
		return "unspecified"
	default:
		return "other"
	}
}

// ObserveUpstreamDuration records upstream request duration with region and bucket labels.
func (c *Collector) ObserveUpstreamDuration(region, bucket string, duration time.Duration) {
	c.upstreamDuration.WithLabelValues(region, bucket).Observe(duration.Seconds())
}

// ServeHTTP implements http.Handler to expose metrics in Prometheus format.
func (c *Collector) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.handler.ServeHTTP(w, r)
}

// endpointFromBucket strips the "region:" prefix from a bucket to get the canonical endpoint.
func endpointFromBucket(bucket string) string {
	if idx := strings.IndexByte(bucket, ':'); idx >= 0 {
		return bucket[idx+1:]
	}
	return bucket
}

// statusCodeStr returns a pre-allocated string for common HTTP status codes.
func statusCodeStr(code int) string {
	switch code {
	case 200:
		return "200"
	case 201:
		return "201"
	case 204:
		return "204"
	case 400:
		return "400"
	case 401:
		return "401"
	case 403:
		return "403"
	case 404:
		return "404"
	case 408:
		return "408"
	case 429:
		return "429"
	case 499:
		return "499"
	case 500:
		return "500"
	case 502:
		return "502"
	case 503:
		return "503"
	case 504:
		return "504"
	default:
		return strconv.Itoa(code)
	}
}
