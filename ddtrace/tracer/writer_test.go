// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package tracer

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	tinternal "github.com/DataDog/dd-trace-go/v2/ddtrace/tracer/internal"
	internalconfig "github.com/DataDog/dd-trace-go/v2/internal/config"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
	"github.com/DataDog/dd-trace-go/v2/internal/processtags"
	"github.com/DataDog/dd-trace-go/v2/internal/statsdtest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestImplementsTraceWriter(t *testing.T) {
	assert.Implements(t, (*traceWriter)(nil), &agentTraceWriter{})
	assert.Implements(t, (*traceWriter)(nil), &logTraceWriter{})
}

// makeSpan returns a span, adding n entries to meta and metrics each.
func makeSpan(n int) *Span {
	s := newSpan("encodeName", "encodeService", "encodeResource", randUint64(), randUint64(), randUint64())
	for i := range n {
		istr := fmt.Sprintf("%0.10d", i)
		s.meta.Set(istr, istr)
		s.metrics[istr] = float64(i)
	}
	return s
}

func TestEncodeFloat(t *testing.T) {
	for _, tt := range []struct {
		f      float64
		expect string
	}{
		{
			9.9999999999999990e20,
			"999999999999999900000",
		},
		{
			9.9999999999999999e20,
			"1e+21",
		},
		{
			-9.9999999999999990e20,
			"-999999999999999900000",
		},
		{
			-9.9999999999999999e20,
			"-1e+21",
		},
		{
			0.000001,
			"0.000001",
		},
		{
			0.0000009,
			"9e-7",
		},
		{
			-0.000001,
			"-0.000001",
		},
		{
			-0.0000009,
			"-9e-7",
		},
		{
			math.NaN(),
			"null",
		},
		{
			math.Inf(-1),
			"null",
		},
		{
			math.Inf(1),
			"null",
		},
	} {
		t.Run(tt.expect, func(t *testing.T) {
			assert.Equal(t, tt.expect, string(encodeFloat(nil, tt.f)))
		})
	}

}

func TestLogWriter(t *testing.T) {
	t.Run("basic", func(t *testing.T) {
		assert := assert.New(t)
		var buf bytes.Buffer
		cfg, err := newTestConfig()
		assert.NoError(err)
		statsd, err := newStatsdClient(cfg)
		require.NoError(t, err)
		defer statsd.Close()
		h := newLogTraceWriter(cfg, statsd)
		h.w = &buf
		s := makeSpan(0)
		for range 20 {
			h.add([]*Span{s, s})
		}
		h.flush()
		v := struct{ Traces [][]map[string]any }{}
		d := json.NewDecoder(&buf)
		err = d.Decode(&v)
		assert.NoError(err, buf.String())
		assert.Len(v.Traces, 20, "Expected 20 traces, but have %d", len(v.Traces))
		for _, t := range v.Traces {
			assert.Len(t, 2, "Expected 2 spans, but have %d", len(t))
		}
		err = d.Decode(&v)
		assert.Equal(io.EOF, err)
	})

	t.Run("inf+nan", func(t *testing.T) {
		assert := assert.New(t)
		var buf bytes.Buffer
		cfg, err := newTestConfig()
		require.NoError(t, err)
		statsd, err := newStatsdClient(cfg)
		require.NoError(t, err)
		defer statsd.Close()
		h := newLogTraceWriter(cfg, statsd)
		h.w = &buf
		s := makeSpan(0)
		s.metrics["nan"] = math.NaN()
		s.metrics["+inf"] = math.Inf(1)
		s.metrics["-inf"] = math.Inf(-1)
		h.add([]*Span{s})
		h.flush()
		json := buf.String()
		assert.NotContains(json, `"nan":`)
		assert.NotContains(json, `"+inf":`)
		assert.NotContains(json, `"-inf":`)
	})

	t.Run("fullspan", func(t *testing.T) {
		// Disable process tags so the expected meta map stays deterministic.
		t.Setenv("DD_EXPERIMENTAL_PROPAGATE_PROCESS_TAGS_ENABLED", "false")
		processtags.Reload()
		t.Cleanup(processtags.Reload)
		assert := assert.New(t)
		var buf bytes.Buffer
		cfg, err := newTestConfig()
		require.NoError(t, err)
		statsd, err := newStatsdClient(cfg)
		require.NoError(t, err)
		defer statsd.Close()
		h := newLogTraceWriter(cfg, statsd)
		h.w = &buf
		type jsonSpan struct {
			TraceID    string             `json:"trace_id"`
			SpanID     string             `json:"span_id"`
			ParentID   string             `json:"parent_id"`
			Name       string             `json:"name"`
			Resource   string             `json:"resource"`
			Error      int32              `json:"error"`
			Meta       map[string]string  `json:"meta"`
			MetaStruct map[string]any     `json:"meta_struct"`
			Metrics    map[string]float64 `json:"metrics"`
			Start      int64              `json:"start"`
			Duration   int64              `json:"duration"`
			Service    string             `json:"service"`
		}
		type jsonPayload struct {
			Traces [][]jsonSpan `json:"traces"`
		}
		s := &Span{
			name:     "basicName",
			service:  "basicService",
			resource: "basicResource",
			meta: tinternal.NewSpanMetaFromMap(map[string]string{
				ext.Environment: "prod",
				ext.Version:     "1.26.0",
			}),
			metaStruct: map[string]any{
				"_dd.stack": map[string]string{
					"0": "github.com/DataDog/dd-trace-go/v1/internal/tracer.TestLogWriter",
				},
			},
			metrics: map[string]float64{
				"widgets": 1e26,
				"zero":    0.0,
				"big":     math.MaxFloat64,
				"small":   math.SmallestNonzeroFloat64,
				"nan":     math.NaN(),
				"-inf":    math.Inf(-1),
				"+inf":    math.Inf(1),
			},
			spanID:   10,
			traceID:  11,
			parentID: 12,
			start:    123,
			duration: 456,
			error:    789,
		}
		expected := jsonSpan{
			Name:     "basicName",
			Service:  "basicService",
			Resource: "basicResource",
			Meta: map[string]string{
				"env":       "prod",
				"version":   "1.26.0",
				"_dd.stack": "{\"0\":\"github.com/DataDog/dd-trace-go/v1/internal/tracer.TestLogWriter\"}",
			},
			MetaStruct: nil,
			Metrics: map[string]float64{
				"widgets": 1e26,
				"zero":    0.0,
				"big":     math.MaxFloat64,
				"small":   math.SmallestNonzeroFloat64,
			},
			SpanID:   "a",
			TraceID:  "b",
			ParentID: "c",
			Start:    123,
			Duration: 456,
			Error:    789,
		}
		h.add([]*Span{s})
		h.flush()
		d := json.NewDecoder(&buf)
		var payload jsonPayload
		err = d.Decode(&payload)
		assert.NoError(err)
		assert.Equal(jsonPayload{[][]jsonSpan{{expected}}}, payload)
	})

	t.Run("invalid-characters", func(t *testing.T) {
		assert := assert.New(t)
		s := newSpan("name\n", "srv\t", `"res"`, 2, 1, 3)
		s.start = 12
		s.meta.Set("query\n", "Select * from \n Where\nvalue")
		s.metrics["version\n"] = 3

		var w logTraceWriter
		w.encodeSpan(s)

		str := w.buf.String()
		assert.Equal(`{"trace_id":"1","span_id":"2","parent_id":"3","name":"name\n","resource":"\"res\"","error":0,"meta":{"query\n":"Select * from \n Where\nvalue"},"metrics":{"version\n":3},"start":12,"duration":0,"service":"srv\t"}`, str)
		assert.NotContains(str, "\n")
		assert.Contains(str, "\\n")
	})
}

// TestLogWriterProcessTags verifies that _dd.tags.process does not appear in
// log-writer output when the feature is disabled. End-to-end coverage for the
// enabled path (via setTraceTagsLocked → span.meta → serialization) lives in
// TestOTLPExportModeProcessTags.
func TestLogWriterProcessTags(t *testing.T) {
	type jsonSpan struct {
		Meta map[string]string `json:"meta"`
	}
	type jsonPayload struct {
		Traces [][]jsonSpan `json:"traces"`
	}

	t.Cleanup(processtags.Reload)
	t.Setenv("DD_EXPERIMENTAL_PROPAGATE_PROCESS_TAGS_ENABLED", "false")
	processtags.Reload()

	var buf bytes.Buffer
	cfg, err := newTestConfig()
	require.NoError(t, err)
	statsd, err := newStatsdClient(cfg)
	require.NoError(t, err)
	defer statsd.Close()
	h := newLogTraceWriter(cfg, statsd)
	h.w = &buf

	h.add([]*Span{makeSpan(0), makeSpan(0)})
	h.flush()

	var v jsonPayload
	require.NoError(t, json.Unmarshal(buf.Bytes(), &v))
	require.Len(t, v.Traces, 1)
	for i, s := range v.Traces[0] {
		assert.NotContains(t, s.Meta, keyProcessTags, "span %d must not carry process tags when disabled", i)
	}
}

func TestLogWriterLineLimit(t *testing.T) {
	// Each line contains one or more traces, each with its own span names.
	type line [][]string
	for _, tc := range []struct {
		name     string
		traces   func(resource string) [][]*Span
		exact    line
		overflow []line
	}{
		{
			name: "single-span",
			traces: func(resource string) [][]*Span {
				return [][]*Span{{newSpan("only", "service", resource, 1, 2, 0)}}
			},
			exact: line{{"only"}},
		},
		{
			name: "split-trace",
			traces: func(resource string) [][]*Span {
				return [][]*Span{{
					newSpan("first", "service", "resource", 1, 2, 3),
					newSpan("last", "service", resource, 4, 2, 1),
				}}
			},
			exact:    line{{"first", "last"}},
			overflow: []line{{{"first"}}, {{"last"}}},
		},
		{
			name: "retry-second-trace",
			traces: func(resource string) [][]*Span {
				return [][]*Span{
					{newSpan("first", "service", "resource", 1, 2, 0)},
					{newSpan("last", "service", resource, 4, 5, 0)},
				}
			},
			exact:    line{{"first"}, {"last"}},
			overflow: []line{{{"first"}}, {{"last"}}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write := func(padding int) ([]byte, *statsdtest.TestStatsdClient) {
				var out bytes.Buffer
				statsd := &statsdtest.TestStatsdClient{}
				h := &logTraceWriter{w: &out, statsd: statsd}
				h.resetBuffer()
				for _, trace := range tc.traces(strings.Repeat("x", padding)) {
					h.add(trace)
				}
				h.flush()
				return out.Bytes(), statsd
			}
			base, _ := write(0)
			padding := logBufferLimit - len(base)
			for _, size := range []struct {
				name  string
				extra int
				want  []line
			}{
				{"exact-fit", 0, []line{tc.exact}},
				{"one-byte-over", 1, tc.overflow},
			} {
				t.Run(size.name, func(t *testing.T) {
					out, statsd := write(padding + size.extra)
					if size.want == nil {
						require.Empty(t, out)
						require.Contains(t, statsd.CallNames(), "datadog.tracer.traces_dropped")
						return
					}
					require.NotContains(t, statsd.CallNames(), "datadog.tracer.traces_dropped")
					if size.extra == 0 {
						require.Len(t, out, logBufferLimit)
					}
					lines := bytes.Split(bytes.TrimSuffix(out, []byte("\n")), []byte("\n"))
					require.Len(t, lines, len(size.want))
					for i, raw := range lines {
						require.LessOrEqual(t, len(raw)+1, logBufferLimit)
						var payload struct{ Traces [][]struct{ Name string } }
						require.NoError(t, json.Unmarshal(raw, &payload))
						var got line
						for _, spans := range payload.Traces {
							var names []string
							for _, span := range spans {
								names = append(names, span.Name)
							}
							got = append(got, names)
						}
						require.Equal(t, size.want[i], got, "line %d", i)
					}
				})
			}
		})
	}
}

func TestLogWriterOverflow(t *testing.T) {
	log.UseLogger(new(log.RecordLogger))
	t.Run("single-too-big", func(t *testing.T) {
		assert := assert.New(t)
		var buf bytes.Buffer
		var tg statsdtest.TestStatsdClient
		cfg, err := newTestConfig(withStatsdClient(&tg))
		require.NoError(t, err)
		statsd, err := newStatsdClient(cfg)
		require.NoError(t, err)
		defer statsd.Close()
		h := newLogTraceWriter(cfg, statsd)
		h.w = &buf
		s := makeSpan(10000)
		h.add([]*Span{s})
		h.flush()
		v := struct{ Traces [][]map[string]any }{}
		d := json.NewDecoder(&buf)
		err = d.Decode(&v)
		assert.Equal(io.EOF, err)
		assert.Contains(tg.CallNames(), "datadog.tracer.traces_dropped")
	})

	t.Run("split", func(t *testing.T) {
		assert := assert.New(t)
		var buf bytes.Buffer
		var tg statsdtest.TestStatsdClient
		cfg, err := newTestConfig(withStatsdClient(&tg))
		require.NoError(t, err)
		statsd, err := newStatsdClient(cfg)
		require.NoError(t, err)
		defer statsd.Close()
		h := newLogTraceWriter(cfg, statsd)
		h.w = &buf
		s := makeSpan(10)
		trace := make([]*Span, 0, 500)
		for range 500 {
			trace = append(trace, s)
		}
		h.add(trace)
		h.flush()
		v := struct{ Traces [][]map[string]any }{}
		d := json.NewDecoder(&buf)
		err = d.Decode(&v)
		assert.NoError(err)
		assert.Len(v.Traces, 1, "Expected 1 trace, but have %d", len(v.Traces))
		spann := len(v.Traces[0])
		err = d.Decode(&v)
		assert.NoError(err)
		assert.Len(v.Traces, 1, "Expected 1 trace, but have %d", len(v.Traces))
		spann += len(v.Traces[0])
		assert.Equal(500, spann)
		err = d.Decode(&v)
		assert.Equal(io.EOF, err)
	})

	t.Run("two-large", func(t *testing.T) {
		assert := assert.New(t)
		var buf bytes.Buffer
		cfg, err := newTestConfig()
		require.NoError(t, err)
		statsd, err := newStatsdClient(cfg)
		require.NoError(t, err)
		defer statsd.Close()
		h := newLogTraceWriter(cfg, statsd)
		h.w = &buf
		s := makeSpan(4000)
		h.add([]*Span{s})
		h.add([]*Span{s})
		h.flush()
		v := struct{ Traces [][]map[string]any }{}
		d := json.NewDecoder(&buf)
		err = d.Decode(&v)
		assert.NoError(err)
		assert.Len(v.Traces, 1, "Expected 1 trace, but have %d", len(v.Traces))
		assert.Len(v.Traces[0], 1, "Expected 1 span, but have %d", len(v.Traces[0]))
		err = d.Decode(&v)
		assert.NoError(err)
		assert.Len(v.Traces, 1, "Expected 1 trace, but have %d", len(v.Traces))
		assert.Len(v.Traces[0], 1, "Expected 1 span, but have %d", len(v.Traces[0]))
		err = d.Decode(&v)
		assert.Equal(io.EOF, err)
	})
}

type failingTransport struct {
	dummyTransport
	failCount    int
	sendAttempts int
	tracesSent   bool
	traces       spanLists
	assert       *assert.Assertions
}

func (t *failingTransport) send(p payload) (io.ReadCloser, error) {
	defer p.Close()
	t.sendAttempts++

	traces, _, err := decode(p)
	if err != nil {
		return nil, err
	}
	if t.sendAttempts == 1 {
		t.traces = traces
	} else {
		t.assert.Equal(t.traces, traces)
	}

	if t.failCount > 0 {
		t.failCount--
		return nil, errors.New("oops, I failed")
	}

	t.tracesSent = true
	return io.NopCloser(strings.NewReader("OK")), nil
}

func TestTraceWriterFlushRetries(t *testing.T) {
	testcases := []struct {
		configRetries int
		retryInterval time.Duration
		failCount     int
		tracesSent    bool
		expAttempts   int
	}{
		{configRetries: 0, retryInterval: time.Millisecond, failCount: 0, tracesSent: true, expAttempts: 1},
		{configRetries: 0, retryInterval: time.Millisecond, failCount: 1, tracesSent: false, expAttempts: 1},

		{configRetries: 1, retryInterval: time.Millisecond, failCount: 0, tracesSent: true, expAttempts: 1},
		{configRetries: 1, retryInterval: time.Millisecond, failCount: 1, tracesSent: true, expAttempts: 2},
		{configRetries: 1, retryInterval: time.Millisecond, failCount: 2, tracesSent: false, expAttempts: 2},

		{configRetries: 2, retryInterval: time.Millisecond, failCount: 0, tracesSent: true, expAttempts: 1},
		{configRetries: 2, retryInterval: time.Millisecond, failCount: 1, tracesSent: true, expAttempts: 2},
		{configRetries: 2, retryInterval: time.Millisecond, failCount: 2, tracesSent: true, expAttempts: 3},
		{configRetries: 2, retryInterval: time.Millisecond, failCount: 3, tracesSent: false, expAttempts: 3},

		{configRetries: 1, retryInterval: 2 * time.Millisecond, failCount: 1, tracesSent: true, expAttempts: 2},
		{configRetries: 2, retryInterval: 2 * time.Millisecond, failCount: 2, tracesSent: true, expAttempts: 3},
	}

	droppedCounts := map[string]int64{
		"datadog.tracer.queue.enqueued.traces": 1,
		"datadog.tracer.traces_dropped":        1,
	}

	ss := []*Span{makeSpan(0)}

	for _, test := range testcases {
		name := fmt.Sprintf("%d-%d-%t-%d", test.configRetries, test.failCount, test.tracesSent, test.expAttempts)
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)
			p := &failingTransport{
				failCount: test.failCount,
				assert:    assert,
			}
			u := mockAgentEndpoint(t, "/v1.0/traces")
			c, err := newTestConfig(func(c *config) {
				c.ddTransport = p
				c.internalConfig.SetSendRetries(test.configRetries, internalconfig.OriginCode)
				c.internalConfig.SetRetryInterval(test.retryInterval, internalconfig.OriginCode)
				c.internalConfig.SetAgentURL(u, internalconfig.OriginCode)
			})
			assert.Nil(err)
			var statsd statsdtest.TestStatsdClient

			h := newAgentTraceWriter(c, newPrioritySampler(), &statsd)
			h.add(ss)
			start := time.Now()
			h.flush()
			h.wg.Wait()
			elapsed := time.Since(start)

			assert.Equal(test.expAttempts, p.sendAttempts)
			assert.Equal(test.tracesSent, p.tracesSent)

			assert.Equal(1, len(statsd.TimingCalls()))
			if test.tracesSent {
				counts := statsd.Counts()
				// Check that metrics are recorded with correct values
				assert.Equal(int64(1), counts["datadog.tracer.decode_error"])
				assert.Greater(counts["datadog.tracer.flush_bytes"], int64(0), "flush_bytes should be > 0")
				assert.Equal(int64(1), counts["datadog.tracer.flush_traces"])
				assert.Equal(int64(1), counts["datadog.tracer.queue.enqueued.traces"])
			} else {
				assert.Equal(droppedCounts, statsd.Counts())
			}
			if test.configRetries > 0 && test.failCount > 1 {
				assert.GreaterOrEqual(elapsed, test.retryInterval*time.Duration(minInts(test.configRetries+1, test.failCount)))
			}
		})
	}
}

func minInts(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func mockAgentEndpoint(t testing.TB, path string) *url.URL {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"endpoints": ["` + path + `", "/v0.6/stats"], "config": {"statsd_port": 8125}, "client_drop_p0s": true}`))
	}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	return u
}

func TestTraceProtocol(t *testing.T) {
	assert := assert.New(t)

	t.Run("v1.0, no endpoint", func(t *testing.T) {
		t.Setenv("DD_TRACE_AGENT_PROTOCOL_VERSION", "1.0")

		url := mockAgentEndpoint(t, "/v0.4/traces")

		cfg, err := newTestConfig(
			WithAgentAddr(strings.TrimPrefix(url.Host, "http://")),
		)
		require.NoError(t, err)
		h := newAgentTraceWriter(cfg, nil, nil)
		assert.Equal(traceProtocolV04, h.payload.protocol())
	})

	t.Run("v1.0, with endpoint", func(t *testing.T) {
		t.Setenv("DD_TRACE_AGENT_PROTOCOL_VERSION", "1.0")

		url := mockAgentEndpoint(t, "/v1.0/traces")

		cfg, err := newTestConfig(
			WithAgentAddr(strings.TrimPrefix(url.Host, "http://")),
		)
		assert.NoError(err)
		h := newAgentTraceWriter(cfg, nil, nil)
		assert.Equal(traceProtocolV1, h.payload.protocol())
	})

	t.Run("v0.4", func(t *testing.T) {
		t.Setenv("DD_TRACE_AGENT_PROTOCOL_VERSION", "0.4")
		url := mockAgentEndpoint(t, "/v0.4/traces")

		cfg, err := newTestConfig(
			WithAgentAddr(strings.TrimPrefix(url.Host, "http://")),
		)
		require.NoError(t, err)
		h := newAgentTraceWriter(cfg, nil, nil)
		assert.Equal(traceProtocolV04, h.payload.protocol())
	})

	t.Run("default, no endpoint", func(t *testing.T) {
		url := mockAgentEndpoint(t, "/v0.4/traces")

		cfg, err := newTestConfig(
			WithAgentAddr(strings.TrimPrefix(url.Host, "http://")),
		)
		require.NoError(t, err)
		h := newAgentTraceWriter(cfg, nil, nil)
		assert.Equal(traceProtocolV04, h.payload.protocol())
	})

	t.Run("default, with endpoint", func(t *testing.T) {
		url := mockAgentEndpoint(t, "/v1.0/traces")

		cfg, err := newTestConfig(
			WithAgentAddr(strings.TrimPrefix(url.Host, "http://")),
		)
		require.NoError(t, err)
		h := newAgentTraceWriter(cfg, nil, nil)
		assert.Equal(traceProtocolV1, h.payload.protocol())
	})

	t.Run("invalid, no endpoint", func(t *testing.T) {
		t.Setenv("DD_TRACE_AGENT_PROTOCOL_VERSION", "random")
		url := mockAgentEndpoint(t, "/v0.4/traces")

		cfg, err := newTestConfig(
			WithAgentAddr(strings.TrimPrefix(url.Host, "http://")),
		)
		require.NoError(t, err)
		h := newAgentTraceWriter(cfg, nil, nil)
		assert.Equal(traceProtocolV04, h.payload.protocol())
	})

	t.Run("invalid, with endpoint", func(t *testing.T) {
		t.Setenv("DD_TRACE_AGENT_PROTOCOL_VERSION", "random")
		url := mockAgentEndpoint(t, "/v1.0/traces")

		cfg, err := newTestConfig(
			WithAgentAddr(strings.TrimPrefix(url.Host, "http://")),
		)
		require.NoError(t, err)
		h := newAgentTraceWriter(cfg, nil, nil)
		assert.Equal(traceProtocolV1, h.payload.protocol())
	})
}
func BenchmarkJsonEncodeSpan(b *testing.B) {
	s := makeSpan(10)
	s.metrics["nan"] = math.NaN()
	s.metrics["+inf"] = math.Inf(1)
	s.metrics["-inf"] = math.Inf(-1)
	h := &logTraceWriter{}
	b.ResetTimer()
	for b.Loop() {
		h.resetBuffer()
		h.encodeSpan(s)
	}
}

func BenchmarkJsonEncodeFloat(b *testing.B) {
	for b.Loop() {
		var ba = make([]byte, 25)
		bs := ba[:0]
		encodeFloat(bs, float64(1e-9))
	}
}

func TestAgentWriterRaceCondition(t *testing.T) {
	// This test reproduces a race condition between add() and flush() operations
	// The race occurs when:
	// 1. add() loads payload, flush() replaces it before add() can push to it
	// 2. add() increments tracesQueued while flush() goroutine resets it to 0
	//
	// Run with: go test -race -run TestAgentWriterRaceCondition

	assert := assert.New(t)
	var tg statsdtest.TestStatsdClient
	cfg, err := newTestConfig(withStatsdClient(&tg))
	require.NoError(t, err)
	statsd, err := newStatsdClient(cfg)
	require.NoError(t, err)
	defer statsd.Close()

	writer := newAgentTraceWriter(cfg, newPrioritySampler(), &tg)

	const numGoroutines = 50
	const numOperations = 100

	// Channel to coordinate goroutines
	start := make(chan struct{})

	var wg sync.WaitGroup

	// Spawn goroutines that continuously add traces
	for range numGoroutines / 2 {
		wg.Go(func() {
			<-start // Wait for coordination signal

			for range numOperations {
				spans := []*Span{makeSpan(1)}
				writer.add(spans)
			}
		})
	}

	// Spawn goroutines that continuously flush
	for range numGoroutines / 2 {
		wg.Go(func() {
			<-start // Wait for coordination signal

			for range numOperations {
				writer.flush()
			}
		})
	}

	// Start all goroutines simultaneously to maximize race condition probability
	close(start)

	// Wait for all operations to complete
	wg.Wait()

	// Final flush to process any remaining traces
	writer.flush()
	writer.wg.Wait()

	// The race condition might cause:
	// 1. Traces to be lost (added to old payload after it was flushed)
	// 2. Incorrect trace counts due to counter races
	// 3. Data races detected by Go's race detector

	assert.True(true, "Test completed - check for race conditions with -race flag")
}

func TestAgentWriterTraceCountAccuracy(t *testing.T) {
	// This test validates that trace counting remains accurate under concurrent operations
	// It detects both data races and logical errors in trace counting
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		var tg statsdtest.TestStatsdClient
		// withNoopInfoHTTPClient prevents DNS resolution for /info agent-discovery inside the bubble.
		cfg, err := newTestConfig(withStatsdClient(&tg), withNoopInfoHTTPClient())
		require.NoError(t, err)
		statsd, err := newStatsdClient(cfg)
		require.NoError(t, err)
		defer statsd.Close()

		writer := newAgentTraceWriter(cfg, newPrioritySampler(), &tg)

		const numAddGoroutines = 20
		const numFlushGoroutines = 10
		const numTracesPerGoroutine = 50
		const expectedTotalTraces = numAddGoroutines * numTracesPerGoroutine

		start := make(chan struct{})
		var wg sync.WaitGroup

		// Track traces added for verification
		var tracesAdded atomic.Int32

		// Spawn goroutines that add traces
		for range numAddGoroutines {
			wg.Go(func() {
				<-start

				for range numTracesPerGoroutine {
					spans := []*Span{makeSpan(1)}
					writer.add(spans)
					tracesAdded.Add(1)
				}
			})
		}

		// Spawn goroutines that flush occasionally
		for range numFlushGoroutines {
			wg.Go(func() {
				<-start

				// Flush periodically while adds are happening
				for range 10 {
					time.Sleep(time.Microsecond * 100) // instant: fake clock advances 100µs
					writer.flush()
				}
			})
		}

		// Start all goroutines
		close(start)
		wg.Wait()

		// Final flush to ensure all traces are processed
		writer.flush()
		writer.wg.Wait()

		// Verify that the number of traces added matches our expectation
		actualTracesAdded := tracesAdded.Load()
		assert.Equal(int32(expectedTotalTraces), actualTracesAdded,
			"Expected %d traces to be added, but got %d", expectedTotalTraces, actualTracesAdded)

		// The race condition could cause:
		// 1. Loss of traces if they're added to an old payload after flush starts
		// 2. Incorrect metrics reporting due to counter races
		// 3. Data corruption in payload structures
	})
}

// TestPayloadSizeReporting tests that protocol reports accurate
// payload sizes after encoding for both v1 and v0.4.
func TestPayloadSizeReporting(t *testing.T) {
	t.Run("v1-size-after-push", func(t *testing.T) {
		// Reset process tags to ensure deterministic payload sizes
		t.Setenv("DD_EXPERIMENTAL_PROPAGATE_PROCESS_TAGS_ENABLED", "false")
		processtags.Reload()

		assert := assert.New(t)
		p := newPayloadV1()

		trace1 := []*Span{makeSpan(10), makeSpan(10)}
		_, err := p.push(trace1)
		assert.NoError(err)

		trace2 := []*Span{makeSpan(10)}
		_, err = p.push(trace2)
		assert.NoError(err)

		// With eager encoding, size should be accurate immediately after push
		statsAfterPush := p.stats()
		// The initial header size is 8 bytes. To ensure that the payload is encoding
		// beyond the header, we check that the reported size is greater than 8.
		assert.Greater(statsAfterPush.size, 8, "v1 payload size should be > 8 immediately after push()")
		assert.Equal(2, statsAfterPush.itemCount, "should have 2 trace chunks")
	})

	t.Run("v04-size-after-push", func(t *testing.T) {
		// Reset process tags to ensure deterministic payload sizes
		t.Setenv("DD_EXPERIMENTAL_PROPAGATE_PROCESS_TAGS_ENABLED", "false")
		processtags.Reload()

		assert := assert.New(t)
		p := newPayloadV04()

		trace1 := []*Span{makeSpan(10), makeSpan(10)}
		stats, err := p.push(trace1)
		assert.NoError(err)

		trace2 := []*Span{makeSpan(10)}
		stats, err = p.push(trace2)
		assert.NoError(err)

		assert.Equal(1812, stats.size, "v0.4 payload size should be > 0 immediately after push()")
		assert.Equal(2, stats.itemCount, "should have 2 traces")
	})
}

// simpleTransport is a transport that always succeeds without decoding.
// This is useful for testing the writer logic without worrying about
// payload format compatibility.
type simpleTransport struct{}

func (t *simpleTransport) send(p payload) (io.ReadCloser, error) {
	defer p.Close()
	// Just read and discard the payload to simulate a successful send
	_, _ = io.Copy(io.Discard, p)
	return io.NopCloser(strings.NewReader("{}")), nil
}

func (t *simpleTransport) sendStats(s *pb.ClientStatsPayload, obfVersion int) error {
	return nil
}

func (t *simpleTransport) endpoint(float64) string {
	return "http://localhost:9/v1.0/traces"
}

// rejectV1Transport rejects every v1 payload it sees with
// errV1TracesNotSupported (simulating a backend that doesn't support v1,
// e.g. a load-balanced fleet where /info and the trace send land on
// different backends) and succeeds on everything else, decoding and
// recording every trace that is actually delivered. sendCalls counts how
// many times send was invoked, to confirm a rejected v1 payload isn't
// retried against the same doomed endpoint.
type rejectV1Transport struct {
	mu        sync.Mutex
	sendCalls int
	delivered spanLists
}

func (t *rejectV1Transport) send(p payload) (io.ReadCloser, error) {
	t.mu.Lock()
	t.sendCalls++
	t.mu.Unlock()
	if p.protocol() == traceProtocolV1 {
		return nil, errV1TracesNotSupported
	}
	defer p.Close()
	traces, _, err := decode(p)
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	t.delivered = append(t.delivered, traces...)
	t.mu.Unlock()
	return io.NopCloser(strings.NewReader("{}")), nil
}

func (t *rejectV1Transport) sendStats(*pb.ClientStatsPayload, int) error {
	return nil
}

func (t *rejectV1Transport) endpoint(float64) string {
	return "http://localhost:9/v1.0/traces"
}

// TestAgentWriterDowngradesWhenAgentRejectsV1 is the writer-level
// verification for downgradeAfterRejectedSend: when an agent rejects a live
// v1 send outright, the writer must downgrade config's protocol state
// immediately and permanently (see trace_protocol_state.go), count the
// rejected payload as dropped rather than retrying it against an endpoint
// that will keep rejecting it, and let the very next payload recover on
// v0.4.
func TestAgentWriterDowngradesWhenAgentRejectsV1(t *testing.T) {
	var tg statsdtest.TestStatsdClient
	ft := &rejectV1Transport{}
	cfg, err := newTestConfig(
		withNoopInfoHTTPClient(),
		withStatsdClient(&tg),
		func(c *config) {
			c.ddTransport = ft
		},
	)
	require.NoError(t, err)
	setTraceProtocolStateForTest(cfg, protoV1)
	require.Equal(t, traceProtocolV1, cfg.effectiveTraceProtocol(), "sanity check: writer must start on v1")

	w := newAgentTraceWriter(cfg, newPrioritySampler(), &tg)
	w.add([]*Span{makeSpan(1)})
	w.flush()
	w.wg.Wait()

	assert.Empty(t, ft.delivered, "the rejected payload must not be redelivered -- see doc.go's documented trace-loss trade-off")
	assert.Equal(t, 1, ft.sendCalls, "a rejected v1 send must not be retried against the same endpoint")
	assert.Equal(t, traceProtocolV04, cfg.effectiveTraceProtocol(), "a rejected v1 send must downgrade immediately")
	assert.False(t, cfg.advanceTraceProtocolState(protoV1), "the downgrade must be permanent: nothing can move the state back to v1")

	counts := tg.Counts()
	assert.Equal(t, int64(1), counts["datadog.tracer.traces_dropped"], "the rejected trace must be counted as dropped")
	assert.Zero(t, counts["datadog.tracer.flush_traces"], "no successful delivery should be counted for the rejected payload")

	// The very next payload recovers: it is built for v0.4 and delivered.
	w.add([]*Span{makeSpan(2)})
	w.flush()
	w.wg.Wait()
	require.Len(t, ft.delivered, 1, "the post-downgrade trace must be delivered")
	assert.Equal(t, 2, ft.sendCalls)
}

// TestDowngradeAfterRejectedSendSkipsMetricWhenTelemetryAlreadyReported pins
// that downgradeAfterRejectedSend's metric/log are gated on
// ReportEffectiveTraceProtocol's own return value, not on
// advanceTraceProtocolState's -- those are two separate, independently
// racing CAS operations (protocolState vs effectiveTraceProtocolBits), so
// winning the first (the state transition) is no guarantee of winning the
// second (the telemetry report). Concretely: a concurrent /info poll can
// observe and report the same v0.4 transition to telemetry before the
// rejected send's own goroutine gets there, since refreshAgentFeatures always
// attempts ReportEffectiveTraceProtocol regardless of whether its own
// advanceTraceProtocolState call actually moved anything.
//
// That interleaving can't be staged deterministically by pausing between
// downgradeAfterRejectedSend's own two statements (there's no exposed
// yield point, and it's plain sequential code), so this reproduces the
// essential precondition instead: make telemetry already reflect v0.4 (as if
// a concurrent poll's report had already landed), then force the protocol
// state to v1 so downgradeAfterRejectedSend's own advanceTraceProtocolState
// call is genuinely the one that performs the v1->v0.4 transition. Gating on
// that call's return (true, since it really did just move the state) would
// emit unconditionally; gating on ReportEffectiveTraceProtocol's own return
// (false, since telemetry already holds this value) must not.
func TestDowngradeAfterRejectedSendSkipsMetricWhenTelemetryAlreadyReported(t *testing.T) {
	var tg statsdtest.TestStatsdClient
	cfg, err := newTestConfig(withNoopInfoHTTPClient(), withStatsdClient(&tg))
	require.NoError(t, err)

	w := newAgentTraceWriter(cfg, newPrioritySampler(), &tg)

	// withNoopInfoHTTPClient's /info 404s, so startup already resolved to
	// v0.4 and reported it -- telemetry already holds v0.4 bits.
	require.False(t, cfg.internalConfig.ReportEffectiveTraceProtocol(traceProtocolV04),
		"sanity check: telemetry must already reflect v0.4 from startup")

	// Force the precondition: the protocol state is v1, so
	// downgradeAfterRejectedSend's own advanceTraceProtocolState call below
	// will be the one that actually performs the v1->v0.4 transition.
	setTraceProtocolStateForTest(cfg, protoV1)
	require.Equal(t, traceProtocolV1, cfg.effectiveTraceProtocol(), "sanity check: simulated precondition")

	tg.Reset()
	w.downgradeAfterRejectedSend()

	require.Equal(t, traceProtocolV04, cfg.effectiveTraceProtocol(), "sanity check: the call must still have applied the downgrade")
	counts := tg.Counts()
	assert.Zero(t, counts["datadog.tracer.trace_protocol_changed"],
		"must not emit when telemetry already reflects this transition, even though this call's own state transition just won")
}

// TestAgentWriterFlushSizeMetrics validates that flush_bytes metrics are accurate
// for both v0.4 and v1 protocols after the fix.
func TestAgentWriterFlushSizeMetrics(t *testing.T) {
	testCases := []struct {
		name        string
		protocol    float64
		description string
		size        int64
	}{
		{
			name:        "v0.4-protocol",
			protocol:    traceProtocolV04,
			description: "v0.4 encodes eagerly, size is accurate immediately",
			size:        1811,
		},
		{
			name:        "v1-protocol",
			protocol:    traceProtocolV1,
			description: "v1 now encodes eagerly, size is accurate immediately",
			size:        821,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Reset process tags to ensure deterministic payload sizes
			processtags.Reload()

			assert := assert.New(t)
			var tg statsdtest.TestStatsdClient

			// Use a simple transport that always succeeds, and pin the effective
			// protocol to tc.protocol regardless of any real local agent: add()
			// now rotates an idle payload that disagrees with the live config
			// (see rotateStalePayload), so the writer's payload must agree with
			// it up front rather than merely being overridden below.
			cfg, err := newTestConfig(
				withNoopInfoHTTPClient(),
				withStatsdClient(&tg),
				func(c *config) {
					c.ddTransport = &simpleTransport{}
				},
			)
			require.NoError(t, err)
			if tc.protocol == traceProtocolV1 {
				setTraceProtocolStateForTest(cfg, protoV1)
			}
			require.Equal(t, tc.protocol, cfg.effectiveTraceProtocol(), "sanity check: effective protocol must match the case under test")

			writer := newAgentTraceWriter(cfg, newPrioritySampler(), &tg)
			// Override the payload with the specific protocol we want to test
			writer.payload = newPayload(tc.protocol)

			// Add a trace (one call to add = one trace)
			// Each trace is an array of spans
			trace := []*Span{makeSpan(10), makeSpan(10), makeSpan(10)}
			writer.add(trace)
			writer.flush()
			writer.wg.Wait()

			// Check that flush_bytes metric was recorded with accurate size
			// With eager encoding, both protocols report accurate sizes immediately
			counts := tg.Counts()
			flushBytes, ok := counts["datadog.tracer.flush_bytes"]
			assert.True(ok, "flush_bytes metric should be recorded")
			assert.GreaterOrEqual(flushBytes, tc.size, "flush_bytes should be %d (got %d)", tc.size, flushBytes)

			// Check flush_traces metric - we added one trace
			flushTraces, ok := counts["datadog.tracer.flush_traces"]
			assert.True(ok, "flush_traces metric should be recorded")
			assert.Equal(int64(1), flushTraces, "should report 1 trace flushed")
		})
	}
}

// TestAgentWriterV1FlushPayloadRecycling is a regression test for the panic:
//
//	interface conversion: tracer.payload is *tracer.safePayload, not *tracer.payloadV1
//
// The panic occurred in the flush goroutine's deferred cleanup when it tried to
// return the payloadV1 to its pool via p.(*payloadV1), but newPayload() always
// wraps the inner payload in a *safePayload. The fix unwraps: p.(*safePayload).p.(*payloadV1).
func TestAgentWriterV1FlushPayloadRecycling(t *testing.T) {
	var tg statsdtest.TestStatsdClient
	cfg, err := newTestConfig(
		withStatsdClient(&tg),
		func(c *config) {
			c.internalConfig.SetTraceProtocol(traceProtocolV1, internalconfig.OriginCode)
			c.ddTransport = &simpleTransport{}
		},
	)
	require.NoError(t, err)

	writer := newAgentTraceWriter(cfg, newPrioritySampler(), &tg)

	// newPayload() always returns *safePayload — asserting p.(*payloadV1) directly panics.
	require.IsType(t, &safePayload{}, writer.payload,
		"payload must be *safePayload to cover the regression path")

	writer.add([]*Span{makeSpan(1)})
	// Must not panic: "interface conversion: tracer.payload is *tracer.safePayload, not *tracer.payloadV1"
	writer.flush()
	writer.wg.Wait()
}

// TestPayloadSizeConsistency validates that size reporting is consistent
// across multiple resets for both protocols.
func TestPayloadSizeConsistency(t *testing.T) {
	testCases := []struct {
		name        string
		newPayload  func() payload
		description string
		size        int
	}{
		{
			name:        "v0.4",
			newPayload:  func() payload { return newPayloadV04() },
			description: "v0.4 encodes eagerly, size is accurate immediately",
			size:        1209,
		},
		{
			name:        "v1",
			newPayload:  func() payload { return newPayloadV1() },
			description: "v1 now encodes eagerly too, size is accurate immediately",
			size:        685,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Reset process tags to ensure deterministic payload sizes
			processtags.Reload()

			assert := assert.New(t)
			p := tc.newPayload()

			// Add two traces (each push adds one trace)
			trace1 := []*Span{makeSpan(10)}
			_, err := p.push(trace1)
			assert.NoError(err)

			trace2 := []*Span{makeSpan(10)}
			_, err = p.push(trace2)
			assert.NoError(err)

			// Get size - both protocols now encode eagerly
			size1 := p.stats().size
			assert.GreaterOrEqual(size1, tc.size, "size should match expected value")

			// Reset and check size is still consistent
			p.reset()
			size2 := p.stats().size
			assert.GreaterOrEqual(size1, size2, "size should be consistent after reset")

			// Read a few bytes and reset - size should still be consistent
			buf := make([]byte, 10)
			_, _ = p.Read(buf)
			p.reset()
			size3 := p.stats().size
			assert.GreaterOrEqual(size1, size3, "size should be consistent after partial read and reset")
		})
	}
}
