// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package tracer

import (
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	tinternal "github.com/DataDog/dd-trace-go/v2/ddtrace/tracer/internal"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/errortrace"
	sharedinternal "github.com/DataDog/dd-trace-go/v2/internal"
	internalconfig "github.com/DataDog/dd-trace-go/v2/internal/config"
	"github.com/DataDog/dd-trace-go/v2/internal/goruntimetest"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
	"github.com/DataDog/dd-trace-go/v2/internal/samplernames"
	"github.com/DataDog/dd-trace-go/v2/internal/stacktrace"
	"github.com/DataDog/dd-trace-go/v2/internal/statsdtest"
	"github.com/DataDog/dd-trace-go/v2/internal/telemetry"
	"github.com/DataDog/dd-trace-go/v2/internal/telemetry/telemetrytest"
	"github.com/DataDog/dd-trace-go/v2/internal/traceprof"

	"github.com/DataDog/datadog-agent/pkg/obfuscate"
	"github.com/DataDog/datadog-go/v5/statsd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newSpan creates a new span. This is a low-level function, required for testing and advanced usage.
// Most of the time one should prefer the Tracer NewRootSpan or NewChildSpan methods.
func newSpan(name, service, resource string, spanID, traceID, parentID uint64) *Span {
	span := &Span{
		name:     name,
		service:  service,
		resource: resource,
		meta:     tinternal.NewSpanMetaFromMap(map[string]string{}),
		metrics:  map[string]float64{},
		spanID:   spanID,
		traceID:  traceID,
		parentID: parentID,
		start:    now(),
	}
	span.context = newSpanContext(span, nil)
	// Production spans get their snapshot populated by tracer.StartSpan after
	// all mutations. Test helpers bypass that path, so populate it here so the
	// span can act as a parent for child spans built via tracer.StartSpan.
	span.context.setSpanSnapshot(span.spanSnapshot())
	return span
}

// newBasicSpan is the OpenTracing Span constructor
func newBasicSpan(operationName string) *Span {
	return newSpan(operationName, "", "", 0, 0, 0)
}

func TestSpanAsMap(t *testing.T) {
	assertions := assert.New(t)
	for _, tt := range []struct {
		name string
		span *Span
		want any
	}{
		{
			name: "basic",
			span: newBasicSpan("my.op"),
			want: "my.op",
		},
		{
			name: "nil span",
			span: nil,
			want: nil,
		},
	} {
		t.Run(tt.name, func(_ *testing.T) {
			assertions.Equal(tt.want, tt.span.AsMap()[ext.SpanName])
		})
	}
}

func TestNilSpan(t *testing.T) {
	assertions := assert.New(t)
	var (
		span *Span
		ctx  = span.Context()
	)
	// nil span should return a nil context
	assertions.Nil(ctx)
	assertions.Equal(TraceIDZero, ctx.TraceID())
	assertions.Equal([16]byte{}, ctx.TraceIDBytes())
	assertions.Equal(uint64(0), ctx.TraceIDLower())
	assertions.Equal(uint64(0), ctx.SpanID())
	sp, ok := ctx.SamplingPriority()
	assertions.Equal(0, sp)
	assertions.Equal(false, ok)
	// calls on nil span should be no-op
	assertions.Nil(span.Root())
	span.SetBaggageItem("key", "value")
	if v := span.BaggageItem("key"); v != "" {
		t.Errorf("expected empty string, got %s", v)
	}
	span.SetTag("key", "value")
	if v := span.AsMap()["key"]; v != nil {
		t.Errorf("expected nil, got %s", v)
	}
	span.SetUser("user")
	assertions.Nil(span.StartChild("child"))
	span.Finish()
}

func TestSpanBaggage(t *testing.T) {
	assert := assert.New(t)

	span := newBasicSpan("web.request")
	span.SetBaggageItem("key", "value")
	assert.Equal("value", span.BaggageItem("key"))
}

func TestSpanContext(t *testing.T) {
	assert := assert.New(t)

	span := newBasicSpan("web.request")
	assert.NotNil(span.Context())
}

func BenchmarkAddLink(b *testing.B) {
	rootSpan := newSpan("root", "service", "res", 123, 456, 0)
	spanContext := newSpanContext(rootSpan, nil)
	attrs := map[string]string{"key1": "val1"}
	link := SpanLink{
		TraceID:     spanContext.TraceIDLower(),
		TraceIDHigh: spanContext.TraceIDUpper(),
		SpanID:      spanContext.SpanID(),
		Attributes:  attrs,
	}

	b.ResetTimer()
	for b.Loop() {
		rootSpan.AddLink(link)
	}
}

func TestSpanOperationName(t *testing.T) {
	assert := assert.New(t)

	span := newBasicSpan("web.request")
	span.SetOperationName("http.request")
	assert.Equal("http.request", span.name)
}

func TestSpanFinish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		wait := time.Millisecond * 2
		tracer, _, err := bootstrapInspectableTracer(t)
		assert.NoError(err)
		span := newRootSpan(tracer, "pylons.request", "pylons", "/")

		// the finish should set finished and the duration
		time.Sleep(wait) // instant: fake clock advances 2ms
		span.Finish()
		assert.GreaterOrEqual(span.duration, int64(wait)) // fake clock is exact, so duration == wait
		assert.True(span.finished)
	})
}

func TestSpanFinishTwice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		wait := time.Millisecond * 2

		tracer, agent, err := bootstrapInspectableTracer(t)
		assert.NoError(err)

		// the finish must be idempotent
		span := newRootSpan(tracer, "pylons.request", "pylons", "/")
		time.Sleep(wait) // instant: fake clock advances 2ms
		span.Finish()
		tracer.Flush()

		// check that the span does not have any span links serialized
		// spans don't have span links by default and they are serialized in the meta map
		// as part of the Finish call
		_, spanLinksStr := getMeta(span, "_dd.span_links")
		assert.False(spanLinksStr)

		// manipulate the span
		span.AddLink(SpanLink{
			TraceID: span.traceID,
			SpanID:  span.spanID,
			Attributes: map[string]string{
				"manual.keep": "true",
			},
		})

		previousDuration := span.duration
		time.Sleep(wait) // instant: fake clock advances 2ms
		span.Finish()
		tracer.Flush()

		assert.Equal(previousDuration, span.duration)
		_, spanLinksStr = getMeta(span, "_dd.span_links")
		assert.False(spanLinksStr)
		assert.Equal(1, agent.CountSpans())
	})
}

func TestSpanFinishNilOption(t *testing.T) {
	assert := assert.New(t)
	tracer, err := newTracer(withTransport(newDefaultTransport()))
	defer tracer.Stop()
	assert.NoError(err)

	tc := []struct {
		name    string
		wantErr bool
		options []FinishOption
	}{
		{
			name:    "all nil options",
			options: []FinishOption{nil, nil, nil},
			wantErr: false,
		},
		{
			name:    "nil options at end",
			options: []FinishOption{WithError(errors.New("test error")), nil, nil},
			wantErr: true,
		},
		{
			name:    "nil options at beginning and end",
			options: []FinishOption{nil, WithError(errors.New("test error")), nil},
			wantErr: true,
		},
		{
			name:    "nil options at beginning",
			options: []FinishOption{nil, nil, WithError(errors.New("test error"))},
			wantErr: true,
		},
	}

	for _, tc := range tc {
		t.Run(tc.name, func(_ *testing.T) {
			span := tracer.newRootSpan("pylons.request", "pylons", "/")
			span.Finish(tc.options...)
			if tc.wantErr {
				assert.Equal(tc.wantErr, span.error != 0)
				errMsg, _ := getMeta(span, ext.ErrorMsg)
				errType, _ := getMeta(span, ext.ErrorType)
				assert.Equal("test error", errMsg)
				assert.Equal("*errors.errorString", errType)
			} else {
				assert.Equal(span.error, int32(0))
				_, ok := getMeta(span, ext.ErrorMsg)
				assert.False(ok)
				_, ok = getMeta(span, ext.ErrorType)
				assert.False(ok)
			}
		})
	}
}

func TestShouldDrop(t *testing.T) {
	for _, tt := range []struct {
		prio   int
		errors int32
		rate   float64
		want   bool
	}{
		{1, 0, 0, true},
		{2, 1, 0, true},
		{0, 1, 0, true},
		{0, 0, 1, true},
		{0, 0, 0.5, true},
		{0, 0, 0.00001, false},
		{0, 0, 0, false},
	} {
		t.Run("", func(t *testing.T) {
			s := newSpan("", "", "", 1, 1, 0)
			s.setSamplingPriority(tt.prio, samplernames.Default)
			s.SetTag(ext.EventSampleRate, tt.rate)
			s.context.errors.Store(tt.errors)
			s.mu.RLock()
			result := shouldKeep(s)
			s.mu.RUnlock()
			assert.Equal(t, result, tt.want)
		})
	}

	t.Run("none", func(t *testing.T) {
		s := newSpan("", "", "", 1, 1, 0)
		s.mu.RLock()
		result := shouldKeep(s)
		s.mu.RUnlock()
		assert.Equal(t, result, false)
	})
}

func TestShouldComputeStats(t *testing.T) {
	for _, tt := range []struct {
		metrics map[string]float64
		want    bool
	}{
		{map[string]float64{keyMeasured: 2}, false},
		{map[string]float64{keyMeasured: 1}, true},
		{map[string]float64{keyMeasured: 0}, false},
		{map[string]float64{keyTopLevel: 0}, false},
		{map[string]float64{keyTopLevel: 1}, true},
		{map[string]float64{keyTopLevel: 2}, false},
		{map[string]float64{keyTopLevel: 2, keyMeasured: 1}, true},
		{map[string]float64{keyTopLevel: 1, keyMeasured: 2}, true},
		{map[string]float64{keyTopLevel: 2, keyMeasured: 2}, false},
		{map[string]float64{}, false},
	} {
		t.Run("", func(t *testing.T) {
			s := &Span{metrics: tt.metrics}
			s.mu.RLock()
			result := shouldComputeStats(s)
			s.mu.RUnlock()
			assert.Equal(t, result, tt.want)
		})
	}
}

func TestSpanFinishWithTime(t *testing.T) {
	assert := assert.New(t)

	finishTime := time.Now().Add(10 * time.Second)
	span := newBasicSpan("web.request")
	span.Finish(FinishTime(finishTime))

	duration := finishTime.UnixNano() - span.start
	assert.Equal(duration, span.duration)
}

func TestSpanFinishWithNegativeDuration(t *testing.T) {
	assert := assert.New(t)
	startTime := time.Now()
	finishTime := startTime.Add(-10 * time.Second)
	span := newBasicSpan("web.request")
	span.start = startTime.UnixNano()
	span.Finish(FinishTime(finishTime))
	assert.Equal(int64(0), span.duration)
}

func TestSpanFinishWithError(t *testing.T) {
	assert := assert.New(t)

	err := errors.New("test error")
	span := newBasicSpan("web.request")
	span.Finish(WithError(err))

	assert.Equal(int32(1), span.error)
	errMsg, _ := getMeta(span, ext.ErrorMsg)
	errType, _ := getMeta(span, ext.ErrorType)
	errStack, _ := getMeta(span, ext.ErrorHandlingStack)
	assert.Equal("test error", errMsg)
	assert.Equal("*errors.errorString", errType)
	assert.NotEmpty(errStack)
}

func TestSpanFinishWithErrorNoDebugStack(t *testing.T) {
	assert := assert.New(t)

	err := errors.New("test error")
	span := newBasicSpan("web.request")
	span.Finish(WithError(err), NoDebugStack())

	errMsg, _ := getMeta(span, ext.ErrorMsg)
	errType, _ := getMeta(span, ext.ErrorType)
	_, hasErrStack := getMeta(span, ext.ErrorHandlingStack)
	assert.Equal(int32(1), span.error)
	assert.Equal("test error", errMsg)
	assert.Equal("*errors.errorString", errType)
	assert.False(hasErrStack)
}

func TestSpanFinishWithErrorStackFrames(t *testing.T) {
	assert := assert.New(t)

	err := errors.New("test error")
	span := newBasicSpan("web.request")
	span.Finish(WithError(err), StackFrames(2, 1))

	errMsg, _ := getMeta(span, ext.ErrorMsg)
	errType, _ := getMeta(span, ext.ErrorType)
	errStack, _ := getMeta(span, ext.ErrorHandlingStack)

	assert.Equal(int32(1), span.error)
	assert.Equal("test error", errMsg)
	assert.Equal("*errors.errorString", errType)
	assert.NotContains(errStack, "stacktrace.SkipAndCaptureWithInternalFrames")
	assert.NotContains(errStack, "tracer.takeStacktrace")
	assert.NotEmpty(errStack)
	assert.Equal(2, strings.Count(errStack, "\n\t"))
}

// nilStringer is used to test nil detection when setting tags.
type nilStringer struct {
	s string
}

// String incorrectly assumes than n will not be nil in order
// to ensure SetTag identifies nils.
func (n *nilStringer) String() string {
	return n.s
}

type panicStringer struct {
}

// String causes panic which SetTag should not handle.
func (p *panicStringer) String() string {
	panic("This should not be handled.")
}

func TestSpanSetTag(t *testing.T) {
	assert := assert.New(t)
	span := newBasicSpan("web.request")
	assert.Equal("web.request", span.name)

	span.SetTag("component", "tracer")
	v, _ := span.meta.Get(ext.Component)
	assert.Equal("tracer", v)

	span.SetTag("tagInt", 1234)
	assert.Equal(float64(1234), span.metrics["tagInt"])

	span.SetTag("tagStruct", struct{ A, B int }{1, 2})
	v, _ = span.meta.Get("tagStruct")
	assert.Equal("{1 2}", v)

	span.SetTag(ext.Error, true)
	assert.Equal(int32(1), span.error)

	span.SetTag(ext.Error, nil)
	assert.Equal(int32(0), span.error)

	span.SetTag(ext.Error, errors.New("abc"))
	assert.Equal(int32(1), span.error)
	v, _ = span.meta.Get(ext.ErrorMsg)
	assert.Equal("abc", v)
	v, _ = span.meta.Get(ext.ErrorType)
	assert.Equal("*errors.errorString", v)
	v, _ = span.meta.Get(ext.ErrorHandlingStack)
	assert.NotEmpty(v)

	span.SetTag(ext.Error, "something else")
	assert.Equal(int32(1), span.error)

	span.SetTag(ext.Error, false)
	assert.Equal(int32(0), span.error)

	span.SetTag("some.bool", true)
	v, _ = span.meta.Get("some.bool")
	assert.Equal("true", v)

	span.SetTag("some.other.bool", false)
	v, _ = span.meta.Get("some.other.bool")
	assert.Equal("false", v)

	span.SetTag("time", (*time.Time)(nil))
	v, _ = span.meta.Get("time")
	assert.Equal("<nil>", v)

	span.SetTag("nilStringer", (*nilStringer)(nil))
	v, _ = span.meta.Get("nilStringer")
	assert.Equal("<nil>", v)

	span.SetTag("somestrings", []string{"foo", "bar"})
	v, _ = span.meta.Get("somestrings.0")
	assert.Equal("foo", v)
	v, _ = span.meta.Get("somestrings.1")
	assert.Equal("bar", v)

	span.SetTag("somebools", []bool{true, false})
	v, _ = span.meta.Get("somebools.0")
	assert.Equal("true", v)
	v, _ = span.meta.Get("somebools.1")
	assert.Equal("false", v)

	span.SetTag("somenums", []int{-1, 5, 2})
	assert.Equal(-1., span.metrics["somenums.0"])
	assert.Equal(5., span.metrics["somenums.1"])
	assert.Equal(2., span.metrics["somenums.2"])

	span.SetTag("someslices", [][]string{{"a, b, c"}, {"d"}, nil, {"e, f"}})
	v, _ = span.meta.Get("someslices.0")
	assert.Equal("[a, b, c]", v)
	v, _ = span.meta.Get("someslices.1")
	assert.Equal("[d]", v)
	v, _ = span.meta.Get("someslices.2")
	assert.Equal("[]", v)
	v, _ = span.meta.Get("someslices.3")
	assert.Equal("[e, f]", v)

	mapStrStr := map[string]string{"b": "c"}
	span.SetTag("map", sharedinternal.MetaStructValue{Value: map[string]string{"b": "c"}})
	assert.Equal(mapStrStr, span.metaStruct["map"])

	mapOfMap := map[string]map[string]any{"a": {"b": "c"}}
	span.SetTag("mapOfMap", sharedinternal.MetaStructValue{Value: mapOfMap})
	assert.Equal(mapOfMap, span.metaStruct["mapOfMap"])

	// testMsgpStruct is a struct that implements the msgp.Marshaler interface
	testValue := &testMsgpStruct{A: "test"}
	span.SetTag("struct", sharedinternal.MetaStructValue{Value: testValue})
	require.Equal(t, testValue, span.metaStruct["struct"])

	mapStrStr = map[string]string{"b": "c"}
	span.SetTag("map", sharedinternal.MetaStructValue{Value: map[string]string{"b": "c"}})
	assert.Equal(mapStrStr, span.metaStruct["map"])

	mapOfMap = map[string]map[string]any{"a": {"b": "c"}}
	span.SetTag("mapOfMap", sharedinternal.MetaStructValue{Value: mapOfMap})
	assert.Equal(mapOfMap, span.metaStruct["mapOfMap"])

	// testMsgpStruct is a struct that implements the msgp.Marshaler interface
	testValue = &testMsgpStruct{A: "test"}
	span.SetTag("struct", sharedinternal.MetaStructValue{Value: testValue})
	require.Equal(t, testValue, span.metaStruct["struct"])

	s := "string"
	span.SetTag("str_ptr", &s)
	strPtr, _ := span.meta.Get("str_ptr")
	assert.Equal(s, strPtr)

	span.SetTag("nil_str_ptr", (*string)(nil))
	nilStrPtr, _ := span.meta.Get("nil_str_ptr")
	assert.Equal("", nilStrPtr)

	assert.Panics(func() {
		span.SetTag("panicStringer", &panicStringer{})
	})
}

func TestSpanTagsStartSpan(t *testing.T) {
	assert := assert.New(t)
	tr, _, _, stop, err := startTestTracer(t)
	assert.NoError(err)
	defer stop()

	span := tr.StartSpan("operation-name", ServiceName("service"), Tag("tag", "value"))

	tags := span.AsMap()
	assert.Equal("value", tags["tag"])
	assert.Equal("service", tags[ext.ServiceName])
	assert.Equal("operation-name", tags[ext.SpanName])
}

// TestPromotedFieldsStorage verifies that setting any of the four V1-promoted
// tags (env, version, component, span.kind) via SetTag stores the value in the
// dedicated SpanAttributes struct field inside meta.  Promoted fields no longer
// appear in the meta.m map.
func TestPromotedFieldsStorage(t *testing.T) {
	assert := assert.New(t)

	for _, tc := range []struct {
		tag string
	}{
		{ext.Environment},
		{ext.Version},
		{ext.Component},
		{ext.SpanKind},
	} {
		t.Run(tc.tag, func(t *testing.T) {
			span := newBasicSpan("op")
			span.SetTag(tc.tag, "value")
			got, ok := span.meta.Get(tc.tag)
			assert.True(ok)
			assert.Equal("value", got, "field must be set")

			// Overwrite: field should track the update.
			span.SetTag(tc.tag, "updated")
			got, ok = span.meta.Get(tc.tag)
			assert.True(ok)
			assert.Equal("updated", got, "field must be set")
		})
	}
}

type testMsgpStruct struct {
	A string
}

func (t *testMsgpStruct) MarshalMsg(_ []byte) ([]byte, error) {
	return nil, nil
}

func TestSpanSetMetaStruct(t *testing.T) {
	t.Run("nil span", func(t *testing.T) {
		var span *Span
		assert.False(t, span.SetMetaStruct("key", &testMsgpStruct{}))
	})

	t.Run("no tracer", func(t *testing.T) {
		previousTracer := getGlobalTracer()
		setGlobalTracer(&NoopTracer{})
		defer setGlobalTracer(previousTracer)

		span := newBasicSpan("web.request")
		assert.False(t, span.SetMetaStruct("key", &testMsgpStruct{}))
		assert.NotContains(t, span.metaStruct, "key")
	})

	for _, supported := range []bool{false, true} {
		t.Run(map[bool]string{false: "unsupported", true: "supported"}[supported], func(t *testing.T) {
			tracer, _, _, stop, err := startTestTracer(t)
			require.NoError(t, err)
			defer stop()

			agentFeatures := tracer.config.agent.load()
			agentFeatures.metaStructAvailable = supported
			tracer.config.agent.store(agentFeatures)

			span := newBasicSpan("web.request")
			value := &testMsgpStruct{A: "test"}
			assert.Equal(t, supported, span.SetMetaStruct("key", value))
			if supported {
				assert.Equal(t, value, span.metaStruct["key"])
			} else {
				assert.NotContains(t, span.metaStruct, "key")
			}
		})
	}

	t.Run("otlp export mode", func(t *testing.T) {
		tracer, _, _, stop, err := startTestTracer(t, func(c *config) {
			c.internalConfig.SetOTLPExportMode(true, internalconfig.OriginCode)
		})
		require.NoError(t, err)
		defer stop()

		agentFeatures := tracer.config.agent.load()
		agentFeatures.metaStructAvailable = true
		tracer.config.agent.store(agentFeatures)

		span := newBasicSpan("web.request")
		assert.False(t, span.SetMetaStruct("key", &testMsgpStruct{A: "test"}))
		assert.NotContains(t, span.metaStruct, "key")
	})

	t.Run("concurrent", func(t *testing.T) {
		tracer, _, _, stop, err := startTestTracer(t)
		require.NoError(t, err)
		defer stop()

		agentFeatures := tracer.config.agent.load()
		agentFeatures.metaStructAvailable = true
		tracer.config.agent.store(agentFeatures)

		span := newBasicSpan("web.request")
		const count = 100
		var wg sync.WaitGroup
		wg.Add(count)
		for i := range count {
			go func() {
				defer wg.Done()
				span.SetMetaStruct(strconv.Itoa(i), &testMsgpStruct{A: "test"})
			}()
		}
		wg.Wait()
		assert.Len(t, span.metaStruct, count)
	})
}

func TestSpanStackTraceMergeWarning(t *testing.T) {
	t.Run("invalid current", func(t *testing.T) {
		telemetryClient := new(telemetrytest.RecordClient)
		defer telemetry.MockClient(telemetryClient)()

		event := &stacktrace.Event{Category: stacktrace.VulnerabilityEvent}
		valid := map[string][]*stacktrace.Event{
			string(stacktrace.VulnerabilityEvent): {event},
		}
		span := newBasicSpan("web.request")
		span.SetTag(stacktrace.SpanKey, sharedinternal.MetaStructValue{Value: "invalid current"})
		span.SetTag(stacktrace.SpanKey, sharedinternal.MetaStructValue{Value: valid})

		require.Equal(t, []telemetrytest.LogLine{{
			Level: telemetry.LogWarn,
			Text:  "failed to merge stack-trace span values",
		}}, telemetryClient.Logs)
		require.Equal(t, "invalid current", span.metaStruct[stacktrace.SpanKey])
	})

	t.Run("invalid next", func(t *testing.T) {
		telemetryClient := new(telemetrytest.RecordClient)
		defer telemetry.MockClient(telemetryClient)()

		event := &stacktrace.Event{Category: stacktrace.VulnerabilityEvent}
		valid := map[string][]*stacktrace.Event{
			string(stacktrace.VulnerabilityEvent): {event},
		}
		span := newBasicSpan("web.request")
		span.SetTag(stacktrace.SpanKey, sharedinternal.MetaStructValue{Value: valid})
		span.SetTag(stacktrace.SpanKey, sharedinternal.MetaStructValue{Value: "invalid next"})

		require.Equal(t, []telemetrytest.LogLine{{
			Level: telemetry.LogWarn,
			Text:  "failed to merge stack-trace span values",
		}}, telemetryClient.Logs)
		require.Equal(t, map[string][]*stacktrace.Event{
			string(stacktrace.VulnerabilityEvent): {event},
		}, span.metaStruct[stacktrace.SpanKey])
	})
}

func TestSpanSetTagError(t *testing.T) {

	t.Run("off", func(t *testing.T) {
		span := newBasicSpan("web.request")
		span.SetTag(ext.ErrorNoStackTrace, errors.New("error value with no trace"))
		v, _ := span.meta.Get(ext.ErrorHandlingStack)
		assert.Empty(t, v)
	})

	t.Run("on", func(t *testing.T) {
		span := newBasicSpan("web.request")
		span.SetTag(ext.Error, errors.New("error value with trace"))
		v, _ := span.meta.Get(ext.ErrorHandlingStack)
		assert.NotEmpty(t, v)
	})

	t.Run("message-copied", func(t *testing.T) {
		for name, record := range map[string]func(*Span, error){
			"SetTag": func(s *Span, err error) { s.SetTag(ext.Error, err) },
			"Finish": func(s *Span, err error) { s.Finish(WithError(err)) },
		} {
			t.Run(name, func(t *testing.T) {
				span := newBasicSpan("web.request")
				err := &bufferViewError{buf: []byte("/first")}
				record(span, err)
				copy(err.buf, "/secnd")
				v, _ := span.meta.Get(ext.ErrorMsg)
				assert.Equal(t, "/first", v)
			})
		}
	})
}

// bufferViewError returns a zero-copy view of buf from Error, like errors built
// from request values in zero-copy frameworks such as Fiber.
type bufferViewError struct{ buf []byte }

func (e *bufferViewError) Error() string { return unsafe.String(&e.buf[0], len(e.buf)) }

func TestTraceManualKeepAndManualDrop(t *testing.T) {
	for _, scenario := range []struct {
		tag  string
		keep bool
		p    int // priority
	}{
		{ext.ManualKeep, true, 0},
		{ext.ManualDrop, false, 1},
	} {
		t.Run(scenario.tag+"/local", func(t *testing.T) {
			tracer, err := newTracer()
			defer tracer.Stop()
			assert.NoError(t, err)
			span := tracer.newRootSpan("root span", "my service", "my resource")
			span.SetTag(scenario.tag, true)
			span.mu.RLock()
			result := shouldKeep(span)
			span.mu.RUnlock()
			assert.Equal(t, scenario.keep, result)
		})

		t.Run(scenario.tag+"/non-local", func(t *testing.T) {
			tracer, err := newTracer()
			defer tracer.Stop()
			assert.NoError(t, err)
			spanCtx := &SpanContext{traceID: traceIDFrom64Bits(42), spanID: 42}
			spanCtx.setSamplingPriority(scenario.p, samplernames.RemoteRate)
			span := tracer.StartSpan("non-local root span", ChildOf(spanCtx))
			span.SetTag(scenario.tag, true)
			span.mu.RLock()
			result := shouldKeep(span)
			span.mu.RUnlock()
			assert.Equal(t, scenario.keep, result)
		})
		t.Run(scenario.tag+"/upstream-drop-locked", func(t *testing.T) {
			tracer, err := newTracer()
			defer tracer.Stop()
			assert.NoError(t, err)

			spanCtx := &SpanContext{
				traceID: traceIDFrom64Bits(42),
				spanID:  42,
				trace:   newTrace(),
			}

			// Set sampling priority (0 = drop decision from upstream) & lock the trace
			// mimicking inheriting a trace from an upstream service with a drop decision.
			spanCtx.setSamplingPriority(ext.PriorityAutoReject, samplernames.Unknown)
			spanCtx.trace.setLocked(true)

			span := tracer.StartSpan("child span with sampling decision", ChildOf(spanCtx))
			span.SetTag(scenario.tag, true)

			// The sampling decision should be applied as manual sampling takes
			// precedence over propagated decision
			span.mu.RLock()
			result := shouldKeep(span)
			span.mu.RUnlock()
			assert.Equal(t, scenario.keep, result)
		})
		t.Run(scenario.tag+"/upstream-keep-locked", func(t *testing.T) {
			tracer, err := newTracer()
			defer tracer.Stop()
			assert.NoError(t, err)

			spanCtx := &SpanContext{
				traceID: traceIDFrom64Bits(42),
				spanID:  42,
				trace:   newTrace(),
			}

			// Set sampling priority (1 = keep decision from upstream) & lock the trace
			// mimicking inheriting a trace from an upstream service with a keep decision.
			spanCtx.setSamplingPriority(ext.PriorityAutoKeep, samplernames.Unknown)
			spanCtx.trace.setLocked(true)

			span := tracer.StartSpan("child span with sampling decision", ChildOf(spanCtx))
			span.SetTag(scenario.tag, true)

			// The sampling decision should be applied as manual sampling takes
			// precedence over propagated decision
			span.mu.RLock()
			result := shouldKeep(span)
			span.mu.RUnlock()
			assert.Equal(t, scenario.keep, result)
		})
	}
}

// This test previously failed when running with -race.
func TestTraceManualKeepRace(t *testing.T) {
	const numGoroutines = 100

	t.Run("SetTag", func(t *testing.T) {
		tracer, err := newTracer()
		defer tracer.Stop()
		assert.NoError(t, err)
		rootSpan := tracer.newRootSpan("root span", "my service", "my resource")
		defer rootSpan.Finish()

		wg := &sync.WaitGroup{}
		wg.Add(numGoroutines)
		for range numGoroutines {
			go func() {
				defer wg.Done()
				childSpan := tracer.newChildSpan("child", rootSpan)
				childSpan.SetTag(ext.ManualKeep, true)
				childSpan.Finish()
			}()
		}
		wg.Wait()
	})

	// setting the tag using a StartSpan option has the same race
	t.Run("StartSpanOption", func(_ *testing.T) {
		tracer, err := newTracer()
		defer tracer.Stop()
		assert.NoError(t, err)
		rootSpan := tracer.newRootSpan("root span", "my service", "my resource")
		defer rootSpan.Finish()

		wg := &sync.WaitGroup{}
		wg.Add(numGoroutines)
		for range numGoroutines {
			go func() {
				defer wg.Done()
				childSpan := tracer.StartSpan(
					"child",
					ChildOf(rootSpan.Context()),
					Tag(ext.ManualKeep, true),
				)
				childSpan.Finish()
			}()
		}
		wg.Wait()
	})
}

func TestSpanSetDatadogTags(t *testing.T) {
	assert := assert.New(t)

	span := newBasicSpan("web.request")
	span.SetTag(ext.SpanType, "http")
	span.SetTag(ext.ServiceName, "db-cluster")
	span.SetTag(ext.ResourceName, "SELECT * FROM users;")

	assert.Equal("http", span.spanType)
	assert.Equal("db-cluster", span.service)
	assert.Equal("SELECT * FROM users;", span.resource)
}

func TestSpanStart(t *testing.T) {
	assert := assert.New(t)
	tracer, err := newTracer(withTransport(newDefaultTransport()))
	defer tracer.Stop()
	assert.NoError(err)
	span := tracer.newRootSpan("pylons.request", "pylons", "/")

	// a new span sets the Start after the initialization
	assert.NotEqual(int64(0), span.start)
}

func TestSpanStartNilOption(t *testing.T) {
	assert := assert.New(t)
	tracer, err := newTracer(withTransport(newDefaultTransport()))
	defer tracer.Stop()
	assert.NoError(err)

	tc := []struct {
		name    string
		wantTag bool
		options []StartSpanOption
	}{
		{
			name:    "all nil options",
			options: []StartSpanOption{nil, nil, nil},
			wantTag: false,
		},
		{
			name:    "nil options at end",
			options: []StartSpanOption{Tag("tag", "value"), nil, nil},
			wantTag: true,
		},
		{
			name:    "nil options at beginning and end",
			options: []StartSpanOption{nil, Tag("tag", "value"), nil},
			wantTag: true,
		},
		{
			name:    "nil options at beginning",
			options: []StartSpanOption{nil, nil, Tag("tag", "value")},
			wantTag: true,
		},
	}

	for _, tc := range tc {
		t.Run(tc.name, func(_ *testing.T) {
			span := tracer.StartSpan("pylons.request", tc.options...)
			if tc.wantTag {
				v, _ := span.meta.Get("tag")
				assert.Equal(tc.wantTag, v == "value")
			} else {
				v, _ := span.meta.Get("tag")
				assert.Empty(v)
			}
		})
	}
}

func TestSpanString(t *testing.T) {
	assert := assert.New(t)
	tracer, err := newTracer(withTransport(newDefaultTransport()))
	assert.NoError(err)
	setGlobalTracer(tracer)
	defer tracer.Stop()
	span := tracer.newRootSpan("pylons.request", "pylons", "/")
	// don't bother checking the contents, just make sure it works.
	assert.NotEqual("", span.String())
	span.Finish()
	assert.NotEqual("", span.String())
}

const (
	intUpperLimit = int64(1) << 53
	intLowerLimit = -intUpperLimit
)

func TestSpanSetMetric(t *testing.T) {
	for name, tt := range map[string]func(assert *assert.Assertions, span *Span){
		"init": func(assert *assert.Assertions, span *Span) {
			assert.Equal(6, len(span.metrics))
			_, ok := span.metrics[keySamplingPriority]
			assert.True(ok)
			_, ok = span.metrics[keySamplingPriorityRate]
			assert.True(ok)
		},
		"float": func(assert *assert.Assertions, span *Span) {
			span.SetTag("temp", 72.42)
			assert.Equal(72.42, span.metrics["temp"])
		},
		"int": func(assert *assert.Assertions, span *Span) {
			span.SetTag("bytes", 1024)
			assert.Equal(1024.0, span.metrics["bytes"])
		},
		"max": func(assert *assert.Assertions, span *Span) {
			span.SetTag("bytes", intUpperLimit-1)
			assert.Equal(float64(intUpperLimit-1), span.metrics["bytes"])
		},
		"min": func(assert *assert.Assertions, span *Span) {
			span.SetTag("bytes", intLowerLimit+1)
			assert.Equal(float64(intLowerLimit+1), span.metrics["bytes"])
		},
		"toobig": func(assert *assert.Assertions, span *Span) {
			span.SetTag("bytes", intUpperLimit)
			assert.Equal(0.0, span.metrics["bytes"])
			v, _ := span.meta.Get("bytes")
			assert.Equal(strconv.FormatInt(intUpperLimit, 10), v)
		},
		"toosmall": func(assert *assert.Assertions, span *Span) {
			span.SetTag("bytes", intLowerLimit)
			assert.Equal(0.0, span.metrics["bytes"])
			v, _ := span.meta.Get("bytes")
			assert.Equal(strconv.FormatInt(intLowerLimit, 10), v)
		},
		"finished": func(assert *assert.Assertions, span *Span) {
			span.Finish()
			span.SetTag("finished.test", 1337)
			assert.Equal(6, len(span.metrics))
			_, ok := span.metrics["finished.test"]
			assert.False(ok)
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)
			tracer, err := newTracer(withTransport(newDefaultTransport()))
			defer tracer.Stop()
			assert.NoError(err)
			span := tracer.newRootSpan("http.request", "mux.router", "/")
			tt(assert, span)
		})
	}
}

func TestSpanProfilingTags(t *testing.T) {
	tracer, err := newTracer(withTransport(newDefaultTransport()))
	defer tracer.Stop()
	assert.NoError(t, err)

	for _, profilerEnabled := range []bool{false, true} {
		name := fmt.Sprintf("profilerEnabled=%t", profilerEnabled)
		t.Run(name, func(t *testing.T) {
			oldVal := traceprof.SetProfilerEnabled(profilerEnabled)
			defer func() { traceprof.SetProfilerEnabled(oldVal) }()

			span := tracer.newRootSpan("pylons.request", "pylons", "/")
			val, ok := span.metrics["_dd.profiling.enabled"]
			require.Equal(t, true, ok)
			require.Equal(t, profilerEnabled, val != 0)

			childSpan := tracer.newChildSpan("my.child", span)
			_, ok = childSpan.metrics["_dd.profiling.enabled"]
			require.Equal(t, false, ok)
		})
	}
}

func createErrorTrace() error {
	return errortrace.New("Something wrong")
}

func createTestError() error {
	return errors.New("Something wrong")
}

func TestErrorStack(t *testing.T) {
	t.Run("with errortrace", func(t *testing.T) {
		assert := assert.New(t)
		tracer, err := newTracer()
		assert.NoError(err)
		defer tracer.Stop()
		span := tracer.StartSpan("test")

		err = createErrorTrace()
		span.SetTag(ext.Error, err)
		assert.Equal(int32(1), span.error)
		v, _ := span.meta.Get(ext.ErrorMsg)
		assert.Equal("Something wrong", v)
		v, _ = span.meta.Get(ext.ErrorType)
		assert.Equal("*errortrace.TracerError", v)

		stack, _ := span.meta.Get(ext.ErrorHandlingStack)
		assert.NotEqual("", stack)

		span.Finish()
	})

	t.Run("with standard error", func(t *testing.T) {
		assert := assert.New(t)
		tracer, err := newTracer()
		assert.NoError(err)
		defer tracer.Stop()
		span := tracer.StartSpan("test")

		err = createTestError()
		span.SetTag(ext.Error, err)
		assert.Equal(int32(1), span.error)
		v, _ := span.meta.Get(ext.ErrorMsg)
		assert.Equal("Something wrong", v)
		v, _ = span.meta.Get(ext.ErrorType)
		assert.Equal("*errors.errorString", v)

		stack, _ := span.meta.Get(ext.ErrorHandlingStack)
		assert.NotEqual("", stack)

		span.Finish()
	})
}

type unwrapPanicError struct{}

func (unwrapPanicError) Error() string { return "unwrap panic" }
func (unwrapPanicError) Unwrap() error { panic("unwrapPanicError.Unwrap") }

// TestErrorStackTracerError checks that error.stack holds the stack that
// errortrace recorded for the error, not only its message.
func TestErrorStackTracerError(t *testing.T) {
	tracer, err := newTracer()
	require.NoError(t, err)
	defer tracer.Stop()

	traced := errortrace.New("Something wrong")
	require.NotEmpty(t, traced.Format())

	t.Run("SetTag", func(t *testing.T) {
		span := tracer.StartSpan("test")
		span.SetTag(ext.Error, traced)
		span.Finish()
		stack, _ := span.meta.Get(ext.ErrorStack)
		assert.Equal(t, traced.Format(), stack)
	})

	t.Run("WithError", func(t *testing.T) {
		span := tracer.StartSpan("test")
		span.Finish(WithError(traced))
		stack, _ := span.meta.Get(ext.ErrorStack)
		assert.Equal(t, traced.Format(), stack)
	})

	t.Run("NoDebugStack", func(t *testing.T) {
		span := tracer.StartSpan("test")
		span.Finish(WithError(traced), NoDebugStack())
		assert.False(t, span.meta.Has(ext.ErrorStack))
	})

	t.Run("wrapped", func(t *testing.T) {
		span := tracer.StartSpan("test")
		span.Finish(WithError(fmt.Errorf("loading: %w", traced)))
		stack, _ := span.meta.Get(ext.ErrorStack)
		assert.Equal(t, traced.Format(), stack)
	})

	t.Run("plain error", func(t *testing.T) {
		span := tracer.StartSpan("test")
		span.Finish(WithError(errors.New("plain")))
		assert.False(t, span.meta.Has(ext.ErrorStack))
	})

	t.Run("Unwrap panics", func(t *testing.T) {
		span := tracer.StartSpan("test")
		assert.NotPanics(t, func() { span.Finish(WithError(unwrapPanicError{})) })
		assert.False(t, span.meta.Has(ext.ErrorStack))
	})

	t.Run("no frames replaces an earlier stack", func(t *testing.T) {
		empty := errortrace.WrapN(errors.New("no frames"), 1000)
		require.Empty(t, empty.Format())

		span := tracer.StartSpan("test")
		span.SetTag(ext.Error, traced)
		span.Finish(WithError(empty))
		stack, _ := span.meta.Get(ext.ErrorStack)
		assert.Empty(t, stack)
	})
}

type invoiceError struct{ err error }

func (e *invoiceError) Error() string { return "invoice: " + e.err.Error() }
func (e *invoiceError) Unwrap() error { return e.err }

type paymentError struct{}

func (*paymentError) Error() string { return "payment declined" }

// TestErrorType checks that error.type skips errors created by fmt.Errorf with
// a single %w, so wrapping an error does not change its type.
func TestErrorType(t *testing.T) {
	goruntimetest.SkipIfWindowsExceptionRecoveryBroken(t)
	tracer, err := newTracer()
	require.NoError(t, err)
	defer tracer.Stop()

	errType := func(t *testing.T, err error) string {
		t.Helper()
		span := tracer.StartSpan("test")
		span.SetTag(ext.Error, err)
		span.Finish()
		v, _ := span.meta.Get(ext.ErrorType)
		return v
	}

	errRecordNotFound := errors.New("record not found")

	t.Run("wrap verb does not change the type", func(t *testing.T) {
		withV := fmt.Errorf("load invoice: %v", errRecordNotFound)
		withW := fmt.Errorf("load invoice: %w", errRecordNotFound)
		require.Equal(t, withV.Error(), withW.Error())
		assert.Equal(t, "*errors.errorString", errType(t, withV))
		assert.Equal(t, "*errors.errorString", errType(t, withW))
	})

	tests := []struct {
		name string
		err  error
		want string
	}{
		{"unwrapped", errRecordNotFound, "*errors.errorString"},
		{"wrapped twice", fmt.Errorf("handler: %w", fmt.Errorf("load invoice: %w", errRecordNotFound)), "*errors.errorString"},
		{"wrapped domain error", fmt.Errorf("load: %w", &paymentError{}), "*tracer.paymentError"},
		{"domain error wrapping a sentinel", fmt.Errorf("load: %w", &invoiceError{errRecordNotFound}), "*tracer.invoiceError"},
		{"wrapped errortrace error", fmt.Errorf("load: %w", errortrace.New("boom")), "*errortrace.TracerError"},
		{"wrapped nil", fmt.Errorf("load: %w", nil), "*fmt.wrapError"},
		// Use paymentError: its Error does not dereference a nil receiver. A
		// recovered nil dereference can crash the test binary on Windows
		// (golang/go#81238).
		{"wrapped typed-nil", fmt.Errorf("load: %w", (*paymentError)(nil)), "*tracer.paymentError"},
		{"wrapped panicking unwrap", fmt.Errorf("load: %w", unwrapPanicError{}), "tracer.unwrapPanicError"},
		{"errortrace wrapping %w", errortrace.Wrap(fmt.Errorf("load: %w", &paymentError{})), "*errortrace.TracerError"},
		{"several %w", fmt.Errorf("load: %w, %w", errRecordNotFound, &paymentError{}), "*fmt.wrapErrors"},
		{"wrapped several %w", fmt.Errorf("load: %w", fmt.Errorf("%w, %w", errRecordNotFound, &paymentError{})), "*fmt.wrapErrors"},
		{"errors.Join", errors.Join(errRecordNotFound, &paymentError{}), "*errors.joinError"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, errType(t, tt.err))
		})
	}

	t.Run("WithError", func(t *testing.T) {
		span := tracer.StartSpan("test")
		span.Finish(WithError(fmt.Errorf("load invoice: %w", errRecordNotFound)))
		v, _ := span.meta.Get(ext.ErrorType)
		assert.Equal(t, "*errors.errorString", v)
	})
}

func TestSpanError(t *testing.T) {
	assert := assert.New(t)
	tracer, err := newTracer(withTransport(newDefaultTransport()))
	assert.NoError(err)
	setGlobalTracer(tracer)
	defer tracer.Stop()
	span := tracer.newRootSpan("pylons.request", "pylons", "/")

	// check the error is set in the default meta
	err = errors.New("Something wrong")
	span.SetTag(ext.Error, err)
	assert.Equal(int32(1), span.error)
	v, _ := span.meta.Get(ext.ErrorMsg)
	assert.Equal("Something wrong", v)
	v, _ = span.meta.Get(ext.ErrorType)
	assert.Equal("*errors.errorString", v)
	v, _ = span.meta.Get(ext.ErrorHandlingStack)
	assert.NotEqual("", v)
	span.Finish()

	// operating on a finished span is a no-op
	span = tracer.newRootSpan("flask.request", "flask", "/")
	span.Finish()
	span.SetTag(ext.Error, err)
	assert.Equal(int32(0), span.error)

	assert.False(span.meta.Has(ext.ErrorMsg))
	assert.False(span.meta.Has(ext.ErrorType))
	assert.False(span.meta.Has(ext.ErrorHandlingStack))
}

func TestSpanError_Typed(t *testing.T) {
	assert := assert.New(t)
	tracer, err := newTracer(withTransport(newDefaultTransport()))
	defer tracer.Stop()
	assert.NoError(err)
	span := tracer.newRootSpan("pylons.request", "pylons", "/")

	// check the error is set in the default meta
	err = &boomError{}
	span.SetTag(ext.Error, err)
	assert.Equal(int32(1), span.error)
	v, _ := span.meta.Get(ext.ErrorMsg)
	assert.Equal("boom", v)
	v, _ = span.meta.Get(ext.ErrorType)
	assert.Equal("*tracer.boomError", v)
	v, _ = span.meta.Get(ext.ErrorHandlingStack)
	assert.NotEqual("", v)
}

func TestSpanErrorNil(t *testing.T) {
	assert := assert.New(t)
	tracer, err := newTracer(withTransport(newDefaultTransport()))
	assert.NoError(err)
	setGlobalTracer(tracer)
	defer tracer.Stop()
	span := tracer.newRootSpan("pylons.request", "pylons", "/")

	// don't set the error if it's nil
	n := span.meta.Count()
	span.SetTag(ext.Error, nil)
	assert.Equal(int32(0), span.error)
	assert.Equal(n, span.meta.Count())
}

func TestSpanErrorStackMetrics(t *testing.T) {
	// this test is flaky on Windows due to differences in time.Duration
	// In order to test as much as we can, we only want to skip over checks for
	// time and/or duration.
	windows := false
	if runtime.GOOS == "windows" {
		windows = true
	}

	t.Run("debug stack disabled", func(t *testing.T) {
		assert := assert.New(t)
		var tg statsdtest.TestStatsdClient

		telemetryClient := new(telemetrytest.RecordClient)
		telemetryClient.ProductStarted(telemetry.NamespaceTracers)
		defer telemetry.MockClient(telemetryClient)()

		tracer, _, _, stop, err := startTestTracer(t, withStatsdClient(&tg), WithDebugStack(false))
		assert.Nil(err)
		defer stop()

		tracer.StartSpan("operation").Finish(WithError(errors.New("test")))

		assert.Equal(0.0, telemetryClient.Count(telemetry.NamespaceTracers, "errorstack.source", []string{"source:takeStacktrace"}).Get())
		assert.Equal(0.0, telemetryClient.Distribution(telemetry.NamespaceTracers, "errorstack.duration", []string{"source:takeStacktrace"}).Get())

		assert.Equal(0.0, telemetryClient.Count(telemetry.NamespaceTracers, "errorstack.source", []string{"source:TracerError"}).Get())
		assert.Equal(0.0, telemetryClient.Distribution(telemetry.NamespaceTracers, "errorstack.duration", []string{"source:TracerError"}).Get())
	})

	t.Run("error:with debugstack", func(t *testing.T) {
		assert := assert.New(t)

		telemetryClient := new(telemetrytest.RecordClient)
		telemetryClient.ProductStarted(telemetry.NamespaceTracers)
		defer telemetry.MockClient(telemetryClient)()

		tracer, _, _, stop, err := startTestTracer(t, WithDebugStack(true))
		assert.Nil(err)
		defer stop()

		tracer.StartSpan("operation").Finish(WithError(errors.New("test")))

		assert.Equal(1.0, telemetryClient.Count(telemetry.NamespaceTracers, "errorstack.source", []string{"source:takeStacktrace"}).Get())
		if !windows {
			assert.Greater(telemetryClient.Distribution(telemetry.NamespaceTracers, "errorstack.duration", []string{"source:takeStacktrace"}).Get(), 0.0)
		}

		assert.Equal(0.0, telemetryClient.Count(telemetry.NamespaceTracers, "errorstack.source", []string{"source:TracerError"}).Get())
		assert.Equal(0.0, telemetryClient.Distribution(telemetry.NamespaceTracers, "errorstack.duration", []string{"source:TracerError"}).Get())
	})

	t.Run("error:multiple spans", func(t *testing.T) {
		assert := assert.New(t)
		numSpans := 5

		telemetryClient := new(telemetrytest.RecordClient)
		telemetryClient.ProductStarted(telemetry.NamespaceTracers)
		defer telemetry.MockClient(telemetryClient)()

		tracer, _, _, stop, err := startTestTracer(t, WithDebugStack(true))
		assert.Nil(err)
		defer stop()

		for range numSpans {
			tracer.StartSpan("operation").Finish(WithError(errors.New("test")))
		}

		assert.Equal(5.0, telemetryClient.Count(telemetry.NamespaceTracers, "errorstack.source", []string{"source:takeStacktrace"}).Get())
		if !windows {
			assert.Greater(telemetryClient.Distribution(telemetry.NamespaceTracers, "errorstack.duration", []string{"source:takeStacktrace"}).Get(), 0.0)
		}

		assert.Equal(0.0, telemetryClient.Count(telemetry.NamespaceTracers, "errorstack.source", []string{"source:TracerError"}).Get())
		assert.Equal(0.0, telemetryClient.Distribution(telemetry.NamespaceTracers, "errorstack.duration", []string{"source:TracerError"}).Get())
	})

	t.Run("errortrace", func(t *testing.T) {
		assert := assert.New(t)
		numSpans := 5

		telemetryClient := new(telemetrytest.RecordClient)
		telemetryClient.ProductStarted(telemetry.NamespaceTracers)
		defer telemetry.MockClient(telemetryClient)()

		tracer, _, _, stop, err := startTestTracer(t, WithDebugStack(true))
		assert.Nil(err)
		defer stop()

		for range numSpans {
			tracer.StartSpan("operation").Finish(WithError(errortrace.New("test")))
		}

		assert.Equal(5.0, telemetryClient.Count(telemetry.NamespaceTracers, "errorstack.source", []string{"source:takeStacktrace"}).Get())

		assert.Equal(5.0, telemetryClient.Count(telemetry.NamespaceTracers, "errorstack.source", []string{"source:TracerError"}).Get())
		if !windows {
			assert.Greater(telemetryClient.Distribution(telemetry.NamespaceTracers, "errorstack.duration", []string{"source:TracerError"}).Get(), 0.0)
		}
	})
}

func TestSpanErrorNoStackTrace(t *testing.T) {
	t.Run("default", func(t *testing.T) {
		assert := assert.New(t)
		tracer, _, _, stop, err := startTestTracer(t, WithDebugStack(true))
		assert.Nil(err)
		defer stop()

		span := tracer.StartSpan("operation")
		span.SetTag(ext.ErrorNoStackTrace, errors.New("test"))
		span.Finish()

		errStack, _ := getMeta(span, ext.ErrorHandlingStack)
		errMsg, _ := getMeta(span, ext.ErrorMsg)
		errType, _ := getMeta(span, ext.ErrorType)
		assert.Equal(int32(1), span.error)
		assert.Equal("", errStack)
		assert.Equal("test", errMsg)
		assert.Equal("*errors.errorString", errType)
	})
}

//go:noinline
func indexPastEnd(s []int, i int) int { return s[i] }

func TestSpanPanicError(t *testing.T) {
	for _, debugStack := range []bool{true, false} {
		t.Run(fmt.Sprintf("debug stack %t", debugStack), func(t *testing.T) {
			tracer, _, _, stop, err := startTestTracer(t, WithDebugStack(debugStack))
			require.NoError(t, err)
			defer stop()

			span := tracer.StartSpan("web.request")
			func() {
				defer func() {
					span.SetTag(ext.Error, sharedinternal.PanicError{Value: recover()})
				}()
				indexPastEnd([]int{1, 2, 3}, 5)
			}()

			errMsg, _ := getMeta(span, ext.ErrorMsg)
			errType, _ := getMeta(span, ext.ErrorType)
			errStack, _ := getMeta(span, ext.ErrorStack)
			handlingStack, _ := getMeta(span, ext.ErrorHandlingStack)
			assert.Equal(t, int32(1), span.error)
			assert.Equal(t, "runtime error: index out of range [5] with length 3", errMsg)
			assert.Equal(t, "runtime.boundsError", errType)
			if !debugStack {
				assert.Empty(t, errStack)
				assert.Empty(t, handlingStack)
				return
			}
			assert.True(t, strings.HasPrefix(errStack, "github.com/DataDog/dd-trace-go/v2/ddtrace/tracer.indexPastEnd\n"), errStack)
			assert.Equal(t, errStack, handlingStack)
		})
	}
}

// A NoStack panic error, set for a handler that configured NoDebugStack,
// records the message and type without capturing any stack.
func TestSpanPanicErrorNoStack(t *testing.T) {
	tracer, _, _, stop, err := startTestTracer(t)
	require.NoError(t, err)
	defer stop()

	span := tracer.StartSpan("web.request")
	span.SetTag(ext.Error, sharedinternal.PanicError{Value: "boom", NoStack: true})

	assert.Equal(t, int32(1), span.error)
	errMsg, _ := getMeta(span, ext.ErrorMsg)
	assert.Equal(t, "handler panicked", errMsg)
	errType, _ := getMeta(span, ext.ErrorType)
	assert.Equal(t, "string", errType)
	_, ok := getMeta(span, ext.ErrorStack)
	assert.False(t, ok, "error.stack must not be captured")
	_, ok = getMeta(span, ext.ErrorHandlingStack)
	assert.False(t, ok, "error.handling_stack must not be captured")
}

// A panic that enough middleware layers recover and raise again pushes the
// first runtime.gopanic boundary past what a depth-limited capture keeps, so
// the recorded stack must still be attributed to the original panic site.
func TestSpanPanicErrorDeepRepanic(t *testing.T) {
	tracer, _, _, stop, err := startTestTracer(t)
	require.NoError(t, err)
	defer stop()

	span := tracer.StartSpan("web.request")
	func() {
		defer func() {
			span.SetTag(ext.Error, sharedinternal.PanicError{Value: recover()})
		}()
		repanicThroughLayers(12)
	}()

	errStack, _ := getMeta(span, ext.ErrorStack)
	assert.True(t, strings.HasPrefix(errStack, "github.com/DataDog/dd-trace-go/v2/ddtrace/tracer.indexPastEnd\n"), errStack)
}

//go:noinline
func repanicThroughLayers(depth int) {
	if depth == 0 {
		indexPastEnd([]int{1, 2, 3}, 5)
		return
	}
	defer func() { panic(recover()) }()
	repanicThroughLayers(depth - 1)
}

func TestSpanStatusError(t *testing.T) {
	statusErr := sharedinternal.StatusError{Err: errors.New("500: Internal Server Error"), ErrorType: "500"}

	t.Run("no error yet", func(t *testing.T) {
		span := newBasicSpan("web.request")
		span.SetTag(ext.ErrorNoStackTrace, statusErr)

		errMsg, _ := getMeta(span, ext.ErrorMsg)
		errType, _ := getMeta(span, ext.ErrorType)
		_, hasStack := getMeta(span, ext.ErrorHandlingStack)
		assert.Equal(t, int32(1), span.error)
		assert.Equal(t, "500: Internal Server Error", errMsg)
		assert.Equal(t, "500", errType)
		assert.False(t, hasStack)
	})

	t.Run("keeps the existing error", func(t *testing.T) {
		span := newBasicSpan("web.request")
		span.SetTag(ext.Error, errors.New("charge declined"))
		wantStack, _ := getMeta(span, ext.ErrorHandlingStack)
		span.SetTag(ext.ErrorNoStackTrace, statusErr)

		errMsg, _ := getMeta(span, ext.ErrorMsg)
		errType, _ := getMeta(span, ext.ErrorType)
		errStack, _ := getMeta(span, ext.ErrorHandlingStack)
		assert.Equal(t, int32(1), span.error)
		assert.Equal(t, "charge declined", errMsg)
		assert.Equal(t, "*errors.errorString", errType)
		assert.Equal(t, wantStack, errStack)
	})
}

func TestUniqueTagKeys(t *testing.T) {
	assert := assert.New(t)
	span := newBasicSpan("web.request")

	// check to see if setMeta correctly wipes out a metric tag
	span.SetTag("foo.bar", 12)
	span.SetTag("foo.bar", "val")

	assert.NotContains(span.metrics, "foo.bar")
	v, _ := span.meta.Get("foo.bar")
	assert.Equal("val", v)

	// check to see if setMetric correctly wipes out a meta tag
	span.SetTag("foo.bar", "val")
	span.SetTag("foo.bar", 12)

	assert.Equal(12.0, span.metrics["foo.bar"])
	assert.False(span.meta.Has("foo.bar"))
}

// Prior to a bug fix, this failed when running `go test -race`
func TestSpanModifyWhileFlushing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// withNoopInfoHTTPClient intercepts the /info agent-discovery request without DNS/TCP.
		// withNoopStats prevents the statsd client from doing DNS resolution inside the bubble.
		tracer, _, _, stop, err := startTestTracer(t, withNoopInfoHTTPClient(), withNoopStats())
		assert.Nil(t, err)
		defer stop()

		done := make(chan struct{})
		go func() {
			span := tracer.newRootSpan("pylons.request", "pylons", "/")
			span.Finish()
			// It doesn't make much sense to update the span after it's been finished,
			// but an error in a user's code could lead to this.
			span.SetOperationName("race_test")
			span.SetTag("race_test", "true")
			span.SetTag("race_test2", 133.7)
			span.SetTag("race_test3", 133.7)
			span.SetTag(ext.Error, errors.New("t"))
			span.SetUser("race_test_user_1")
			done <- struct{}{}
		}()

		for {
			select {
			case <-done:
				return
			default:
				tracer.traceWriter.flush()
				time.Sleep(10 * time.Millisecond) // instant: fake clock advances 10ms
			}
		}
	})
}

func TestSpanSamplingPriority(t *testing.T) {
	assert := assert.New(t)
	tracer, err := newTracer(withTransport(newDefaultTransport()))
	defer tracer.Stop()
	assert.NoError(err)

	span := tracer.newRootSpan("my.name", "my.service", "my.resource")
	_, ok := span.metrics[keySamplingPriority]
	assert.True(ok)
	_, ok = span.metrics[keySamplingPriorityRate]
	assert.True(ok)

	for _, priority := range []int{
		ext.PriorityUserReject,
		ext.PriorityAutoReject,
		ext.PriorityAutoKeep,
		ext.PriorityUserKeep,
		999, // not used, but we should allow it
	} {
		span.setSamplingPriority(priority, samplernames.Default)
		v, ok := span.metrics[keySamplingPriority]
		assert.True(ok)
		assert.EqualValues(priority, v)
		assert.EqualValues(*span.context.trace.priority.Load(), v)

		childSpan := tracer.newChildSpan("my.child", span)
		v0, ok0 := span.metrics[keySamplingPriority]
		v1, ok1 := childSpan.metrics[keySamplingPriority]
		assert.Equal(ok0, ok1)
		assert.Equal(v0, v1)
		assert.EqualValues(*childSpan.context.trace.priority.Load(), v0)
	}
}

func TestSpanLog(t *testing.T) {
	// this test is executed multiple times to ensure we clean up global state correctly
	noServiceTest := func(t *testing.T) {
		assert := assert.New(t)
		tracer, _, _, stop, err := startTestTracer(t)
		assert.Nil(err)
		defer stop()
		span := tracer.StartSpan("test.request")
		expect := fmt.Sprintf(`dd.trace_id="%s" dd.span_id="%d" dd.parent_id="0"`, span.context.TraceID(), span.spanID)
		assert.Equal(expect, fmt.Sprintf("%v", span))
	}
	t.Run("noservice_first", noServiceTest)

	t.Run("default", func(t *testing.T) {
		assert := assert.New(t)
		tracer, _, _, stop, err := startTestTracer(t, WithService("tracer.test"))
		assert.Nil(err)
		defer stop()
		span := tracer.StartSpan("test.request")
		expect := fmt.Sprintf(`dd.service=tracer.test dd.trace_id="%s" dd.span_id="%d" dd.parent_id="0"`, span.context.TraceID(), span.spanID)
		assert.Equal(expect, fmt.Sprintf("%v", span))
	})

	t.Run("env", func(t *testing.T) {
		assert := assert.New(t)
		tracer, _, _, stop, err := startTestTracer(t, WithService("tracer.test"), WithEnv("testenv"))
		assert.Nil(err)
		defer stop()
		span := tracer.StartSpan("test.request")
		expect := fmt.Sprintf(`dd.service=tracer.test dd.env=testenv dd.trace_id="%s" dd.span_id="%d" dd.parent_id="0"`, span.context.TraceID(), span.spanID)
		assert.Equal(expect, fmt.Sprintf("%v", span))
	})

	t.Run("version", func(t *testing.T) {
		assert := assert.New(t)
		tracer, _, _, stop, err := startTestTracer(t, WithService("tracer.test"), WithServiceVersion("1.2.3"))
		assert.Nil(err)
		defer stop()
		span := tracer.StartSpan("test.request")
		expect := fmt.Sprintf(`dd.service=tracer.test dd.version=1.2.3 dd.trace_id="%s" dd.span_id="%d" dd.parent_id="0"`, span.context.TraceID(), span.spanID)
		assert.Equal(expect, fmt.Sprintf("%v", span))
	})

	t.Run("full", func(t *testing.T) {
		assert := assert.New(t)
		tracer, _, _, stop, err := startTestTracer(t, WithService("tracer.test"), WithServiceVersion("1.2.3"), WithEnv("testenv"))
		assert.Nil(err)
		defer stop()
		span := tracer.StartSpan("test.request")
		expect := fmt.Sprintf(`dd.service=tracer.test dd.env=testenv dd.version=1.2.3 dd.trace_id="%s" dd.span_id="%d" dd.parent_id="0"`, span.context.TraceID(), span.spanID)
		assert.Equal(expect, fmt.Sprintf("%v", span))
	})

	// run no_service again: it should have forgotten the global state
	t.Run("no_service_after_full", noServiceTest)

	t.Run("subservice", func(t *testing.T) {
		assert := assert.New(t)
		tracer, _, _, stop, err := startTestTracer(t, WithService("tracer.test"), WithServiceVersion("1.2.3"), WithEnv("testenv"))
		assert.Nil(err)
		defer stop()
		span := tracer.StartSpan("test.request", ServiceName("subservice name"))
		expect := fmt.Sprintf(`dd.service=tracer.test dd.env=testenv dd.version=1.2.3 dd.trace_id="%s" dd.span_id="%d" dd.parent_id="0"`, span.context.TraceID(), span.spanID)
		assert.Equal(expect, fmt.Sprintf("%v", span))
	})

	t.Run("env", func(t *testing.T) {
		t.Setenv("DD_SERVICE", "tracer.test")
		t.Setenv("DD_VERSION", "1.2.3")
		t.Setenv("DD_ENV", "testenv")
		assert := assert.New(t)
		tracer, _, _, stop, err := startTestTracer(t)
		assert.Nil(err)
		defer stop()
		span := tracer.StartSpan("test.request")
		expect := fmt.Sprintf(`dd.service=tracer.test dd.env=testenv dd.version=1.2.3 dd.trace_id="%s" dd.span_id="%d" dd.parent_id="0"`, span.context.TraceID(), span.spanID)
		assert.Equal(expect, fmt.Sprintf("%v", span))
	})

	t.Run("badformat", func(t *testing.T) {
		assert := assert.New(t)
		tracer, _, _, stop, err := startTestTracer(t, WithService("tracer.test"), WithServiceVersion("1.2.3"))
		assert.Nil(err)
		defer stop()
		span := tracer.StartSpan("test.request")
		expect := fmt.Sprintf(`%%!b(tracer.Span=dd.service=tracer.test dd.version=1.2.3 dd.trace_id="%s" dd.span_id="%d" dd.parent_id="0")`, span.context.TraceID(), span.spanID)
		assert.Equal(expect, fmt.Sprintf("%b", span))
	})

	t.Run("notracer/options", func(t *testing.T) {
		assert := assert.New(t)
		tracer, _, _, stop, err := startTestTracer(t, WithService("tracer.test"), WithServiceVersion("1.2.3"), WithEnv("testenv"))
		assert.Nil(err)
		span := tracer.StartSpan("test.request")
		stop()
		// no service, env, or version after the tracer is stopped
		expect := fmt.Sprintf(`dd.trace_id="%s" dd.span_id="%d" dd.parent_id="0"`, span.context.TraceID(), span.spanID)
		assert.Equal(expect, fmt.Sprintf("%v", span))
	})

	t.Run("notracer/env", func(t *testing.T) {
		t.Setenv("DD_SERVICE", "tracer.test")
		t.Setenv("DD_VERSION", "1.2.3")
		t.Setenv("DD_ENV", "testenv")
		assert := assert.New(t)
		tracer, _, _, stop, err := startTestTracer(t)
		assert.Nil(err)
		span := tracer.StartSpan("test.request")
		stop()
		// service is not included: it is cleared when we stop the tracer
		// env, version are included: it reads the environment variable when there is no tracer
		expect := fmt.Sprintf(`dd.env=testenv dd.version=1.2.3 dd.trace_id="%s" dd.span_id="%d" dd.parent_id="0"`, span.context.TraceID(), span.spanID)
		assert.Equal(expect, fmt.Sprintf("%v", span))
	})

	t.Run("128-bit-logging-default", func(t *testing.T) {
		// Generate and log 128 bit trace ids by default
		assert := assert.New(t)
		tracer, _, _, stop, err := startTestTracer(t, WithService("tracer.test"), WithEnv("testenv"))
		assert.Nil(err)
		defer stop()
		span := tracer.StartSpan("test.request")
		span.spanID = 87654321
		span.Finish()
		expect := fmt.Sprintf(`dd.service=tracer.test dd.env=testenv dd.trace_id=%q dd.span_id="87654321" dd.parent_id="0"`, span.context.TraceID())
		assert.Equal(expect, fmt.Sprintf("%v", span))
	})

	t.Run("128-bit-logging-only", func(t *testing.T) {
		// Logging 128-bit trace ids is enabled, but 128bit format is not present in
		// the span. So only the lower 64 bits should be logged in decimal form.
		assert := assert.New(t)
		tracer, _, _, stop, err := startTestTracer(t, WithService("tracer.test"), WithEnv("testenv"))
		assert.Nil(err)
		defer stop()
		old := traceID128BitEnabled.Swap(false)
		defer func(v bool) { traceID128BitEnabled.Store(v) }(old)
		span := tracer.StartSpan("test.request")
		span.traceID = 12345678
		span.spanID = 87654321
		span.Finish()
		expect := `dd.service=tracer.test dd.env=testenv dd.trace_id="12345678" dd.span_id="87654321" dd.parent_id="0"`
		assert.Equal(expect, fmt.Sprintf("%v", span))
	})

	t.Run("128-bit-logging-with-generation", func(t *testing.T) {
		// Logging 128-bit trace ids is enabled, and a 128-bit trace id, so
		// a quoted 32 byte hex string should be printed for the dd.trace_id.
		old := traceID128BitEnabled.Swap(true)
		defer func(v bool) { traceID128BitEnabled.Store(v) }(old)
		t.Setenv("DD_TRACE_128_BIT_TRACEID_LOGGING_ENABLED", "true")
		assert := assert.New(t)
		tracer, _, _, stop, err := startTestTracer(t, WithService("tracer.test"), WithEnv("testenv"))
		assert.Nil(err)
		defer stop()
		span := tracer.StartSpan("test.request")
		span.spanID = 87654321
		span.Finish()
		expect := fmt.Sprintf(`dd.service=tracer.test dd.env=testenv dd.trace_id=%q dd.span_id="87654321" dd.parent_id="0"`, span.context.TraceID())
		assert.Equal(expect, fmt.Sprintf("%v", span))
		v, _ := getMeta(span, keyTraceID128)
		assert.NotEmpty(v)
	})

	t.Run("128-bit-logging-with-small-upper-bits", func(t *testing.T) {
		// Logging 128-bit trace ids is enabled, and a 128-bit trace id, so
		// a quoted 32 byte hex string should be printed for the dd.trace_id.
		old := traceID128BitEnabled.Swap(false)
		defer func(v bool) { traceID128BitEnabled.Store(v) }(old)
		assert := assert.New(t)
		tracer, _, _, stop, err := startTestTracer(t, WithService("tracer.test"), WithEnv("testenv"))
		assert.Nil(err)
		defer stop()
		span := tracer.StartSpan("test.request", WithSpanID(87654321))
		span.context.traceID.SetUpper(1)
		span.Finish()
		assert.Equal(`dd.service=tracer.test dd.env=testenv dd.trace_id="00000000000000010000000005397fb1" dd.span_id="87654321" dd.parent_id="0"`, fmt.Sprintf("%v", span))
		v, _ := getMeta(span, keyTraceID128)
		assert.Equal("0000000000000001", v)
	})

	t.Run("128-bit-logging-with-empty-upper-bits", func(t *testing.T) {
		// Logging 128-bit trace ids is enabled, but the upper 64 bits
		// are empty, so the dd.trace_id should be printed as raw digits (not hex).
		assert := assert.New(t)
		tracer, _, _, stop, err := startTestTracer(t, WithService("tracer.test"), WithEnv("testenv"))
		assert.Nil(err)
		defer stop()
		old := traceID128BitEnabled.Swap(false)
		defer func(v bool) { traceID128BitEnabled.Store(v) }(old)
		span := tracer.StartSpan("test.request", WithSpanID(87654321))
		span.Finish()
		assert.False(span.context.traceID.HasUpper()) // it should not have generated upper bits
		assert.Equal(`dd.service=tracer.test dd.env=testenv dd.trace_id="87654321" dd.span_id="87654321" dd.parent_id="0"`, fmt.Sprintf("%v", span))
		v, _ := getMeta(span, keyTraceID128)
		assert.Equal("", v)
	})

	t.Run("128-bit-logging-disabled", func(t *testing.T) {
		// Only the lower 64 bits should be logged in decimal form.
		// DD_TRACE_128_BIT_TRACEID_GENERATION_ENABLED is true by default
		t.Setenv("DD_TRACE_128_BIT_TRACEID_LOGGING_ENABLED", "false")
		assert := assert.New(t)
		tracer, _, _, stop, err := startTestTracer(t, WithService("tracer.test"), WithEnv("testenv"))
		defer stop()
		assert.Nil(err)
		span := tracer.StartSpan("test.request")
		span.traceID = 12345678
		span.spanID = 87654321
		span.Finish()
		expect := `dd.service=tracer.test dd.env=testenv dd.trace_id="12345678" dd.span_id="87654321" dd.parent_id="0"`
		assert.Equal(expect, fmt.Sprintf("%v", span))
	})
}

func TestSpanFormatNil(t *testing.T) {
	// The nil guard in Format must return: without it, execution fell through to
	// the verb switch and fmt's panic recovery appended a second "<nil>", so a nil
	// span rendered as the malformed "<nil><nil>".
	assert.Equal(t, "<nil>", fmt.Sprintf("%v", (*Span)(nil)))
	assert.Equal(t, "<nil>", fmt.Sprintf("%s", (*Span)(nil)))
}

func TestSpanFormatNonNil(t *testing.T) {
	tracer, _, _, stop, err := startTestTracer(t)
	require.NoError(t, err)
	defer stop()
	span := tracer.StartSpan("test.request")

	expect := fmt.Sprintf(`dd.trace_id=%q dd.span_id="%d" dd.parent_id="0"`, span.context.TraceID(), span.spanID)
	assert.Equal(t, expect, fmt.Sprintf("%v", span))

	// The tag lines come from map iteration, so only the fixed header is compared.
	dump := fmt.Sprintf("%s", span)
	assert.Contains(t, dump, "Name: test.request")
	assert.Contains(t, dump, "\nService: "+span.service)
	assert.Contains(t, dump, "\nTags:")
}

func TestRootSpanAccessor(t *testing.T) {
	tracer, _, _, stop, err := startTestTracer(t)
	assert.Nil(t, err)
	defer stop()

	t.Run("nil-span", func(t *testing.T) {
		var s *Span
		require.Nil(t, s.Root())
	})

	t.Run("single-span", func(t *testing.T) {
		sp := tracer.StartSpan("root")
		require.Equal(t, sp, sp.Root())
		sp.Finish()
	})

	t.Run("single-span-finished", func(t *testing.T) {
		sp := tracer.StartSpan("root")
		sp.Finish()
		require.Equal(t, sp, sp.Root())
	})

	t.Run("root-with-children", func(t *testing.T) {
		root := tracer.StartSpan("root")
		defer root.Finish()
		child1 := tracer.StartSpan("child1", ChildOf(root.Context()))
		defer child1.Finish()
		child2 := tracer.StartSpan("child2", ChildOf(root.Context()))
		defer child2.Finish()
		child21 := tracer.StartSpan("child2.1", ChildOf(child2.Context()))
		defer child21.Finish()
		child211 := tracer.StartSpan("child2.1.1", ChildOf(child21.Context()))
		defer child211.Finish()

		require.Equal(t, root, root.Root())
		require.Equal(t, root, child1.Root())
		require.Equal(t, root, child2.Root())
		require.Equal(t, root, child21.Root())
		require.Equal(t, root, child211.Root())
	})

	t.Run("root-finished-with-children", func(t *testing.T) {
		root := tracer.StartSpan("root")
		root.Finish()
		child1 := tracer.StartSpan("child1", ChildOf(root.Context()))
		defer child1.Finish()
		child2 := tracer.StartSpan("child2", ChildOf(root.Context()))
		defer child2.Finish()
		child21 := tracer.StartSpan("child2.1", ChildOf(child2.Context()))
		defer child21.Finish()
		child211 := tracer.StartSpan("child2.1.1", ChildOf(child21.Context()))
		defer child211.Finish()

		require.Equal(t, root, root.Root())
		require.Equal(t, root, child1.Root())
		require.Equal(t, root, child2.Root())
		require.Equal(t, root, child21.Root())
		require.Equal(t, root, child211.Root())
	})
}

func TestSpanStartAndFinishLogs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tp := new(log.RecordLogger)
		// withNoopInfoHTTPClient intercepts the /info agent-discovery request without DNS/TCP.
		// withNoopStats prevents the statsd client from doing DNS resolution inside the bubble.
		tracer, _, _, stop, err := startTestTracer(t, WithLogger(tp), WithDebugMode(true), withNoopInfoHTTPClient(), withNoopStats())
		assert.Nil(t, err)
		defer stop()

		span := tracer.StartSpan("op")
		time.Sleep(time.Millisecond * 2) // instant: fake clock advances 2ms
		span.Finish()
		synctest.Wait() // wait for tracer goroutines to process the span
		started, finished := false, false
		for _, l := range tp.Logs() {
			if !started {
				started = strings.Contains(l, "DEBUG: Started Span")
			}
			if !finished {
				finished = strings.Contains(l, "DEBUG: Finished Span")
			}
			if started && finished {
				break
			}
		}
		require.True(t, started)
		require.True(t, finished)
	})
}

func TestSetUserPropagatedUserID(t *testing.T) {
	tracer, _, _, stop, err := startTestTracer(t)
	assert.Nil(t, err)
	defer stop()

	// Service 1, create span with propagated user
	s := tracer.StartSpan("op")
	s.SetUser("userino", WithPropagation())
	m := make(map[string]string)
	err = tracer.Inject(s.Context(), TextMapCarrier(m))
	require.NoError(t, err)

	// Service 2, extract user
	c, err := tracer.Extract(TextMapCarrier(m))
	require.NoError(t, err)
	s = tracer.StartSpan("op", ChildOf(c))
	s.SetUser("userino")
	assert.True(t, s.context.updated)
}

func TestStartChild(t *testing.T) {
	t.Run("own-service", func(t *testing.T) {
		assert := assert.New(t)
		tracer, _, _, stop, err := startTestTracer(t)
		assert.Nil(err)
		defer stop()
		root := tracer.StartSpan("web.request", ServiceName("root-service"))
		child := root.StartChild("db.query", ServiceName("child-service"), WithSpanID(1337))

		assert.NotEqual(uint64(0), child.traceID)
		assert.NotEqual(uint64(0), child.spanID)
		assert.Equal(root.spanID, child.parentID)
		assert.Equal(root.traceID, child.parentID)
		assert.Equal(root.traceID, child.traceID)
		assert.Equal(uint64(1337), child.spanID)
		assert.Equal("child-service", child.service)

		// the root and child are both marked as "top level"
		assert.Equal(1.0, root.metrics[keyTopLevel])
		assert.Equal(1.0, child.metrics[keyTopLevel])
	})

	t.Run("inherit-service", func(t *testing.T) {
		assert := assert.New(t)
		tracer, _, _, stop, err := startTestTracer(t)
		assert.Nil(err)
		defer stop()
		root := tracer.StartSpan("web.request", ServiceName("root-service"))
		child := root.StartChild("db.query")

		assert.NotEqual(uint64(0), child.traceID)
		assert.NotEqual(uint64(0), child.spanID)
		assert.Equal(root.spanID, child.parentID)

		assert.Equal("root-service", child.service)
		// the root is marked as "top level", but the child is not
		assert.Equal(1.0, root.metrics[keyTopLevel])
		assert.NotContains(child.metrics, keyTopLevel)
	})
}

func BenchmarkSetTagMetric(b *testing.B) {
	span := newBasicSpan("bench.span")
	keys := strings.Split("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ", "")

	b.ResetTimer()
	for i := range b.N {
		k := keys[i%len(keys)]
		span.SetTag(k, float64(12.34))
	}
}

func BenchmarkSetTagString(b *testing.B) {
	span := newBasicSpan("bench.span")
	keys := strings.Split("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ", "")

	b.ResetTimer()
	for i := range b.N {
		k := string(keys[i%len(keys)])
		span.SetTag(k, "some text")
	}
}

func BenchmarkSetTagStringPtr(b *testing.B) {
	span := newBasicSpan("bench.span")
	keys := strings.Split("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ", "")
	v := new("some text")

	b.ResetTimer()
	for i := range b.N {
		k := keys[i%len(keys)]
		span.SetTag(k, v)
	}
}

func BenchmarkSetTagStringer(b *testing.B) {
	span := newBasicSpan("bench.span")
	keys := strings.Split("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ", "")
	value := &stringer{}
	b.ResetTimer()
	for i := range b.N {
		k := keys[i%len(keys)]
		span.SetTag(k, value)
	}
}

func BenchmarkSetTagField(b *testing.B) {
	span := newBasicSpan("bench.span")
	keys := []string{ext.ServiceName, ext.ResourceName, ext.SpanType}

	b.ResetTimer()
	for i := range b.N {
		k := keys[i%len(keys)]
		span.SetTag(k, "some text")
	}
}

func BenchmarkSetTagVsSetTagLocked(b *testing.B) {
	span := newBasicSpan("bench.span")

	b.ResetTimer()
	b.Run("SetTag", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			span.SetTag("key", "value")
		}
	})
	b.Run("setTagLocked", func(b *testing.B) {
		span.mu.Lock()
		defer span.mu.Unlock()

		b.ReportAllocs()
		for b.Loop() {
			span.setTagLocked("key", "value")
		}
	})
}

func BenchmarkSerializeSpanLinksInMeta(b *testing.B) {
	span := newBasicSpan("bench.span")

	span.AddLink(SpanLink{SpanID: 123, TraceID: 456})
	span.AddLink(SpanLink{SpanID: 789, TraceID: 101})

	// Sample span pointer
	attributes := map[string]string{
		"link.kind": "span-pointer",
		"ptr.dir":   "d",
		"ptr.hash":  "eb29cb7d923f904f02bd8b3d85e228ed",
		"ptr.kind":  "aws.s3.object",
	}
	span.AddLink(SpanLink{TraceID: 0, SpanID: 0, Attributes: attributes})

	b.ResetTimer()
	for b.Loop() {
		span.serializeSpanLinksInMeta()
	}
}

type boomError struct{}

func (e *boomError) Error() string { return "boom" }

type stringer struct{}

func (s *stringer) String() string {
	return "string"
}

// TestConcurrentSpanSetTag tests that setting tags concurrently on a span directly or
// not (through tracer.Inject when trace sampling rules are in place) does not cause
// concurrent map writes. It seems to only be consistently reproduced with the -count=100
// flag when running go test, but it's a good test to have.
func TestConcurrentSpanSetTag(t *testing.T) {
	testConcurrentSpanSetTag(t)
	testConcurrentSpanSetTag(t)
}

func testConcurrentSpanSetTag(t *testing.T) {
	tracer, _, _, stop, err := startTestTracer(t, WithSamplingRules(SpanSamplingRules(Rule{NameGlob: "root", Rate: 1.0})))
	assert.NoError(t, err)
	defer stop()

	span := tracer.StartSpan("root")
	defer span.Finish()

	const n = 100
	wg := sync.WaitGroup{}
	wg.Add(n * 2)
	for range n {
		go func() {
			tracer.Inject(span.Context(), TextMapCarrier(map[string]string{}))
			wg.Done()
		}()
		go func() {
			span.SetTag("key", "value")
			wg.Done()
		}()
	}
	wg.Wait()
}

func TestSpanLinksInMeta(t *testing.T) {
	t.Run("no_links", func(t *testing.T) {
		tracer, err := newTracer()
		require.NoError(t, err)
		defer tracer.Stop()

		sp := tracer.StartSpan("test-no-links")
		sp.Finish()

		internalSpan := sp
		_, ok := internalSpan.meta.Get("_dd.span_links")
		assert.False(t, ok, "Expected no _dd.span_links in Meta.")
	})

	t.Run("with_links", func(t *testing.T) {
		tracer, err := newTracer()
		require.NoError(t, err)
		defer tracer.Stop()

		sp := tracer.StartSpan("test-with-links")

		sp.AddLink(SpanLink{SpanID: 123, TraceID: 456})
		sp.AddLink(SpanLink{SpanID: 789, TraceID: 012})
		sp.Finish()

		internalSpan := sp
		raw, ok := internalSpan.meta.Get("_dd.span_links")
		require.True(t, ok, "Expected _dd.span_links in Meta after adding links.")

		var links []SpanLink
		err = json.Unmarshal([]byte(raw), &links)
		require.NoError(t, err, "Failed to unmarshal links JSON")
		require.Len(t, links, 2, "Expected 2 links in _dd.span_links JSON")

		assert.Equal(t, uint64(123), links[0].SpanID)
		assert.Equal(t, uint64(456), links[0].TraceID)
		assert.Equal(t, uint64(789), links[1].SpanID)
		assert.Equal(t, uint64(012), links[1].TraceID)
	})
}

func TestStatsAfterFinish(t *testing.T) {
	t.Run("peerServiceDefaults-enabled", func(t *testing.T) {
		tracer, err := newTracer(
			WithPeerServiceDefaults(true),
			WithStatsComputation(true),
		)
		assert.NoError(t, err)
		defer tracer.Stop()
		setGlobalTracer(tracer)

		transport := newDummyTransport()
		tracer.config.ddTransport = transport
		af := tracer.config.agent.load()
		af.Stats = true
		af.DropP0s = true
		af.peerTags = []string{"peer.service"}
		tracer.config.agent.store(af)

		c := newConcentrator(tracer.config, (10 * time.Second).Nanoseconds(), &statsd.NoOpClientDirect{})
		assert.Len(t, transport.Stats(), 0)
		c.Start()
		tracer.stats.Stop()
		tracer.stats = c

		sp := tracer.StartSpan("sp1")
		sp.SetTag("span.kind", "client")
		sp.SetTag("messaging.system", "kafka")
		sp.SetTag("messaging.kafka.bootstrap.servers", "kafka-cluster")
		sp.SetTag(keyMeasured, 1)
		sp.Finish()

		peerService, _ := getMeta(sp, "peer.service")
		assert.Equal(t, "kafka-cluster", peerService)

		// peer.service has been added on the span.Finish() call. Ensure the StatSpan is also accessing this.
		c.Stop()
		stats := transport.Stats()
		assert.Equal(t, 1, len(stats))
		peerTags := stats[0].Stats[0].Stats[0].PeerTags
		assert.Contains(t, peerTags, "peer.service:kafka-cluster")
	})
	t.Run("peerServiceDefaults-disabled", func(t *testing.T) {
		tracer, err := newTracer(
			WithPeerServiceDefaults(false),
			WithStatsComputation(true),
		)
		assert.NoError(t, err)
		defer tracer.Stop()
		setGlobalTracer(tracer)

		transport := newDummyTransport()
		tracer.config.ddTransport = transport
		af2 := tracer.config.agent.load()
		af2.Stats = true
		af2.DropP0s = true
		af2.peerTags = []string{"peer.service"}
		tracer.config.agent.store(af2)

		c := newConcentrator(tracer.config, (10 * time.Second).Nanoseconds(), &statsd.NoOpClientDirect{})
		assert.Len(t, transport.Stats(), 0)
		c.Start()
		tracer.stats.Stop()
		tracer.stats = c

		sp := tracer.StartSpan("sp1")
		sp.SetTag("span.kind", "client")
		sp.SetTag("messaging.system", "kafka")
		sp.SetTag("messaging.kafka.bootstrap.servers", "kafka-cluster")
		sp.SetTag(keyMeasured, 1)
		sp.Finish()

		_, ok := getMeta(sp, "peer.service")
		assert.False(t, ok)

		c.Stop()
		stats := transport.Stats()
		assert.Equal(t, 1, len(stats))
		peerTags := stats[0].Stats[0].Stats[0].PeerTags
		assert.Empty(t, peerTags)
	})
}

func TestStatsAdditionalMetricTags(t *testing.T) {
	t.Run("tags-present", func(t *testing.T) {
		t.Setenv("DD_TRACE_EXPERIMENTAL_FEATURES_ENABLED", "true")
		tracer, err := newTracer(
			WithStatsComputation(true),
			WithStatsAdditionalTags([]string{"region", "tenant_id"}),
		)
		assert.NoError(t, err)
		defer tracer.Stop()
		setGlobalTracer(tracer)

		transport := newDummyTransport()
		tracer.config.ddTransport = transport
		af := tracer.config.agent.load()
		af.Stats = true
		af.DropP0s = true
		tracer.config.agent.store(af)

		c := newConcentrator(tracer.config, (10 * time.Second).Nanoseconds(), &statsd.NoOpClientDirect{})
		assert.Len(t, transport.Stats(), 0)
		c.Start()
		tracer.stats.Stop()
		tracer.stats = c

		sp := tracer.StartSpan("sp1")
		sp.SetTag(keyMeasured, 1)
		sp.SetTag("region", "us-east-1")
		sp.SetTag("tenant_id", "acme-corp")
		sp.Finish()

		c.Stop()
		stats := transport.Stats()
		assert.Equal(t, 1, len(stats))
		additionalTags := stats[0].Stats[0].Stats[0].AdditionalMetricTags
		assert.Contains(t, additionalTags, "region:us-east-1")
		assert.Contains(t, additionalTags, "tenant_id:acme-corp")
	})
	t.Run("tags-missing", func(t *testing.T) {
		t.Setenv("DD_TRACE_EXPERIMENTAL_FEATURES_ENABLED", "true")
		tracer, err := newTracer(
			WithStatsComputation(true),
			WithStatsAdditionalTags([]string{"region"}),
		)
		assert.NoError(t, err)
		defer tracer.Stop()
		setGlobalTracer(tracer)

		transport := newDummyTransport()
		tracer.config.ddTransport = transport
		af := tracer.config.agent.load()
		af.Stats = true
		af.DropP0s = true
		tracer.config.agent.store(af)

		c := newConcentrator(tracer.config, (10 * time.Second).Nanoseconds(), &statsd.NoOpClientDirect{})
		assert.Len(t, transport.Stats(), 0)
		c.Start()
		tracer.stats.Stop()
		tracer.stats = c

		sp := tracer.StartSpan("sp1")
		sp.SetTag(keyMeasured, 1)
		// no "region" tag set on the span
		sp.Finish()

		c.Stop()
		stats := transport.Stats()
		assert.Equal(t, 1, len(stats))
		additionalTags := stats[0].Stats[0].Stats[0].AdditionalMetricTags
		assert.Empty(t, additionalTags)
	})
	t.Run("no-config", func(t *testing.T) {
		tracer, err := newTracer(
			WithStatsComputation(true),
		)
		assert.NoError(t, err)
		defer tracer.Stop()
		setGlobalTracer(tracer)

		transport := newDummyTransport()
		tracer.config.ddTransport = transport
		af := tracer.config.agent.load()
		af.Stats = true
		af.DropP0s = true
		tracer.config.agent.store(af)

		c := newConcentrator(tracer.config, (10 * time.Second).Nanoseconds(), &statsd.NoOpClientDirect{})
		assert.Len(t, transport.Stats(), 0)
		c.Start()
		tracer.stats.Stop()
		tracer.stats = c

		sp := tracer.StartSpan("sp1")
		sp.SetTag(keyMeasured, 1)
		sp.SetTag("region", "us-east-1")
		sp.Finish()

		c.Stop()
		stats := transport.Stats()
		assert.Equal(t, 1, len(stats))
		additionalTags := stats[0].Stats[0].Stats[0].AdditionalMetricTags
		assert.Empty(t, additionalTags)
	})
}

func TestObfuscatedResource(t *testing.T) {
	o := obfuscate.NewObfuscator(obfuscate.Config{})
	defer o.Stop()

	tests := []struct {
		typ      string
		resource string
		want     string
	}{
		// single commands
		{typ: "redis", resource: "SET key value", want: "SET"},
		{typ: "valkey", resource: "SET key value", want: "SET"},
		// pipeline / multi-command spans (newline-joined, up to 5 commands) as generated
		// by the rueidis and valkey-go integrations
		{typ: "redis", resource: "GET\nSET\nGET\nSET\nGET", want: "GET SET GET ..."},
		{typ: "valkey", resource: "GET\nSET\nGET\nSET\nGET", want: "GET SET GET ..."},
		// newline-separated commands — the quantizer recognizes each line as a separate
		// command and returns them joined with spaces, truncated with "..."
		{typ: "redis", resource: "GET key1\nSET key2 value", want: "GET SET"},
		{typ: "redis", resource: "GET key1\nSET key2 value\nGET key3", want: "GET SET GET ..."},
		{typ: "valkey", resource: "GET key1\nSET key2 value", want: "GET SET"},
		{typ: "valkey", resource: "GET key1\nSET key2 value\nGET key3", want: "GET SET GET ..."},
		{typ: "redis", resource: "GET\nSET\nDEL\nHGET\nLPUSH\nRPUSH\nSADD\nZADD\nINCR\nEXPIRE", want: "GET SET DEL ..."},
		{typ: "valkey", resource: "GET\nSET\nDEL\nHGET\nLPUSH\nRPUSH\nSADD\nZADD\nINCR\nEXPIRE", want: "GET SET DEL ..."},
		{typ: "sql", resource: "SELECT * FROM users WHERE id = 1", want: "SELECT * FROM users WHERE id = ?"},
		{typ: "cassandra", resource: "SELECT * FROM users WHERE id = 1", want: "SELECT * FROM users WHERE id = ?"},
		{typ: "grpc", resource: "some-resource", want: "some-resource"},
		{typ: "", resource: "some-resource", want: "some-resource"},
	}
	for _, tt := range tests {
		t.Run(tt.typ, func(t *testing.T) {
			assert.Equal(t, tt.want, obfuscatedResource(o, tt.typ, tt.resource))
		})
	}
}

func TestSpanErrorStackNoDebugStackInteraction(t *testing.T) {
	tracer, err := newTracer()
	require.NoError(t, err)
	defer tracer.Stop()

	sp := tracer.StartSpan("test-error-stack")
	sp.SetTag("error.stack", "boom")
	sp.Finish(
		WithError(errors.New("test error")),
		NoDebugStack(),
	)
	errorStack, _ := getMeta(sp, "error.stack")
	assert.Equal(t, "boom", errorStack)
}

func TestSpanFinished(t *testing.T) {
	assert.True(t, spanFinished(nil))

	tracer, _, _, stop, err := startTestTracer(t)
	require.NoError(t, err)
	defer stop()

	s := tracer.StartSpan("op")
	assert.False(t, spanFinished(s))
	s.Finish()
	assert.True(t, spanFinished(s))
}

// A borrowed OpenTelemetry view of the span must stop recording when tracing is
// disabled: the tracer drops the span, but the span is finished.
func TestSpanFinishedTracingDisabled(t *testing.T) {
	tracer, _, _, stop, err := startTestTracer(t)
	require.NoError(t, err)
	defer stop()
	t.Cleanup(func() { internalconfig.CreateNew() })

	// The span must start while tracing is on, because startSpan returns nil
	// when tracing is already off.
	s := tracer.StartSpan("op")
	tracer.config.internalConfig.SetTracingEnabled(false, telemetry.OriginCode, internalconfig.ProductTracer)
	s.Finish()
	assert.True(t, spanFinished(s))
}

func TestSetTagsInitParity(t *testing.T) {
	strVal := "from-ptr"
	testCases := []struct {
		name string
		tags map[string]any
	}{
		{
			name: "empty",
			tags: nil,
		},
		{
			name: "common strings and numbers",
			tags: map[string]any{
				ext.SpanName:     "custom.op",
				ext.ResourceName: "GET /items",
				ext.SpanType:     "web",
				ext.Component:    "net/http",
				ext.Environment:  "staging",
				ext.Version:      "1.2.3",
				ext.PeerService:  "orders-db",
				"http.method":    "GET",
				"http.status":    200,
				"latency.ms":     12.5,
			},
		},
		{
			name: "service name precedence over KeyServiceSource override",
			tags: map[string]any{
				ext.KeyServiceSource: sharedinternal.ServiceOverride{Name: "inferred-svc", Source: "db"},
				ext.ServiceName:      "explicit-svc",
				"extra":              "val",
			},
		},
		{
			name: "KeyServiceSource override without ServiceName",
			tags: map[string]any{
				ext.KeyServiceSource: sharedinternal.ServiceOverride{Name: "inferred-svc", Source: "db"},
				"extra":              "val",
			},
		},
		{
			name: "KeyServiceSource non-override with ServiceName",
			tags: map[string]any{
				ext.KeyServiceSource: "custom-src",
				ext.ServiceName:      "explicit-svc",
			},
		},
		{
			name: "fallback types and special keys",
			tags: map[string]any{
				ext.Error:                   errors.New("boom"),
				ext.ManualKeep:              float64(samplernames.AppSec),
				"_sampling_priority_v1shim": 2,
				"flag":                      true,
				"ptr":                       &strVal,
				"raw":                       []byte("bytes"),
				"big_int":                   int64(1 << 54),
				"list":                      []string{"a", "b"},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			want := newBasicSpan("initial.op")
			got := newBasicSpan("initial.op")
			want.noDebugStack = true
			got.noDebugStack = true

			want.setTags(tc.tags)
			got.setTagsInit(tc.tags)
			// Production StartSpan syncs the full snapshot after init mutations.
			got.context.setSpanSnapshot(got.spanSnapshot())

			assert.Equal(t, want.name, got.name)
			assert.Equal(t, want.service, got.service)
			assert.Equal(t, want.serviceSource, got.serviceSource)
			assert.Equal(t, want.resource, got.resource)
			assert.Equal(t, want.spanType, got.spanType)
			assert.Equal(t, want.integration, got.integration)
			assert.Equal(t, want.error, got.error)
			assert.Equal(t, want.meta.Map(true), got.meta.Map(true))
			assert.Equal(t, want.metrics, got.metrics)
			assert.Equal(t, want.context.getSpanSnapshot(), got.context.getSpanSnapshot())

			wantPrio, wantOK := want.context.SamplingPriority()
			gotPrio, gotOK := got.context.SamplingPriority()
			assert.Equal(t, wantOK, gotOK)
			assert.Equal(t, wantPrio, gotPrio)
		})
	}
}

func TestStartSpanSnapshotAndGlobalTagsInit(t *testing.T) {
	tr, _, _, stop, err := startTestTracer(t,
		WithService("svc"),
		WithEnv("prod"),
		WithServiceVersion("2.0"),
		WithGlobalTag("g1", "v1"),
		WithGlobalTag("g2", 42),
		WithGlobalTag("g3", "v3"),
	)
	require.NoError(t, err)
	defer stop()

	root := tr.StartSpan("root.op",
		Tag("t1", "a"),
		Tag("t2", "b"),
		Tag("t3", "c"),
		Tag(ext.PeerService, "root-peer"),
	)
	snap := root.context.getSpanSnapshot()
	assert.Equal(t, "svc", snap.service)
	assert.Equal(t, "prod", snap.env)
	assert.Equal(t, "2.0", snap.version)
	assert.Equal(t, "root-peer", snap.peerService)
	g1, ok := root.meta.Get("g1")
	assert.True(t, ok)
	assert.Equal(t, "v1", g1)
	assert.Equal(t, float64(42), root.metrics["g2"])

	child := tr.StartSpan("child.op",
		ChildOf(root.Context()),
		Tag("c1", "1"),
		Tag("c2", "2"),
		Tag("c3", "3"),
		Tag("c4", "4"),
		Tag("c5", "5"),
		Tag(ext.PeerService, "child-peer"),
	)
	childSnap := child.context.getSpanSnapshot()
	assert.Equal(t, "svc", childSnap.service)
	assert.Equal(t, "prod", childSnap.env)
	assert.Equal(t, "2.0", childSnap.version)
	assert.Equal(t, "child-peer", childSnap.peerService)
	child.Finish()
	root.Finish()
}
