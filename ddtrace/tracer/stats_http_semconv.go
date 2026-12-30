// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package tracer

import (
	"slices"
	"strconv"
	"time"

	otlpcommon "go.opentelemetry.io/proto/otlp/common/v1"
	otlpmetrics "go.opentelemetry.io/proto/otlp/metrics/v1"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/internal/locking"
)

type httpSemconvMetric uint8

const (
	httpServerDuration httpSemconvMetric = iota
	httpClientDuration
	httpSemconvMetricCount
)

const (
	keyInferredSpan  = "_dd.inferred_span"
	errorTypeUnknown = "_OTHER"

	// httpSemconvCardinalityLimit is the OTel SDK default limit of attribute
	// sets per metric.
	httpSemconvCardinalityLimit = 2000
	// httpSemconvBufferLen is the number of past time buckets kept open for late
	// spans, as in the agent's span concentrator.
	httpSemconvBufferLen = 2
)

var httpSemconvMetricNames = [httpSemconvMetricCount]string{
	httpServerDuration: "http.server.request.duration",
	httpClientDuration: "http.client.request.duration",
}

// httpSemconvDurationBounds are the bucket boundaries, in seconds, that the
// OTel HTTP semantic conventions advise for request durations.
var httpSemconvDurationBounds = []float64{0.005, 0.01, 0.025, 0.05, 0.075, 0.1, 0.25, 0.5, 0.75, 1, 2.5, 5, 7.5, 10}

// httpSemconvAttrs holds the attributes of an OTel HTTP semantic-convention
// data point. A zero value means the attribute is absent.
type httpSemconvAttrs struct {
	method, scheme, route, address, errorType string
	port, statusCode                          int
}

type httpSemconvPoint struct {
	metric   httpSemconvMetric
	attrs    httpSemconvAttrs
	duration int64 // nanoseconds
	end      int64 // nanoseconds since the Unix epoch
}

// newHTTPSemconvPoint returns the data point for s, and false when s is not an
// HTTP server or client span tagged with OTel semantic conventions.
//
// +checklocksignore — Post-finish: reads finished span fields during stats computation.
func newHTTPSemconvPoint(s *Span) (*httpSemconvPoint, bool) {
	kind, _ := s.meta.Get(ext.SpanKind)
	var metric httpSemconvMetric
	switch {
	case s.spanType == ext.SpanTypeWeb && kind == ext.SpanKindServer:
		if _, inferred := s.metrics[keyInferredSpan]; inferred {
			return nil, false
		}
		metric = httpServerDuration
	case s.spanType == ext.SpanTypeHTTP && kind == ext.SpanKindClient:
		metric = httpClientDuration
	default:
		return nil, false
	}
	method, _ := s.meta.Get(ext.HTTPRequestMethod)
	if method == "" {
		return nil, false
	}

	attrs := httpSemconvAttrs{method: method}
	status, _ := s.meta.Get(ext.HTTPResponseStatusCode)
	attrs.statusCode, _ = strconv.Atoi(status)
	if metric == httpServerDuration {
		attrs.scheme, _ = s.meta.Get(ext.URLScheme)
		attrs.route, _ = s.meta.Get(ext.HTTPRoute)
	} else {
		attrs.address, _ = s.meta.Get(ext.ServerAddress)
		attrs.port = int(s.metrics[ext.ServerPort])
	}
	if s.error != 0 {
		attrs.errorType, _ = s.meta.Get(ext.ErrorType)
		if attrs.errorType == "" {
			attrs.errorType = errorTypeUnknown
		}
	}
	return &httpSemconvPoint{
		metric:   metric,
		attrs:    attrs,
		duration: s.duration,
		end:      s.start + s.duration,
	}, true
}

type httpSemconvKey struct {
	version  string
	metric   httpSemconvMetric
	overflow bool
	attrs    httpSemconvAttrs
}

type httpSemconvHistogram struct {
	bucketCounts  []uint64
	count         uint64
	sum, min, max float64 // seconds
}

type httpSemconvBucket struct {
	histograms    map[httpSemconvKey]*httpSemconvHistogram
	attributeSets [httpSemconvMetricCount]int
}

// httpSemconvAggregator aggregates OTel HTTP semantic-convention metrics into
// explicit-bucket histograms, one set per time bucket.
//
// It is a proof-of-concept choice to keep this aggregation inside the tracer: a
// clean realization may have to involve changes in pkg/trace/stats, whose
// shared aggregation key lacks some of the semantic-convention attributes.
type httpSemconvAggregator struct {
	bucketSize int64

	mu       locking.Mutex
	buckets  map[int64]*httpSemconvBucket // +checklocks:mu
	oldest   int64                        // +checklocks:mu
	overflow int64                        // +checklocks:mu
}

func newHTTPSemconvAggregator(bucketSize int64) *httpSemconvAggregator {
	return &httpSemconvAggregator{
		bucketSize: bucketSize,
		buckets:    make(map[int64]*httpSemconvBucket),
		oldest:     alignTs(time.Now().UnixNano(), bucketSize),
	}
}

func (a *httpSemconvAggregator) add(p *httpSemconvPoint, version string) {
	now := time.Now().UnixNano()
	a.mu.Lock()
	defer a.mu.Unlock()
	start := max(alignTs(p.end, a.bucketSize), a.oldest)
	if start > now {
		start = max(alignTs(now, a.bucketSize), a.oldest)
	}
	bucket, ok := a.buckets[start]
	if !ok {
		bucket = &httpSemconvBucket{histograms: make(map[httpSemconvKey]*httpSemconvHistogram)}
		a.buckets[start] = bucket
	}

	key := httpSemconvKey{version: version, metric: p.metric, attrs: p.attrs}
	histogram, ok := bucket.histograms[key]
	if !ok && bucket.attributeSets[p.metric] >= httpSemconvCardinalityLimit {
		a.overflow++
		// The version is dropped too, so that there is a single overflow series.
		key = httpSemconvKey{metric: p.metric, overflow: true}
		histogram, ok = bucket.histograms[key]
	}
	if !ok {
		histogram = &httpSemconvHistogram{bucketCounts: make([]uint64, len(httpSemconvDurationBounds)+1)}
		bucket.histograms[key] = histogram
		if !key.overflow {
			bucket.attributeSets[p.metric]++
		}
	}
	histogram.record(float64(p.duration) / float64(time.Second))
}

func (h *httpSemconvHistogram) record(value float64) {
	if h.count == 0 || value < h.min {
		h.min = value
	}
	h.max = max(h.max, value)
	h.sum += value
	h.count++
	// Bucket i covers (bounds[i-1], bounds[i]].
	i, _ := slices.BinarySearch(httpSemconvDurationBounds, value)
	h.bucketCounts[i]++
}

// flush removes the closed time buckets, or all of them when includeCurrent is
// true. It returns their metrics per payload version, and the number of points
// that went to an overflow series since the previous flush.
func (a *httpSemconvAggregator) flush(now int64, includeCurrent bool) (map[string][]*otlpmetrics.Metric, int64) {
	a.mu.Lock()
	defer a.mu.Unlock()

	type series struct {
		version string
		metric  httpSemconvMetric
	}
	points := make(map[series][]*otlpmetrics.HistogramDataPoint)
	for start, bucket := range a.buckets {
		if !includeCurrent && start > now-httpSemconvBufferLen*a.bucketSize {
			continue
		}
		for key, histogram := range bucket.histograms {
			s := series{key.version, key.metric}
			points[s] = append(points[s], histogram.dataPoint(key, start, start+a.bucketSize))
		}
		delete(a.buckets, start)
	}
	a.oldest = max(a.oldest, alignTs(now, a.bucketSize)-(httpSemconvBufferLen-1)*a.bucketSize)

	metrics := make(map[string][]*otlpmetrics.Metric)
	for s, dataPoints := range points {
		metrics[s.version] = append(metrics[s.version], &otlpmetrics.Metric{
			Name: httpSemconvMetricNames[s.metric],
			Unit: "s",
			Data: &otlpmetrics.Metric_Histogram{
				Histogram: &otlpmetrics.Histogram{
					AggregationTemporality: otlpmetrics.AggregationTemporality_AGGREGATION_TEMPORALITY_DELTA,
					DataPoints:             dataPoints,
				},
			},
		})
	}
	overflow := a.overflow
	a.overflow = 0
	return metrics, overflow
}

func (h *httpSemconvHistogram) dataPoint(key httpSemconvKey, start, end int64) *otlpmetrics.HistogramDataPoint {
	return &otlpmetrics.HistogramDataPoint{
		StartTimeUnixNano: uint64(start),
		TimeUnixNano:      uint64(end),
		Count:             h.count,
		Sum:               &h.sum,
		Min:               &h.min,
		Max:               &h.max,
		ExplicitBounds:    httpSemconvDurationBounds,
		BucketCounts:      h.bucketCounts,
		Attributes:        key.attributes(),
	}
}

func (k httpSemconvKey) attributes() []*otlpcommon.KeyValue {
	if k.overflow {
		return []*otlpcommon.KeyValue{otlpKeyValue("otel.metric.overflow", otlpBoolValue(true))}
	}
	attrs := []*otlpcommon.KeyValue{otlpKeyValue("network.protocol.name", otlpStringValue("http"))}
	addString := func(name, value string) {
		if value != "" {
			attrs = append(attrs, otlpKeyValue(name, otlpStringValue(value)))
		}
	}
	addInt := func(name string, value int) {
		if value != 0 {
			attrs = append(attrs, otlpKeyValue(name, otlpIntValue(int64(value))))
		}
	}
	addString(ext.HTTPRequestMethod, k.attrs.method)
	addString(ext.URLScheme, k.attrs.scheme)
	addString(ext.HTTPRoute, k.attrs.route)
	addString(ext.ServerAddress, k.attrs.address)
	addInt(ext.ServerPort, k.attrs.port)
	addInt(ext.HTTPResponseStatusCode, k.attrs.statusCode)
	addString(ext.ErrorType, k.attrs.errorType)
	return attrs
}
