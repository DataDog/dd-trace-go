// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package tracer

import (
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	otlpmetrics "go.opentelemetry.io/proto/otlp/metrics/v1"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/internal/httpsemconv"
)

func TestHTTPSemconvRecorderGate(t *testing.T) {
	for _, value := range []string{"", "false", "otel_http_metrics", "true"} {
		t.Run("experimental="+value, func(t *testing.T) {
			newHTTPSemconvMetricsServer(t, "true", "true")
			t.Setenv("DD_TRACE_EXPERIMENTAL_FEATURES_ENABLED", value)
			trc, err := newTracer(withNoopInfoHTTPClient())
			require.NoError(t, err)
			defer trc.Stop()

			assert.Equal(t, value == "true", httpsemconv.Get() != nil)
			trc.Stop()
			assert.Nil(t, httpsemconv.Get())
		})
	}
}

// devMetrics records one value on every Development metric and returns the
// exported metrics by name.
func devMetrics(t *testing.T) map[string]*otlpmetrics.Metric {
	t.Helper()
	a := newHTTPSemconvAggregator(testSemconvBucketSize)
	a.development = true
	r := newHTTPSemconvRecorder(a, "")

	server := newHTTPTestSpan(ext.SpanTypeWeb, serverSpanMeta(), map[string]float64{
		ext.HTTPRequestBodySize:  10,
		ext.HTTPResponseBodySize: 0,
	})
	client := newHTTPTestSpan(ext.SpanTypeHTTP, clientSpanMeta(), map[string]float64{
		ext.ServerPort:           443,
		ext.HTTPRequestBodySize:  20,
		ext.HTTPResponseBodySize: 30,
	})
	for _, s := range []*Span{server, client} {
		p, ok := newHTTPSemconvPoint(s)
		require.True(t, ok)
		a.add(p, "")
	}
	address := httpsemconv.ClientAttrs{Address: "example.com", Port: 443}
	r.AddServerActiveRequests(httpsemconv.ServerAttrs{Method: "GET", Scheme: "https"}, 1)
	r.AddClientActiveRequests(address, 1)
	r.AddOpenConnections(address, httpsemconv.ConnIdle, 1)
	r.RecordConnectionDuration(address, 2*time.Second)
	r.RecordClientResponseBodySize(httpsemconv.ClientRequestAttrs{Method: "GET", Address: "example.com", Port: 443, StatusCode: 500, ErrorType: "500"}, 40)

	metrics := make(map[string]*otlpmetrics.Metric)
	histograms, _ := a.flush(time.Now().UnixNano(), withCurrentBucket)
	sums, _ := r.flush(time.Now().UnixNano())
	for _, m := range append(histograms[""], sums...) {
		require.NotContains(t, metrics, m.Name)
		metrics[m.Name] = m
	}
	return metrics
}

func TestHTTPSemconvDevAttributes(t *testing.T) {
	serverRequest := map[string]any{
		"http.request.method":       "GET",
		"url.scheme":                "https",
		"http.route":                "/users/{id}",
		"http.response.status_code": int64(200),
		"network.protocol.name":     "http",
	}
	clientRequest := map[string]any{
		"http.request.method":       "POST",
		"server.address":            "example.com",
		"server.port":               int64(443),
		"http.response.status_code": int64(201),
		"network.protocol.name":     "http",
	}
	address := map[string]any{"server.address": "example.com", "server.port": int64(443)}
	want := map[string]map[string]any{
		"http.server.request.duration":   serverRequest,
		"http.server.request.body.size":  serverRequest,
		"http.server.response.body.size": serverRequest,
		"http.client.request.duration":   clientRequest,
		"http.client.request.body.size":  clientRequest,
		"http.client.response.body.size": {
			"http.request.method":       "GET",
			"server.address":            "example.com",
			"server.port":               int64(443),
			"http.response.status_code": int64(500),
			"error.type":                "500",
			"network.protocol.name":     "http",
		},
		"http.server.active_requests":     {"http.request.method": "GET", "url.scheme": "https"},
		"http.client.active_requests":     address,
		"http.client.open_connections":    {"server.address": "example.com", "server.port": int64(443), "http.connection.state": "idle"},
		"http.client.connection.duration": address,
	}

	got := make(map[string]map[string]any)
	for name, m := range devMetrics(t) {
		if histogram := m.GetHistogram(); histogram != nil {
			require.Len(t, histogram.DataPoints, 1, name)
			got[name] = attributeMap(histogram.DataPoints[0].Attributes)
			continue
		}
		require.Len(t, m.GetSum().GetDataPoints(), 1, name)
		got[name] = attributeMap(m.GetSum().DataPoints[0].Attributes)
	}
	assert.Equal(t, want, got)
}

func TestHTTPSemconvDevInstruments(t *testing.T) {
	metrics := devMetrics(t)
	sizeBounds := []float64{0, 5, 10, 25, 50, 75, 100, 250, 500, 750, 1000, 2500, 5000, 7500, 10000}
	for _, tt := range []struct {
		name, unit string
		sum        float64
		bounds     []float64
	}{
		{"http.server.request.body.size", "By", 10, sizeBounds},
		{"http.server.response.body.size", "By", 0, sizeBounds},
		{"http.client.request.body.size", "By", 20, sizeBounds},
		{"http.client.response.body.size", "By", 40, sizeBounds},
		{"http.client.connection.duration", "s", 2, []float64{0.01, 0.02, 0.05, 0.1, 0.2, 0.5, 1, 2, 5, 10, 30, 60, 120, 300}},
	} {
		m := metrics[tt.name]
		require.NotNil(t, m, tt.name)
		assert.Equal(t, tt.unit, m.Unit, tt.name)
		assert.Equal(t, otlpmetrics.AggregationTemporality_AGGREGATION_TEMPORALITY_DELTA, m.GetHistogram().GetAggregationTemporality(), tt.name)
		dp := m.GetHistogram().GetDataPoints()[0]
		assert.Equal(t, tt.sum, dp.GetSum(), tt.name)
		assert.Equal(t, tt.bounds, dp.ExplicitBounds, tt.name)
	}
	for name, unit := range map[string]string{
		"http.server.active_requests":  "{request}",
		"http.client.active_requests":  "{request}",
		"http.client.open_connections": "{connection}",
	} {
		m := metrics[name]
		require.NotNil(t, m, name)
		assert.Equal(t, unit, m.Unit, name)
		sum := m.GetSum()
		require.NotNil(t, sum, name)
		assert.Equal(t, otlpmetrics.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE, sum.AggregationTemporality, name)
		assert.False(t, sum.IsMonotonic, name)
		assert.Equal(t, int64(1), sum.DataPoints[0].GetAsInt(), name)
		assert.LessOrEqual(t, sum.DataPoints[0].StartTimeUnixNano, sum.DataPoints[0].TimeUnixNano, name)
	}
}

func TestHTTPSemconvUpDownCounterIsCumulative(t *testing.T) {
	r := newHTTPSemconvRecorder(newHTTPSemconvAggregator(testSemconvBucketSize), "")
	attrs := httpsemconv.ServerAttrs{Method: "GET", Scheme: "http"}
	r.AddServerActiveRequests(attrs, 1)
	first, _ := r.flush(time.Now().UnixNano())
	r.AddServerActiveRequests(attrs, -1)
	second, _ := r.flush(time.Now().UnixNano())

	assert.Equal(t, int64(1), first[0].GetSum().DataPoints[0].GetAsInt())
	assert.Equal(t, int64(0), second[0].GetSum().DataPoints[0].GetAsInt())
	assert.Equal(t, first[0].GetSum().DataPoints[0].StartTimeUnixNano, second[0].GetSum().DataPoints[0].StartTimeUnixNano)
}

func TestHTTPSemconvUpDownCounterOverflow(t *testing.T) {
	r := newHTTPSemconvRecorder(newHTTPSemconvAggregator(testSemconvBucketSize), "")
	for i := range httpSemconvCardinalityLimit + 1 {
		r.AddClientActiveRequests(httpsemconv.ClientAttrs{Address: strconv.Itoa(i)}, 1)
	}
	metrics, overflow := r.flush(time.Now().UnixNano())
	assert.Equal(t, int64(1), overflow)
	require.Len(t, metrics, 1)
	points := metrics[0].GetSum().DataPoints
	require.Len(t, points, httpSemconvCardinalityLimit+1)
	var overflowPoints []map[string]any
	for _, dp := range points {
		if attrs := attributeMap(dp.Attributes); attrs["otel.metric.overflow"] != nil {
			overflowPoints = append(overflowPoints, attrs)
		}
	}
	assert.Equal(t, []map[string]any{{"otel.metric.overflow": true}}, overflowPoints)
}

func TestHTTPSemconvBodySizesNeedDevelopment(t *testing.T) {
	a := newHTTPSemconvAggregator(testSemconvBucketSize)
	p, ok := newHTTPSemconvPoint(newHTTPTestSpan(ext.SpanTypeWeb, serverSpanMeta(), map[string]float64{ext.HTTPRequestBodySize: 10}))
	require.True(t, ok)
	a.add(p, "")
	metrics, _ := a.flush(time.Now().UnixNano(), withCurrentBucket)
	require.Len(t, metrics[""], 1)
	assert.Equal(t, "http.server.request.duration", metrics[""][0].Name)
}
