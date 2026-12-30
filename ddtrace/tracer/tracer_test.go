// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package tracer

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	llog "log"
	"net/http"
	"os"
	"runtime"
	"runtime/pprof"
	rt "runtime/trace"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	otlpcommon "go.opentelemetry.io/proto/otlp/common/v1"
	otlptrace "go.opentelemetry.io/proto/otlp/trace/v1"
	"go.uber.org/goleak"
	"google.golang.org/protobuf/proto"

	"github.com/DataDog/dd-trace-go/v2/ddtrace"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/internal/tracerstats"
	traceinternal "github.com/DataDog/dd-trace-go/v2/ddtrace/tracer/internal"
	tracertest "github.com/DataDog/dd-trace-go/v2/ddtrace/x/agenttest"
	"github.com/DataDog/dd-trace-go/v2/internal"
	"github.com/DataDog/dd-trace-go/v2/internal/appsec"
	internalconfig "github.com/DataDog/dd-trace-go/v2/internal/config"
	"github.com/DataDog/dd-trace-go/v2/internal/globalconfig"
	"github.com/DataDog/dd-trace-go/v2/internal/locking"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
	"github.com/DataDog/dd-trace-go/v2/internal/processtags"
	"github.com/DataDog/dd-trace-go/v2/internal/remoteconfig"
	"github.com/DataDog/dd-trace-go/v2/internal/statsdtest"
	"github.com/DataDog/dd-trace-go/v2/internal/traceprof"

	"github.com/DataDog/datadog-go/v5/statsd"
	"github.com/DataDog/go-runtime-metrics-internal/pkg/runtimemetrics"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newEnvSpan(t Tracer, service, env string) *Span {
	return t.StartSpan("test.op", SpanType("test"), ServiceName(service), ResourceName("/"), Tag(ext.Environment, env))
}

func (t *tracer) newRootSpan(name, service, resource string) *Span {
	return newRootSpan(t, name, service, resource)
}

func newRootSpan(t Tracer, name, service, resource string) *Span {
	return t.StartSpan(name, SpanType("test"), ServiceName(service), ResourceName(resource))
}

func (t *tracer) newChildSpan(name string, parent *Span) *Span {
	if parent == nil {
		return t.StartSpan(name)
	}
	return t.StartSpan(name, ChildOf(parent.Context()))
}

func id128FromSpan(assert *assert.Assertions, ctx ddtrace.SpanContext) string {
	id := ctx.TraceID()
	assert.Len(id, 32)
	return id
}

var (
	// timeMultiplicator specifies by how long to extend waiting times.
	// It may be altered in some environments (like AppSec) where things
	// move slower and could otherwise create flaky tests.
	timeMultiplicator = time.Duration(1)

	// integration indicates if the test suite should run integration tests.
	integration bool
)

func TestMain(m *testing.M) {
	internalconfig.SetUseFreshConfig(true)
	if internal.BoolEnv("DD_APPSEC_ENABLED", false) {
		// things are slower with AppSec; double wait times
		timeMultiplicator = time.Duration(2)
	}
	_, integration = os.LookupEnv("INTEGRATION")

	// Run the tests and exit on failure
	if code := m.Run(); code != 0 {
		os.Exit(code)
	}

	// If the tests pass, check for goroutine leaks:
	if err := goleak.Find(); err != nil {
		fmt.Fprintf(os.Stderr, "goleak: Errors on successful test run: %v\n\n", err)
		fmt.Fprintf(os.Stderr, "See Goroutine Leak section in CONTRIBUTING.md for more information on how to fix this.\n")
		os.Exit(1)
	}
}

// noopRoundTripper is an http.RoundTripper that immediately returns 404 for all
// requests without performing any network I/O. Used inside synctest bubbles to
// prevent DNS resolution and TCP connects from violating the bubble boundary.
type noopRoundTripper struct{}

func (noopRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	// A real transport always drains and closes the request body. The telemetry
	// writer streams the body into a pipe while it holds bodyMu, so a body that
	// no transport reads blocks that goroutine forever.
	if req.Body != nil {
		_, _ = io.Copy(io.Discard, req.Body)
		_ = req.Body.Close()
	}
	return &http.Response{
		StatusCode: http.StatusNotFound,
		Body:       io.NopCloser(strings.NewReader("")),
	}, nil
}

// withNoopInfoHTTPClient returns a StartOption that provides an HTTP client with
// a mock transport. This prevents the /info agent-discovery request from doing
// any DNS resolution or network I/O inside a synctest bubble, while still
// allowing the tracer to use agentTraceWriter (unlike WithLambdaMode).
func withNoopInfoHTTPClient() StartOption {
	return WithHTTPClient(&http.Client{Transport: noopRoundTripper{}})
}

// setLogWriter sets the io.Writer that any new logTraceWriter will write to and returns a function
// which will return the io.Writer to its original value.
func setLogWriter(w io.Writer) func() {
	tmp := logWriter
	logWriter = w
	return func() { logWriter = tmp }
}

// TestTracerCleanStop does frenetic testing in a scenario where the tracer is started
// and stopped in parallel with spans being created.
func TestTracerCleanStop(t *testing.T) {
	if testing.Short() {
		return
	}
	if runtime.GOOS == "windows" {
		t.Skip("This test causes windows CI to fail due to out-of-memory issues")
	}
	// avoid CI timeouts due to AppSec and telemetry slowing down this test
	t.Setenv("DD_APPSEC_ENABLED", "false")
	t.Setenv("DD_INSTRUMENTATION_TELEMETRY_ENABLED", "false")
	t.Setenv("DD_TRACE_STARTUP_LOGS", "0")

	var wg sync.WaitGroup
	transport := newDummyTransport()

	n := tracerCleanStopIterations

	wg.Add(3)
	for range 3 {
		go func() {
			defer wg.Done()
			for range n {
				span := StartSpan("test.span")
				child := StartSpan("child.span", ChildOf(span.Context()))
				time.Sleep(time.Millisecond)
				child.Finish()
				time.Sleep(time.Millisecond)
				span.Finish()
			}
		}()
	}

	defer setLogWriter(io.Discard)()
	wg.Go(func() {
		for range n {
			// Lambda mode is used to avoid the startup cost associated with agent discovery.
			Start(withTransport(transport), WithLambdaMode(true), withNoopStats())
			time.Sleep(time.Millisecond)
			Start(withTransport(transport), WithLambdaMode(true), WithSamplerRate(0.99), withNoopStats())
			Start(withTransport(transport), WithLambdaMode(true), WithSamplerRate(0.99), withNoopStats())
		}
	})

	wg.Go(func() {
		for range n {
			Stop()
			Stop()
			Stop()
			time.Sleep(time.Millisecond)
			Stop()
			Stop()
			Stop()
		}
	})

	wg.Wait()
	Stop()
}

func TestTracerStart(t *testing.T) {
	t.Run("normal", func(t *testing.T) {
		Start()
		defer Stop()
		if _, ok := getGlobalTracer().(*tracer); !ok {
			t.Fail()
		}
	})

	t.Run("dd_tracing_not_enabled", func(t *testing.T) {
		t.Setenv("DD_TRACE_ENABLED", "false")
		Start()
		defer Stop()
		if _, ok := getGlobalTracer().(*tracer); ok {
			t.Fail()
		}
		if _, ok := getGlobalTracer().(*NoopTracer); !ok {
			t.Fail()
		}
	})

	t.Run("otel_tracing_not_enabled", func(t *testing.T) {
		t.Setenv("OTEL_TRACES_EXPORTER", "none")
		Start()
		defer Stop()
		if _, ok := getGlobalTracer().(*tracer); ok {
			t.Fail()
		}
		if _, ok := getGlobalTracer().(*NoopTracer); !ok {
			t.Fail()
		}
	})

	t.Run("otel_sdk_disabled", func(t *testing.T) {
		t.Setenv("OTEL_SDK_DISABLED", "true")
		Start()
		defer Stop()
		if _, ok := getGlobalTracer().(*tracer); ok {
			t.Fail()
		}
		if _, ok := getGlobalTracer().(*NoopTracer); !ok {
			t.Fail()
		}
	})

	t.Run("deadlock/api", func(_ *testing.T) {
		Stop()
		Stop()

		Start()
		Start()
		Start()

		// ensure at least one worker started and handles requests
		getGlobalTracer().(*tracer).pushChunk(&chunk{spans: []*Span{}})

		Stop()
		Stop()
		Stop()
		Stop()
	})

	t.Run("deadlock/direct", func(t *testing.T) {
		tr, _, _, stop, err := startTestTracer(t)
		assert.Nil(t, err)
		defer stop()
		tr.pushChunk(&chunk{spans: []*Span{}}) // blocks until worker is started
		select {
		case <-tr.stop:
			t.Fatal("stopped channel should be open")
		default:
			// OK
		}
		tr.Stop()
		select {
		case <-tr.stop:
			// OK
		default:
			t.Fatal("stopped channel should be closed")
		}
		tr.Stop()
		tr.Stop()
	})
}

func TestTracerLogFile(t *testing.T) {
	t.Run("valid", func(t *testing.T) {
		dir, err := os.MkdirTemp("", "example")
		if err != nil {
			t.Fatalf("Failure to make temp dir: %v", err)
		}
		t.Setenv("DD_TRACE_LOG_DIRECTORY", dir)
		tracer, err := newTracer()
		defer tracer.Stop()
		assert.Nil(t, err)
		assert.Equal(t, dir, tracer.config.internalConfig.LogDirectory())
		assert.NotNil(t, tracer.logFile)
		assert.Equal(t, dir+"/"+log.LoggerFile, tracer.logFile.Name())
	})
	t.Run("invalid", func(t *testing.T) {
		t.Setenv("DD_TRACE_LOG_DIRECTORY", "some/nonexistent/path")
		tracer, err := newTracer()
		assert.Nil(t, err)
		defer tracer.Stop()
		assert.Empty(t, tracer.config.internalConfig.LogDirectory())
		assert.Nil(t, tracer.logFile)
	})
}

func TestTracerStartSpan(t *testing.T) {
	t.Run("generic", func(t *testing.T) {
		tracer, err := newTracer()
		defer tracer.Stop()
		assert.NoError(t, err)
		span := tracer.StartSpan("web.request")
		assert := assert.New(t)
		assert.NotEqual(uint64(0), span.traceID)
		assert.NotEqual(uint64(0), span.spanID)
		assert.Equal(uint64(0), span.parentID)
		assert.Equal("web.request", span.name)
		assert.Regexp(`tracer\.test(\.exe)?`, span.service)
		assert.Contains([]float64{
			ext.PriorityAutoReject,
			ext.PriorityAutoKeep,
		}, span.metrics[keySamplingPriority])
		assert.Equal("-1", span.context.trace.propagatingTag(keyDecisionMaker))
		// A span is not measured unless made so specifically
		_, ok := span.meta.Get(keyMeasured)
		assert.False(ok)
		v, _ := span.meta.Get(ext.RuntimeID)
		assert.Equal(globalconfig.RuntimeID(), v)
		assert.NotEqual("", v)
	})

	t.Run("priority", func(t *testing.T) {
		tracer, err := newTracer()
		defer tracer.Stop()
		assert.NoError(t, err)
		span := tracer.StartSpan("web.request", Tag(ext.ManualKeep, true))
		assert.Equal(t, float64(ext.PriorityUserKeep), span.metrics[keySamplingPriority])
		assert.Equal(t, "-4", span.context.trace.propagatingTag(keyDecisionMaker))
	})

	t.Run("name", func(t *testing.T) {
		tracer, err := newTracer()
		defer tracer.Stop()
		assert.NoError(t, err)
		span := tracer.StartSpan("/home/user", Tag(ext.SpanName, "db.query"))
		assert.Equal(t, "db.query", span.name)
		assert.Equal(t, "/home/user", span.resource)
	})

	t.Run("measured_top_level", func(t *testing.T) {
		tracer, err := newTracer()
		defer tracer.Stop()
		assert.NoError(t, err)
		span := tracer.StartSpan("/home/user", Measured())
		_, ok := span.metrics[keyMeasured]
		assert.False(t, ok)
		assert.Equal(t, 1.0, span.metrics[keyTopLevel])
	})

	t.Run("measured_non_top_level", func(t *testing.T) {
		tracer, err := newTracer()
		defer tracer.Stop()
		assert.NoError(t, err)
		parent := tracer.StartSpan("/home/user")
		child := tracer.StartSpan("home/user", Measured(), ChildOf(parent.context))
		assert.Equal(t, 1.0, child.metrics[keyMeasured])
	})

	t.Run("attribute_schema_is_set_v0", func(t *testing.T) {
		t.Setenv("DD_TRACE_SPAN_ATTRIBUTE_SCHEMA", "v0")
		tracer, err := newTracer()
		defer tracer.Stop()
		assert.NoError(t, err)
		parent := tracer.StartSpan("/home/user")
		child := tracer.StartSpan("home/user", ChildOf(parent.context))
		assert.Contains(t, parent.metrics, "_dd.trace_span_attribute_schema")
		assert.Equal(t, 0.0, parent.metrics["_dd.trace_span_attribute_schema"])
		assert.NotContains(t, child.metrics, "_dd.trace_span_attribute_schema")
	})

	t.Run("attribute_schema_is_set_v1", func(t *testing.T) {
		t.Setenv("DD_TRACE_SPAN_ATTRIBUTE_SCHEMA", "v1")
		tracer, err := newTracer()
		defer tracer.Stop()
		assert.NoError(t, err)
		parent := tracer.StartSpan("/home/user")
		child := tracer.StartSpan("home/user", ChildOf(parent.context))
		assert.Contains(t, parent.metrics, "_dd.trace_span_attribute_schema")
		assert.Equal(t, 1.0, parent.metrics["_dd.trace_span_attribute_schema"])
		assert.NotContains(t, child.metrics, "_dd.trace_span_attribute_schema")
	})

	t.Run("attribute_schema_is_set_wrong_value", func(t *testing.T) {
		t.Setenv("DD_TRACE_SPAN_ATTRIBUTE_SCHEMA", "bad-version")
		tracer, err := newTracer()
		defer tracer.Stop()
		assert.NoError(t, err)
		parent := tracer.StartSpan("/home/user")
		child := tracer.StartSpan("home/user", ChildOf(parent.context))
		assert.Contains(t, parent.metrics, "_dd.trace_span_attribute_schema")
		assert.Equal(t, 0.0, parent.metrics["_dd.trace_span_attribute_schema"])
		assert.NotContains(t, child.metrics, "_dd.trace_span_attribute_schema")
	})
}

func TestSamplingDecision(t *testing.T) {

	t.Run("sampled", func(t *testing.T) {
		tracer, _, _, stop, err := startTestTracer(t, WithService("test_service"))
		assert.Nil(t, err)
		testPrioritySampler(tracer).defaultRate = 1
		span := tracer.StartSpan("name_1")
		child := tracer.StartSpan("name_2", ChildOf(span.context))
		child.Finish()
		span.Finish()
		stop()
		// Must check these after tracer is stopped to avoid flakiness
		assert.Equal(t, uint32(0), tracerstats.Count(tracerstats.DroppedP0Traces))
		assert.Equal(t, uint32(0), tracerstats.Count(tracerstats.DroppedP0Spans))
		assert.Equal(t, float64(ext.PriorityAutoKeep), span.metrics[keySamplingPriority])
		assert.Equal(t, "-1", span.context.trace.propagatingTag(keyDecisionMaker))
		assert.Equal(t, decisionKeep, span.context.trace.samplingDecision)
	})

	t.Run("dropped_sent", func(t *testing.T) {
		// Even if DropP0s is enabled, spans should always be kept unless
		// client-side stats are also enabled.
		tracer, _, _, stop, err := startTestTracer(t, WithStatsComputation(false), WithService("test_service"))
		assert.Nil(t, err)
		testPrioritySampler(tracer).defaultRate = 0
		span := tracer.StartSpan("name_1")
		child := tracer.StartSpan("name_2", ChildOf(span.context))
		child.Finish()
		span.Finish()
		stop()
		// Must check these after tracer is stopped to avoid flakiness
		assert.Equal(t, uint32(0), tracerstats.Count(tracerstats.DroppedP0Traces))
		assert.Equal(t, uint32(2), tracerstats.Count(tracerstats.DroppedP0Spans))
		assert.Equal(t, float64(ext.PriorityAutoReject), span.metrics[keySamplingPriority])
		assert.Equal(t, "", span.context.trace.propagatingTag(keyDecisionMaker))
		assert.Equal(t, decisionKeep, span.context.trace.samplingDecision)
	})

	t.Run("dropped_stats", func(t *testing.T) {
		tracer, _, _, stop, err := startTestTracer(t, WithService("test_service"))
		assert.Nil(t, err)
		testPrioritySampler(tracer).defaultRate = 0
		span := tracer.StartSpan("name_1")
		child := tracer.StartSpan("name_2", ChildOf(span.context))
		child.Finish()
		span.Finish()
		stop()
		// Must check these after tracer is stopped to avoid flakiness
		assert.Equal(t, uint32(1), tracerstats.Count(tracerstats.DroppedP0Traces))
		assert.Equal(t, uint32(2), tracerstats.Count(tracerstats.DroppedP0Spans))
		assert.Equal(t, float64(ext.PriorityAutoReject), span.metrics[keySamplingPriority])
		assert.Equal(t, "", span.context.trace.propagatingTag(keyDecisionMaker))
		assert.Equal(t, decisionNone, span.context.trace.samplingDecision)
	})

	t.Run("events_sampled", func(t *testing.T) {
		tracer, _, _, stop, err := startTestTracer(t, WithService("test_service"))
		assert.Nil(t, err)
		testPrioritySampler(tracer).defaultRate = 0
		span := tracer.StartSpan("name_1")
		child := tracer.StartSpan("name_2", ChildOf(span.context))
		child.SetTag(ext.EventSampleRate, 1)
		child.Finish()
		span.Finish()
		stop()
		// Must check these after tracer is stopped to avoid flakiness
		assert.Equal(t, uint32(0), tracerstats.Count(tracerstats.DroppedP0Traces))
		assert.Equal(t, uint32(2), tracerstats.Count(tracerstats.DroppedP0Spans))
		assert.Equal(t, float64(ext.PriorityAutoReject), span.metrics[keySamplingPriority])
		assert.Equal(t, "", span.context.trace.tags[keyDecisionMaker])
		assert.Equal(t, decisionKeep, span.context.trace.samplingDecision)
	})

	t.Run("client_dropped", func(t *testing.T) {
		tracer, _, _, stop, err := startTestTracer(t, WithService("test_service"))
		assert.Nil(t, err)
		tracer.config.sampler = NewRateSampler(0)
		testPrioritySampler(tracer).defaultRate = 0
		span := tracer.StartSpan("name_1")
		child := tracer.StartSpan("name_2", ChildOf(span.context))
		child.SetTag(ext.EventSampleRate, 1)
		p, ok := span.context.SamplingPriority()
		require.True(t, ok)
		assert.Equal(t, ext.PriorityAutoReject, p)
		child.Finish()
		span.Finish()
		stop()
		// Must check these after tracer is stopped to avoid flakiness
		assert.Equal(t, uint32(1), tracerstats.Count(tracerstats.DroppedP0Traces))
		assert.Equal(t, uint32(2), tracerstats.Count(tracerstats.DroppedP0Spans))
		assert.Equal(t, float64(ext.PriorityAutoReject), span.metrics[keySamplingPriority])
		// this trace won't be sent to the agent,
		// therefore not necessary to populate keyDecisionMaker
		assert.Equal(t, "", span.context.trace.propagatingTag(keyDecisionMaker))
		assert.Equal(t, decisionDrop, span.context.trace.samplingDecision)
	})

	t.Run("client_dropped_with_single_spans:stats_enabled", func(t *testing.T) {
		t.Setenv("DD_SPAN_SAMPLING_RULES", `[{"service": "test_*","name":"*_1", "sample_rate": 1.0, "max_per_second": 15.0}]`)
		// Stats are enabled, rules are available. Trace sample rate equals 0.
		// Span sample rate equals 1. The trace should be dropped. One single span is extracted.
		tracer, _, _, stop, err := startTestTracer(t, WithService("test_service"))
		assert.Nil(t, err)
		tracer.config.internalConfig.SetFeatureFlags([]string{"discovery"}, internalconfig.OriginCode)
		tracer.config.sampler = NewRateSampler(0)
		testPrioritySampler(tracer).defaultRate = 0
		parent := tracer.StartSpan("name_1")
		child := tracer.StartSpan("name_2", ChildOf(parent.context))
		child.Finish()
		parent.Finish()
		stop()
		// Must check these after tracer is stopped to avoid flakiness
		assert.Equal(t, uint32(0), tracerstats.Count(tracerstats.DroppedP0Traces))
		assert.Equal(t, uint32(1), tracerstats.Count(tracerstats.DroppedP0Spans))
		assert.Equal(t, float64(ext.PriorityAutoReject), parent.metrics[keySamplingPriority])
		assert.Equal(t, decisionDrop, parent.context.trace.samplingDecision)
		assert.Equal(t, 8.0, parent.metrics[keySpanSamplingMechanism])
		assert.Equal(t, 1.0, parent.metrics[keySingleSpanSamplingRuleRate])
		assert.Equal(t, 15.0, parent.metrics[keySingleSpanSamplingMPS])
	})

	t.Run("client_dropped_with_single_spans:stats_disabled", func(t *testing.T) {
		t.Setenv("DD_SPAN_SAMPLING_RULES", `[{"service": "test_*","name":"*_1", "sample_rate": 1.0, "max_per_second": 15.0}]`)
		// Stats are disabled, rules are available. Trace sample rate equals 0.
		// Span sample rate equals 1. The trace should be dropped. One span has single span tags set.
		tracer, _, _, stop, err := startTestTracer(t, WithService("test_service"))
		assert.Nil(t, err)
		tracer.config.sampler = NewRateSampler(0)
		testPrioritySampler(tracer).defaultRate = 0
		parent := tracer.StartSpan("name_1")
		child := tracer.StartSpan("name_2", ChildOf(parent.context))
		child.Finish()
		parent.Finish()
		stop()
		// Must check these after tracer is stopped to avoid flakiness
		assert.Equal(t, uint32(0), tracerstats.Count(tracerstats.DroppedP0Traces))
		assert.Equal(t, uint32(1), tracerstats.Count(tracerstats.DroppedP0Spans))
		assert.Equal(t, float64(ext.PriorityAutoReject), parent.metrics[keySamplingPriority])
		assert.Equal(t, decisionDrop, parent.context.trace.samplingDecision)
		assert.Equal(t, 8.0, parent.metrics[keySpanSamplingMechanism])
		assert.Equal(t, 1.0, parent.metrics[keySingleSpanSamplingRuleRate])
		assert.Equal(t, 15.0, parent.metrics[keySingleSpanSamplingMPS])
	})

	t.Run("client_dropped_with_single_span_rules", func(t *testing.T) {
		t.Setenv("DD_SPAN_SAMPLING_RULES", `[{"service": "match","name":"nothing", "sample_rate": 1.0, "max_per_second": 15.0}]`)
		// Rules are available, but match nothing. Trace sample rate equals 0.
		// The trace should be dropped. No single spans extracted.
		tracer, _, _, stop, err := startTestTracer(t, WithService("test_service"))
		assert.Nil(t, err)
		tracer.config.sampler = NewRateSampler(0)
		testPrioritySampler(tracer).defaultRate = 0
		parent := tracer.StartSpan("name_1")
		child := tracer.StartSpan("name_2", ChildOf(parent.context))
		child.Finish()
		parent.Finish()
		stop()
		// Must check these after tracer is stopped to avoid flakiness
		assert.Equal(t, uint32(1), tracerstats.Count(tracerstats.DroppedP0Traces))
		assert.Equal(t, uint32(2), tracerstats.Count(tracerstats.DroppedP0Spans))
		assert.Equal(t, float64(ext.PriorityAutoReject), parent.metrics[keySamplingPriority])
		assert.Equal(t, decisionDrop, parent.context.trace.samplingDecision)
		assert.NotContains(t, parent.metrics, keySpanSamplingMechanism)
		assert.NotContains(t, parent.metrics, keySingleSpanSamplingRuleRate)
		assert.NotContains(t, parent.metrics, keySingleSpanSamplingMPS)
	})

	t.Run("client_kept_with_single_spans", func(t *testing.T) {
		t.Setenv("DD_SPAN_SAMPLING_RULES", `[{"service": "test_*","name":"*", "sample_rate": 1.0}]`)
		// Rules are available. Trace sample rate equals 1. Span sample rate equals 1.
		// The trace should be kept. No single spans extracted.
		tracer, _, _, stop, err := startTestTracer(t, WithService("test_service"))
		assert.Nil(t, err)
		tracer.config.sampler = NewRateSampler(1)
		testPrioritySampler(tracer).defaultRate = 1
		parent := tracer.StartSpan("name_1")
		child := tracer.StartSpan("name_2", ChildOf(parent.context))
		child.Finish()
		parent.Finish()
		stop()
		// Must check these after tracer is stopped to avoid flakiness
		assert.Equal(t, uint32(0), tracerstats.Count(tracerstats.DroppedP0Traces))
		assert.Equal(t, uint32(0), tracerstats.Count(tracerstats.DroppedP0Spans))
		// single span sampling should only run on dropped traces
		assert.Equal(t, float64(ext.PriorityAutoKeep), parent.metrics[keySamplingPriority])
		assert.Equal(t, decisionKeep, parent.context.trace.samplingDecision)
		assert.NotContains(t, parent.metrics, keySpanSamplingMechanism)
		assert.NotContains(t, parent.metrics, keySingleSpanSamplingRuleRate)
		assert.NotContains(t, parent.metrics, keySingleSpanSamplingMPS)
	})

	t.Run("single_spans_with_max_per_second:rate_1.0", func(t *testing.T) {
		t.Setenv("DD_SPAN_SAMPLING_RULES",
			`[{"service": "test_*","name":"name_*", "sample_rate": 1.0,"max_per_second":50}]`)
		t.Setenv("DD_TRACE_SAMPLE_RATE", "0.8")
		tracer, _, _, stop, err := startTestTracer(t, WithService("test_service"))
		assert.Nil(t, err)
		// Don't allow the rate limiter to reset while the test is running.
		current := time.Now()
		nowTime = func() time.Time { return current }
		defer func() {
			nowTime = func() time.Time { return time.Now() }
		}()
		defer stop()
		spans := make([]*Span, 0, 1000)
		// Use deterministic IDs so Knuth hash sampling is reproducible across runs.
		for i := range 100 {
			traceID := uint64(i + 1)
			s := tracer.StartSpan(fmt.Sprintf("name_%d", i), WithSpanID(traceID))
			for j := range 9 {
				childID := traceID*100 + uint64(j+1)
				child := tracer.StartSpan(fmt.Sprintf("name_%d_%d", i, j), ChildOf(s.context), WithSpanID(childID))
				child.Finish()
				spans = append(spans, child)
			}
			s.Finish()
			spans = append(spans, s)
		}
		tracer.Stop()

		keptTraces := map[uint64]struct{}{}
		var singleSpans, keptSpans int
		for _, s := range spans {
			if _, ok := s.metrics[keySpanSamplingMechanism]; ok {
				singleSpans++
				keptTraces[s.traceID] = struct{}{}
				assert.Equal(t, 1.0, s.metrics[keySingleSpanSamplingRuleRate])
				assert.Equal(t, 50.0, s.metrics[keySingleSpanSamplingMPS])
			}
			if s.metrics[keySamplingPriority] == ext.PriorityUserKeep {
				keptSpans++
				keptTraces[s.traceID] = struct{}{}
			}
		}
		assert.Equal(t, 50, singleSpans)
		assert.InDelta(t, 800, keptSpans, 190)
		assert.Equal(t, uint32(100-len(keptTraces)), tracerstats.Count(tracerstats.DroppedP0Traces))
	})

	t.Run("single_spans_without_max_per_second:rate_1.0", func(t *testing.T) {
		t.Setenv("DD_SPAN_SAMPLING_RULES", `[{"service": "test_*","name":"name_*", "sample_rate": 1.0}]`)
		t.Setenv("DD_TRACE_SAMPLE_RATE", "0.8")
		tracer, _, _, stop, err := startTestTracer(t, WithService("test_service"))
		assert.Nil(t, err)
		defer stop()
		spans := make([]*Span, 0, 1000)
		// Use deterministic IDs so Knuth hash sampling is reproducible across runs.
		for i := range 100 {
			traceID := uint64(i + 1)
			s := tracer.StartSpan("name_1", WithSpanID(traceID))
			for j := range 9 {
				childID := traceID*100 + uint64(j+1)
				child := tracer.StartSpan("name_2", ChildOf(s.context), WithSpanID(childID))
				child.Finish()
				spans = append(spans, child)
			}
			spans = append(spans, s)
			s.Finish()
		}
		tracer.Stop()

		singleSpans, keptSpans := 0, 0
		for _, s := range spans {
			if _, ok := s.metrics[keySpanSamplingMechanism]; ok {
				singleSpans++
				continue
			}
			if s.metrics[keySamplingPriority] == ext.PriorityUserKeep {
				keptSpans++
			}
		}
		assert.Equal(t, 1000, keptSpans+singleSpans)
		assert.InDelta(t, 800, keptSpans, 150)
		assert.Equal(t, uint32(0), tracerstats.Count(tracerstats.DroppedP0Traces))
	})

	t.Run("single_spans_without_max_per_second:rate_0.5", func(t *testing.T) {
		t.Setenv("DD_SPAN_SAMPLING_RULES", `[{"service": "test_*","name":"name_2", "sample_rate": 0.5}]`)
		t.Setenv("DD_TRACE_SAMPLE_RATE", "0.8")
		tracer, _, _, stop, err := startTestTracer(t, WithService("test_service"))
		assert.Nil(t, err)
		defer stop()
		spans := make([]*Span, 0, 1000)
		// Use deterministic IDs so Knuth hash sampling is reproducible across runs.
		for i := range 100 {
			traceID := uint64(i + 1)
			s := tracer.StartSpan("name_1", WithSpanID(traceID))
			for j := range 9 {
				childID := traceID*100 + uint64(j+1)
				child := tracer.StartSpan("name_2", ChildOf(s.context), WithSpanID(childID))
				child.Finish()
				spans = append(spans, child)
			}
			spans = append(spans, s)
			s.Finish()
		}
		tracer.Stop()
		keptTraces := map[uint64]struct{}{}
		singleSpans, keptTotal, keptChildren := 0, 0, 0
		for _, s := range spans {
			if _, ok := s.metrics[keySpanSamplingMechanism]; ok {
				singleSpans++
				keptTraces[s.traceID] = struct{}{}
				continue
			}
			if s.metrics[keySamplingPriority] == ext.PriorityUserKeep {
				keptTotal++
				keptTraces[s.traceID] = struct{}{}
				if s.context.trace.root.spanID != s.spanID {
					keptChildren++
				}
			}
		}
		// Assert singleSpans/denom ≈ 0.5 ± 0.15, i.e. the ratio falls in [0.35, 0.65].
		// Rewritten as integer inequalities to avoid IEEE 754 precision issues: when the
		// ratio lands exactly on the boundary (e.g. 35/100 = 0.35), float64 division can
		// produce a value like 0.35000000000000003 that exceeds the tolerance by a ULP,
		// causing spurious failures. Multiplying through by 20 clears the denominator and
		// yields 7/20 = 0.35 and 13/20 = 0.65 as exact integer bounds.
		denom := 900 - keptChildren
		assert.GreaterOrEqual(t, 20*singleSpans, 7*denom) // singleSpans/denom >= 0.35
		assert.LessOrEqual(t, 20*singleSpans, 13*denom)   // singleSpans/denom <= 0.65
		assert.InDelta(t, 800, keptTotal, 150)
		assert.Equal(t, uint32(100-len(keptTraces)), tracerstats.Count(tracerstats.DroppedP0Traces))
	})
}

func TestTracerRuntimeMetrics(t *testing.T) {
	t.Run("on", func(t *testing.T) {
		tp := new(log.RecordLogger)
		tp.Ignore(commonLogIgnore...)
		tracer, err := newTracer(WithRuntimeMetrics(), WithLogger(tp), WithDebugMode(true), WithEnv("test"))
		defer tracer.Stop()
		assert.NoError(t, err)
		found := false
		for _, log := range tp.Logs() {
			if strings.Contains(log, "Runtime metrics") {
				found = true
				break
			}
		}
		assert.True(t, found)
	})

	t.Run("dd-env", func(t *testing.T) {
		t.Setenv("DD_RUNTIME_METRICS_ENABLED", "true")
		tp := new(log.RecordLogger)
		tp.Ignore(commonLogIgnore...)
		tracer, err := newTracer(WithLogger(tp), WithDebugMode(true), WithEnv("test"))
		defer tracer.Stop()
		assert.NoError(t, err)
		found := false
		for _, log := range tp.Logs() {
			if strings.Contains(log, "Runtime metrics") {
				found = true
				break
			}
		}
		assert.True(t, found)
	})

	t.Run("otel-env", func(t *testing.T) {
		t.Setenv("OTEL_METRICS_EXPORTER", "none")
		c, err := newTestConfig()
		assert.NoError(t, err)
		assert.False(t, c.internalConfig.RuntimeMetricsEnabled())
	})

	t.Run("override-chain", func(t *testing.T) {
		// dd env overrides otel env
		t.Setenv("OTEL_METRICS_EXPORTER", "none")
		t.Setenv("DD_RUNTIME_METRICS_ENABLED", "true")
		c, err := newTestConfig()
		assert.NoError(t, err)
		assert.True(t, c.internalConfig.RuntimeMetricsEnabled())
		// tracer option overrides dd env
		t.Setenv("DD_RUNTIME_METRICS_ENABLED", "false")
		c, err = newTestConfig(WithRuntimeMetrics())
		assert.NoError(t, err)
		assert.True(t, c.internalConfig.RuntimeMetricsEnabled())
	})
}

func TestTracerStartSpanOptions(t *testing.T) {
	tracer, err := newTracer()
	defer tracer.Stop()
	assert.NoError(t, err)
	now := time.Now()
	opts := []StartSpanOption{
		SpanType("test"),
		ServiceName("test.service"),
		ResourceName("test.resource"),
		StartTime(now),
		WithSpanID(420),
	}
	span := tracer.StartSpan("web.request", opts...)
	assert := assert.New(t)
	assert.Equal("test", span.spanType)
	assert.Equal("test.service", span.service)
	assert.Equal("test.resource", span.resource)
	assert.Equal(now.UnixNano(), span.start)
	assert.Equal(uint64(420), span.spanID)
	assert.Equal(uint64(420), span.traceID)
	assert.Equal(1.0, span.metrics[keyTopLevel])
}

func TestStartSpanUnixEpochAndRuntimeIDGlobalTag(t *testing.T) {
	tr, _, _, stop, err := startTestTracer(t)
	require.NoError(t, err)
	defer stop()

	t.Run("unix_epoch", func(t *testing.T) {
		s := tr.StartSpan("epoch", StartTime(time.Unix(0, 0)))
		assert.Equal(t, int64(0), s.start)
		s.Finish()
	})

	t.Run("runtime_id_global_tag", func(t *testing.T) {
		want, _ := tr.config.internalConfig.GlobalTags()[ext.RuntimeID].(string)
		require.NotEmpty(t, want)
		s := tr.StartSpan("override-rid", Tag(ext.RuntimeID, "custom-rid"))
		got, ok := s.meta.RuntimeID()
		assert.True(t, ok)
		assert.Equal(t, want, got)
		s.Finish()
	})
}

func TestTracerStartSpanOptions128(t *testing.T) {
	tracer, err := newTracer()
	assert.NoError(t, err)
	setGlobalTracer(tracer)
	defer tracer.Stop()
	defer setGlobalTracer(&NoopTracer{})
	t.Run("64-bit-trace-id", func(t *testing.T) {
		assert := assert.New(t)
		old := traceID128BitEnabled.Swap(false)
		defer func(v bool) { traceID128BitEnabled.Store(v) }(old)
		opts := []StartSpanOption{
			WithSpanID(987654),
		}
		s := tracer.StartSpan("web.request", opts...)
		assert.Equal(uint64(987654), s.spanID)
		assert.Equal(uint64(987654), s.traceID)
		id := id128FromSpan(assert, s.Context())
		v, _ := s.meta.Get(keyTraceID128)
		assert.Empty(v)
		idBytes, err := hex.DecodeString(id)
		assert.NoError(err)
		assert.Equal(uint64(0), binary.BigEndian.Uint64(idBytes[:8])) // high 64 bits should be 0
		tid := s.Context().TraceIDBytes()
		assert.Equal(tid[:], idBytes)
	})
	t.Run("128-bit-trace-id", func(t *testing.T) {
		assert := assert.New(t)
		// 128-bit trace ids are enabled by default.
		opts128 := []StartSpanOption{
			WithSpanID(987654),
			StartTime(time.Unix(123456, 0)),
		}
		s := tracer.StartSpan("web.request", opts128...)
		assert.Equal(uint64(987654), s.spanID)
		assert.Equal(uint64(987654), s.traceID)
		id := id128FromSpan(assert, s.Context())
		// hex_encoded(<32-bit unix seconds> <32 bits of zero> <64 random bits>)
		// 0001e240 (123456) + 00000000 (zeros) + 00000000000f1206 (987654)
		assert.Equal("0001e2400000000000000000000f1206", id)
		s.Finish()
		v, _ := s.meta.Get(keyTraceID128)
		assert.Equal(id[:16], v)
	})
}

func TestTracerStartChildSpan(t *testing.T) {
	t.Run("own-service", func(t *testing.T) {
		assert := assert.New(t)
		tracer, err := newTracer()
		defer tracer.Stop()
		assert.NoError(err)
		root := tracer.StartSpan("web.request", ServiceName("root-service"))
		child := tracer.StartSpan("db.query",
			ChildOf(root.Context()),
			ServiceName("child-service"),
			WithSpanID(69))

		assert.NotEqual(uint64(0), child.traceID)
		assert.NotEqual(uint64(0), child.spanID)
		assert.Equal(root.spanID, child.parentID)
		assert.Equal(root.traceID, child.parentID)
		assert.Equal(root.traceID, child.traceID)
		assert.Equal(uint64(69), child.spanID)
		assert.Equal("child-service", child.service)

		// the root and child are both marked as "top level"
		assert.Equal(1.0, root.metrics[keyTopLevel])
		assert.Equal(1.0, child.metrics[keyTopLevel])
	})

	t.Run("inherit-service", func(t *testing.T) {
		assert := assert.New(t)
		tracer, err := newTracer()
		defer tracer.Stop()
		assert.NoError(err)
		root := tracer.StartSpan("web.request", ServiceName("root-service"))
		child := tracer.StartSpan("db.query", ChildOf(root.Context()))

		assert.Equal("root-service", child.service)
		// the root is marked as "top level", but the child is not
		assert.Equal(1.0, root.metrics[keyTopLevel])
		assert.NotContains(child.metrics, keyTopLevel)
	})
}

func TestSpanTopLevelServiceResolution(t *testing.T) {
	t.Run("empty-service", func(t *testing.T) {
		// A child span started with an explicitly empty service name gets the
		// tracer's default service, the same service as its parent. It must
		// not be marked top-level and must keep _dd.measured.
		tracer, err := newTracer(WithService("connect.test"))
		require.NoError(t, err)
		defer tracer.Stop()

		parent := tracer.StartSpan("parent")
		child := tracer.StartSpan("child.empty_service",
			ChildOf(parent.Context()),
			Measured(),
			ServiceName(""),
		)
		child.Finish()
		parent.Finish()

		assert.Equal(t, "connect.test", child.service)
		assert.NotContains(t, child.metrics, keyTopLevel)
		assert.Equal(t, 1.0, child.metrics[keyMeasured])
	})

	t.Run("empty-service-other-parent-service", func(t *testing.T) {
		// When the parent runs a different service than the tracer default, a
		// child with an empty service name ends up in the default service. It
		// is the entry point of that service and must be top-level.
		tracer, err := newTracer(WithService("default-service"))
		require.NoError(t, err)
		defer tracer.Stop()

		parent := tracer.StartSpan("parent", ServiceName("parent-service"))
		child := tracer.StartSpan("child.empty_service",
			ChildOf(parent.Context()),
			Measured(),
			ServiceName(""),
		)
		child.Finish()
		parent.Finish()

		assert.Equal(t, "default-service", child.service)
		assert.Equal(t, 1.0, child.metrics[keyTopLevel])
		assert.NotContains(t, child.metrics, keyMeasured)
	})

	t.Run("service-mapping", func(t *testing.T) {
		// A child explicitly started with a service name that the tracer maps
		// to the parent's (already mapped) service ends up in the same service
		// as its parent. It must not be marked top-level.
		tracer, err := newTracer(
			WithService("connect.test"),
			WithServiceMapping("map.me", "mapped-service"),
		)
		require.NoError(t, err)
		defer tracer.Stop()

		parent := tracer.StartSpan("parent", ServiceName("map.me"))
		child := tracer.StartSpan("child.mapped_service",
			ChildOf(parent.Context()),
			Measured(),
			ServiceName("map.me"),
		)
		child.Finish()
		parent.Finish()

		assert.Equal(t, "mapped-service", parent.service)
		assert.Equal(t, "mapped-service", child.service)
		assert.NotContains(t, child.metrics, keyTopLevel)
		assert.Equal(t, 1.0, child.metrics[keyMeasured])
	})

	t.Run("reentrant-sampler", func(t *testing.T) {
		// A custom sampler may synchronously start a child span while the
		// parent is still being started. The child must read the parent's
		// resolved service, not the empty service from the parent's
		// not-yet-published snapshot.
		sampler := &childStartingSampler{}
		tracer, err := newTracer(WithService("connect.test"), WithSampler(sampler))
		require.NoError(t, err)
		defer tracer.Stop()
		sampler.tr = tracer

		parent := tracer.StartSpan("parent")
		parent.Finish()
		require.NotNil(t, sampler.child)

		assert.Equal(t, "connect.test", sampler.child.service)
		assert.NotContains(t, sampler.child.metrics, keyTopLevel)
		assert.Equal(t, 1.0, sampler.child.metrics[keyMeasured])
	})
}

// childStartingSampler starts a child span of every span it samples. It is
// used to test spans that are started while their parent is still being
// started.
type childStartingSampler struct {
	tr         *tracer
	child      *Span
	reentrancy bool
}

func (s *childStartingSampler) Sample(span *Span) bool {
	if s.reentrancy || s.tr == nil {
		return true
	}
	s.reentrancy = true
	s.child = s.tr.StartSpan("child.reentrant", ChildOf(span.Context()), Measured())
	s.child.Finish()
	s.reentrancy = false
	return true
}

func TestTracerBaggagePropagation(t *testing.T) {
	assert := assert.New(t)
	tracer, err := newTracer()
	defer tracer.Stop()
	assert.Nil(err)
	root := tracer.StartSpan("web.request")
	root.SetBaggageItem("key", "value")
	child := tracer.StartSpan("db.query", ChildOf(root.Context()))
	context := child.Context()

	assert.Equal("value", context.baggage["key"])
}

func TestStartSpanOrigin(t *testing.T) {
	t.Setenv(envPropagationStyleExtract, "datadog")
	t.Setenv(envPropagationStyleInject, "datadog")
	assert := assert.New(t)

	tracer, err := newTracer()
	defer tracer.Stop()
	assert.Nil(err)

	carrier := TextMapCarrier(map[string]string{
		DefaultTraceIDHeader:  "1",
		DefaultParentIDHeader: "1",
		originHeader:          "synthetics",
	})
	ctx, err := tracer.Extract(carrier)
	assert.Nil(err)

	// first child contains tag
	child := tracer.StartSpan("child", ChildOf(ctx))
	v, _ := child.meta.Get(keyOrigin)
	assert.Equal("synthetics", v)

	// secondary child doesn't
	child2 := tracer.StartSpan("child2", ChildOf(child.Context()))
	v, _ = child2.meta.Get(keyOrigin)
	assert.Empty(v)

	// but injecting its context marks origin
	carrier2 := TextMapCarrier(map[string]string{})
	err = tracer.Inject(child2.Context(), carrier2)
	assert.Nil(err)
	assert.Equal("synthetics", carrier2[originHeader])
}

func TestPropagationDefaults(t *testing.T) {
	t.Setenv(envPropagationStyleExtract, "datadog")
	t.Setenv(envPropagationStyleInject, "datadog")
	assert := assert.New(t)

	tracer, err := newTracer()
	defer tracer.Stop()
	assert.Nil(err)
	root := tracer.StartSpan("web.request")
	root.SetBaggageItem("x", "y")
	root.SetTag(ext.ManualDrop, true)
	ctx := root.Context()
	headers := http.Header{}

	// inject the spanContext
	carrier := HTTPHeadersCarrier(headers)
	err = tracer.Inject(ctx, carrier)
	assert.Nil(err)

	tid := strconv.FormatUint(root.traceID, 10)
	pid := strconv.FormatUint(root.spanID, 10)

	assert.Equal(headers.Get(DefaultTraceIDHeader), tid)
	assert.Equal(headers.Get(DefaultParentIDHeader), pid)
	assert.Equal(headers.Get(DefaultBaggageHeaderPrefix+"x"), "y")
	assert.Equal(headers.Get(DefaultPriorityHeader), "-1")

	// retrieve the spanContext
	propagated, err := tracer.Extract(carrier)
	assert.Nil(err)
	pctx := propagated

	// compare if there is a Context match
	assert.Equal(ctx.traceID.HexEncoded(), pctx.traceID.HexEncoded())
	assert.Equal(ctx.spanID, pctx.spanID)
	assert.Equal(ctx.baggage, pctx.baggage)
	assert.Equal(*ctx.trace.priority.Load(), -1.)

	// ensure a child can be created
	child := tracer.StartSpan("db.query", ChildOf(propagated))

	assert.NotEqual(uint64(0), child.traceID)
	assert.NotEqual(uint64(0), child.spanID)
	assert.Equal(root.spanID, child.parentID)
	assert.Equal(root.traceID, child.parentID)
	assert.Equal(*child.context.trace.priority.Load(), -1.)
}

func TestPropagationDefaultIncludesBaggage(t *testing.T) {
	assert := assert.New(t)

	tracer, err := newTracer()
	assert.NoError(err)
	defer tracer.Stop()
	root := tracer.StartSpan("web.request")
	root.SetBaggageItem("foo", "bar")
	root.SetTag(ext.ManualDrop, true)
	ctx := root.Context()
	headers := http.Header{}

	// inject the spanContext
	carrier := HTTPHeadersCarrier(headers)
	err = tracer.Inject(ctx, carrier)
	assert.Nil(err)

	tid := strconv.FormatUint(root.traceID, 10)
	pid := strconv.FormatUint(root.spanID, 10)

	assert.Equal(headers.Get(DefaultTraceIDHeader), tid)
	assert.Equal(headers.Get(DefaultParentIDHeader), pid)
	assert.Equal(headers.Get(DefaultPriorityHeader), "-1")
	assert.Equal(headers.Get(DefaultBaggageHeader), "foo=bar")

	// retrieve the spanContext
	propagated, err := tracer.Extract(carrier)
	assert.Nil(err)

	// compare if there is a Context match
	assert.Equal(ctx.traceID.HexEncoded(), propagated.traceID.HexEncoded())
	assert.Equal(ctx.spanID, propagated.spanID)
	assert.Equal(*ctx.trace.priority.Load(), -1.)
	assert.Equal(ctx.baggage, propagated.baggage)

	// ensure a child can be created
	child := tracer.StartSpan("db.query", ChildOf(propagated))

	assert.NotEqual(uint64(0), child.traceID)
	assert.NotEqual(uint64(0), child.spanID)
	assert.Equal(root.spanID, child.parentID)
	assert.Equal(root.traceID, child.parentID)
	assert.Equal(*child.context.trace.priority.Load(), -1.)
}

func TestPropagationStyleOnlyBaggage(t *testing.T) {
	t.Setenv(envPropagationStyle, "baggage")
	assert := assert.New(t)

	tracer, err := newTracer()
	assert.NoError(err)
	defer tracer.Stop()
	root := tracer.StartSpan("web.request")
	root.SetBaggageItem("foo", "bar")
	ctx := root.Context()
	headers := http.Header{}

	// inject the spanContext
	carrier := HTTPHeadersCarrier(headers)
	err = tracer.Inject(ctx, carrier)
	assert.Nil(err)

	assert.Equal(headers.Get(DefaultBaggageHeader), "foo=bar")

	// retrieve the spanContext
	propagated, err := tracer.Extract(carrier)
	assert.Nil(err)

	// compare if there is a Context match
	assert.Equal(ctx.baggage, propagated.baggage)
}

func TestTracerSamplingPriorityPropagation(t *testing.T) {
	assert := assert.New(t)
	tracer, err := newTracer()
	defer tracer.Stop()
	assert.Nil(err)
	root := tracer.StartSpan("web.request", Tag(ext.ManualKeep, true))
	child := tracer.StartSpan("db.query", ChildOf(root.Context()))
	assert.EqualValues(2, root.metrics[keySamplingPriority])
	assert.Equal("-4", root.context.trace.propagatingTag(keyDecisionMaker))
	assert.EqualValues(2, child.metrics[keySamplingPriority])
	assert.EqualValues(2., *root.context.trace.priority.Load())
	assert.EqualValues(2., *child.context.trace.priority.Load())
}

func TestTracerSamplingPriorityEmptySpanCtx(t *testing.T) {
	assert := assert.New(t)
	tracer, _, _, stop, err := startTestTracer(t)
	assert.Nil(err)
	defer stop()
	root := newBasicSpan("web.request")
	spanCtx := &SpanContext{
		traceID: root.context.traceID,
		spanID:  root.context.SpanID(),
		trace:   &trace{},
	}
	child := tracer.StartSpan("db.query", ChildOf(spanCtx))
	assert.EqualValues(1, child.metrics[keySamplingPriority])
	assert.Equal("-1", child.context.trace.propagatingTag(keyDecisionMaker))
}

func TestTracerDDUpstreamServicesManualKeep(t *testing.T) {
	assert := assert.New(t)
	tracer, err := newTracer()
	defer tracer.Stop()
	assert.Nil(err)
	root := newBasicSpan("web.request")
	spanCtx := &SpanContext{
		traceID: root.context.traceID,
		spanID:  root.context.SpanID(),
		trace:   &trace{},
	}
	child := tracer.StartSpan("db.query", ChildOf(spanCtx))
	grandChild := tracer.StartSpan("db.query", ChildOf(child.Context()))
	grandChild.SetTag(ext.ManualDrop, true)
	grandChild.SetTag(ext.ManualKeep, true)
	assert.Equal("-4", grandChild.context.trace.propagatingTag(keyDecisionMaker))
}

func TestTracerBaggageImmutability(t *testing.T) {
	assert := assert.New(t)
	tracer, err := newTracer()
	defer tracer.Stop()
	assert.Nil(err)
	root := tracer.StartSpan("web.request")
	root.SetBaggageItem("key", "value")
	child := tracer.StartSpan("db.query", ChildOf(root.Context()))
	child.SetBaggageItem("key", "changed!")
	parentContext := root.Context()
	childContext := child.Context()
	assert.Equal("value", parentContext.baggage["key"])
	assert.Equal("changed!", childContext.baggage["key"])
}

func TestTracerInjectConcurrency(t *testing.T) {
	tracer, _, _, stop, err := startTestTracer(t)
	assert.NoError(t, err)
	defer stop()
	span, _ := StartSpanFromContext(context.Background(), "main")
	defer span.Finish()

	var wg sync.WaitGroup
	for i := range 500 {
		wg.Add(1)
		i := i
		go func(val int) {
			defer wg.Done()
			span.SetBaggageItem("val", strconv.Itoa(val))

			traceContext := map[string]string{}
			_ = tracer.Inject(span.Context(), TextMapCarrier(traceContext))
		}(i)
	}

	wg.Wait()
}

func TestTracerSpanTags(t *testing.T) {
	tracer, err := newTracer()
	defer tracer.Stop()
	assert.NoError(t, err)
	tag := Tag("key", "value")
	span := tracer.StartSpan("web.request", tag)
	assert := assert.New(t)
	v, _ := span.meta.Get("key")
	assert.Equal("value", v)
}

func TestTracerSpanGlobalTags(t *testing.T) {
	assert := assert.New(t)
	tracer, err := newTracer(WithGlobalTag("key", "value"))
	defer tracer.Stop()
	assert.Nil(err)
	s := tracer.StartSpan("web.request")
	v, _ := s.meta.Get("key")
	assert.Equal("value", v)
	child := tracer.StartSpan("db.query", ChildOf(s.Context()))
	v, _ = child.meta.Get("key")
	assert.Equal("value", v)
}

func TestTracerSpanServiceMappings(t *testing.T) {

	t.Run("WithServiceMapping", func(t *testing.T) {
		tracer, err := newTracer(WithService("initial_service"), WithServiceMapping("initial_service", "new_service"))
		defer tracer.Stop()
		assert.Nil(t, err)
		s := tracer.StartSpan("web.request")
		assert.Equal(t, "new_service", s.service)

	})

	t.Run("child", func(t *testing.T) {
		tracer, err := newTracer(WithServiceMapping("initial_service", "new_service"))
		defer tracer.Stop()
		assert.Nil(t, err)
		s := tracer.StartSpan("web.request", ServiceName("initial_service"))
		child := tracer.StartSpan("db.query", ChildOf(s.Context()))
		assert.Equal(t, "new_service", child.service)

	})

	t.Run("StartSpanOption", func(t *testing.T) {
		tracer, err := newTracer(WithServiceMapping("initial_service", "new_service"))
		defer tracer.Stop()
		assert.Nil(t, err)
		s := tracer.StartSpan("web.request", ServiceName("initial_service"))
		assert.Equal(t, "new_service", s.service)

	})

	t.Run("tag", func(t *testing.T) {
		tracer, err := newTracer(WithServiceMapping("initial_service", "new_service"))
		defer tracer.Stop()
		assert.Nil(t, err)
		s := tracer.StartSpan("web.request", Tag("service.name", "initial_service"))
		assert.Equal(t, "new_service", s.service)
	})

	t.Run("globalTags", func(t *testing.T) {
		tracer, err := newTracer(WithGlobalTag("service.name", "initial_service"), WithServiceMapping("initial_service", "new_service"))
		defer tracer.Stop()
		assert.Nil(t, err)
		s := tracer.StartSpan("web.request")
		assert.Equal(t, "new_service", s.service)
	})
}

func TestTracerNoDebugStack(t *testing.T) {

	t.Run("Finish", func(t *testing.T) {
		tracer, err := newTracer(WithDebugStack(false))
		defer tracer.Stop()
		assert.Nil(t, err)
		s := tracer.StartSpan("web.request")
		err = errors.New("test error")
		s.Finish(WithError(err))
		v, _ := s.meta.Get(ext.ErrorStack)
		assert.Empty(t, v)
	})

	t.Run("SetTag", func(t *testing.T) {
		tracer, err := newTracer(WithDebugStack(false))
		defer tracer.Stop()
		assert.Nil(t, err)
		s := tracer.StartSpan("web.request")
		err = errors.New("error value with no trace")
		s.SetTag(ext.Error, err)
		v, _ := s.meta.Get(ext.ErrorStack)
		assert.Empty(t, v)
	})
}

// newDefaultTransport return a default transport for this tracing client
func newDefaultTransport() ddTransport {
	return newHTTPTransport(defaultURL, internal.DefaultHTTPClient(defaultHTTPTimeout, true), datadogHeaders())
}

func TestNewSpan(t *testing.T) {
	assert := assert.New(t)

	// the tracer must create root spans
	tracer, err := newTracer(withTransport(newDefaultTransport()))
	defer tracer.Stop()
	assert.Nil(err)
	span := tracer.newRootSpan("pylons.request", "pylons", "/")
	assert.Equal(uint64(0), span.parentID)
	assert.Equal("pylons", span.service)
	assert.Equal("pylons.request", span.name)
	assert.Equal("/", span.resource)
}

func TestNewSpanChild(t *testing.T) {
	testNewSpanChild(t, false)
	testNewSpanChild(t, true)
}

func testNewSpanChild(t *testing.T, is128 bool) {
	t.Run(fmt.Sprintf("TestNewChildSpan(is128=%t)", is128), func(t *testing.T) {
		assert := assert.New(t)

		// the tracer must create child spans
		tracer, err := newTracer(withTransport(newDefaultTransport()))
		setGlobalTracer(tracer)
		defer tracer.Stop()
		if !is128 {
			old := traceID128BitEnabled.Swap(false)
			defer func(v bool) { traceID128BitEnabled.Store(v) }(old)
		}
		assert.Nil(err)
		parent := tracer.newRootSpan("pylons.request", "pylons", "/")
		child := tracer.newChildSpan("redis.command", parent)
		// ids and services are inherited
		assert.Equal(parent.spanID, child.parentID)
		assert.Equal(parent.traceID, child.traceID)
		id := id128FromSpan(assert, child.Context())
		assert.Equal(id128FromSpan(assert, parent.Context()), id)
		assert.Equal(parent.service, child.service)
		// the resource is not inherited and defaults to the name
		assert.Equal("redis.command", child.resource)

		// Meta[keyTraceID128] gets set upon Finish
		parent.Finish()
		child.Finish()
		if is128 {
			v, _ := parent.meta.Get(keyTraceID128)
			assert.Equal(id[:16], v)
			v, _ = child.meta.Get(keyTraceID128)
			assert.Empty(v)
		} else {
			v, _ := child.meta.Get(keyTraceID128)
			assert.Empty(v)
			v, _ = parent.meta.Get(keyTraceID128)
			assert.Empty(v)
		}
	})
}

func TestNewRootSpanHasPid(t *testing.T) {
	assert := assert.New(t)

	tracer, err := newTracer(withTransport(newDefaultTransport()))
	defer tracer.Stop()
	assert.Nil(err)
	root := tracer.newRootSpan("pylons.request", "pylons", "/")

	assert.Equal(float64(os.Getpid()), root.metrics[ext.Pid])
}

func TestNewChildHasNoPid(t *testing.T) {
	assert := assert.New(t)

	tracer, err := newTracer(withTransport(newDefaultTransport()))
	defer tracer.Stop()
	assert.Nil(err)
	root := tracer.newRootSpan("pylons.request", "pylons", "/")
	child := tracer.newChildSpan("redis.command", root)

	v, _ := child.meta.Get(ext.Pid)
	assert.Empty(v)
}

func TestTracerSampler(t *testing.T) {
	assert := assert.New(t)

	sampler := NewRateSampler(0.9999) // high probability of sampling
	tracer, err := newTracer(
		withTransport(newDefaultTransport()),
	)
	tracer.config.sampler = sampler
	defer tracer.Stop()
	assert.NoError(err)

	span := tracer.newRootSpan("pylons.request", "pylons", "/")

	if !sampler.Sample(span) {
		t.Skip("wasn't sampled") // no flaky tests
	}
	// only run test if span was sampled to avoid flaky tests
	_, ok := span.metrics[sampleRateMetricKey]
	assert.True(ok)
}

func TestTracerPrioritySampler(t *testing.T) {
	assert := assert.New(t)
	tr, agent, err := bootstrapInspectableTracer(t)
	require.NoError(t, err)

	agent.Info().RateByService("", "", 0.1)
	agent.Info().RateByService("my-service", "", 0.2)
	agent.Info().RateByService("my-service", "default", 0.2)
	agent.Info().RateByService("my-service", "other", 0.3)

	// default rates (1.0)
	s := newEnvSpan(tr, "pylons", "")
	assert.Equal(1., s.metrics[keySamplingPriorityRate])
	assert.Equal(1., s.metrics[keySamplingPriority])
	assert.Equal("-1", s.context.trace.propagatingTag(keyDecisionMaker))
	p, ok := s.context.SamplingPriority()
	assert.True(ok)
	assert.EqualValues(p, s.metrics[keySamplingPriority])
	s.Finish()
	tr.Flush()

	for i, tt := range []struct {
		service, env string
		rate         float64
	}{
		{
			service: "pylons",
			rate:    0.1,
		},
		{
			service: "my-service",
			rate:    0.2,
		},
		{
			service: "my-service",
			env:     "default",
			rate:    0.2,
		},
		{
			service: "my-service",
			env:     "other",
			rate:    0.3,
		},
	} {
		s := newEnvSpan(tr, tt.service, tt.env)
		assert.Equal(tt.rate, s.metrics[keySamplingPriorityRate], strconv.Itoa(i))
		prio, ok := s.metrics[keySamplingPriority]
		if prio > 0 {
			assert.Equal("-1", s.context.trace.propagatingTag(keyDecisionMaker))
		} else {
			assert.Equal("", s.context.trace.propagatingTag(keyDecisionMaker))
		}
		assert.True(ok)
		assert.Contains([]float64{0, 1}, prio)
		p, ok := s.context.SamplingPriority()
		assert.True(ok)
		assert.EqualValues(p, prio)

		// injectable
		h := make(http.Header)
		tr.Inject(s.Context(), HTTPHeadersCarrier(h))
		assert.Equal(strconv.Itoa(int(prio)), h.Get(DefaultPriorityHeader))
	}
}

func TestTracerEdgeSampler(t *testing.T) {
	assert := assert.New(t)
	agent, err := startAgentTest(t)
	assert.Nil(err)

	// a sample rate of 0 should sample nothing
	tracer0, err := startInspectableTracer(t,
		agent,
		WithSamplerRate(0),
	)
	assert.Nil(err)
	// a sample rate of 1 should sample everything
	tracer1, err := startInspectableTracer(t,
		agent,
		WithSamplerRate(1),
	)
	assert.Nil(err)

	// Set tracer1 as global. span.Finish() submits chunks through the global
	// tracer, so all spans from both tracers end up on tracer1's worker.
	setGlobalTracer(tracer1)

	count := internalconfig.DefaultPayloadQueueSize / 3

	for range count {
		span0 := tracer0.StartSpan("pylons.request", SpanType("test"), ServiceName("pylons"), ResourceName("/"))
		span0.Finish()
		span1 := tracer1.StartSpan("pylons.request", SpanType("test"), ServiceName("pylons"), ResourceName("/"))
		span1.Finish()
	}

	tracer0.Flush()
	tracer1.Flush()

	assert.Equal(333, agent.CountSpans())
}

func TestOTLPExportMode(t *testing.T) {
	t.Run("default mode uses agentTraceWriter and prioritySampler", func(t *testing.T) {
		assert := assert.New(t)
		tracer, err := newUnstartedTracer()
		assert.NoError(err)
		defer tracer.Stop()
		_, isAgentWriter := tracer.traceWriter.(*agentTraceWriter)
		assert.True(isAgentWriter, "expected agentTraceWriter in default mode")
		_, isPriority := tracer.defaultSampler.(*prioritySampler)
		assert.True(isPriority, "expected prioritySampler in default mode")
	})

	t.Run("uses otlpTraceWriter and otelParentBasedAlwaysOnSampler", func(t *testing.T) {
		assert := assert.New(t)
		tracer, err := newUnstartedTracer(func(c *config) { c.internalConfig.SetOTLPExportMode(true, internalconfig.OriginCode) })
		assert.NoError(err)
		defer tracer.Stop()
		_, isOTLPWriter := tracer.traceWriter.(*otlpTraceWriter)
		assert.True(isOTLPWriter, "expected otlpTraceWriter in OTLP export mode")
		_, isAlwaysOn := tracer.defaultSampler.(*otelParentBasedAlwaysOnSampler)
		assert.True(isAlwaysOn, "expected otelParentBasedAlwaysOnSampler in OTLP export mode")
		assert.IsType(&noopConcentrator{}, tracer.stats, "expected noopConcentrator in OTLP export mode")
	})

	t.Run("OTEL_TRACES_EXPORTER=otlp env var enables OTLP mode", func(t *testing.T) {
		assert := assert.New(t)
		t.Setenv("OTEL_TRACES_EXPORTER", "otlp")
		tracer, err := newUnstartedTracer()
		assert.NoError(err)
		defer tracer.Stop()
		_, isOTLPWriter := tracer.traceWriter.(*otlpTraceWriter)
		assert.True(isOTLPWriter, "expected otlpTraceWriter when OTEL_TRACES_EXPORTER=otlp")
		_, isAlwaysOn := tracer.defaultSampler.(*otelParentBasedAlwaysOnSampler)
		assert.True(isAlwaysOn, "expected otelParentBasedAlwaysOnSampler when OTEL_TRACES_EXPORTER=otlp")
	})
}

func TestMetaStructAvailable(t *testing.T) {
	for _, tc := range []struct {
		name            string
		agentMetaStruct bool
		otlpExportMode  bool
		want            bool
	}{
		{name: "agent supports meta_struct", agentMetaStruct: true, want: true},
		{name: "agent supports meta_struct but OTLP export", agentMetaStruct: true, otlpExportMode: true},
		{name: "agent without meta_struct"},
		{name: "agent without meta_struct and OTLP export", otlpExportMode: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := &tracer{config: &config{}, otlpExportMode: tc.otlpExportMode}
			tr.config.agent.store(agentFeatures{metaStructAvailable: tc.agentMetaStruct})
			assert.Equal(t, tc.want, tr.metaStructAvailable())
		})
	}
}

// TestMetaStructAvailableAtStartup builds real unstarted tracers. It checks
// that the startup path sets otlpExportMode and the agent features as the
// meta_struct decision expects.
func TestMetaStructAvailableAtStartup(t *testing.T) {
	t.Run("OTLP export, agent unreachable", func(t *testing.T) {
		t.Setenv("OTEL_TRACES_EXPORTER", "otlp")
		tr, err := newUnstartedTracer(WithAgentAddr("127.0.0.1:1"))
		require.NoError(t, err)
		defer tr.Stop()
		assert.True(t, tr.otlpExportMode)
		assert.False(t, tr.metaStructAvailable())
	})

	// CI Visibility is selected before OTLP, so the OTLP writer stays off.
	// The agent value then decides.
	for _, agentMetaStruct := range []bool{true, false} {
		t.Run(fmt.Sprintf("CI Visibility with OTLP configured, agent meta_struct %t", agentMetaStruct), func(t *testing.T) {
			t.Setenv("OTEL_TRACES_EXPORTER", "otlp")
			tr, err := newUnstartedTracer(withNoopInfoHTTPClient(), func(c *config) {
				c.internalConfig.SetCIVisibilityEnabled(true, internalconfig.OriginCode)
			})
			require.NoError(t, err)
			defer tr.Stop()
			tr.config.agent.store(agentFeatures{metaStructAvailable: agentMetaStruct})
			assert.False(t, tr.otlpExportMode)
			assert.Equal(t, agentMetaStruct, tr.metaStructAvailable())
		})
	}
}

func TestOTLPSpanMetricsUseOTLPSenderWithAgentTraceWriter(t *testing.T) {
	tr, err := newUnstartedTracer(func(c *config) {
		c.internalConfig.SetOTLPSpanMetricsEnabled(true, internalconfig.OriginCode)
	})
	require.NoError(t, err)
	defer tr.Stop()

	assert.IsType(t, &agentTraceWriter{}, tr.traceWriter)
	conc, ok := tr.stats.(*concentrator)
	require.True(t, ok)
	assert.IsType(t, &otlpStatsSender{}, conc.sender)
}

func TestOTLPStatsSelectionUsesEffectiveTraceWriterWithOTelSemantics(t *testing.T) {
	tests := []struct {
		name          string
		spanMetrics   bool
		configure     func(*config)
		wantTraceType traceWriter
	}{
		{
			name:          "log writer without span metrics",
			configure:     func(c *config) { c.internalConfig.SetLogToStdout(true, internalconfig.OriginCode) },
			wantTraceType: &logTraceWriter{},
		},
		{
			name:          "log writer with span metrics",
			spanMetrics:   true,
			configure:     func(c *config) { c.internalConfig.SetLogToStdout(true, internalconfig.OriginCode) },
			wantTraceType: &logTraceWriter{},
		},
		{
			name:          "CI Visibility writer without span metrics",
			configure:     func(c *config) { c.internalConfig.SetCIVisibilityEnabled(true, internalconfig.OriginCode) },
			wantTraceType: &ciVisibilityTraceWriter{},
		},
		{
			name:          "CI Visibility writer with span metrics",
			spanMetrics:   true,
			configure:     func(c *config) { c.internalConfig.SetCIVisibilityEnabled(true, internalconfig.OriginCode) },
			wantTraceType: &ciVisibilityTraceWriter{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr, err := newUnstartedTracer(func(c *config) {
				c.internalConfig.SetOTelSemanticsEnabled(true, internalconfig.OriginCode)
				c.internalConfig.SetOTLPSpanMetricsEnabled(tt.spanMetrics, internalconfig.OriginCode)
				tt.configure(c)
			})
			require.NoError(t, err)
			defer tr.Stop()

			assert.IsType(t, tt.wantTraceType, tr.traceWriter)
			conc, ok := tr.stats.(*concentrator)
			require.True(t, ok, "non-OTLP writers must use the native stats concentrator")
			assert.IsType(t, &ddStatsSender{}, conc.sender)
		})
	}
}

func TestOTLPStatsSelectionPreservesLegacyConfigurationBehavior(t *testing.T) {
	tests := []struct {
		name          string
		spanMetrics   bool
		configure     func(*config)
		wantTraceType traceWriter
	}{
		{
			name:          "log writer without span metrics",
			configure:     func(c *config) { c.internalConfig.SetLogToStdout(true, internalconfig.OriginCode) },
			wantTraceType: &logTraceWriter{},
		},
		{
			name:          "log writer with span metrics",
			spanMetrics:   true,
			configure:     func(c *config) { c.internalConfig.SetLogToStdout(true, internalconfig.OriginCode) },
			wantTraceType: &logTraceWriter{},
		},
		{
			name:          "CI Visibility writer without span metrics",
			configure:     func(c *config) { c.internalConfig.SetCIVisibilityEnabled(true, internalconfig.OriginCode) },
			wantTraceType: &ciVisibilityTraceWriter{},
		},
		{
			name:          "CI Visibility writer with span metrics",
			spanMetrics:   true,
			configure:     func(c *config) { c.internalConfig.SetCIVisibilityEnabled(true, internalconfig.OriginCode) },
			wantTraceType: &ciVisibilityTraceWriter{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr, err := newUnstartedTracer(func(c *config) {
				c.internalConfig.SetOTLPExportMode(true, internalconfig.OriginCode)
				c.internalConfig.SetOTLPSpanMetricsEnabled(tt.spanMetrics, internalconfig.OriginCode)
				tt.configure(c)
			})
			require.NoError(t, err)
			defer tr.Stop()

			assert.IsType(t, tt.wantTraceType, tr.traceWriter)
			if tt.spanMetrics {
				conc, ok := tr.stats.(*concentrator)
				require.True(t, ok)
				assert.IsType(t, &otlpStatsSender{}, conc.sender)
			} else {
				assert.IsType(t, &noopConcentrator{}, tr.stats)
			}
		})
	}
}

func TestOTLPExportModeStatsSkipped(t *testing.T) {
	srv := newTestOTLPServer()
	defer srv.Close()

	tick := make(chan time.Time)
	trc, err := newTracer(
		func(c *config) {
			c.internalConfig.SetOTLPExportMode(true, internalconfig.OriginCode)
			c.ddTransport = newDummyTransport()
			c.tickChan = tick
		},
	)
	require.NoError(t, err)

	w := trc.traceWriter.(*otlpTraceWriter)
	w.transport = newOTLPTransport(srv.Client(), srv.URL, map[string]string{"Content-Type": "application/x-protobuf"})

	// Enable canDropP0s so submit() reaches the noopConcentrator
	// rather than short-circuiting.
	af := trc.config.agent.load()
	af.Stats = true
	af.DropP0s = true
	trc.config.agent.store(af)
	trc.config.internalConfig.SetFeatureFlags([]string{"discovery"}, internalconfig.OriginCode)

	setGlobalTracer(trc)

	assert.IsType(t, &noopConcentrator{}, trc.stats, "concentrator must be noop in OTLP mode")
	assert.True(t, trc.config.canDropP0s(), "canDropP0s must be true for this test to exercise submit()")

	const spanCount = 5
	for range spanCount {
		span := trc.newRootSpan("test.op", "test-service", "/test")
		span.Finish()
	}

	// Stop drains t.out, flushes the writer, and waits for in-flight sends.
	trc.Stop()

	payloads := srv.getPayloads()
	require.NotEmpty(t, payloads, "expected at least one OTLP payload")

	totalSpans := 0
	for _, p := range payloads {
		var td otlptrace.TracesData
		require.NoError(t, proto.Unmarshal(p, &td))
		for _, rs := range td.ResourceSpans {
			for _, ss := range rs.ScopeSpans {
				totalSpans += len(ss.Spans)
			}
		}
	}
	assert.Equal(t, spanCount, totalSpans, "all spans should be retained in OTLP mode, not dropped by nil concentrator")
}

// TestOTLPExportModeProcessTags verifies that _dd.tags.process appears on the
// first span of an OTLP-exported trace when process tag propagation is enabled,
// and is absent on all spans when it is disabled. This is an end-to-end test
// that exercises the full span lifecycle (Start → Finish → flush → OTLP encode).
func TestOTLPExportModeProcessTags(t *testing.T) {
	findAttr := func(attrs []*otlpcommon.KeyValue, key string) bool {
		for _, kv := range attrs {
			if kv.Key == key {
				return true
			}
		}
		return false
	}

	newOTLPTracer := func(t *testing.T, srv *testOTLPServer) *tracer {
		t.Helper()
		trc, err := newTracer(func(c *config) {
			c.internalConfig.SetOTLPExportMode(true, internalconfig.OriginCode)
			c.ddTransport = newDummyTransport()
		})
		require.NoError(t, err)
		w := trc.traceWriter.(*otlpTraceWriter)
		w.transport = newOTLPTransport(srv.Client(), srv.URL, map[string]string{"Content-Type": "application/x-protobuf"})
		setGlobalTracer(trc)
		t.Cleanup(func() { setGlobalTracer(&NoopTracer{}) })
		return trc
	}

	decodeSpans := func(t *testing.T, payloads [][]byte) []*otlptrace.Span {
		t.Helper()
		var spans []*otlptrace.Span
		for _, p := range payloads {
			var td otlptrace.TracesData
			require.NoError(t, proto.Unmarshal(p, &td))
			for _, rs := range td.ResourceSpans {
				for _, ss := range rs.ScopeSpans {
					spans = append(spans, ss.Spans...)
				}
			}
		}
		return spans
	}

	t.Run("enabled", func(t *testing.T) {
		t.Cleanup(processtags.Reload)
		t.Setenv("DD_EXPERIMENTAL_PROPAGATE_PROCESS_TAGS_ENABLED", "true")
		processtags.Reload()

		srv := newTestOTLPServer()
		defer srv.Close()
		trc := newOTLPTracer(t, srv)

		// Root span + child in the same trace; only the root (t.spans[0]) gets
		// the process-tag stamp from otlpTraceWriter.add.
		root := trc.newRootSpan("root.op", "test-svc", "/")
		child := trc.newChildSpan("child.op", root)
		child.Finish()
		root.Finish()
		trc.Stop()

		spans := decodeSpans(t, srv.getPayloads())
		require.Len(t, spans, 2)

		// The root has no parent span ID; the child does.
		var rootSpan, childSpan *otlptrace.Span
		for _, s := range spans {
			if len(s.ParentSpanId) == 0 {
				rootSpan = s
			} else {
				childSpan = s
			}
		}
		require.NotNil(t, rootSpan, "root span not found in OTLP output")
		require.NotNil(t, childSpan, "child span not found in OTLP output")

		assert.True(t, findAttr(rootSpan.Attributes, keyProcessTags),
			"root span must carry %s when process tags are enabled", keyProcessTags)
		assert.False(t, findAttr(childSpan.Attributes, keyProcessTags),
			"child span must not carry %s", keyProcessTags)
	})

	t.Run("disabled", func(t *testing.T) {
		t.Cleanup(processtags.Reload)
		t.Setenv("DD_EXPERIMENTAL_PROPAGATE_PROCESS_TAGS_ENABLED", "false")
		processtags.Reload()

		srv := newTestOTLPServer()
		defer srv.Close()
		trc := newOTLPTracer(t, srv)

		trc.newRootSpan("root.op", "test-svc", "/").Finish()
		trc.Stop()

		for _, s := range decodeSpans(t, srv.getPayloads()) {
			assert.False(t, findAttr(s.Attributes, keyProcessTags),
				"span must not carry %s when process tags are disabled", keyProcessTags)
		}
	})
}

func TestOTLPExportModeSpanEvents(t *testing.T) {
	// OTLP mode must mark spans supportsEvents so serializeSpanEvents doesn't
	// string-tag events into a "events" meta tag (which convertEvents can't read).
	assert := assert.New(t)
	tr, err := newUnstartedTracer(func(c *config) { c.internalConfig.SetOTLPExportMode(true, internalconfig.OriginCode) })
	assert.NoError(err)
	defer tr.Stop()

	s := tr.StartSpan("op")
	assert.True(s.supportsEvents, "spans must support native events in OTLP export mode")
	s.AddEvent("exception", WithSpanEventAttributes(map[string]any{
		"exception.type":    "*errors.errorString",
		"exception.message": "boom",
	}))
	s.Finish()

	// Events are preserved on the span (not string-tagged away).
	assert.NotEmpty(s.spanEvents, "span events should be preserved for native OTLP export")
	_, hasEventsTag := s.meta.Get("events")
	assert.False(hasEventsTag, "span events must not be string-tagged in OTLP export mode")

	// convertSpan emits a native OTLP event carrying its attributes.
	otlp := convertSpan(s, "svc", false, nil)
	assert.Len(otlp.Events, 1)
	assert.Equal("exception", otlp.Events[0].Name)
	assert.NotEmpty(otlp.Events[0].Attributes)
}

// TestOTLPExportModeSpanEventsWriterGating verifies supportsEvents follows the actual
// selected writer, not OTEL_TRACES_EXPORTER. LogToStdout is selected before the OTLP
// writer, and the log writer doesn't serialize spanEvents, so events must stay
// string-tagged (supportsEvents=false) there to avoid being silently dropped.
func TestOTLPExportModeSpanEventsWriterGating(t *testing.T) {
	for _, tc := range []struct {
		name       string
		configure  func(*config)
		wantNative bool
	}{
		{
			name:       "otlp writer enables native events",
			configure:  func(c *config) { c.internalConfig.SetOTLPExportMode(true, internalconfig.OriginCode) },
			wantNative: true,
		},
		{
			name: "log-to-stdout keeps events string-tagged",
			configure: func(c *config) {
				c.internalConfig.SetOTLPExportMode(true, internalconfig.OriginCode)
				c.internalConfig.SetLogToStdout(true, internalconfig.OriginCode)
			},
			wantNative: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr, err := newUnstartedTracer(tc.configure)
			require.NoError(t, err)
			defer tr.Stop()
			assert.Equal(t, tc.wantNative, tr.StartSpan("op").supportsEvents)
		})
	}
}

// TestOTLPExportModeSpanEventsRoundTrip verifies a span event survives the full OTLP
// encode → send → unmarshal cycle as a native event, not a string "events" meta tag.
func TestOTLPExportModeSpanEventsRoundTrip(t *testing.T) {
	srv := newTestOTLPServer()
	defer srv.Close()

	trc, err := newTracer(func(c *config) {
		c.internalConfig.SetOTLPExportMode(true, internalconfig.OriginCode)
		c.ddTransport = newDummyTransport()
	})
	require.NoError(t, err)
	w := trc.traceWriter.(*otlpTraceWriter)
	w.transport = newOTLPTransport(srv.Client(), srv.URL, map[string]string{"Content-Type": "application/x-protobuf"})
	setGlobalTracer(trc)
	t.Cleanup(func() { setGlobalTracer(&NoopTracer{}) })

	s := trc.newRootSpan("op", "test-svc", "/")
	s.AddEvent("exception", WithSpanEventAttributes(map[string]any{
		"exception.type":    "*errors.errorString",
		"exception.message": "boom",
	}))
	s.Finish()
	trc.Stop()

	var spans []*otlptrace.Span
	for _, p := range srv.getPayloads() {
		var td otlptrace.TracesData
		require.NoError(t, proto.Unmarshal(p, &td))
		for _, rs := range td.ResourceSpans {
			for _, ss := range rs.ScopeSpans {
				spans = append(spans, ss.Spans...)
			}
		}
	}
	require.Len(t, spans, 1)
	require.Len(t, spans[0].Events, 1, "exception event must survive as a native OTLP event")
	assert.Equal(t, "exception", spans[0].Events[0].Name)
	for _, kv := range spans[0].Attributes {
		assert.NotEqual(t, "events", kv.Key, "events must not be string-tagged into a meta attribute")
	}
}

func TestTracerConcurrent(t *testing.T) {
	assert := assert.New(t)
	tracer, transport, flush, stop, err := startTestTracer(t)
	assert.Nil(err)
	defer stop()

	// Wait for three different goroutines that should create
	// three different traces with one child each
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		tracer.newRootSpan("pylons.request", "pylons", "/").Finish()
	}()
	go func() {
		defer wg.Done()
		tracer.newRootSpan("pylons.request", "pylons", "/home").Finish()
	}()
	go func() {
		defer wg.Done()
		tracer.newRootSpan("pylons.request", "pylons", "/trace").Finish()
	}()

	wg.Wait()
	flush(3)
	traces := transport.Traces()
	assert.Len(traces, 3)
	assert.Len(traces[0], 1)
	assert.Len(traces[1], 1)
	assert.Len(traces[2], 1)
}

func TestTracerParentFinishBeforeChild(t *testing.T) {
	assert := assert.New(t)
	tracer, transport, flush, stop, err := startTestTracer(t)
	assert.Nil(err)
	defer stop()

	// Testing an edge case: a child refers to a parent that is already closed.

	parent := tracer.newRootSpan("pylons.request", "pylons", "/")
	parent.Finish()

	flush(1)
	traces := transport.Traces()
	assert.Len(traces, 1)
	assert.Len(traces[0], 1)
	comparePayloadSpans(t, parent, traces[0][0])

	child := tracer.newChildSpan("redis.command", parent)
	child.Finish()

	flush(1)

	traces = transport.Traces()
	assert.Len(traces, 1)
	assert.Len(traces[0], 1)
	comparePayloadSpans(t, child, traces[0][0])
	assert.Equal(parent.spanID, traces[0][0].parentID, "child should refer to parent, even if they have been flushed separately")
}

func TestTracerConcurrentMultipleSpans(t *testing.T) {
	assert := assert.New(t)
	tracer, transport, flush, stop, err := startTestTracer(t)
	assert.Nil(err)
	defer stop()

	// Wait for two different goroutines that should create
	// two traces with two children each
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		parent := tracer.newRootSpan("pylons.request", "pylons", "/")
		child := tracer.newChildSpan("redis.command", parent)
		child.Finish()
		parent.Finish()
	}()
	go func() {
		defer wg.Done()
		parent := tracer.newRootSpan("pylons.request", "pylons", "/")
		child := tracer.newChildSpan("redis.command", parent)
		child.Finish()
		parent.Finish()
	}()

	wg.Wait()
	flush(2)
	traces := transport.Traces()
	assert.Len(traces, 2)
	assert.Len(traces[0], 2)
	assert.Len(traces[1], 2)
}

func TestTracerAtomicFlush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		tracer, transport, flush, stop, err := startTestTracer(t, withNoopInfoHTTPClient(), withNoopStats())
		assert.Nil(err)
		defer stop()

		// Make sure we don't flush partial bits of traces
		root := tracer.newRootSpan("pylons.request", "pylons", "/")
		span := tracer.newChildSpan("redis.command", root)
		span1 := tracer.newChildSpan("redis.command.1", span)
		span2 := tracer.newChildSpan("redis.command.2", span)
		span.Finish()
		span1.Finish()
		span2.Finish()

		flush(-1)
		synctest.Wait() // wait for writer to process tick and find no complete trace
		traces := transport.Traces()
		assert.Len(traces, 0, "nothing should be flushed now as span2 is not finished yet")

		root.Finish()

		flush(1)
		traces = transport.Traces()
		assert.Len(traces, 1)
		assert.Len(traces[0], 4, "all spans should show up at once")
	})
}

// TestTracerTraceMaxSize tests a bug that was encountered in environments
// creating a large volume of spans that reached the trace cap value (traceMaxSize).
// The bug was that once the cap is reached, no more spans are pushed onto
// the buffer, yet they are part of the same trace. The trace is considered
// completed and flushed when the number of finished spans == number of spans
// in buffer. When reaching the cap, this condition might become true too
// early, and some spans in the buffer might still not be finished when flushing.
// Changing these spans at the moment of flush would (and did) cause a race
// condition.
func TestTracerTraceMaxSize(t *testing.T) {
	_, _, _, stop, err := startTestTracer(t)
	assert.Nil(t, err)
	defer stop()

	otss, otms := traceStartSize, traceMaxSize
	traceStartSize, traceMaxSize = 3, 3
	defer func() {
		traceStartSize, traceMaxSize = otss, otms
	}()

	spans := make([]*Span, 5)
	spans[0] = StartSpan("span0")
	spans[1] = StartSpan("span1", ChildOf(spans[0].Context()))
	spans[2] = StartSpan("span2", ChildOf(spans[0].Context()))
	spans[3] = StartSpan("span3", ChildOf(spans[0].Context()))
	spans[4] = StartSpan("span4", ChildOf(spans[0].Context()))

	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range 5000 {
			spans[1].SetTag(strconv.Itoa(i), 1)
			spans[2].SetTag(strconv.Itoa(i), 1)
		}
	})

	wg.Go(func() {
		spans[0].Finish()
		spans[3].Finish()
		spans[4].Finish()
	})

	wg.Wait()
}

func TestTracerRace(t *testing.T) {
	assert := assert.New(t)

	tracer, transport, flush, stop, err := startTestTracer(t)
	assert.Nil(err)
	defer stop()

	total := cap(tracer.out) / 3
	var wg sync.WaitGroup
	wg.Add(total)

	// Trying to be quite brutal here, firing lots of concurrent things, finishing in
	// different orders, and modifying spans after creation.
	for n := range total {
		i := n // keep local copy
		odd := (i % 2) != 0
		go func() {
			if i%11 == 0 {
				time.Sleep(time.Microsecond)
			}

			parent := tracer.newRootSpan("pylons.request", "pylons", "/")

			tracer.newChildSpan("redis.command", parent).Finish()
			child := tracer.newChildSpan("async.service", parent)

			if i%13 == 0 {
				time.Sleep(time.Microsecond)
			}

			if odd {
				parent.SetTag("odd", "true")
				parent.SetTag("oddity", 1)
				parent.Finish()
			} else {
				child.SetTag("odd", "false")
				child.SetTag("oddity", 0)
				child.Finish()
			}

			if i%17 == 0 {
				time.Sleep(time.Microsecond)
			}

			if odd {
				child.resource = "HGETALL"
				child.SetTag("odd", "false")
				child.SetTag("oddity", 0)
			} else {
				parent.resource = "/" + strconv.Itoa(i) + ".html"
				parent.SetTag("odd", "true")
				parent.SetTag("oddity", 1)
			}

			if i%19 == 0 {
				time.Sleep(time.Microsecond)
			}

			if odd {
				child.Finish()
			} else {
				parent.Finish()
			}

			wg.Done()
		}()
	}

	wg.Wait()

	flush(total)
	traces := transport.Traces()
	ids := transport.TraceIDs()
	assert.Len(traces, total, "we should have exactly as many traces as expected")
	for i, trace := range traces {
		assert.Len(trace, 3, "each trace should have exactly 3 spans")
		var parent, child, redis *Span
		for _, span := range trace {
			switch span.name {
			case "pylons.request":
				parent = span
			case "async.service":
				child = span
			case "redis.command":
				redis = span
			default:
				assert.Fail("unexpected span", span)
			}
		}
		assert.NotNil(parent)
		assert.NotNil(child)
		assert.NotNil(redis)

		tid := ids[i]
		assert.Equal(uint64(0), parent.parentID)
		assert.Equal(tid, parent.spanID)

		assert.Equal(tid, redis.parentID)
		assert.Equal(tid, child.parentID)
	}
}

// TestWorker is definitely a flaky test, as here we test that the worker
// background task actually does flush things. Most other tests are and should
// be using forceFlush() to make sure things are really sent to transport.
// Here, we just wait until things show up, as we would do with a real program.
func TestWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tracer, transport, flush, stop, err := startTestTracer(t, withNoopInfoHTTPClient(), withNoopStats())
		assert.Nil(t, err)
		defer stop()

		n := cap(tracer.out) * 10 // put more traces than the chan size, on purpose
		for range n {
			root := tracer.newRootSpan("pylons.request", "pylons", "/")
			child := tracer.newChildSpan("redis.command", root)
			child.Finish()
			root.Finish()
		}

		flush(-1)
		synctest.Wait() // wait for writer to process the tick and flush queued traces
		assert.GreaterOrEqual(t, transport.Len(), cap(tracer.out))
	})
}

func TestPushPayload(t *testing.T) {
	tr, agent, err := bootstrapInspectableTracer(t)
	assert.Nil(t, err)

	s := newBasicSpan("3MB")
	s.meta.Set("key", strings.Repeat("X", payloadSizeLimit/2+10))
	s.meta.Set("_dd.test_id", "1")

	tracer := tr.(*tracer)
	// half payload size reached
	tracer.pushChunk(&chunk{spans: []*Span{s}, willSend: true})
	tracer.Flush()

	// payload size exceeded
	s.meta.Set("_dd.test_id", "2")
	tracer.pushChunk(&chunk{spans: []*Span{s}, willSend: true})
	tracer.Flush()

	as := agent.FindSpan(tracertest.With().Tag("_dd.test_id", "1"))
	assert.NotNil(t, as)

	as = agent.FindSpan(tracertest.With().Tag("_dd.test_id", "2"))
	assert.NotNil(t, as)
}

func TestPushTrace(t *testing.T) {
	assert := assert.New(t)

	oldLvl := log.GetLevel()
	defer func() { log.SetLevel(oldLvl) }()

	tp := new(log.RecordLogger)
	log.UseLogger(tp)
	tracer, err := newUnstartedTracer(WithDebugMode(true))
	assert.Nil(err)
	defer tracer.Stop()
	trace := []*Span{
		{
			name:     "pylons.request",
			service:  "pylons",
			resource: "/",
		},
		{
			name:     "pylons.request",
			service:  "pylons",
			resource: "/foo",
		},
	}
	tracer.pushChunk(&chunk{spans: trace})

	assert.Len(tracer.out, 1)

	t0 := <-tracer.out
	assert.Equal(&chunk{spans: trace}, t0)

	many := cap(tracer.out) * 2
	for i := range many {
		tracer.pushChunk(&chunk{spans: make([]*Span, i)})
	}
	assert.Len(tracer.out, cap(tracer.out))
	log.Flush()
	assert.True(len(tp.Logs()) >= 1)
}

func TestTracerFlush(t *testing.T) {
	// https://github.com/DataDog/dd-trace-go/issues/377
	tracer, transport, flush, stop, err := startTestTracer(t)
	assert.Nil(t, err)
	defer stop()

	t.Run("direct", func(t *testing.T) {
		defer transport.Reset()
		assert := assert.New(t)
		root := tracer.StartSpan("root")
		tracer.StartSpan("child.direct", ChildOf(root.Context())).Finish()
		root.Finish()
		flush(1)

		list := transport.Traces()
		assert.Len(list, 1)
		assert.Len(list[0], 2)
		assert.Equal("child.direct", list[0][1].name)
	})

	t.Run("extracted", func(t *testing.T) {
		defer transport.Reset()
		assert := assert.New(t)
		root := tracer.StartSpan("root")
		h := HTTPHeadersCarrier(http.Header{})
		if err := tracer.Inject(root.Context(), h); err != nil {
			t.Fatal(err)
		}
		sctx, err := tracer.Extract(h)
		if err != nil {
			t.Fatal(err)
		}
		tracer.StartSpan("child.extracted", ChildOf(sctx)).Finish()
		flush(1)
		list := transport.Traces()
		assert.Len(list, 1)
		assert.Len(list[0], 1)
		assert.Equal("child.extracted", list[0][0].name)
	})
}

func TestTracerReportsHostname(t *testing.T) {
	const hostname = "hostname-test"

	testReportHostnameEnabled := func(t *testing.T, name string, withComputeStats bool) {
		t.Run(name, func(t *testing.T) {
			t.Setenv("DD_TRACE_REPORT_HOSTNAME", "true")
			t.Setenv("DD_TRACE_COMPUTE_STATS", strconv.FormatBool(withComputeStats))

			tracer, _, _, stop, err := startTestTracer(t)
			assert.Nil(t, err)
			defer stop()

			root := tracer.StartSpan("root")
			child := tracer.StartSpan("child", ChildOf(root.Context()))
			child.Finish()
			root.Finish()

			assert := assert.New(t)

			name, ok := root.meta.Get(keyHostname)
			assert.True(ok)
			assert.Equal(name, tracer.config.internalConfig.Hostname())

			name, ok = child.meta.Get(keyHostname)
			assert.True(ok)
			assert.Equal(name, tracer.config.internalConfig.Hostname())
		})
	}
	testReportHostnameEnabled(t, "DD_TRACE_REPORT_HOSTNAME/set,DD_TRACE_COMPUTE_STATS/true", true)
	testReportHostnameEnabled(t, "DD_TRACE_REPORT_HOSTNAME/set,DD_TRACE_COMPUTE_STATS/false", false)

	testReportHostnameDisabled := func(t *testing.T, name string, withComputeStats bool) {
		t.Run(name, func(t *testing.T) {
			t.Setenv("DD_TRACE_COMPUTE_STATS", strconv.FormatBool(withComputeStats))
			tracer, _, _, stop, err := startTestTracer(t)
			assert.Nil(t, err)
			defer stop()

			root := tracer.StartSpan("root")
			child := tracer.StartSpan("child", ChildOf(root.Context()))
			child.Finish()
			root.Finish()

			assert := assert.New(t)

			_, ok := root.meta.Get(keyHostname)
			assert.False(ok)
			_, ok = child.meta.Get(keyHostname)
			assert.False(ok)
		})
	}
	testReportHostnameDisabled(t, "DD_TRACE_REPORT_HOSTNAME/unset,DD_TRACE_COMPUTE_STATS/true", true)
	testReportHostnameDisabled(t, "DD_TRACE_REPORT_HOSTNAME/unset,DD_TRACE_COMPUTE_STATS/false", false)

	t.Run("WithHostname", func(t *testing.T) {
		tracer, _, _, stop, err := startTestTracer(t, WithHostname(hostname))
		assert.Nil(t, err)
		defer stop()

		root := tracer.StartSpan("root")
		child := tracer.StartSpan("child", ChildOf(root.Context()))
		child.Finish()
		root.Finish()

		assert := assert.New(t)

		got, ok := root.meta.Get(keyHostname)
		assert.True(ok)
		assert.Equal(got, hostname)

		got, ok = child.meta.Get(keyHostname)
		assert.True(ok)
		assert.Equal(got, hostname)
	})

	t.Run("DD_TRACE_SOURCE_HOSTNAME/set", func(t *testing.T) {
		t.Setenv("DD_TRACE_SOURCE_HOSTNAME", "hostname-test")

		tracer, _, _, stop, err := startTestTracer(t)
		assert.Nil(t, err)
		defer stop()

		root := tracer.StartSpan("root")
		child := tracer.StartSpan("child", ChildOf(root.Context()))
		child.Finish()
		root.Finish()

		assert := assert.New(t)

		got, ok := root.meta.Get(keyHostname)
		assert.True(ok)
		assert.Equal(got, hostname)

		got, ok = child.meta.Get(keyHostname)
		assert.True(ok)
		assert.Equal(got, hostname)
	})

	t.Run("DD_TRACE_SOURCE_HOSTNAME/unset", func(t *testing.T) {
		tracer, _, _, stop, err := startTestTracer(t)
		assert.Nil(t, err)
		defer stop()

		root := tracer.StartSpan("root")
		child := tracer.StartSpan("child", ChildOf(root.Context()))
		child.Finish()
		root.Finish()

		assert := assert.New(t)

		_, ok := root.meta.Get(keyHostname)
		assert.False(ok)
		_, ok = child.meta.Get(keyHostname)
		assert.False(ok)
	})
}

func TestVersion(t *testing.T) {
	t.Run("normal", func(t *testing.T) {
		tracer, _, _, stop, err := startTestTracer(t, WithServiceVersion("4.5.6"))
		assert.Nil(t, err)
		defer stop()

		assert := assert.New(t)
		sp := tracer.StartSpan("http.request")
		v, _ := sp.meta.Get(ext.Version)
		assert.Equal("4.5.6", v)
	})
	t.Run("service", func(t *testing.T) {
		tracer, _, _, stop, err := startTestTracer(t, WithServiceVersion("4.5.6"),
			WithService("servenv"))
		assert.Nil(t, err)
		defer stop()

		assert := assert.New(t)
		sp := tracer.StartSpan("http.request", ServiceName("otherservenv"))
		v, ok := sp.meta.Get(ext.Version)
		assert.Equal("", v)
		assert.False(ok)
	})
	t.Run("universal", func(t *testing.T) {
		tracer, _, _, stop, err := startTestTracer(t, WithService("servenv"), WithUniversalVersion("4.5.6"))
		assert.Nil(t, err)
		defer stop()

		assert := assert.New(t)
		sp := tracer.StartSpan("http.request", ServiceName("otherservenv"))
		v, _ := sp.meta.Get(ext.Version)
		assert.Equal("4.5.6", v)
	})
	t.Run("env-universal", func(t *testing.T) {
		t.Setenv("DD_SERVICE", "servenv")
		t.Setenv("DD_VERSION", "4.5.6")
		t.Setenv("DD_TRACE_UNIVERSAL_VERSION_ENABLED", "true")
		tracer, _, _, stop, err := startTestTracer(t)
		assert.Nil(t, err)
		defer stop()

		assert := assert.New(t)
		sp := tracer.StartSpan("http.request", ServiceName("otherservenv"))
		v, _ := sp.meta.Get(ext.Version)
		assert.Equal("4.5.6", v)
	})
	t.Run("service/universal", func(t *testing.T) {
		tracer, _, _, stop, err := startTestTracer(t, WithServiceVersion("4.5.6"),
			WithService("servenv"), WithUniversalVersion("1.2.3"))
		assert.Nil(t, err)
		defer stop()

		assert := assert.New(t)
		sp := tracer.StartSpan("http.request", ServiceName("otherservenv"))
		v, _ := sp.meta.Get(ext.Version)
		assert.Equal("1.2.3", v)
	})
	t.Run("universal/service", func(t *testing.T) {
		tracer, _, _, stop, err := startTestTracer(t, WithUniversalVersion("1.2.3"),
			WithServiceVersion("4.5.6"), WithService("servenv"))
		assert.Nil(t, err)
		defer stop()

		assert := assert.New(t)
		sp := tracer.StartSpan("http.request", ServiceName("otherservenv"))
		v, ok := sp.meta.Get(ext.Version)
		assert.Equal("", v)
		assert.False(ok)
	})
}

func TestEnvironment(t *testing.T) {
	t.Run("normal", func(t *testing.T) {
		tracer, _, _, stop, err := startTestTracer(t, WithEnv("test"))
		assert.Nil(t, err)
		defer stop()

		assert := assert.New(t)
		sp := tracer.StartSpan("http.request")
		v, _ := sp.meta.Get(ext.Environment)
		assert.Equal("test", v)
	})

	t.Run("unset", func(t *testing.T) {
		tracer, _, _, stop, err := startTestTracer(t)
		assert.Nil(t, err)
		defer stop()

		assert := assert.New(t)
		sp := tracer.StartSpan("http.request")
		v, ok := sp.meta.Get(ext.Environment)
		assert.Equal("", v)
		assert.False(ok)
	})
}

func TestGitMetadata(t *testing.T) {
	t.Run("git-metadata-from-dd-tags", func(t *testing.T) {
		assert := assert.New(t)
		t.Setenv(internal.EnvDDTags, "git.commit.sha:123456789ABCD git.repository_url:github.com/user/repo go_path:somepath")
		internal.RefreshGitMetadataTags()

		tracer, _, err := bootstrapInspectableTracer(t)
		assert.NoError(err)

		sp := tracer.StartSpan("http.request")
		sp.Finish()
		tracer.Flush()

		sp.mu.RLock()
		defer sp.mu.RUnlock()

		v, _ := sp.meta.Get(internal.TraceTagCommitSha)
		assert.Equal("123456789ABCD", v)
		v, _ = sp.meta.Get(internal.TraceTagRepositoryURL)
		assert.Equal("github.com/user/repo", v)
		v, _ = sp.meta.Get(internal.TraceTagGoPath)
		assert.Equal("somepath", v)
	})

	t.Run("git-metadata-from-dd-tags-with-credentials", func(t *testing.T) {
		t.Setenv(internal.EnvDDTags, "git.commit.sha:123456789ABCD git.repository_url:https://user:passwd@github.com/user/repo go_path:somepath")
		internal.RefreshGitMetadataTags()

		tracer, _, _, stop, err := startTestTracer(t)
		require.Nil(t, err)
		defer stop()

		assert := assert.New(t)
		sp := tracer.StartSpan("http.request")
		sp.Finish()

		sp.mu.RLock()
		defer sp.mu.RUnlock()

		v, _ := sp.meta.Get(internal.TraceTagCommitSha)
		assert.Equal("123456789ABCD", v)
		v, _ = sp.meta.Get(internal.TraceTagRepositoryURL)
		assert.Equal("https://github.com/user/repo", v)
		v, _ = sp.meta.Get(internal.TraceTagGoPath)
		assert.Equal("somepath", v)
	})

	t.Run("git-metadata-from-env", func(t *testing.T) {
		t.Setenv(internal.EnvDDTags, "git.commit.sha:123456789ABCD git.repository_url:github.com/user/repo")

		// git metadata env has priority over DD_TAGS
		t.Setenv(internal.EnvGitRepositoryURL, "github.com/user/repo_new")
		t.Setenv(internal.EnvGitCommitSha, "123456789ABCDE")
		internal.RefreshGitMetadataTags()

		tracer, _, _, stop, err := startTestTracer(t)
		assert.Nil(t, err)
		defer stop()

		assert := assert.New(t)
		sp := tracer.StartSpan("http.request")
		sp.Finish()

		sp.mu.RLock()
		defer sp.mu.RUnlock()

		v, _ := sp.meta.Get(internal.TraceTagCommitSha)
		assert.Equal("123456789ABCDE", v)
		v, _ = sp.meta.Get(internal.TraceTagRepositoryURL)
		assert.Equal("github.com/user/repo_new", v)
	})

	t.Run("git-metadata-from-env-with-credentials", func(t *testing.T) {
		t.Setenv(internal.EnvGitRepositoryURL, "https://u:t@github.com/user/repo_new")
		t.Setenv(internal.EnvGitCommitSha, "123456789ABCDE")
		internal.RefreshGitMetadataTags()

		tracer, _, _, stop, err := startTestTracer(t)
		require.Nil(t, err)
		defer stop()

		assert := assert.New(t)
		sp := tracer.StartSpan("http.request")
		sp.Finish()

		sp.mu.RLock()
		defer sp.mu.RUnlock()

		v, _ := sp.meta.Get(internal.TraceTagCommitSha)
		assert.Equal("123456789ABCDE", v)
		v, _ = sp.meta.Get(internal.TraceTagRepositoryURL)
		assert.Equal("https://github.com/user/repo_new", v)
	})

	t.Run("git-metadata-from-env-and-tags", func(t *testing.T) {
		t.Setenv(internal.EnvDDTags, "git.commit.sha:123456789ABCD")
		t.Setenv(internal.EnvGitRepositoryURL, "github.com/user/repo")
		internal.RefreshGitMetadataTags()

		tracer, _, _, stop, err := startTestTracer(t)
		assert.Nil(t, err)
		defer stop()

		assert := assert.New(t)
		sp := tracer.StartSpan("http.request")
		sp.Finish()

		sp.mu.RLock()
		defer sp.mu.RUnlock()

		v, _ := sp.meta.Get(internal.TraceTagCommitSha)
		assert.Equal("123456789ABCD", v)
		v, _ = sp.meta.Get(internal.TraceTagRepositoryURL)
		assert.Equal("github.com/user/repo", v)
	})

	t.Run("git-metadata-disabled", func(t *testing.T) {
		t.Setenv(internal.EnvGitMetadataEnabledFlag, "false")

		t.Setenv(internal.EnvDDTags, "git.commit.sha:123456789ABCD git.repository_url:github.com/user/repo")
		t.Setenv(internal.EnvGitRepositoryURL, "github.com/user/repo_new")
		t.Setenv(internal.EnvGitCommitSha, "123456789ABCDE")
		internal.RefreshGitMetadataTags()

		tracer, _, _, stop, err := startTestTracer(t)
		assert.Nil(t, err)
		defer stop()

		assert := assert.New(t)
		sp := tracer.StartSpan("http.request")
		sp.Finish()

		sp.mu.RLock()
		defer sp.mu.RUnlock()

		v, _ := sp.meta.Get(internal.TraceTagCommitSha)
		assert.Empty(v)
		v, _ = sp.meta.Get(internal.TraceTagRepositoryURL)
		assert.Empty(v)
	})
}

// BenchmarkConcurrentTracing tests the performance of spawning a lot of
// goroutines where each one creates a trace with a parent and a child.
func BenchmarkConcurrentTracing(b *testing.B) {
	tracer, _, _, stop, err := startTestTracer(b, WithLogger(log.DiscardLogger{}), WithSamplerRate(0))
	assert.Nil(b, err)
	defer stop()

	b.ResetTimer()
	for b.Loop() {
		wg := sync.WaitGroup{}
		for range 100 {
			wg.Go(func() {
				parent := tracer.StartSpan("pylons.request", ServiceName("pylons"), ResourceName("/"))
				defer parent.Finish()

				for range 10 {
					tracer.StartSpan("redis.command", ChildOf(parent.Context())).Finish()
				}
			})
		}
		wg.Wait()
	}
}

// BenchmarkPartialFlushing tests the performance of creating a lot of spans in a single thread
// while partial flushing is enabled.
func BenchmarkPartialFlushing(b *testing.B) {
	addr := mockAgentEndpoint(b, "/v1.0/traces")
	b.Run("Enabled", func(b *testing.B) {
		b.Setenv("DD_TRACE_PARTIAL_FLUSH_ENABLED", "true")
		b.Setenv("DD_TRACE_PARTIAL_FLUSH_MIN_SPANS", "500")
		genBigTraces(b, WithAgentAddr(addr.Host))
	})
	b.Run("Disabled", func(b *testing.B) {
		genBigTraces(b, WithAgentAddr(addr.Host))
	})
}

func BenchmarkPartialFlushingSpanPool(b *testing.B) {
	addr := mockAgentEndpoint(b, "/v1.0/traces")
	b.Run("Enabled", func(b *testing.B) {
		b.Setenv("DD_TRACE_PARTIAL_FLUSH_ENABLED", "true")
		b.Setenv("DD_TRACE_PARTIAL_FLUSH_MIN_SPANS", "500")
		genBigTraces(b, WithAgentAddr(addr.Host), WithSpanPool(true))
	})
	b.Run("Disabled", func(b *testing.B) {
		genBigTraces(b, WithAgentAddr(addr.Host), WithSpanPool(true))
	})
}

// BenchmarkBigTraces tests the performance of creating a lot of spans in a single thread
func BenchmarkBigTraces(b *testing.B) {
	b.Run("Big traces", func(b *testing.B) {
		genBigTraces(b)
	})
}

func genBigTraces(b *testing.B, opts ...StartOption) {
	opts = append(opts, withTransport(discardTransport{}))
	tracer, _, flush, stop, err := startTestTracer(b, append(opts, WithLogger(log.DiscardLogger{}))...)
	assert.Nil(b, err)
	defer stop()

	ctx, cancel := context.WithCancel(context.Background())
	wg := sync.WaitGroup{}
	wg.Add(1)
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	m := runtime.MemStats{}
	sumHeapUsageMB := float64(0)
	heapCounts := 0
	go func() {
		defer wg.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				runtime.ReadMemStats(&m)
				heapCounts++
				sumHeapUsageMB += float64(m.HeapInuse) / 1_000_000
			}
		}
	}()

	// Don't use b.Loop() here because it'll cause measurement artifacts.
	b.ResetTimer()
	for range b.N {
		for range 10 {
			parent := tracer.StartSpan("pylons.request", ResourceName("/"))
			for range 10_000 {
				sp := tracer.StartSpan("redis.command", ChildOf(parent.Context()))
				sp.SetTag("someKey", "some much larger value to create some fun memory usage here")
				sp.Finish()
			}
			parent.Finish()
			// TODO(fg): This test has historically not waited for the flush
			// goroutine below to finish. This was causing test failures when
			// goroutine leak checks were added to TestMain. However, looking at
			// the code, perhaps these goroutines should be required to finish
			// before b.StopTimer() is called?
			wg.Go(func() {
				flush(-1) // act like a ticker
			})
		}
	}
	b.StopTimer()
	cancel()
	wg.Wait()
	b.ReportMetric(sumHeapUsageMB/float64(heapCounts), "avgHeapInUse(Mb)")
}

// BenchmarkTracerAddSpans tests the performance of creating and finishing a root
// span. It should include the encoding overhead.
func BenchmarkTracerAddSpans(b *testing.B) {
	tracer, _, _, stop, err := startTestTracer(b, WithLogger(log.DiscardLogger{}), WithSamplerRate(0))
	assert.Nil(b, err)
	defer stop()

	// Don't use b.Loop() here because it'll cause measurement artifacts.
	b.ResetTimer()
	for range b.N { //nolint:modernize
		span := tracer.StartSpan("pylons.request", ServiceName("pylons"), ResourceName("/"))
		span.Finish()
	}
}

func BenchmarkTracerAddSpansSpanPool(b *testing.B) {
	tracer, _, _, stop, err := startTestTracer(b, WithLogger(log.DiscardLogger{}), WithSamplerRate(0), WithSpanPool(true))
	assert.Nil(b, err)
	defer stop()

	// Don't use b.Loop() here because it'll cause measurement artifacts.
	b.ResetTimer()
	for range b.N { //nolint:modernize
		span := tracer.StartSpan("pylons.request", ServiceName("pylons"), ResourceName("/"))
		span.Finish()
	}
}

func BenchmarkStartSpan(b *testing.B) {
	tracer, _, _, stop, err := startTestTracer(b, WithLogger(log.DiscardLogger{}), WithSamplerRate(0))
	assert.Nil(b, err)
	defer stop()

	root := tracer.StartSpan("pylons.request", ServiceName("pylons"), ResourceName("/"))
	ctx := ContextWithSpan(context.TODO(), root)

	b.ResetTimer()
	for b.Loop() {
		s, ok := SpanFromContext(ctx)
		if !ok {
			b.Fatal("no span")
		}
		StartSpan("op", ChildOf(s.Context()))
	}
}

// BenchmarkStartSpanManyTags exercises setting several individual Tag
// options in one StartSpan call (component, span.kind, db.system, host,
// port, resource.name, ...) instead of a single WithStartSpanConfig/WithTags
// call. This is the common shape for contribs and third-party integrations
// using the plain Tag/ServiceName/ResourceName option API, and it crosses
// Go's small-map (8-bucket) growth threshold, making it a baseline for
// evaluating future changes to how spanStart/Tag size the per-span tag map.
//
// The child cases pin the overcount trade-off of spanStart's len(options)
// hint: StartSpanFromContext appends ChildOf and withContext after the
// caller's options, so 7 and 8 Tag options reach spanStart as 9 and 10.
// The hint presizes the tag map past the real entry count, and since 7 and
// 8 entries fit an unsized map's initial group, these cases pay the
// presized allocation without a rehash to avoid. They show the cost of
// that accepted trade-off next to the 9-tag win.
func BenchmarkStartSpanManyTags(b *testing.B) {
	tags := []StartSpanOption{
		Tag("component", "valkey-io/valkey-go"),
		Tag("span.kind", "client"),
		Tag("db.system", "valkey"),
		Tag("out.host", "127.0.0.1"),
		Tag("out.port", "6379"),
		Tag("out.db", "0"),
		Tag("resource.name", "GET"),
		Tag("db.user", "default"),
		Tag("valkey.raw_command", "GET foo"),
	}

	b.Run("9-tags", func(b *testing.B) {
		tracer, _, _, stop, err := startTestTracer(b, WithLogger(log.DiscardLogger{}), WithSamplerRate(0))
		assert.Nil(b, err)
		defer stop()

		b.ResetTimer()
		for b.Loop() {
			tracer.StartSpan("valkey.command", tags...)
		}
	})

	child := func(b *testing.B, n int) {
		tracer, _, _, stop, err := startTestTracer(b, WithLogger(log.DiscardLogger{}), WithSamplerRate(0))
		assert.Nil(b, err)
		defer stop()
		parent := tracer.StartSpan("valkey.client")
		ctx := ContextWithSpan(context.Background(), parent)

		b.ResetTimer()
		for b.Loop() {
			StartSpanFromContext(ctx, "valkey.command", tags[:n]...)
		}
	}
	b.Run("7-tags-child", func(b *testing.B) { child(b, 7) })
	b.Run("8-tags-child", func(b *testing.B) { child(b, 8) })
}

// BenchmarkStartFinishSpanDropped measures the full lifecycle of child spans
// on a trace the sampler dropped at the root: start, tag storage, finish with
// stats computation, retention in the trace buffer, and the flush of the
// unsent chunk across t.out to the worker. Existing BenchmarkStartSpan*
// benchmarks cover start-only cost and never finish their spans, so the
// drop-path cost of finish, retention, and the chunk hop is invisible in them.
// The children series amortizes the root and the chunk hop over 1, 10, and 100
// child spans, giving a per-child cost for the drop path.
func BenchmarkStartFinishSpanDropped(b *testing.B) {
	tags := []StartSpanOption{
		Tag("component", "net/http"),
		Tag("span.kind", "server"),
		Tag("http.method", "GET"),
		Tag("http.url", "/io-bound?key=abc&data=foo"),
	}
	for _, children := range []int{1, 10, 100} {
		b.Run(strconv.Itoa(children)+"-children", func(b *testing.B) {
			tracer, _, _, stop, err := startTestTracer(b, WithLogger(log.DiscardLogger{}), WithSamplerRate(0))
			assert.Nil(b, err)
			defer stop()

			b.ResetTimer()
			for b.Loop() {
				root := tracer.StartSpan("pylons.request", ServiceName("pylons"), ResourceName("/"))
				ctx := ContextWithSpan(context.Background(), root)
				for range children {
					s, _ := StartSpanFromContext(ctx, "pylons.controller", tags...)
					s.SetTag("http.status_code", 200)
					s.Finish()
				}
				root.Finish()
			}
		})
	}
}

func BenchmarkStartSpanConcurrent(b *testing.B) {
	tracer, _, _, stop, err := startTestTracer(b, WithLogger(log.DiscardLogger{}), WithSampler(NewRateSampler(0)))
	assert.NoError(b, err)
	defer stop()

	b.RunParallel(func(p *testing.PB) {
		root := tracer.StartSpan("pylons.request", ServiceName("pylons"), ResourceName("/"))
		ctx := ContextWithSpan(context.TODO(), root)
		for p.Next() {
			s, ok := SpanFromContext(ctx)
			if !ok {
				b.Error("no span")
				return
			}
			StartSpan("op", ChildOf(s.Context()))
		}
	})
}

func BenchmarkGenSpanID(b *testing.B) {
	b.ResetTimer()
	for b.Loop() {
		generateSpanID(0)
	}
}

// startTestTracer returns a Tracer with a DummyTransport
func startTestTracer(t testing.TB, opts ...StartOption) (trc *tracer, transport *dummyTransport, flush func(n int), stop func(), err error) {
	tracerstats.Reset()
	transport = newDummyTransport()
	tick := make(chan time.Time)
	o := append([]StartOption{
		withTransport(transport),
		withTickChan(tick),
		// disable keep-alives to avoid goroutine leaks between tests
		WithHTTPClient(internal.DefaultHTTPClient(defaultHTTPTimeout, true)),
	}, opts...)
	tracer, err := newTracer(o...)
	if err != nil {
		return tracer, transport, nil, nil, err
	}
	// These settings are always enabled on the trace-agent.
	af := tracer.config.agent.load()
	af.Stats = true
	af.DropP0s = true
	// Only force v0.4 when the caller did not pick an agent: at the default
	// address a developer machine may have a real v1-capable Agent listening,
	// which would flip the protocol under tests that assert on it. A caller that
	// points the tracer at a specific agent (a mock, a UDS, a real one) is opting
	// into that agent's advertised capabilities, so leave those alone —
	// otherwise benchmarks that stand up a /v1.0/traces mock would silently
	// measure the v0.4 encoder instead.
	if u := tracer.config.internalConfig.AgentURL(); u == nil || u.String() == defaultURL {
		af = pinTestTracerToV04(tracer, af)
	} else {
		tracer.config.agent.store(af)
	}
	setGlobalTracer(tracer)
	flushFunc := func(n int) {
		tracer.reportHealthMetrics()
		if n < 0 {
			tick <- time.Now()
			return
		}
		d := time.Second * timeMultiplicator
		expire := time.After(d)
	loop:
		for {
			select {
			case <-expire:
				t.Fatalf("timed out in %s waiting for %d trace(s)", d, n)
			default:
				tick <- time.Now()
				if transport.Len() == n {
					break loop
				}
				time.Sleep(5 * time.Millisecond)
			}
		}
	}
	return tracer, transport, flushFunc, func() {
		setGlobalTracer(&NoopTracer{})
		tracer.Stop()
		// clear any service name that was set: we want the state to be the same as startup
		globalconfig.SetServiceName("")
	}, nil
}

// pinTestTracerToV04 forces tr onto the v0.4 trace protocol, in both config and the
// writer's already-built payload. Only startTestTracer calls this, and only when the
// caller did not pick an explicit agent (see there for why).
//
// newTracer may have already built the writer's initial payload using whatever
// protocol was in effect at construction time — v1, if the default address happens to
// have a real, v1-capable Agent listening (a developer's local Agent). Overriding
// config alone does not retroactively change an already-built payload: only an
// empty-payload flush re-reads the effective protocol (see agentTraceWriter.flush), so
// trigger one here rather than leaving the first real trace to encode for whatever
// protocol construction happened to pick.
//
// Pin the requested protocol too, not just the protocol state:
// advanceTraceProtocolState(protoV04) is always safe here since v0.4 is the terminal,
// "no more upgrades" state in the lattice (see trace_protocol_state.go) — but the
// requested protocol is what refreshAgentFeatures's next poll re-derives the effective
// protocol from, so it must also read v0.4 or a later poll observing v1 would resolve
// straight back to v1.
func pinTestTracerToV04(tr *tracer, af agentFeatures) agentFeatures {
	tr.config.advanceTraceProtocolState(protoV04)
	tr.config.internalConfig.SetTraceProtocol(traceProtocolV04, internalconfig.OriginCode)
	tr.config.agent.store(af)
	tr.traceWriter.flush()
	return af
}

// setTraceProtocolStateForTest forces cfg's trace-protocol state directly,
// bypassing advanceTraceProtocolState's monotonicity. Production code must
// never do this — test setup routinely needs an arbitrary precondition that
// the monotone lattice's own transition rules cannot produce, such as
// simulating a developer machine that already resolved to v1, or forcing v1
// despite a test HTTP client that 404s everything (including /info) at
// startup, which the lattice would otherwise treat as conclusive and
// terminal.
func setTraceProtocolStateForTest(cfg *config, s traceProtocolState) {
	cfg.protocolState.Store(int32(s))
}

// testPrioritySampler extracts the *prioritySampler from a test tracer.
// Only valid for agent-mode tracers (the default in tests).
func testPrioritySampler(t *tracer) *prioritySampler {
	return t.defaultSampler.(*prioritySampler)
}

// newTestConfig wraps newConfig to set a default HTTP client with keep-alives
// disabled. This is necessary to avoid goroutine leaks between tests, see
// TestMain.
func newTestConfig(opts ...StartOption) (*config, error) {
	opts = append([]StartOption{WithHTTPClient(internal.DefaultHTTPClient(defaultHTTPTimeout, true))}, opts...)
	return newConfig(opts...)
}

// comparePayloadSpans allows comparing two spans which might have been
// read from the msgpack payload. In that case the private fields will
// not be available and the maps (meta & metrics will be nil for lengths
// of 0). This function covers for those cases and correctly compares.
func comparePayloadSpans(t *testing.T, a, b *Span) {
	spanA, langA, spanKindA, traceIDA := cpspan(a)
	spanB, langB, spanKindB, traceIDB := cpspan(b)
	assert.Equal(t, langA, langB)
	assert.Equal(t, spanKindA, spanKindB)
	assert.Equal(t, traceIDA, traceIDB)
	assert.Equal(t, spanA, spanB)
}

func cpspan(s *Span) (sp *Span, lang string, spanKind string, traceID uint64) {
	if len(s.metrics) == 0 {
		s.metrics = nil
	}
	s.meta.Normalize()
	m := s.meta.Map(true)

	// Other fields that are not consistent between v0.4 and v1.0
	lang = m["language"]
	spanKind = m[ext.SpanKind]
	traceID = s.traceID

	delete(m, "language")
	delete(m, ext.SpanKind)
	sp = &Span{
		name:     s.name,
		service:  s.service,
		resource: s.resource,
		spanType: s.spanType,
		start:    s.start,
		duration: s.duration,
		meta:     traceinternal.NewSpanMetaFromMap(m), // flatten to plain map for comparison
		metrics:  s.metrics,
		spanID:   s.spanID,
		parentID: s.parentID,
		error:    s.error,
	}
	return sp, lang, spanKind, traceID
}

type testTraceWriter struct {
	mu      locking.RWMutex
	buf     []*Span
	flushed []*Span
}

func newTestTraceWriter() *testTraceWriter {
	return &testTraceWriter{
		buf:     []*Span{},
		flushed: []*Span{},
	}
}

func (w *testTraceWriter) add(spans []*Span) {
	w.mu.Lock()
	w.buf = append(w.buf, spans...)
	w.mu.Unlock()
}

func (w *testTraceWriter) flush() {
	w.mu.Lock()
	w.flushed = append(w.flushed, w.buf...)
	w.buf = w.buf[:0]
	w.mu.Unlock()
}

func (w *testTraceWriter) stop() {}

// Buffered returns the spans buffered by the writer.
func (w *testTraceWriter) Buffered() []*Span {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.buf
}

// Flushed returns the spans flushed by the writer.
func (w *testTraceWriter) Flushed() []*Span {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.flushed
}

func TestFlush(t *testing.T) {
	tr, _, _, stop, err := startTestTracer(t)
	assert.Nil(t, err)
	defer stop()

	tw := newTestTraceWriter()
	tr.traceWriter = tw

	ts := &statsdtest.TestStatsdClient{}
	tr.statsd.Close()
	tr.statsd = ts

	transport := newDummyTransport()
	cfg := newTestConfigWithTransportAndEnv(t, transport, "someEnv")
	c := newConcentrator(cfg, defaultStatsBucketSize, &statsd.NoOpClientDirect{})
	tr.stats.Stop()
	tr.stats = c
	c.Start()
	defer c.Stop()

	tr.StartSpan("op").Finish()
	timeout := time.After(time.Second)
loop:
	for {
		select {
		case <-timeout:
			t.Fatal("timed out waiting for trace to be added to writer")
		default:
			if len(tw.Buffered()) > 0 {
				// trace got buffered
				break loop
			}
			time.Sleep(time.Millisecond)
		}
	}
	s := &Span{
		name: "http.request",
		// Start must be older than latest bucket to get flushed
		start:    time.Now().UnixNano() - 3*defaultStatsBucketSize,
		duration: 1,
		metrics:  map[string]float64{keyMeasured: 1},
	}
	statSpan, ok := c.newTracerStatSpan(s, tr.obfuscator)
	assert.True(t, ok)
	c.add(statSpan)

	assert.Len(t, tw.Flushed(), 0)
	assert.Zero(t, ts.Flushed())
	assert.Len(t, transport.Stats(), 0)
	tr.Flush()
	assert.Len(t, tw.Flushed(), 1)
	assert.Equal(t, 1, ts.Flushed())
	assert.Len(t, transport.Stats(), 1)
}

//go:noinline
func captureStacktraceForTest(depth, skip uint) string {
	return takeStacktrace(depth, skip)
}

func TestTakeStackTrace(t *testing.T) {
	t.Run("n=12", func(t *testing.T) {
		val := takeStacktrace(12, 0)
		// top frame should be runtime.main or runtime.goexit, in case of tests that's goexit
		assert.Contains(t, val, "runtime.goexit")
		assert.Contains(t, val, "testing.tRunner")
		assert.Contains(t, val, "tracer.TestTakeStackTrace")
	})

	t.Run("n=3,skip=1", func(t *testing.T) {
		val := captureStacktraceForTest(3, 1)
		assert.NotContains(t, val, "captureStacktraceForTest")
		assert.Contains(t, val, "tracer.TestTakeStackTrace")
		assert.Contains(t, val, "runtime.goexit")
		assert.Equal(t, 3, strings.Count(val, "\n\t"))
	})

	t.Run("n=1", func(t *testing.T) {
		val := takeStacktrace(1, 0)
		// each frame consists of two strings separated by \n\t, thus number of frames == number of \n\t
		numFrames := strings.Count(val, "\n\t")
		assert.Equal(t, 1, numFrames)
	})

	t.Run("invalid", func(t *testing.T) {
		assert.Empty(t, takeStacktrace(100, 115))
	})
}

func TestUserMonitoring(t *testing.T) {
	const id = "john.doe#12345"
	const name = "John Doe"
	const email = "john.doe@hostname.com"
	const scope = "read:message, write:files"
	const role = "admin"
	const sessionID = "session#12345"
	expected := []struct{ key, value string }{
		{key: keyUserID, value: id},
		{key: keyUserName, value: name},
		{key: keyUserEmail, value: email},
		{key: keyUserScope, value: scope},
		{key: keyUserRole, value: role},
		{key: keyUserSessionID, value: sessionID},
	}
	tr, err := newTracer()
	defer tr.Stop()
	assert.NoError(t, err)
	setGlobalTracer(tr)
	defer setGlobalTracer(&NoopTracer{})

	t.Run("root", func(t *testing.T) {
		s := tr.newRootSpan("root", "test", "test")
		SetUser(s, id, WithUserEmail(email), WithUserName(name), WithUserScope(scope),
			WithUserRole(role), WithUserSessionID(sessionID))
		s.Finish()
		for _, pair := range expected {
			v, _ := s.meta.Get(pair.key)
			assert.Equal(t, pair.value, v)
		}
	})

	t.Run("nested", func(t *testing.T) {
		root := tr.newRootSpan("root", "test", "test")
		child := tr.newChildSpan("child", root)
		SetUser(child, id, WithUserEmail(email), WithUserName(name), WithUserScope(scope),
			WithUserRole(role), WithUserSessionID(sessionID))
		child.Finish()
		root.Finish()
		for _, pair := range expected {
			v, _ := root.meta.Get(pair.key)
			assert.Equal(t, pair.value, v)
		}
	})

	t.Run("propagation", func(t *testing.T) {
		s := tr.newRootSpan("root", "test", "test")
		SetUser(s, id, WithPropagation())
		s.Finish()
		v, _ := s.meta.Get(keyUserID)
		assert.Equal(t, id, v)
		encoded := base64.StdEncoding.EncodeToString([]byte(id))
		assert.Equal(t, encoded, s.context.trace.propagatingTag(keyPropagatedUserID))
		v, _ = s.meta.Get(keyPropagatedUserID)
		assert.Equal(t, encoded, v)
	})

	t.Run("no-propagation", func(t *testing.T) {
		s := tr.newRootSpan("root", "test", "test")
		SetUser(s, id)
		s.Finish()
		_, ok := s.meta.Get(keyUserID)
		assert.True(t, ok)
		_, ok = s.meta.Get(keyPropagatedUserID)
		assert.False(t, ok)
		assert.False(t, s.context.trace.hasPropagatingTag(keyPropagatedUserID))
	})

	// This tests data races for trace.propagatingTags reads/writes through public API.
	// The Go data race detector should not complain when running the test with '-race'.
	t.Run("data-race", func(_ *testing.T) {
		wg := &sync.WaitGroup{}
		wg.Add(2)

		root := tr.newRootSpan("root", "test", "test")

		go func() {
			defer wg.Done()
			for range 10000 {
				SetUser(root, "test")
			}
		}()
		go func() {
			defer wg.Done()
			for range 10000 {
				tr.StartSpan("test", ChildOf(root.Context())).Finish()
			}
		}()

		// Finish root after children so pool recycling can't race child reads of the parent.
		wg.Wait()
		root.Finish()
	})
}

// BenchmarkTracerStackFrames tests the performance of taking stack trace.
func BenchmarkTracerStackFrames(b *testing.B) {
	tracer, _, _, stop, err := startTestTracer(b, WithSamplerRate(0))
	assert.Nil(b, err)
	defer stop()

	for b.Loop() {
		span := tracer.StartSpan("test")
		span.Finish(StackFrames(64, 0))
	}
}

func BenchmarkSingleSpanRetention(b *testing.B) {
	// Don't use b.Loop() here because it'll cause measurement artifacts.
	b.Run("no-rules", func(b *testing.B) {
		tracer, _, _, stop, err := startTestTracer(b, WithService("test_service"))
		assert.Nil(b, err)
		defer stop()
		tracer.config.internalConfig.SetFeatureFlags([]string{"discovery"}, internalconfig.OriginCode)
		tracer.config.sampler = NewRateSampler(0)
		testPrioritySampler(tracer).defaultRate = 0
		b.ResetTimer()
		for range b.N {
			span := tracer.StartSpan("name_1")
			for range 100 {
				child := tracer.StartSpan("name_2", ChildOf(span.context))
				child.Finish()
			}
			span.Finish()
		}
	})

	b.Run("with-rules/match-half", func(b *testing.B) {
		b.Setenv("DD_SPAN_SAMPLING_RULES", `[{"service": "test_*","name":"*_1", "sample_rate": 1.0, "max_per_second": 15.0}]`)
		tracer, _, _, stop, err := startTestTracer(b, WithService("test_service"))
		assert.Nil(b, err)
		defer stop()
		tracer.config.internalConfig.SetFeatureFlags([]string{"discovery"}, internalconfig.OriginCode)
		tracer.config.sampler = NewRateSampler(0)
		testPrioritySampler(tracer).defaultRate = 0
		b.ResetTimer()
		for range b.N {
			span := tracer.StartSpan("name_1")
			for range 50 {
				child := tracer.StartSpan("name_2", ChildOf(span.context))
				child.Finish()
			}
			for range 50 {
				child := tracer.StartSpan("name", ChildOf(span.context))
				child.Finish()
			}
			span.Finish()
		}
	})

	b.Run("with-rules/match-all", func(b *testing.B) {
		b.Setenv("DD_SPAN_SAMPLING_RULES", `[{"service": "test_*","name":"*_1", "sample_rate": 1.0, "max_per_second": 15.0}]`)
		tracer, _, _, stop, err := startTestTracer(b, WithService("test_service"))
		assert.Nil(b, err)
		defer stop()
		tracer.config.internalConfig.SetFeatureFlags([]string{"discovery"}, internalconfig.OriginCode)
		tracer.config.sampler = NewRateSampler(0)
		testPrioritySampler(tracer).defaultRate = 0
		b.ResetTimer()
		for range b.N {
			span := tracer.StartSpan("name_1")
			for range 100 {
				child := tracer.StartSpan("name_2", ChildOf(span.context))
				child.Finish()
			}
			span.Finish()
		}
	})
}

func BenchmarkSingleSpanRetentionSpanPool(b *testing.B) {
	// Don't use b.Loop() here because it'll cause measurement artifacts.
	b.Run("no-rules", func(b *testing.B) {
		tracer, _, _, stop, err := startTestTracer(b, WithService("test_service"), WithSpanPool(true))
		assert.Nil(b, err)
		defer stop()
		tracer.config.internalConfig.SetFeatureFlags([]string{"discovery"}, internalconfig.OriginCode)
		tracer.config.sampler = NewRateSampler(0)
		testPrioritySampler(tracer).defaultRate = 0
		b.ResetTimer()
		for range b.N {
			span := tracer.StartSpan("name_1")
			for range 100 {
				child := tracer.StartSpan("name_2", ChildOf(span.context))
				child.Finish()
			}
			span.Finish()
		}
	})

	b.Run("with-rules/match-half", func(b *testing.B) {
		b.Setenv("DD_SPAN_SAMPLING_RULES", `[{"service": "test_*","name":"*_1", "sample_rate": 1.0, "max_per_second": 15.0}]`)
		tracer, _, _, stop, err := startTestTracer(b, WithService("test_service"), WithSpanPool(true))
		assert.Nil(b, err)
		defer stop()
		tracer.config.internalConfig.SetFeatureFlags([]string{"discovery"}, internalconfig.OriginCode)
		tracer.config.sampler = NewRateSampler(0)
		testPrioritySampler(tracer).defaultRate = 0
		b.ResetTimer()
		for range b.N {
			span := tracer.StartSpan("name_1")
			for range 50 {
				child := tracer.StartSpan("name_2", ChildOf(span.context))
				child.Finish()
			}
			for range 50 {
				child := tracer.StartSpan("name", ChildOf(span.context))
				child.Finish()
			}
			span.Finish()
		}
	})

	b.Run("with-rules/match-all", func(b *testing.B) {
		b.Setenv("DD_SPAN_SAMPLING_RULES", `[{"service": "test_*","name":"*_1", "sample_rate": 1.0, "max_per_second": 15.0}]`)
		tracer, _, _, stop, err := startTestTracer(b, WithService("test_service"), WithSpanPool(true))
		assert.Nil(b, err)
		defer stop()
		tracer.config.internalConfig.SetFeatureFlags([]string{"discovery"}, internalconfig.OriginCode)
		tracer.config.sampler = NewRateSampler(0)
		testPrioritySampler(tracer).defaultRate = 0
		b.ResetTimer()
		for range b.N {
			span := tracer.StartSpan("name_1")
			for range 100 {
				child := tracer.StartSpan("name_2", ChildOf(span.context))
				child.Finish()
			}
			span.Finish()
		}
	})
}

func TestExecutionTraceSpanTagged(t *testing.T) {
	if rt.IsEnabled() {
		t.Skip("runtime execution tracing is already enabled")
	}

	if err := rt.Start(io.Discard); err != nil {
		t.Fatal(err)
	}
	// Ensure we unconditionally stop tracing. It's safe to call this
	// multiple times.
	defer rt.Stop()

	tracer, _, _, stop, err := startTestTracer(t)
	assert.Nil(t, err)
	defer stop()

	tracedSpan := tracer.StartSpan("traced")
	tracedSpan.Finish()

	partialSpan := tracer.StartSpan("partial")

	rt.Stop()

	partialSpan.Finish()

	untracedSpan := tracer.StartSpan("untraced")
	untracedSpan.Finish()

	v, _ := tracedSpan.meta.Get("go_execution_traced")
	assert.Equal(t, v, "yes")
	v, _ = partialSpan.meta.Get("go_execution_traced")
	assert.Equal(t, v, "partial")
	assert.False(t, untracedSpan.meta.Has("go_execution_traced"))
}

func wasteA(d time.Duration) {
	start := time.Now()
	i := 0
	for start.Add(d).Before(time.Now()) {
		_ = fmt.Sprintf("waste %d", i)
	}
}

func wasteB(d time.Duration) {
	start := time.Now()
	i := 0
	for start.Add(d).Before(time.Now()) {
		_ = fmt.Sprintf("waste %d", i)
	}
}

func wasteC(d time.Duration) {
	start := time.Now()
	i := 0
	for start.Add(d).Before(time.Now()) {
		_ = fmt.Sprintf("waste %d", i)
	}
}

func TestPprofLabels(t *testing.T) {
	if err := Start(
		WithProfilerCodeHotspots(false),
		WithProfilerEndpoints(false),
	); err != nil {
		t.Fatal(err)
	}
	defer Stop()
	pprof.Do(context.Background(), pprof.Labels("foo", "bar"), func(ctx context.Context) {
		wasteA(time.Second)
		var span *Span
		pprof.Do(ctx, pprof.Labels("foo", "baz"), func(ctx context.Context) {
			span, _ = StartSpanFromContext(ctx, "myoperation")
			wasteB(time.Second)
		})
		span.Finish()
		wasteC(time.Second)
	})
}

// TestApplyPPROFLabelsTraceID verifies that profiling features do not emit the
// AppSec-only "trace id" label. "span id" stays hotspots-only, "trace endpoint"
// stays endpoints-only, and nothing is emitted when no feature is enabled.
func TestApplyPPROFLabelsTraceID(t *testing.T) {
	// WithAppSecEnabled(false) disables AppSec so the code-hotspots and endpoints
	// gates can be tested deterministically; assert the global state to be safe.
	tr, err := newTracer(WithAppSecEnabled(false))
	require.NoError(t, err)
	defer tr.Stop()
	require.False(t, appsec.Enabled(), "appsec must be off for the deterministic gating cases")

	span := tr.StartSpan("web.request", ResourceName("/things"), SpanType(ext.SpanTypeWeb))
	defer span.Finish()

	spanID := strconv.FormatUint(span.spanID, 10)

	// apply resets the label context and (re)applies the labels for snap.
	apply := func(snap internalconfig.SpanStartSnapshot) context.Context {
		span.pprofCtxActive = nil
		tr.applyPPROFLabels(context.Background(), span, snap)
		return span.pprofCtxActive
	}
	present := func(t *testing.T, ctx context.Context, key, want string) {
		t.Helper()
		got, ok := pprof.Label(ctx, key)
		require.Truef(t, ok, "label %q should be present", key)
		require.Equalf(t, want, got, "value of label %q", key)
	}
	absent := func(t *testing.T, ctx context.Context, keys ...string) {
		t.Helper()
		for _, key := range keys {
			_, ok := pprof.Label(ctx, key)
			require.Falsef(t, ok, "label %q should be absent", key)
		}
	}

	t.Run("hotspots", func(t *testing.T) {
		ctx := apply(internalconfig.SpanStartSnapshot{ProfilerHotspotsEnabled: true})
		require.NotNil(t, ctx)
		present(t, ctx, traceprof.SpanID, spanID)
		absent(t, ctx, traceprof.TraceID, traceprof.TraceEndpoint, legacyLocalRootSpanIDLabel)
	})
	t.Run("endpoints-only", func(t *testing.T) {
		ctx := apply(internalconfig.SpanStartSnapshot{ProfilerEndpoints: true})
		require.NotNil(t, ctx)
		present(t, ctx, traceprof.TraceEndpoint, "/things")
		absent(t, ctx, traceprof.TraceID, traceprof.SpanID, legacyLocalRootSpanIDLabel)
	})
	t.Run("hotspots and endpoints", func(t *testing.T) {
		ctx := apply(internalconfig.SpanStartSnapshot{ProfilerHotspotsEnabled: true, ProfilerEndpoints: true})
		require.NotNil(t, ctx)
		present(t, ctx, traceprof.SpanID, spanID)
		present(t, ctx, traceprof.TraceEndpoint, "/things")
		absent(t, ctx, traceprof.TraceID, legacyLocalRootSpanIDLabel)
	})
	t.Run("none", func(t *testing.T) {
		require.Nil(t, apply(internalconfig.SpanStartSnapshot{}))
	})
}

// legacyLocalRootSpanIDLabel is the pprof label removed by #5087. It is spelled
// out here so the tests fail if it is ever reintroduced.
const legacyLocalRootSpanIDLabel = "local root span id"

// TestApplyPPROFLabelsTraceIDFormat pins the wire format of the "trace id"
// label against a known 128-bit trace ID: 32 lowercase hexadecimal characters,
// zero-padded, and identical for every span of the trace.
func TestApplyPPROFLabelsTraceIDFormat(t *testing.T) {
	tr, err := newTracer()
	require.NoError(t, err)
	defer tr.Stop()

	for _, tc := range []struct {
		name  string
		upper uint64
		lower uint64
		want  string
	}{
		{name: "letters", upper: 0xabcdef0123456789, lower: 0xfedcba9876543210, want: "abcdef0123456789fedcba9876543210"},
		{name: "zero padded", upper: 0, lower: 1, want: "0000000000000000" + "0000000000000001"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := tr.StartSpan("web.request")
			defer root.Finish()
			root.context.traceID.SetUpper(tc.upper)
			root.context.traceID.SetLower(tc.lower)
			root.context.traceID.cacheHex()

			child := tr.StartSpan("child", ChildOf(root.context))
			defer child.Finish()

			require.Equal(t, tc.want, root.context.traceID.HexEncoded())
			require.Equal(t, tc.want, child.context.traceID.HexEncoded(), "the whole trace shares one trace ID")
			require.Equal(t, strings.ToLower(tc.want), root.context.traceID.HexEncoded(), "must be lowercase hex")
			require.Len(t, root.context.traceID.HexEncoded(), 32)
		})
	}
}

// TestApplyPPROFLabelsTraceIDAppSec covers the AppSec half of the gating matrix
// end to end: "trace id" is emitted for every AppSec configuration, while
// "span id" and "trace endpoint" stay bound to their own profiler features.
func TestApplyPPROFLabelsTraceIDAppSec(t *testing.T) {
	for _, tc := range []struct {
		name      string
		hotspots  bool
		endpoints bool
	}{
		{name: "appsec only"},
		{name: "appsec and hotspots", hotspots: true},
		{name: "appsec and endpoints", endpoints: true},
		{name: "appsec and hotspots and endpoints", hotspots: true, endpoints: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, Start(
				WithAppSecEnabled(true),
				WithProfilerCodeHotspots(tc.hotspots),
				WithProfilerEndpoints(tc.endpoints),
			))
			defer Stop()
			if !appsec.Enabled() {
				t.Skip("appsec is not enabled on this platform; skipping appsec pprof label test")
			}

			span := StartSpan("web.request", ResourceName("/things"), SpanType(ext.SpanTypeWeb))
			defer span.Finish()

			ctx := span.pprofCtxActive
			require.NotNil(t, ctx)

			traceID, ok := pprof.Label(ctx, traceprof.TraceID)
			require.True(t, ok, "trace id must be present whenever appsec is enabled")
			require.Equal(t, span.context.TraceID(), traceID)
			require.Len(t, traceID, 32)

			spanID, ok := pprof.Label(ctx, traceprof.SpanID)
			require.Equalf(t, tc.hotspots, ok, "span id presence must follow code hotspots")
			if tc.hotspots {
				require.Equal(t, strconv.FormatUint(span.spanID, 10), spanID)
			}

			endpoint, ok := pprof.Label(ctx, traceprof.TraceEndpoint)
			require.Equalf(t, tc.endpoints, ok, "trace endpoint presence must follow endpoint profiling")
			if tc.endpoints {
				require.Equal(t, "/things", endpoint)
			}

			_, ok = pprof.Label(ctx, legacyLocalRootSpanIDLabel)
			require.False(t, ok, "the local root span id label was removed")
		})
	}
}

// TestSetResourceNameDoesNotLeakEndpointLabel verifies that overriding the
// resource name only relabels "trace endpoint" when endpoint profiling is on.
// AppSec also populates pprofCtxActive, which must not imply endpoint labels.
func TestSetResourceNameDoesNotLeakEndpointLabel(t *testing.T) {
	require.NoError(t, Start(
		WithAppSecEnabled(true),
		WithProfilerCodeHotspots(false),
		WithProfilerEndpoints(false),
	))
	defer Stop()
	if !appsec.Enabled() {
		t.Skip("appsec is not enabled on this platform; skipping appsec endpoint leak test")
	}

	span := StartSpan("web.request", SpanType(ext.SpanTypeWeb))
	defer span.Finish()
	require.NotNil(t, span.pprofCtxActive, "appsec labels the span")

	span.SetTag(ext.ResourceName, "/updated")

	_, ok := pprof.Label(span.pprofCtxActive, traceprof.TraceEndpoint)
	require.False(t, ok, "endpoint profiling is disabled, so no endpoint label may be added")
}

// publishingSampler emulates a custom Sampler that publishes each span to
// another goroutine. StartSpan must apply the pprof labels before invoking
// Sample; once Sample returns, any further write to the span races with that
// reader.
type publishingSampler struct {
	t       *testing.T
	readers sync.WaitGroup
}

// Sample emulates a custom Sampler that publishes the span to another
// goroutine. StartSpan invokes it after the span context is built, so the
// reader it starts overlaps with the remainder of StartSpan.
func (s *publishingSampler) Sample(span *Span) bool {
	// The pprof labels must already be applied here. StartSpan calls
	// applyPPROFLabels before the sampler precisely so that a custom Sampler
	// cannot observe (or publish) a span whose labels are still missing. This
	// fails if those two calls are ever reordered.
	if ctx := span.pprofCtxActive; ctx == nil {
		s.t.Error("pprof labels were not applied before sampling")
	} else if got, ok := pprof.Label(ctx, traceprof.TraceID); !ok {
		s.t.Error(`"trace id" pprof label was not applied before sampling`)
	} else if want := span.context.traceID.HexEncoded(); got != want {
		s.t.Errorf(`"trace id" pprof label = %q, want %q`, got, want)
	}
	// The hex cache must already be finalized here: everything after this point
	// runs concurrently with the reader below, so a later write would race.
	if got := span.context.traceID.hexEncoded; len(got) != 32 {
		s.t.Errorf("hex cache = %q at sampler time, want it finalized to 32 characters", got)
	}
	s.readers.Go(func() {
		for range 200 {
			if got := span.Context().TraceID(); len(got) != 32 {
				s.t.Errorf("trace id = %q, want 32 hex characters", got)
			}
		}
	})
	return true
}

// TestApplyPPROFLabelsBeforeSampleAndNoCacheWriteAfterPublish verifies two
// things about the AppSec "trace id" label: that StartSpan applies it before it
// hands the span to the sampler, and that it needs no further write once the
// span is published. Under -race, such a write would collide with the
// concurrent TraceID() reads started from Sample.
func TestApplyPPROFLabelsBeforeSampleAndNoCacheWriteAfterPublish(t *testing.T) {
	sampler := &publishingSampler{t: t}
	require.NoError(t, Start(
		WithAppSecEnabled(true),
		WithProfilerCodeHotspots(false),
		WithProfilerEndpoints(false),
		WithSampler(sampler),
	))
	defer Stop()
	if !appsec.Enabled() {
		t.Skip("appsec is not enabled on this platform; skipping appsec-only pprof label race test")
	}

	for range 64 {
		StartSpan("web.request").Finish()
	}
	sampler.readers.Wait()
}

// TestNewSpanContextInheritsTraceIDHexCache verifies that a child context reuses
// its parent's trace ID hex cache instead of re-encoding it, so a whole trace
// pays a single hex allocation.
func TestNewSpanContextInheritsTraceIDHexCache(t *testing.T) {
	tr, err := newTracer(WithAppSecEnabled(false))
	require.NoError(t, err)
	defer tr.Stop()

	// Extracted contexts finalize the hex cache, so the parent starts warm.
	parent, err := tr.Extract(TextMapCarrier{
		DefaultTraceIDHeader:  "1234",
		DefaultParentIDHeader: "5678",
	})
	require.NoError(t, err)
	want := parent.traceID.hexEncoded
	require.Len(t, want, 32)

	child := tr.StartSpan("child", ChildOf(parent))
	defer child.Finish()
	require.Equal(t, want, child.context.traceID.hexEncoded, "child must inherit the parent hex cache")
}

func TestNoopTracerStartSpan(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("Failed to create pipe: %v", err)
	}

	undo := log.UseLogger(customLogger{l: llog.New(w, "", llog.LstdFlags)})
	defer undo()

	defer log.SetLevel(log.GetLevel())
	log.SetLevel(log.LevelDebug)

	StartSpan("abcd")

	w.Close()
	var buf bytes.Buffer
	buf.ReadFrom(r)

	log := buf.String()
	expected := "Tracer must be started before starting a span"
	assert.Contains(t, log, expected)
}

type customLogger struct{ l *llog.Logger }

func (c customLogger) Log(msg string) {
	c.l.Print(msg)
}

// TestEmptyChunksNotSent verifies that empty trace chunks are not
// sent to the trace writer when P0 dropping and stats computation are enabled.
func TestEmptyChunksNotSent(t *testing.T) {
	assert := assert.New(t)

	// Use the same setup as the working "dropped_stats" test but add stats computation
	tracer, transport, _, stop, err := startTestTracer(t, WithStatsComputation(true), WithService("test_service"))
	assert.NoError(err)
	defer stop()

	tracer.config.internalConfig.SetStatsComputationEnabled(true, internalconfig.OriginCode)
	testPrioritySampler(tracer).defaultRate = 0

	span := tracer.StartSpan("name_1")
	child := tracer.StartSpan("name_2", ChildOf(span.Context()))
	child.Finish()
	span.Finish()

	tracer.Flush()

	traces := transport.Traces()
	assert.Empty(traces, "No traces should be sent when all spans are dropped")

	assert.Equal(decisionNone, span.context.trace.samplingDecision)
}

// TestOTelBridgeP0StatsAndErrorRescue verifies the full pipeline for spans
// created under an unsampled OTel parent (P0 via FromGenericCtx).
//
// With client-side stats enabled (the v2 default), the tracer's concentrator
// should compute stats from P0 spans regardless of the sampling decision.
// Additionally, if an error span is present, the keep() CAS should rescue
// the trace and the payload should be sent to the agent.
func TestOTelBridgeP0StatsAndErrorRescue(t *testing.T) {
	t.Run("p0_dropped_stats_computed", func(t *testing.T) {
		// Unsampled OTel parent, no errors: the trace payload should be
		// dropped (P0 + canDropP0s), but stats should still be computed
		// by the concentrator from the finished spans.
		trc, transport, _, stop, err := startTestTracer(t,
			WithStatsComputation(true),
			WithService("test_service"),
		)
		require.NoError(t, err)

		// Build a SpanContext that simulates an unsampled OTel parent.
		dropPri := float64(ext.PriorityAutoReject)
		otelParent := FromGenericCtx(&otelBridgeCtx{
			decision: uint32(decisionDrop),
			priority: &dropPri,
		})

		span := trc.StartSpan("http.server.request", ChildOf(otelParent))
		span.Finish()
		stop()

		// Trace payload should be empty: P0 with no error rescue.
		traces := transport.Traces()
		assert.Empty(t, traces, "P0 trace without errors should not be sent as a payload")

		// Stats should have been computed by the concentrator.
		stats := transport.Stats()
		require.NotEmpty(t, stats, "concentrator should have produced stats from the P0 span")
		found := false
		for _, sp := range stats {
			for _, bucket := range sp.Stats {
				for _, group := range bucket.Stats {
					if group.Name == "http.server.request" {
						found = true
					}
				}
			}
		}
		assert.True(t, found,
			"stats should contain an entry for the 'http.server.request' operation")
	})

	t.Run("p0_error_rescued", func(t *testing.T) {
		// Unsampled OTel parent, but an error span is present: keep() should
		// CAS(decisionNone -> decisionKeep), rescuing the trace.
		trc, transport, flush, stop, err := startTestTracer(t,
			WithStatsComputation(true),
			WithService("test_service"),
		)
		require.NoError(t, err)

		dropPri := float64(ext.PriorityAutoReject)
		otelParent := FromGenericCtx(&otelBridgeCtx{
			decision: uint32(decisionDrop),
			priority: &dropPri,
		})

		span := trc.StartSpan("http.server.request", ChildOf(otelParent))
		span.SetTag(ext.Error, true)
		span.Finish()
		flush(1)
		stop()

		traces := transport.Traces()
		require.Len(t, traces, 1, "error span should rescue the P0 trace")
		assert.Equal(t, "http.server.request", traces[0][0].name)
		assert.Equal(t, decisionKeep, span.context.trace.samplingDecision,
			"keep() CAS should have flipped samplingDecision to decisionKeep")
	})

	t.Run("p0_sent_when_stats_disabled", func(t *testing.T) {
		// When client-side stats are disabled (DD_TRACE_STATS_COMPUTATION_ENABLED=false),
		// canDropP0s() returns false and P0 traces must be sent to the agent so
		// it can compute stats from them. This is the path that broke for OTel
		// bridge spans before the fix: samplingDecision was hard-set to
		// decisionDrop, so the trace was never sent regardless of canDropP0s.
		trc, transport, flush, stop, err := startTestTracer(t,
			WithStatsComputation(false),
			WithService("test_service"),
		)
		require.NoError(t, err)

		dropPri := float64(ext.PriorityAutoReject)
		otelParent := FromGenericCtx(&otelBridgeCtx{
			decision: uint32(decisionDrop),
			priority: &dropPri,
		})

		span := trc.StartSpan("http.server.request", ChildOf(otelParent))
		span.Finish()
		flush(1)
		stop()

		// With stats disabled the tracer must keep all traces (even P0) so
		// the agent can compute stats server-side.
		traces := transport.Traces()
		require.Len(t, traces, 1,
			"P0 trace should be sent when client-side stats are disabled")
		assert.Equal(t, "http.server.request", traces[0][0].name)
		assert.Equal(t, decisionKeep, span.context.trace.samplingDecision,
			"samplingDecision should be decisionKeep when canDropP0s is false")
	})
}

// otelBridgeCtx simulates a span context from the OTel bridge with a
// configurable sampling decision and priority. It implements
// spanContextWithSamplingDecision but NOT spanContextV1Adapter, matching
// the interface that otelCtxToDDCtx provides in production.
type otelBridgeCtx struct {
	decision uint32
	priority *float64
}

func (c *otelBridgeCtx) SpanID() uint64                              { return 1 }
func (c *otelBridgeCtx) TraceID() string                             { return "1" }
func (c *otelBridgeCtx) TraceIDBytes() [16]byte                      { var b [16]byte; b[15] = 1; return b }
func (c *otelBridgeCtx) TraceIDLower() uint64                        { return 1 }
func (c *otelBridgeCtx) ForeachBaggageItem(_ func(k, v string) bool) {}
func (c *otelBridgeCtx) SamplingDecision() uint32                    { return c.decision }
func (c *otelBridgeCtx) Priority() *float64                          { return c.priority }

func TestPPROFLabelRootSpanRace(t *testing.T) {
	tracer, _, _, stop, err := startTestTracer(t)
	assert.NoError(t, err)
	defer stop()
	parent := tracer.StartSpan("parent")
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 1000 {
			tracer.StartSpan("child", ChildOf(parent.Context()))
		}
	})
	wg.Go(func() {
		for range 1000 {
			parent.SetTag(ext.ResourceName, "x")
		}
	})
	wg.Wait()
}

func TestExecTraceLargeTaskNameRegression(t *testing.T) {
	if rt.IsEnabled() {
		t.Skip("execution tracing is already enabled")
	}
	rt.Start(io.Discard)
	defer rt.Stop()

	Start()
	defer Stop()

	// Create a string big enough that in practice the execution tracer will
	// crash if we try to use it as a task name
	var b strings.Builder
	for range 160000 {
		b.WriteByte('a')
	}

	s := StartSpan("test", ResourceName(b.String()))
	s.Finish()
}

// Test a v2 regression where the global service name is removed if the tracer is started more than once.
func TestTracerStartMultipleTimesGlobalService(t *testing.T) {
	prev := globalconfig.ServiceName()
	t.Cleanup(func() {
		globalconfig.SetServiceName(prev)
	})

	err := Start()
	require.NoError(t, err)
	defer Stop()

	err = Start(WithService("global_service"))
	require.NoError(t, err)

	assert.Equal(t, "global_service", globalconfig.ServiceName())
}

func TestNewUnstartedTracerDDAgentHostNotFound(t *testing.T) {
	t.Setenv("DD_AGENT_HOST", "ddapm-test-agent-c07208")
	_, err := newUnstartedTracer()
	assert.NoError(t, err)
}

func TestTracerTwiceStartRuntimeMetrics(t *testing.T) {
	// This checks that starting the tracer twice properly shuts down the
	// previous tracer, specifically the runtime metrics emitter.
	tp := new(log.RecordLogger)
	err := Start(WithLogger(tp))
	require.NoError(t, err)
	err = Start(WithLogger(tp))
	require.NoError(t, err)
	Stop()

	// log.Error output is buffered until flushed; without this the assertion
	// below could never observe the message.
	log.Flush()

	// Check that runtime metrics emitters lifetimes did not overlap.
	for _, logMsg := range tp.Logs() {
		assert.NotContains(t, logMsg, "runtimemetrics has already been started")
	}
}

// TestTracerStartRuntimeMetricsAlreadyStartedElsewhere covers a process where
// another component already runs a runtime metrics emitter. Only one emitter
// may run per process, so the tracer cannot start its own and logs a warning
// instead of an error.
func TestTracerStartRuntimeMetricsAlreadyStartedElsewhere(t *testing.T) {
	other, err := runtimemetrics.NewEmitter(&statsd.NoOpClientDirect{}, nil)
	require.NoError(t, err)
	t.Cleanup(other.Stop)

	tp := new(log.RecordLogger)
	require.NoError(t, Start(WithLogger(tp)))
	defer Stop()

	tr, ok := getGlobalTracer().(*tracer)
	require.True(t, ok)
	assert.Nil(t, tr.runtimeMetrics)

	log.Flush()
	var found bool
	for _, logMsg := range tp.Logs() {
		if !strings.Contains(logMsg, "Failed to enable runtime metrics v2") {
			continue
		}
		found = true
		assert.Contains(t, logMsg, "WARN")
		assert.NotContains(t, logMsg, "ERROR")
		assert.Contains(t, logMsg, "another runtime metrics emitter is already running in this process")
		assert.Contains(t, logMsg, "err=runtimemetrics has already been started")
	}
	assert.True(t, found, "expected the runtime metrics v2 warning")
}

// TestTracerTwiceStartRemoteConfig tests how RC behaves during tracer restarts.
func TestTracerTwiceStartRemoteConfig(t *testing.T) {
	rcOpt := withAgentRemoteConfig(t)
	defer Stop()

	err := Start(rcOpt)
	require.NoError(t, err)
	err = remoteconfig.RegisterProduct("testing")
	require.NoError(t, err)

	// "testing" should be present and RC is active
	got, err := remoteconfig.HasProduct("testing")
	require.True(t, got)
	require.NoError(t, err)

	err = Start(rcOpt)
	require.NoError(t, err)
	got, err = remoteconfig.HasProduct("testing")
	require.False(t, got)
	require.NoError(t, err)

	Stop()
	// This should be noop.
	Stop()
}

func TestTracerConcurrentStartStop(t *testing.T) {
	const iterations = 100
	var wg sync.WaitGroup

	t.Setenv("DD_REMOTE_CONFIG_POLL_INTERVAL_SECONDS", "0.01") // Set aggresive poll interval
	rcOpt := withAgentRemoteConfig(t)                          // create mock server once, reuse in loop
	defer Stop()

	// Goroutine 1: Continuously start the tracer
	wg.Go(func() {
		for range iterations {
			Start(rcOpt)
		}
	})

	// Goroutine 2: Continuously stop the tracer
	wg.Go(func() {
		for range iterations {
			Stop()
		}
	})

	// Wait for both goroutines to complete
	wg.Wait()

	// Ensure the tracer is stopped before proceeding
	Stop()

	// Now verify that starting the tracer enables remote config
	err := Start(rcOpt)
	require.NoError(t, err)

	// Register a remote config product
	err = remoteconfig.RegisterProduct("testing")
	require.NoError(t, err)

	// Verify that remote config is active and product is registered
	got, err := remoteconfig.HasProduct("testing")
	require.NoError(t, err)
	require.True(t, got, "remote config should be active after Start()")

	// Now stop the tracer and verify remote config is disabled
	Stop()

	// After Stop(), remote config should be disabled
	// Attempting to check for the product should indicate it's not available
	got, err = remoteconfig.HasProduct("testing")
	require.ErrorIs(t, err, remoteconfig.ErrClientNotStarted)
	require.False(t, got, "remote config should be disabled after Stop()")
}

func TestStartSpanFromPropagatedContext(t *testing.T) {
	tracer, _, _, stop, err := startTestTracer(t)
	assert.NoError(t, err)
	defer stop()

	root := tracer.StartSpan("root")
	root.Finish()

	t.Run("with parent", func(t *testing.T) {
		carrier := TextMapCarrier(map[string]string{})
		err = Inject(root.Context(), carrier)
		assert.NoError(t, err)

		ctx := context.Background()
		span, newCtx := StartSpanFromPropagatedContext(ctx, "child", carrier)
		assert.Equal(t, root.traceID, span.traceID)
		assert.Equal(t, root.spanID, span.parentID)
		ctxSpan, ok := SpanFromContext(newCtx)
		assert.True(t, ok)
		assert.Equal(t, span, ctxSpan)
	})
	t.Run("no parent", func(t *testing.T) {
		ctx := context.Background()
		span, newCtx := StartSpanFromPropagatedContext(ctx, "child", TextMapCarrier(map[string]string{}))
		assert.NotNil(t, span)
		ctxSpan, ok := SpanFromContext(newCtx)
		assert.True(t, ok)
		assert.Equal(t, span, ctxSpan)
		assert.Equal(t, uint64(0), span.parentID)
	})
	t.Run("span links preservation", func(t *testing.T) {
		carrier := TextMapCarrier(map[string]string{})
		err = Inject(root.Context(), carrier)
		assert.NoError(t, err)

		link := SpanLink{TraceID: 0x1234, SpanID: 0x5678}
		span, _ := StartSpanFromPropagatedContext(context.Background(), "child-with-links", carrier, WithSpanLinks([]SpanLink{link}))
		assert.Equal(t, root.spanID, span.parentID)
		assert.Contains(t, span.spanLinks, link)
	})
	t.Run("options merging", func(t *testing.T) {
		carrier := TextMapCarrier(map[string]string{})
		err = Inject(root.Context(), carrier)
		assert.NoError(t, err)

		span, _ := StartSpanFromPropagatedContext(context.Background(), "child-with-tags", carrier, Tag("custom.tag", "hello"))
		assert.Equal(t, root.spanID, span.parentID)
		v, _ := span.meta.Get("custom.tag")
		assert.Equal(t, "hello", v)
	})
	t.Run("http headers carrier", func(t *testing.T) {
		httpCarrier := HTTPHeadersCarrier{}
		err = Inject(root.Context(), httpCarrier)
		assert.NoError(t, err)

		span, _ := StartSpanFromPropagatedContext(context.Background(), "child-http", httpCarrier)
		assert.Equal(t, root.traceID, span.traceID)
		assert.Equal(t, root.spanID, span.parentID)
	})
}

func BenchmarkStartSpanFromPropagatedContext(b *testing.B) {
	tracer, _, _, stop, err := startTestTracer(b)
	assert.NoError(b, err)
	defer stop()

	root := tracer.StartSpan("root")
	root.Finish()

	carrier := TextMapCarrier(map[string]string{})
	err = Inject(root.Context(), carrier)
	assert.NoError(b, err)

	b.ResetTimer()
	for b.Loop() {
		_, _ = StartSpanFromPropagatedContext(context.Background(), "child", carrier)
	}
}

type spanStartBenchKey int

type spanStartInput struct {
	name string
	opts []StartSpanOption
}

// BenchmarkSpanStart drives spanStart with a weighted mix of inputs.
//
// Input classes:
//   - 60% child spans started from a deep context chain (StartSpanFromContext
//     style: ChildOf + withContext). The chain alternates spanCtx and
//     context.WithValue nodes 24 levels deep with a cancelCtx in the middle.
//     No LLM span is in the chain, so a lookup for one walks the whole chain.
//     The parent has a sampling priority.
//   - 25% tag-heavy child spans on the same deep chain with 10-14 string Tag
//     options, so the span meta map holds more than 8 entries.
//   - 15% root spans (no parent, background context, 3-4 tags).
//
// Parents are recreated on each pool regeneration so trace.spans does not grow
// without bound.
func BenchmarkSpanStart(b *testing.B) {
	const poolSize = 1000
	var shared traceinternal.SpanAttributes

	newParent := func() (*Span, context.Context) {
		root, _, _ := spanStart("http.request", &shared, false, ServiceName("metrics-querier"))
		root.context.setSamplingPriority(1, 0)
		ctx := context.Background()
		for d := range 24 {
			if d == 12 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				defer cancel()
			}
			ctx = context.WithValue(ctx, spanStartBenchKey(d), d)
			ctx = &spanCtx{Context: ctx, span: root, snapshot: root.context}
		}
		return root, ctx
	}

	genPool := func() []spanStartInput {
		parent, deep := newParent()
		pool := make([]spanStartInput, poolSize)
		for i := range pool {
			switch r := i % 20; {
			case r < 12:
				pool[i] = spanStartInput{name: "query.execute", opts: []StartSpanOption{
					ChildOf(parent.context), withContext(deep),
					ResourceName(fmt.Sprintf("q%d", i%37)),
					Tag("org_id", "o"),
					Tag(ext.Component, "metrics"),
				}}
			case r < 17:
				opts := []StartSpanOption{ChildOf(parent.context), withContext(deep),
					ServiceName("metrics-querier"), SpanType("db"), ResourceName("fetch")}
				for k := range 10 + i%5 {
					opts = append(opts, Tag(fmt.Sprintf("tag.%d", k), "v"))
				}
				opts = append(opts, Measured())
				pool[i] = spanStartInput{name: "storage.fetch", opts: opts}
			default:
				pool[i] = spanStartInput{name: "grpc.server", opts: []StartSpanOption{
					ServiceName("metrics-querier"), ResourceName("/Query"),
					SpanType("rpc"), Tag("peer", "x"),
				}}
			}
		}
		return pool
	}

	pool := genPool()
	i := 0
	b.ReportAllocs()
	for b.Loop() {
		if i == poolSize {
			b.StopTimer()
			pool = genPool()
			i = 0
			b.StartTimer()
		}
		spanStart(pool[i].name, &shared, false, pool[i].opts...)
		i++
	}
}
