// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package tracer

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace"
	"github.com/DataDog/datadog-go/v5/statsd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	otlpcommon "go.opentelemetry.io/proto/otlp/common/v1"
	otlpmetrics "go.opentelemetry.io/proto/otlp/metrics/v1"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	tinternal "github.com/DataDog/dd-trace-go/v2/ddtrace/tracer/internal"
	"github.com/DataDog/dd-trace-go/v2/internal/statsdtest"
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
	return attributeMap(dp.Attributes)
}

func attributeMap(kvs []*otlpcommon.KeyValue) map[string]any {
	attrs := make(map[string]any, len(kvs))
	for _, kv := range kvs {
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

// otlpMetricsBody is the subset of an OTLP/JSON metrics request read by the tests.
type otlpMetricsBody struct {
	ResourceMetrics []struct {
		Resource struct {
			Attributes []struct {
				Key   string `json:"key"`
				Value struct {
					StringValue string `json:"stringValue"`
				} `json:"value"`
			} `json:"attributes"`
		} `json:"resource"`
		ScopeMetrics []struct {
			Metrics []struct {
				Name string `json:"name"`
			} `json:"metrics"`
		} `json:"scopeMetrics"`
	} `json:"resourceMetrics"`
}

// receivedHTTPMetrics returns the names of the HTTP semconv metrics received,
// keyed by the service.version of their resource.
func receivedHTTPMetrics(t *testing.T, srv *captureMetricsServer) map[string][]string {
	t.Helper()
	names := make(map[string][]string)
	for _, raw := range srv.receivedBodies() {
		var body otlpMetricsBody
		require.NoError(t, json.Unmarshal(raw, &body))
		for _, rm := range body.ResourceMetrics {
			version := ""
			for _, attr := range rm.Resource.Attributes {
				if attr.Key == "service.version" {
					version = attr.Value.StringValue
				}
			}
			for _, sm := range rm.ScopeMetrics {
				for _, m := range sm.Metrics {
					if strings.HasPrefix(m.Name, "http.") {
						names[version] = append(names[version], m.Name)
					}
				}
			}
		}
	}
	return names
}

func newHTTPSemconvMetricsServer(t *testing.T, spanMetrics, otelSemantics string) *captureMetricsServer {
	t.Helper()
	srv := newCaptureMetricsServer(t)
	t.Setenv("OTEL_TRACES_SPAN_METRICS_ENABLED", spanMetrics)
	t.Setenv("DD_TRACE_OTEL_SEMANTICS_ENABLED", otelSemantics)
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", srv.URL+"/v1/metrics")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_PROTOCOL", "http/json")
	return srv
}

func TestOTLPConcentratorHTTPSemconvGate(t *testing.T) {
	for _, spanMetrics := range []string{"true", "false"} {
		for _, otelSemantics := range []string{"true", "false"} {
			t.Run("span metrics="+spanMetrics+"/otel semantics="+otelSemantics, func(t *testing.T) {
				srv := newHTTPSemconvMetricsServer(t, spanMetrics, otelSemantics)
				tr, err := newUnstartedTracer(withNoopInfoHTTPClient())
				require.NoError(t, err)
				defer tr.Stop()

				if ss, ok := tr.stats.newTracerStatSpan(newHTTPTestSpan(ext.SpanTypeWeb, serverSpanMeta(), nil), nil); ok {
					tr.stats.trySendSpan(ss)
				}
				tr.stats.flushAndSend(time.Now(), withCurrentBucket)

				var want map[string][]string
				if spanMetrics == "true" && otelSemantics == "true" {
					want = map[string][]string{"": {"http.server.request.duration"}}
				}
				if want == nil {
					assert.Empty(t, receivedHTTPMetrics(t, srv))
					return
				}
				assert.Equal(t, want, receivedHTTPMetrics(t, srv))
			})
		}
	}
}

func TestOTLPConcentratorHTTPSemconvFlushPaths(t *testing.T) {
	finishServerSpan := func(trc *tracer) {
		span := trc.StartSpan("http.request", SpanType(ext.SpanTypeWeb))
		for key, value := range serverSpanMeta() {
			span.SetTag(key, value)
		}
		span.Finish()
	}
	start := func(t *testing.T) (*tracer, *captureMetricsServer) {
		srv := newHTTPSemconvMetricsServer(t, "true", "true")
		trc, err := newTracer(withNoopInfoHTTPClient())
		require.NoError(t, err)
		setGlobalTracer(trc)
		return trc, srv
	}
	want := map[string][]string{"": {"http.server.request.duration"}}

	t.Run("flush", func(t *testing.T) {
		trc, srv := start(t)
		defer trc.Stop()
		finishServerSpan(trc)
		trc.Flush()
		assert.Equal(t, want, receivedHTTPMetrics(t, srv))
	})
	t.Run("stop", func(t *testing.T) {
		trc, srv := start(t)
		finishServerSpan(trc)
		trc.Stop()
		assert.Equal(t, want, receivedHTTPMetrics(t, srv))
	})
	t.Run("no span metric payload for the version", func(t *testing.T) {
		srv := newHTTPSemconvMetricsServer(t, "true", "true")
		cfg, err := newTestConfig(withNoopInfoHTTPClient())
		require.NoError(t, err)
		c := newOTLPMetricsConcentrator(cfg, &statsd.NoOpClientDirect{})

		c.httpSemconv.add(testHTTPPoint("/a", time.Millisecond), "v9")
		c.flushAndSend(time.Now(), withCurrentBucket)

		assert.Equal(t, map[string][]string{"v9": {"http.server.request.duration"}}, receivedHTTPMetrics(t, srv))
	})
}

func TestBuildOTLPMetricsRequestHTTPSemconvMetrics(t *testing.T) {
	cfg, err := newTestConfig(withNoopInfoHTTPClient())
	require.NoError(t, err)
	a := newHTTPSemconvAggregator(testSemconvBucketSize)
	a.add(testHTTPPoint("/a", time.Millisecond), "1.0")
	metrics, _ := a.flush(time.Now().UnixNano(), withCurrentBucket)

	gs := &pb.ClientGroupedStats{Service: "svc", Hits: 1, OkSummary: encodeSketch(t, 1e6)}
	rms, err := buildOTLPMetricsRequest(makePayload("svc", "prod", "1.0", []*pb.ClientGroupedStats{gs}), cfg.internalConfig, metrics["1.0"])
	require.NoError(t, err)
	require.Len(t, rms, 1)
	require.Len(t, rms[0].ScopeMetrics, 1)
	got := rms[0].ScopeMetrics[0].Metrics
	require.Len(t, got, 2)
	assert.Equal(t, spanDurationMetricName, got[0].Name)
	assert.Equal(t, "http.server.request.duration", got[1].Name)

	rms, err = buildOTLPMetricsRequest(makePayload("svc", "prod", "1.0", nil), cfg.internalConfig, metrics["1.0"])
	require.NoError(t, err)
	require.Len(t, rms, 1)
	require.Len(t, rms[0].ScopeMetrics[0].Metrics, 1)
}

func TestFlushAndSendHTTPSemconvOverflowTelemetry(t *testing.T) {
	newHTTPSemconvMetricsServer(t, "true", "true")
	cfg, err := newTestConfig(withNoopInfoHTTPClient())
	require.NoError(t, err)
	testStats := &statsdtest.TestStatsdClient{}
	c := newOTLPMetricsConcentrator(cfg, testStats)

	end := time.Now().UnixNano()
	for i := range httpSemconvCardinalityLimit + 1 {
		p := testHTTPPoint("/"+strconv.Itoa(i), time.Millisecond)
		p.end = end
		c.httpSemconv.add(p, "")
	}
	c.flushAndSend(time.Now(), withCurrentBucket)

	calls := testStats.GetCallsByName("datadog.tracer.stats.collapsed_spans")
	assert.Equal(t, int64(1), testStats.CountCallsByTag(calls, "collapsed:http_semconv_attributes"))
}

func BenchmarkConcentratorHTTPSemconv(b *testing.B) {
	for _, bm := range []struct {
		name string
		gate bool
	}{{"gate-off", false}, {"gate-on", true}} {
		b.Run(bm.name, func(b *testing.B) {
			cfg, err := newTestConfig(withNoopInfoHTTPClient())
			require.NoError(b, err)
			c := newConcentrator(cfg, testSemconvBucketSize, &statsd.NoOpClientDirect{})
			if bm.gate {
				c.httpSemconv = newHTTPSemconvAggregator(testSemconvBucketSize)
			}
			spans := []*Span{
				newHTTPTestSpan(ext.SpanTypeWeb, serverSpanMeta(), nil),
				newHTTPTestSpan(ext.SpanTypeHTTP, clientSpanMeta(), map[string]float64{ext.ServerPort: 443}),
			}

			b.ReportAllocs()
			for b.Loop() {
				for _, s := range spans {
					ss, ok := c.newTracerStatSpan(s, nil)
					if ok {
						c.add(ss)
					}
				}
			}
		})
	}
}
