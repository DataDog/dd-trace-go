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
	otlpcommon "go.opentelemetry.io/proto/otlp/common/v1"
	otlpmetrics "go.opentelemetry.io/proto/otlp/metrics/v1"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	tinternal "github.com/DataDog/dd-trace-go/v2/ddtrace/tracer/internal"
)

func newHTTPTestSpan(spanType string, meta map[string]string, metrics map[string]float64) *Span {
	return &Span{
		spanType: spanType,
		start:    time.Now().UnixNano(),
		duration: int64(50 * time.Millisecond),
		meta:     tinternal.NewSpanMetaFromMap(meta),
		metrics:  metrics,
	}
}

func serverSpanMeta() map[string]string {
	return map[string]string{
		ext.SpanKind:               ext.SpanKindServer,
		ext.HTTPRequestMethod:      "GET",
		ext.URLScheme:              "https",
		ext.HTTPResponseStatusCode: "200",
		ext.HTTPRoute:              "/users/{id}",
	}
}

func clientSpanMeta() map[string]string {
	return map[string]string{
		ext.SpanKind:               ext.SpanKindClient,
		ext.HTTPRequestMethod:      "POST",
		ext.ServerAddress:          "example.com",
		ext.HTTPResponseStatusCode: "201",
	}
}

func TestHTTPSemconvPointSelection(t *testing.T) {
	without := func(meta map[string]string, key string) map[string]string {
		delete(meta, key)
		return meta
	}
	with := func(meta map[string]string, key, value string) map[string]string {
		meta[key] = value
		return meta
	}
	for _, tt := range []struct {
		name string
		span *Span
		want httpSemconvMetric
		ok   bool
	}{
		{"server", newHTTPTestSpan(ext.SpanTypeWeb, serverSpanMeta(), nil), httpServerDuration, true},
		{"client", newHTTPTestSpan(ext.SpanTypeHTTP, clientSpanMeta(), nil), httpClientDuration, true},
		{"inferred proxy", newHTTPTestSpan(ext.SpanTypeWeb, serverSpanMeta(), map[string]float64{"_dd.inferred_span": 1}), 0, false},
		{"no span type", newHTTPTestSpan("", serverSpanMeta(), nil), 0, false},
		{"datadog tags only", newHTTPTestSpan(ext.SpanTypeWeb, with(without(serverSpanMeta(), ext.HTTPRequestMethod), ext.HTTPMethod, "GET"), nil), 0, false},
		{"web client span", newHTTPTestSpan(ext.SpanTypeWeb, clientSpanMeta(), nil), 0, false},
		{"http server span", newHTTPTestSpan(ext.SpanTypeHTTP, serverSpanMeta(), nil), 0, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p, ok := newHTTPSemconvPoint(tt.span)
			require.Equal(t, tt.ok, ok)
			if !tt.ok {
				assert.Nil(t, p)
				return
			}
			assert.Equal(t, tt.want, p.metric)
			assert.Equal(t, tt.span.duration, p.duration)
			assert.Equal(t, tt.span.start+tt.span.duration, p.end)
		})
	}
}

func TestHTTPSemconvPointAttributes(t *testing.T) {
	attrs := func(t *testing.T, s *Span) httpSemconvAttrs {
		p, ok := newHTTPSemconvPoint(s)
		require.True(t, ok)
		return p.attrs
	}
	t.Run("server", func(t *testing.T) {
		meta := serverSpanMeta()
		meta[ext.ServerAddress] = "ignored.example.com"
		got := attrs(t, newHTTPTestSpan(ext.SpanTypeWeb, meta, map[string]float64{ext.ServerPort: 443}))
		assert.Equal(t, httpSemconvAttrs{method: "GET", scheme: "https", route: "/users/{id}", statusCode: 200}, got)
	})
	t.Run("server without route", func(t *testing.T) {
		meta := serverSpanMeta()
		delete(meta, ext.HTTPRoute)
		meta[ext.HTTPEndpoint] = "/users/{param:int}"
		got := attrs(t, newHTTPTestSpan(ext.SpanTypeWeb, meta, nil))
		assert.Equal(t, httpSemconvAttrs{method: "GET", scheme: "https", statusCode: 200}, got)
	})
	t.Run("client", func(t *testing.T) {
		meta := clientSpanMeta()
		meta[ext.URLScheme] = "https"
		got := attrs(t, newHTTPTestSpan(ext.SpanTypeHTTP, meta, map[string]float64{ext.ServerPort: 443}))
		assert.Equal(t, httpSemconvAttrs{method: "POST", address: "example.com", port: 443, statusCode: 201}, got)
	})
	t.Run("client without port", func(t *testing.T) {
		got := attrs(t, newHTTPTestSpan(ext.SpanTypeHTTP, clientSpanMeta(), nil))
		assert.Equal(t, httpSemconvAttrs{method: "POST", address: "example.com", statusCode: 201}, got)
	})
}

func TestHTTPSemconvErrorType(t *testing.T) {
	for _, tt := range []struct {
		name      string
		spanError int32
		errorType string
		want      string
	}{
		{"no error", 0, "500", ""},
		{"status string", 1, "500", "500"},
		{"go type name", 1, "*net.OpError", "*net.OpError"},
		{"other", 1, "", "_OTHER"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			meta := serverSpanMeta()
			if tt.errorType != "" {
				meta[ext.ErrorType] = tt.errorType
			}
			s := newHTTPTestSpan(ext.SpanTypeWeb, meta, nil)
			s.error = tt.spanError
			p, ok := newHTTPSemconvPoint(s)
			require.True(t, ok)
			assert.Equal(t, tt.want, p.attrs.errorType)
		})
	}
}

const testSemconvBucketSize = int64(10 * time.Second)

func testHTTPPoint(route string, duration time.Duration) *httpSemconvPoint {
	return &httpSemconvPoint{
		metric:   httpServerDuration,
		attrs:    httpSemconvAttrs{method: "GET", scheme: "http", route: route, statusCode: 200},
		duration: int64(duration),
		end:      time.Now().UnixNano(),
	}
}

func flushHTTPPoints(t *testing.T, a *httpSemconvAggregator) []*otlpmetrics.HistogramDataPoint {
	t.Helper()
	metrics, _ := a.flush(time.Now().UnixNano(), withCurrentBucket)
	var points []*otlpmetrics.HistogramDataPoint
	for _, versionMetrics := range metrics {
		for _, m := range versionMetrics {
			points = append(points, m.GetHistogram().GetDataPoints()...)
		}
	}
	return points
}

func pointAttributes(dp *otlpmetrics.HistogramDataPoint) map[string]any {
	attrs := make(map[string]any, len(dp.Attributes))
	for _, kv := range dp.Attributes {
		switch v := kv.Value.Value.(type) {
		case *otlpcommon.AnyValue_StringValue:
			attrs[kv.Key] = v.StringValue
		case *otlpcommon.AnyValue_IntValue:
			attrs[kv.Key] = v.IntValue
		case *otlpcommon.AnyValue_BoolValue:
			attrs[kv.Key] = v.BoolValue
		}
	}
	return attrs
}

func TestHTTPSemconvAggregatorExactSum(t *testing.T) {
	a := newHTTPSemconvAggregator(testSemconvBucketSize)
	duration := 250 * time.Millisecond // exactly on a bucket bound
	a.add(testHTTPPoint("/a", duration), "v1")

	metrics, overflow := a.flush(time.Now().UnixNano(), withCurrentBucket)
	assert.Zero(t, overflow)
	require.Len(t, metrics["v1"], 1)
	m := metrics["v1"][0]
	assert.Equal(t, "http.server.request.duration", m.Name)
	assert.Equal(t, "s", m.Unit)
	histogram := m.GetHistogram()
	assert.Equal(t, otlpmetrics.AggregationTemporality_AGGREGATION_TEMPORALITY_DELTA, histogram.AggregationTemporality)
	require.Len(t, histogram.DataPoints, 1)
	dp := histogram.DataPoints[0]
	assert.Equal(t, uint64(1), dp.Count)
	assert.Equal(t, duration.Seconds(), dp.GetSum())
	assert.Equal(t, duration.Seconds(), dp.GetMin())
	assert.Equal(t, duration.Seconds(), dp.GetMax())
	assert.Equal(t, []float64{0.005, 0.01, 0.025, 0.05, 0.075, 0.1, 0.25, 0.5, 0.75, 1, 2.5, 5, 7.5, 10}, dp.ExplicitBounds)
	assert.Equal(t, []uint64{0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 0}, dp.BucketCounts)
	assert.Equal(t, uint64(testSemconvBucketSize), dp.TimeUnixNano-dp.StartTimeUnixNano)
	assert.Equal(t, map[string]any{
		"http.request.method":       "GET",
		"url.scheme":                "http",
		"http.route":                "/a",
		"http.response.status_code": int64(200),
		"network.protocol.name":     "http",
	}, pointAttributes(dp))
}

func TestHTTPSemconvAggregatorUniquePoints(t *testing.T) {
	a := newHTTPSemconvAggregator(testSemconvBucketSize)
	for _, resource := range []string{"GET /a", "GET /b"} {
		s := newHTTPTestSpan(ext.SpanTypeWeb, serverSpanMeta(), nil)
		s.resource, s.name = resource, resource
		p, ok := newHTTPSemconvPoint(s)
		require.True(t, ok)
		p.end = time.Now().UnixNano()
		a.add(p, "")
	}
	points := flushHTTPPoints(t, a)
	require.Len(t, points, 1)
	assert.Equal(t, uint64(2), points[0].Count)
}

func TestHTTPSemconvAggregatorOverflow(t *testing.T) {
	a := newHTTPSemconvAggregator(testSemconvBucketSize)
	end := time.Now().UnixNano()
	for i := range httpSemconvCardinalityLimit + 1 {
		p := testHTTPPoint("/"+strconv.Itoa(i), time.Millisecond)
		p.end = end
		a.add(p, "")
	}
	metrics, overflow := a.flush(time.Now().UnixNano(), withCurrentBucket)
	assert.Equal(t, int64(1), overflow)
	require.Len(t, metrics[""], 1)
	points := metrics[""][0].GetHistogram().DataPoints
	require.Len(t, points, httpSemconvCardinalityLimit+1)
	var overflowPoints []map[string]any
	for _, dp := range points {
		if attrs := pointAttributes(dp); attrs["otel.metric.overflow"] != nil {
			overflowPoints = append(overflowPoints, attrs)
		}
	}
	assert.Equal(t, []map[string]any{{"otel.metric.overflow": true}}, overflowPoints)
}

func TestHTTPSemconvAggregatorLateSpan(t *testing.T) {
	a := newHTTPSemconvAggregator(testSemconvBucketSize)
	late := testHTTPPoint("/late", time.Millisecond)
	late.end -= int64(time.Hour)
	a.add(late, "")
	a.add(testHTTPPoint("/now", time.Millisecond), "")

	metrics, _ := a.flush(time.Now().UnixNano(), withoutCurrentBucket)
	assert.Empty(t, metrics, "the late span belongs to a bucket that is still kept")

	points := flushHTTPPoints(t, a)
	require.Len(t, points, 2)
	assert.Equal(t, points[0].StartTimeUnixNano, points[1].StartTimeUnixNano)
}
