// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package http

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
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
	Name      string `json:"name"`
	Unit      string `json:"unit"`
	Histogram struct {
		AggregationTemporality string `json:"aggregationTemporality"`
		DataPoints             []struct {
			Count          string    `json:"count"`
			ExplicitBounds []float64 `json:"explicitBounds"`
			Attributes     []struct {
				Key   string `json:"key"`
				Value struct {
					StringValue *string `json:"stringValue"`
					IntValue    *string `json:"intValue"`
				} `json:"value"`
			} `json:"attributes"`
		} `json:"dataPoints"`
	} `json:"histogram"`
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

// points returns the attributes of the points of each metric, and checks the
// shape shared by all of them.
func (o *otlpReceiver) points(t *testing.T) map[string][]map[string]any {
	t.Helper()
	o.mu.Lock()
	defer o.mu.Unlock()
	points := make(map[string][]map[string]any)
	for _, m := range o.metrics {
		assert.Equal(t, "s", m.Unit)
		assert.Equal(t, "AGGREGATION_TEMPORALITY_DELTA", m.Histogram.AggregationTemporality)
		for _, dp := range m.Histogram.DataPoints {
			assert.Equal(t, "1", dp.Count)
			assert.Equal(t, []float64{0.005, 0.01, 0.025, 0.05, 0.075, 0.1, 0.25, 0.5, 0.75, 1, 2.5, 5, 7.5, 10}, dp.ExplicitBounds)
			attrs := make(map[string]any)
			for _, attr := range dp.Attributes {
				if attr.Value.IntValue != nil {
					n, err := strconv.Atoi(*attr.Value.IntValue)
					require.NoError(t, err)
					attrs[attr.Key] = n
					continue
				}
				require.NotNil(t, attr.Value.StringValue, attr.Key)
				attrs[attr.Key] = *attr.Value.StringValue
			}
			points[m.Name] = append(points[m.Name], attrs)
		}
	}
	return points
}

// traceHTTP starts the tracer with OTLP span metrics and OTel semantics, runs
// requests, and returns the HTTP metric points it exported.
func traceHTTP(t *testing.T, env map[string]string, requests func(client *http.Client)) map[string][]map[string]any {
	t.Helper()
	receiver := &otlpReceiver{}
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
	return receiver.points(t)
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
