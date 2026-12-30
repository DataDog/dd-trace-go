// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package http

import (
	"encoding/json"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/httptrace"
)

const (
	serverDurationMetric = "http.server.request.duration"
	clientDurationMetric = "http.client.request.duration"
)

type otlpHTTPMetric struct {
	Name      string        `json:"name"`
	Unit      string        `json:"unit"`
	Histogram *otlpHTTPData `json:"histogram"`
	Sum       *otlpHTTPData `json:"sum"`
}

type otlpHTTPData struct {
	AggregationTemporality string `json:"aggregationTemporality"`
	DataPoints             []struct {
		Count          string    `json:"count"`
		Sum            float64   `json:"sum"`
		AsInt          string    `json:"asInt"`
		ExplicitBounds []float64 `json:"explicitBounds"`
		Attributes     []struct {
			Key   string `json:"key"`
			Value struct {
				StringValue *string `json:"stringValue"`
				IntValue    *string `json:"intValue"`
			} `json:"value"`
		} `json:"attributes"`
	} `json:"dataPoints"`
}

// otlpReceiver records the HTTP metrics posted to it.
type otlpReceiver struct {
	mu      sync.Mutex
	metrics []otlpHTTPMetric
}

func (o *otlpReceiver) ServeHTTP(_ http.ResponseWriter, r *http.Request) {
	var body struct {
		ResourceMetrics []struct {
			ScopeMetrics []struct {
				Metrics []otlpHTTPMetric `json:"metrics"`
			} `json:"scopeMetrics"`
		} `json:"resourceMetrics"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, rm := range body.ResourceMetrics {
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				if strings.HasPrefix(m.Name, "http.") {
					o.metrics = append(o.metrics, m)
				}
			}
		}
	}
}

// otlpHTTPPoint is one point of an exported metric. Its value is the sum of a
// histogram, or the value of an UpDownCounter.
type otlpHTTPPoint struct {
	unit, temporality, count string
	value                    float64
	bounds                   []float64
	attrs                    map[string]any
}

// received returns the points of each metric, in the order they were received.
func (o *otlpReceiver) received(t *testing.T) map[string][]otlpHTTPPoint {
	t.Helper()
	o.mu.Lock()
	defer o.mu.Unlock()
	points := make(map[string][]otlpHTTPPoint)
	for _, m := range o.metrics {
		data := m.Histogram
		if data == nil {
			data = m.Sum
		}
		require.NotNil(t, data, m.Name)
		for _, dp := range data.DataPoints {
			point := otlpHTTPPoint{
				unit:        m.Unit,
				temporality: data.AggregationTemporality,
				count:       dp.Count,
				value:       dp.Sum,
				bounds:      dp.ExplicitBounds,
				attrs:       make(map[string]any),
			}
			if m.Sum != nil {
				n, err := strconv.Atoi(dp.AsInt)
				require.NoError(t, err)
				point.value = float64(n)
			}
			for _, attr := range dp.Attributes {
				if attr.Value.IntValue != nil {
					n, err := strconv.Atoi(*attr.Value.IntValue)
					require.NoError(t, err)
					point.attrs[attr.Key] = n
					continue
				}
				require.NotNil(t, attr.Value.StringValue, attr.Key)
				point.attrs[attr.Key] = *attr.Value.StringValue
			}
			points[m.Name] = append(points[m.Name], point)
		}
	}
	return points
}

// points returns the attributes of the points of each duration metric, and
// checks the shape shared by all of them.
func (o *otlpReceiver) points(t *testing.T) map[string][]map[string]any {
	t.Helper()
	points := make(map[string][]map[string]any)
	for name, received := range o.received(t) {
		for _, p := range received {
			assert.Equal(t, "s", p.unit, name)
			assert.Equal(t, "AGGREGATION_TEMPORALITY_DELTA", p.temporality)
			assert.Equal(t, "1", p.count)
			assert.Equal(t, []float64{0.005, 0.01, 0.025, 0.05, 0.075, 0.1, 0.25, 0.5, 0.75, 1, 2.5, 5, 7.5, 10}, p.bounds)
			points[name] = append(points[name], p.attrs)
		}
	}
	return points
}

// traceHTTP runs requests as runTraced does, and returns the duration points.
func traceHTTP(t *testing.T, env map[string]string, requests func(client *http.Client)) map[string][]map[string]any {
	t.Helper()
	receiver := &otlpReceiver{}
	runTraced(t, receiver, env, requests)
	return receiver.points(t)
}

// runTraced starts the tracer with OTLP span metrics and OTel semantics, runs
// requests, and flushes the HTTP metrics to receiver.
func runTraced(t *testing.T, receiver *otlpReceiver, env map[string]string, requests func(client *http.Client)) {
	t.Helper()
	otlp := httptest.NewServer(receiver)
	defer otlp.Close()
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"endpoints":[]}`))
	}))
	defer agent.Close()

	// Called before t.Setenv, so its cleanup reloads the config once the whole
	// environment is restored.
	setOTelSemantics(t, "true")
	t.Setenv("OTEL_TRACES_SPAN_METRICS_ENABLED", "true")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", otlp.URL+"/v1/metrics")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_PROTOCOL", "http/json")
	for key, value := range env {
		t.Setenv(key, value)
	}
	require.NoError(t, tracer.Start(tracer.WithAgentAddr(agent.Listener.Addr().String())))
	defer tracer.Stop()
	httptrace.ResetCfg()

	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	requests(WrapClient(&http.Client{Transport: transport}))

	tracer.Flush()
}

func get(t *testing.T, client *http.Client, url string) {
	t.Helper()
	res, err := client.Get(url)
	require.NoError(t, err)
	_, err = io.Copy(io.Discard, res.Body)
	require.NoError(t, err)
	require.NoError(t, res.Body.Close())
}

func statusHandler(status int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })
}

func hostPort(t *testing.T, rawURL string) (string, int) {
	t.Helper()
	u, err := url.Parse(rawURL)
	require.NoError(t, err)
	host, port, err := net.SplitHostPort(u.Host)
	require.NoError(t, err)
	n, err := strconv.Atoi(port)
	require.NoError(t, err)
	return host, n
}

func TestHTTPSemconvDurationMetrics(t *testing.T) {
	// oneRequest sends one request to a traced server and returns both points.
	oneRequest := func(t *testing.T, env map[string]string, status int) (server, client map[string]any, address string, port int) {
		points := traceHTTP(t, env, func(c *http.Client) {
			mux := NewServeMux()
			mux.Handle("/users/{id}", statusHandler(status))
			srv := httptest.NewServer(mux)
			defer srv.Close()
			address, port = hostPort(t, srv.URL)
			get(t, c, srv.URL+"/users/123")
		})
		require.Len(t, points[serverDurationMetric], 1)
		require.Len(t, points[clientDurationMetric], 1)
		return points[serverDurationMetric][0], points[clientDurationMetric][0], address, port
	}

	t.Run("success", func(t *testing.T) {
		server, client, address, port := oneRequest(t, nil, http.StatusOK)
		assert.Equal(t, map[string]any{
			"http.request.method":       "GET",
			"url.scheme":                "http",
			"network.protocol.name":     "http",
			"http.response.status_code": 200,
			"http.route":                "/users/{id}",
		}, server)
		assert.Equal(t, map[string]any{
			"http.request.method":       "GET",
			"server.address":            address,
			"server.port":               port,
			"network.protocol.name":     "http",
			"http.response.status_code": 200,
		}, client)
	})

	for _, tt := range []struct {
		name        string
		env         map[string]string
		status      int
		serverError any
		clientError any
	}{
		{"server 500", nil, 500, "500", "500"},
		{"404 is an error for the client only", nil, 404, nil, "404"},
		{"server error statuses override", map[string]string{"DD_TRACE_HTTP_SERVER_ERROR_STATUSES": "404"}, 404, "404", "404"},
		{"client error statuses override", map[string]string{"DD_TRACE_HTTP_CLIENT_ERROR_STATUSES": "500"}, 404, nil, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server, client, _, _ := oneRequest(t, tt.env, tt.status)
			assert.Equal(t, tt.serverError, server["error.type"])
			assert.Equal(t, tt.clientError, client["error.type"])
		})
	}

	t.Run("handler without route", func(t *testing.T) {
		points := traceHTTP(t, nil, func(c *http.Client) {
			srv := httptest.NewServer(WrapHandler(statusHandler(http.StatusOK), "svc", "resource"))
			defer srv.Close()
			get(t, c, srv.URL+"/users/123")
		})
		require.Len(t, points[serverDurationMetric], 1)
		assert.NotContains(t, points[serverDurationMetric][0], "http.route")
	})

	t.Run("client transport error", func(t *testing.T) {
		points := traceHTTP(t, nil, func(c *http.Client) {
			srv := httptest.NewServer(statusHandler(http.StatusOK))
			srv.Close()
			res, err := c.Get(srv.URL)
			if err == nil {
				res.Body.Close()
			}
			require.Error(t, err)
		})
		require.Len(t, points[clientDurationMetric], 1)
		client := points[clientDurationMetric][0]
		assert.Equal(t, "*net.OpError", client["error.type"])
		assert.NotContains(t, client, "http.response.status_code")
	})
}

func TestHTTPSemconvDevelopmentMetrics(t *testing.T) {
	const requestBody, responseBody = "hello", "world!"

	// post sends one request whose handler waits for release, and calls active
	// while it does.
	post := func(t *testing.T, client *http.Client, active func()) (address string, port int) {
		started, release := make(chan struct{}), make(chan struct{})
		mux := NewServeMux()
		mux.HandleFunc("/users/{id}", func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			close(started)
			<-release
			_, _ = io.WriteString(w, responseBody)
		})
		srv := httptest.NewServer(mux)
		defer srv.Close()
		done := make(chan error, 1)
		go func() {
			res, err := client.Post(srv.URL+"/users/123", "text/plain", strings.NewReader(requestBody))
			if err == nil {
				_, err = io.Copy(io.Discard, res.Body)
				res.Body.Close()
			}
			done <- err
		}()
		<-started
		active()
		close(release)
		require.NoError(t, <-done)
		client.CloseIdleConnections()
		return hostPort(t, srv.URL)
	}

	t.Run("enabled", func(t *testing.T) {
		receiver := &otlpReceiver{}
		var address string
		var port int
		var whileActive map[string][]otlpHTTPPoint
		runTraced(t, receiver, map[string]string{"DD_TRACE_EXPERIMENTAL_FEATURES_ENABLED": "true"}, func(c *http.Client) {
			address, port = post(t, c, func() {
				tracer.Flush()
				whileActive = receiver.received(t)
			})
		})
		points := receiver.received(t)

		serverActive := map[string]any{"http.request.method": "POST", "url.scheme": "http"}
		peer := map[string]any{"server.address": address, "server.port": port}
		server := map[string]any{
			"http.request.method":       "POST",
			"url.scheme":                "http",
			"network.protocol.name":     "http",
			"http.response.status_code": 200,
			"http.route":                "/users/{id}",
		}
		client := map[string]any{
			"http.request.method":       "POST",
			"server.address":            address,
			"server.port":               port,
			"network.protocol.name":     "http",
			"http.response.status_code": 200,
		}
		// UpDownCounters are cumulative, so the last point is the current value.
		last := func(points []otlpHTTPPoint, state string) otlpHTTPPoint {
			for _, p := range slices.Backward(points) {
				if s, _ := p.attrs["http.connection.state"].(string); s == state {
					return p
				}
			}
			require.FailNow(t, "no point", state)
			return otlpHTTPPoint{}
		}
		assertSum := func(name, unit, state string, active, final float64, attrs map[string]any) {
			want := maps.Clone(attrs)
			if state != "" {
				want["http.connection.state"] = state
			}
			during, after := last(whileActive[name], state), last(points[name], state)
			assert.Equal(t, []any{unit, "AGGREGATION_TEMPORALITY_CUMULATIVE", want}, []any{after.unit, after.temporality, after.attrs}, name)
			assert.Equal(t, []float64{active, final}, []float64{during.value, after.value}, "%s %s", name, state)
		}
		assertSum("http.server.active_requests", "{request}", "", 1, 0, serverActive)
		assertSum("http.client.active_requests", "{request}", "", 1, 0, peer)
		assertSum("http.client.open_connections", "{connection}", "active", 1, 0, peer)
		assertSum("http.client.open_connections", "{connection}", "idle", 0, 0, peer)

		assertHistogram := func(name, unit string, attrs map[string]any) otlpHTTPPoint {
			require.Len(t, points[name], 1, name)
			p := points[name][0]
			assert.Equal(t, []any{unit, "AGGREGATION_TEMPORALITY_DELTA", "1", attrs}, []any{p.unit, p.temporality, p.count, p.attrs}, name)
			return p
		}
		for name, want := range map[string]struct {
			bytes int
			attrs map[string]any
		}{
			"http.server.request.body.size":  {len(requestBody), server},
			"http.server.response.body.size": {len(responseBody), server},
			"http.client.request.body.size":  {len(requestBody), client},
			"http.client.response.body.size": {len(responseBody), client},
		} {
			assert.Equal(t, float64(want.bytes), assertHistogram(name, "By", want.attrs).value, name)
		}
		assert.Positive(t, assertHistogram("http.client.connection.duration", "s", peer).value)
		assert.Len(t, points, 10, "the 8 development metrics and the 2 durations")
	})

	for _, value := range []string{"", "false", "otel_http_metrics"} {
		t.Run("disabled by "+strconv.Quote(value), func(t *testing.T) {
			points := traceHTTP(t, map[string]string{"DD_TRACE_EXPERIMENTAL_FEATURES_ENABLED": value}, func(c *http.Client) {
				assert.IsType(t, &roundTripper{}, c.Transport)
				post(t, c, func() {})
			})
			assert.ElementsMatch(t, []string{serverDurationMetric, clientDurationMetric}, slices.Collect(maps.Keys(points)))
		})
	}
}
