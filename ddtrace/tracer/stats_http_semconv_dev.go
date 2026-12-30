// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package tracer

import (
	"time"

	otlpmetrics "go.opentelemetry.io/proto/otlp/metrics/v1"

	"github.com/DataDog/dd-trace-go/v2/internal/httpsemconv"
	"github.com/DataDog/dd-trace-go/v2/internal/locking"
)

var _ httpsemconv.Recorder = (*httpSemconvRecorder)(nil)

// httpSemconvRecorder records the OTel HTTP metrics that cannot be computed
// from finished spans. UpDownCounters are cumulative and live in the recorder;
// histograms go to the aggregator.
type httpSemconvRecorder struct {
	aggregator *httpSemconvAggregator
	version    string
	start      int64

	mu            locking.Mutex
	sums          map[httpSemconvKey]int64    // +checklocks:mu
	attributeSets [httpSemconvMetricCount]int // +checklocks:mu
	overflow      int64                       // +checklocks:mu
}

func newHTTPSemconvRecorder(aggregator *httpSemconvAggregator, version string) *httpSemconvRecorder {
	return &httpSemconvRecorder{
		aggregator: aggregator,
		version:    version,
		start:      time.Now().UnixNano(),
		sums:       make(map[httpSemconvKey]int64),
	}
}

func (r *httpSemconvRecorder) AddServerActiveRequests(a httpsemconv.ServerAttrs, delta int64) {
	r.addSum(httpServerActiveRequests, httpSemconvAttrs{method: a.Method, scheme: a.Scheme}, delta)
}

func (r *httpSemconvRecorder) AddClientActiveRequests(a httpsemconv.ClientAttrs, delta int64) {
	r.addSum(httpClientActiveRequests, httpSemconvAttrs{address: a.Address, port: a.Port}, delta)
}

func (r *httpSemconvRecorder) AddOpenConnections(a httpsemconv.ClientAttrs, s httpsemconv.ConnState, delta int64) {
	r.addSum(httpClientOpenConnections, httpSemconvAttrs{address: a.Address, port: a.Port, connectionState: s.String()}, delta)
}

func (r *httpSemconvRecorder) RecordClientResponseBodySize(a httpsemconv.ClientRequestAttrs, bytes int64) {
	attrs := httpSemconvAttrs{method: a.Method, address: a.Address, port: a.Port, statusCode: a.StatusCode, errorType: a.ErrorType}
	r.aggregator.record(r.version, httpClientResponseBodySize, attrs, float64(bytes))
}

func (r *httpSemconvRecorder) RecordConnectionDuration(a httpsemconv.ClientAttrs, d time.Duration) {
	r.aggregator.record(r.version, httpClientConnectionDuration, httpSemconvAttrs{address: a.Address, port: a.Port}, d.Seconds())
}

func (r *httpSemconvRecorder) addSum(metric httpSemconvMetric, attrs httpSemconvAttrs, delta int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := httpSemconvKey{metric: metric, attrs: attrs}
	if _, ok := r.sums[key]; !ok {
		if r.attributeSets[metric] >= httpSemconvCardinalityLimit {
			if delta > 0 {
				r.overflow++
			}
			key = httpSemconvKey{metric: metric, overflow: true}
		} else {
			r.attributeSets[metric]++
		}
	}
	r.sums[key] += delta
}

// flush returns every UpDownCounter series, and the number of increments that
// went to an overflow series since the previous flush.
func (r *httpSemconvRecorder) flush(now int64) ([]*otlpmetrics.Metric, int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	points := make(map[httpSemconvMetric][]*otlpmetrics.NumberDataPoint)
	for key, value := range r.sums {
		points[key.metric] = append(points[key.metric], &otlpmetrics.NumberDataPoint{
			StartTimeUnixNano: uint64(r.start),
			TimeUnixNano:      uint64(now),
			Value:             &otlpmetrics.NumberDataPoint_AsInt{AsInt: value},
			Attributes:        key.attributes(),
		})
	}
	metrics := make([]*otlpmetrics.Metric, 0, len(points))
	for metric, dataPoints := range points {
		metrics = append(metrics, &otlpmetrics.Metric{
			Name: httpSemconvInstruments[metric].name,
			Unit: httpSemconvInstruments[metric].unit,
			Data: &otlpmetrics.Metric_Sum{
				Sum: &otlpmetrics.Sum{
					AggregationTemporality: otlpmetrics.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE,
					DataPoints:             dataPoints,
				},
			},
		})
	}
	overflow := r.overflow
	r.overflow = 0
	return metrics, overflow
}
