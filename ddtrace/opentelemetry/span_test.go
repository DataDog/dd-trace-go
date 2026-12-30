// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023 Datadog, Inc.

package opentelemetry

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/httpmem"
	internalconfig "github.com/DataDog/dd-trace-go/v2/internal/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tinylib/msgp/msgp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	oteltrace "go.opentelemetry.io/otel/trace"
	otlpcommon "go.opentelemetry.io/proto/otlp/common/v1"
	otlptrace "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

type traces [][]map[string]any

func mockTracerProvider(t *testing.T, opts ...tracer.StartOption) (tp *TracerProvider, payloads chan traces, cleanup func()) {
	payloads = make(chan traces)
	s, c := httpmem.ServerAndClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v0.4/traces":
			if h := r.Header.Get("X-Datadog-Trace-Count"); h == "0" {
				return
			}
			req := r.Clone(context.Background())
			defer req.Body.Close()
			buf, err := io.ReadAll(req.Body)
			if err != nil || len(buf) == 0 {
				t.Fatalf("Test agent: Error receiving traces: %v", err)
			}
			var payload bytes.Buffer
			_, err = msgp.UnmarshalAsJSON(&payload, buf)
			if err != nil {
				t.Fatalf("Failed to unmarshal payload bytes as JSON: %v", err)
			}
			var tr [][]map[string]any
			err = json.Unmarshal(payload.Bytes(), &tr)
			if err != nil || len(tr) == 0 {
				t.Fatalf("Failed to unmarshal payload bytes as trace: %v", err)
			}
			payloads <- tr
		default:
			if r.Method == "GET" {
				// Write an empty JSON object to the output, to avoid spurious decoding
				// errors to be reported in the logs, which may lead someone
				// investigating a test failure into the wrong direction.
				w.Write([]byte("{}"))
				return
			}
		}
		w.WriteHeader(200)
	}))
	opts = append(opts, tracer.WithHTTPClient(c))
	tp = NewTracerProvider(opts...)
	otel.SetTracerProvider(tp)
	return tp, payloads, func() {
		if err := s.Close(); err != nil {
			t.Fatalf("Test Agent server Close failure: %v", err)
		}
		if err := tp.Shutdown(); err != nil {
			t.Fatalf("Tracer Provider shutdown failure: %v", err)
		}
	}
}

func waitForPayload(payloads chan traces) (traces, error) {
	select {
	case p := <-payloads:
		return p, nil
	case <-time.After(10 * time.Second):
		return nil, errors.New("Timed out waiting for traces")
	}
}

type otlpPayload struct {
	traces *otlptrace.TracesData
	err    error
}

func mockOTLPTracerProvider(t *testing.T, opts ...tracer.StartOption) (*TracerProvider, <-chan otlpPayload, func()) {
	payloads := make(chan otlpPayload, 1)
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/traces" {
			err := fmt.Errorf("unexpected OTLP request: %s %s", r.Method, r.URL.Path)
			payloads <- otlpPayload{err: err}
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			payloads <- otlpPayload{err: err}
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var data otlptrace.TracesData
		if err := proto.Unmarshal(body, &data); err != nil {
			payloads <- otlpPayload{err: err}
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		payloads <- otlpPayload{traces: &data}
		w.WriteHeader(http.StatusOK)
	}))
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", collector.URL+"/v1/traces")

	tp := NewTracerProvider(opts...)
	otel.SetTracerProvider(tp)
	return tp, payloads, func() {
		if err := tp.Shutdown(); err != nil {
			t.Fatalf("Tracer Provider shutdown failure: %v", err)
		}
		collector.Close()
	}
}

func waitForOTLPPayload(payloads <-chan otlpPayload) (*otlptrace.TracesData, error) {
	select {
	case payload := <-payloads:
		return payload.traces, payload.err
	case <-time.After(10 * time.Second):
		return nil, errors.New("timed out waiting for OTLP traces")
	}
}

func spansFromOTLPPayload(payload *otlptrace.TracesData) []*otlptrace.Span {
	var spans []*otlptrace.Span
	for _, resourceSpans := range payload.ResourceSpans {
		for _, scopeSpans := range resourceSpans.ScopeSpans {
			spans = append(spans, scopeSpans.Spans...)
		}
	}
	return spans
}

func findOTLPAttribute(span *otlptrace.Span, key string) (*otlpcommon.AnyValue, bool) {
	for _, attribute := range span.Attributes {
		if attribute.Key == key {
			return attribute.Value, true
		}
	}
	return nil, false
}

func TestSpanResourceNameDefault(t *testing.T) {
	assert := assert.New(t)
	ctx := context.Background()

	_, payloads, cleanup := mockTracerProvider(t)
	tr := otel.Tracer("")
	defer cleanup()

	_, sp := tr.Start(ctx, "OperationName")
	sp.End()

	tracer.Flush()
	traces, err := waitForPayload(payloads)
	if err != nil {
		t.Fatal(err.Error())
	}
	p := traces[0]
	assert.Equal("internal", p[0]["name"])
	assert.Equal("OperationName", p[0]["resource"])
}

func TestSpanContextRemote(t *testing.T) {
	t.Cleanup(func() { internalconfig.CreateNew() })
	t.Setenv("DD_TRACE_PROPAGATION_STYLE_INJECT", "tracecontext")
	tp, _, cleanup := mockTracerProvider(t)
	defer cleanup()
	tr := tp.Tracer("")
	sampler := sdktrace.ParentBased(sdktrace.NeverSample(),
		sdktrace.WithLocalParentSampled(sdktrace.AlwaysSample()),
		sdktrace.WithLocalParentNotSampled(sdktrace.AlwaysSample()),
		sdktrace.WithRemoteParentSampled(sdktrace.NeverSample()),
		sdktrace.WithRemoteParentNotSampled(sdktrace.NeverSample()),
	)

	t.Run("local", func(t *testing.T) {
		ctx, parent := tr.Start(t.Context(), "parent")
		defer parent.End()
		assert.False(t, parent.SpanContext().IsRemote())
		assertSpanContextPropagation(t, parent)

		parentContext := oteltrace.SpanContextFromContext(ctx)
		assert.Equal(t, parent.SpanContext().TraceID(), parentContext.TraceID())
		assert.Equal(t, parent.SpanContext().SpanID(), parentContext.SpanID())
		assert.False(t, parentContext.IsRemote())
		assert.Equal(t, sdktrace.RecordAndSample, sampler.ShouldSample(sdktrace.SamplingParameters{ParentContext: ctx}).Decision)

		_, child := tr.Start(ctx, "child")
		defer child.End()
		assert.False(t, child.SpanContext().IsRemote())
		assert.Equal(t, parentContext.TraceID(), child.SpanContext().TraceID())
		assert.NotEqual(t, parentContext.SpanID(), child.SpanContext().SpanID())
		parentSpanID := parentContext.SpanID()
		assert.Equal(t, binary.BigEndian.Uint64(parentSpanID[:]), child.(*span).DD.AsMap()[ext.MapSpanParentID])
		assertSpanContextPropagation(t, child)
	})

	for _, flags := range []string{"00", "01"} {
		t.Run("remote/"+flags, func(t *testing.T) {
			carrier := propagation.MapCarrier{
				"traceparent": "00-5b8aa5a2d2c872e8321cf37308d69df1-051581bf3cb55c11-" + flags,
			}
			ctx := propagation.TraceContext{}.Extract(t.Context(), carrier)
			parentContext := oteltrace.SpanContextFromContext(ctx)
			require.True(t, parentContext.IsValid())
			assert.True(t, parentContext.IsRemote())
			assert.Equal(t, flags == "01", parentContext.IsSampled())
			assert.Equal(t, sdktrace.Drop, sampler.ShouldSample(sdktrace.SamplingParameters{ParentContext: ctx}).Decision)

			childCtx, child := tr.Start(ctx, "child")
			defer child.End()
			assert.False(t, child.SpanContext().IsRemote())
			assert.Equal(t, parentContext.TraceID(), child.SpanContext().TraceID())
			assert.NotEqual(t, parentContext.SpanID(), child.SpanContext().SpanID())
			parentSpanID := parentContext.SpanID()
			assert.Equal(t, binary.BigEndian.Uint64(parentSpanID[:]), child.(*span).DD.AsMap()[ext.MapSpanParentID])
			assert.Equal(t, parentContext.IsSampled(), child.SpanContext().IsSampled())
			assert.Equal(t, sdktrace.RecordAndSample, sampler.ShouldSample(sdktrace.SamplingParameters{ParentContext: childCtx}).Decision)
			assertSpanContextPropagation(t, child)
		})
	}
}

func assertSpanContextPropagation(t *testing.T, sp oteltrace.Span) {
	t.Helper()
	ddContext := sp.(*span).DD.Context()
	carrier := tracer.TextMapCarrier{}
	require.NoError(t, tracer.Inject(ddContext, carrier))
	propagated := oteltrace.SpanContextFromContext(propagation.TraceContext{}.Extract(t.Context(), propagation.MapCarrier(carrier)))
	require.True(t, propagated.IsValid())
	got := sp.SpanContext()
	assert.Equal(t, oteltrace.TraceID(ddContext.TraceIDBytes()), got.TraceID())
	spanID := got.SpanID()
	assert.Equal(t, ddContext.SpanID(), binary.BigEndian.Uint64(spanID[:]))
	assert.Equal(t, propagated.TraceID(), got.TraceID())
	assert.Equal(t, propagated.SpanID(), got.SpanID())
	assert.Equal(t, propagated.TraceFlags(), got.TraceFlags())
	// Datadog tracestate fields have no defined order.
	wantDD := propagated.TraceState().Get("dd")
	gotDD := got.TraceState().Get("dd")
	require.NotEmpty(t, gotDD)
	wantFields := strings.Split(wantDD, ";")
	gotFields := strings.Split(gotDD, ";")
	slices.Sort(wantFields)
	slices.Sort(gotFields)
	assert.Equal(t, wantFields, gotFields)
}

func TestSpanSetName(t *testing.T) {
	assert := assert.New(t)

	_, payloads, cleanup := mockTracerProvider(t)
	tr := otel.Tracer("")
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, sp := tr.Start(ctx, "OldName")
	sp.SetName("NewName")
	sp.End()

	tracer.Flush()
	traces, err := waitForPayload(payloads)
	if err != nil {
		t.Fatal(err.Error())
	}
	p := traces[0]
	assert.Equal(strings.ToLower("NewName"), p[0]["name"])
}

// TestSpanSetNameUpdatesResourceOtelSemantics verifies that under OTel semantics SetName
// determines the exported OTLP span name, as when otelhttp renames "GET" to "GET /users/{id}".
func TestSpanSetNameUpdatesResourceOtelSemantics(t *testing.T) {
	// The flag is resolved when the provider is created; reload on cleanup so it
	// doesn't leak (LIFO order runs this after t.Setenv restores the env).
	t.Cleanup(func() { internalconfig.CreateNew() })
	t.Setenv("DD_TRACE_OTEL_SEMANTICS_ENABLED", "true")

	_, payloads, cleanup := mockOTLPTracerProvider(t)
	tr := otel.Tracer("")
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, sp := tr.Start(ctx, "GET")
	sp.SetName("GET /users/{id}")
	sp.End()

	tracer.Flush()
	payload, err := waitForOTLPPayload(payloads)
	require.NoError(t, err)
	spans := spansFromOTLPPayload(payload)
	require.Len(t, spans, 1)
	assert.Equal(t, "GET /users/{id}", spans[0].Name)
}

func TestSpanLink(t *testing.T) {
	assert := assert.New(t)
	_, payloads, cleanup := mockTracerProvider(t)
	tr := otel.Tracer("")
	defer cleanup()

	// Use traceID, spanID, and traceflags that can be unmarshalled from unint64 to float64 without loss of precision
	traceID, _ := oteltrace.TraceIDFromHex("00000000000001c8000000000000007b")
	spanID, _ := oteltrace.SpanIDFromHex("000000000000000f")
	traceStateVal := "dd_origin=ci"
	traceState, _ := oteltrace.ParseTraceState(traceStateVal)
	remoteSpanContext := oteltrace.NewSpanContext(
		oteltrace.SpanContextConfig{
			TraceID:    traceID,
			SpanID:     spanID,
			TraceFlags: oteltrace.FlagsSampled,
			TraceState: traceState,
			Remote:     true,
		},
	)

	// Create a span with a link to a remote span
	_, span := tr.Start(context.Background(), "span_with_link",
		oteltrace.WithLinks(oteltrace.Link{
			SpanContext: remoteSpanContext,
			Attributes:  []attribute.KeyValue{attribute.String("link.name", "alpha_transaction")},
		}))
	span.End()

	tracer.Flush()
	payload, err := waitForPayload(payloads)
	if err != nil {
		t.Fatal(err.Error())
	}
	assert.NotNil(payload)
	assert.Len(payload, 1)    // only one trace
	assert.Len(payload[0], 1) // only one span

	// Convert the span_links field from type []map[string]interface{} to a struct
	var spanLinks []tracer.SpanLink
	spanLinkBytes, _ := json.Marshal(payload[0][0]["span_links"])
	json.Unmarshal(spanLinkBytes, &spanLinks)
	assert.Len(spanLinks, 1) // only one span link

	// Ensure the span link has the correct values
	assert.Equal(uint64(123), spanLinks[0].TraceID)
	assert.Equal(uint64(456), spanLinks[0].TraceIDHigh)
	assert.Equal(uint64(15), spanLinks[0].SpanID)
	assert.Equal(map[string]string{"link.name": "alpha_transaction"}, spanLinks[0].Attributes)
	assert.Equal(traceStateVal, spanLinks[0].Tracestate)
	assert.Equal(uint32(0x80000001), spanLinks[0].Flags) // sampled and set
}

func TestSpanEnd(t *testing.T) {
	assert := assert.New(t)
	_, payloads, cleanup := mockTracerProvider(t)
	tr := otel.Tracer("")
	defer cleanup()

	name, ignoredName := "trueName", "invalidName"
	code, ignoredCode := codes.Error, codes.Ok
	msg, ignoredMsg := "error_desc", "ok_desc"
	attributes := map[string]string{"trueKey": "trueVal"}
	ignoredAttributes := map[string]string{"trueKey": "fakeVal", "invalidKey": "invalidVal"}

	_, sp := tr.Start(context.Background(), name)
	sp.SetStatus(code, msg)
	for k, v := range attributes {
		sp.SetAttributes(attribute.String(k, v))
	}
	assert.True(sp.IsRecording())
	now := time.Now()
	nowUnixNano := now.UnixNano()
	sp.AddEvent("evt1", oteltrace.WithTimestamp(now))
	sp.AddEvent("evt2", oteltrace.WithTimestamp(now), oteltrace.WithAttributes(attribute.String("key1", "value"), attribute.Int("key2", 1234)))

	sp.End()
	assert.False(sp.IsRecording())

	// following operations should not be able to modify the Span since the span has finished
	sp.SetName(ignoredName)
	sp.SetStatus(ignoredCode, ignoredMsg)
	for k, v := range ignoredAttributes {
		sp.SetAttributes(attribute.String(k, v))
		sp.SetAttributes(attribute.String(k, v))
	}

	tracer.Flush()
	traces, err := waitForPayload(payloads)
	if err != nil {
		t.Fatal(err.Error())
	}
	p := traces[0]

	assert.Equal(name, p[0]["resource"])
	assert.Equal(ext.SpanKindInternal, p[0]["name"]) // default
	assert.Equal(1.0, p[0]["error"])                 // this should be an error span
	meta := fmt.Sprintf("%v", p[0]["meta"])
	assert.Contains(meta, msg)
	// Non-semantics error path: WithError injects error.type as the wrapper's reflect type.
	assert.Contains(meta, "error.type:*errors.errorString")
	for k, v := range attributes {
		assert.Contains(meta, fmt.Sprintf("%s:%s", k, v))
	}
	for k, v := range ignoredAttributes {
		assert.NotContains(meta, fmt.Sprintf("%s:%s", k, v))
	}
	jsonMeta := fmt.Sprintf(
		"events:[{\"name\":\"evt1\",\"time_unix_nano\":%v},{\"name\":\"evt2\",\"time_unix_nano\":%v,\"attributes\":{\"key1\":\"value\",\"key2\":1234}}]",
		nowUnixNano, nowUnixNano,
	)
	assert.Contains(meta, jsonMeta)
}

// TestSpanEndKeepsUserErrorAttributes verifies that finishing an error-status span keeps
// user-set error.message, error.type and error.stack attributes instead of replacing them
// with values derived from the status description.
// See https://github.com/DataDog/dd-trace-go/issues/3708.
func TestSpanEndKeepsUserErrorAttributes(t *testing.T) {
	const statusDesc = "status description"

	tests := []struct {
		name       string
		attributes []attribute.KeyValue
		wantMeta   map[string]string
	}{
		{
			name:       "no error attributes",
			attributes: nil,
			wantMeta: map[string]string{
				ext.ErrorMsg:  statusDesc,
				ext.ErrorType: "*errors.errorString",
			},
		},
		{
			name:       "error.message",
			attributes: []attribute.KeyValue{attribute.String(ext.ErrorMsg, "custom message")},
			wantMeta: map[string]string{
				ext.ErrorMsg: "custom message",
			},
		},
		{
			name:       "error.type",
			attributes: []attribute.KeyValue{attribute.String(ext.ErrorType, "custom.ErrorType")},
			wantMeta: map[string]string{
				ext.ErrorMsg:  statusDesc,
				ext.ErrorType: "custom.ErrorType",
			},
		},
		{
			name:       "error.stack",
			attributes: []attribute.KeyValue{attribute.String(ext.ErrorStack, "custom stack")},
			wantMeta: map[string]string{
				ext.ErrorMsg:   statusDesc,
				ext.ErrorStack: "custom stack",
			},
		},
		{
			name: "all error attributes",
			attributes: []attribute.KeyValue{
				attribute.String(ext.ErrorMsg, "custom message"),
				attribute.String(ext.ErrorType, "custom.ErrorType"),
				attribute.String(ext.ErrorStack, "custom stack"),
			},
			wantMeta: map[string]string{
				ext.ErrorMsg:   "custom message",
				ext.ErrorType:  "custom.ErrorType",
				ext.ErrorStack: "custom stack",
			},
		},
	}

	_, payloads, cleanup := mockTracerProvider(t)
	tr := otel.Tracer("")
	defer cleanup()

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, sp := tr.Start(context.Background(), "op")
			sp.SetAttributes(tc.attributes...)
			sp.SetStatus(codes.Error, statusDesc)
			sp.End()

			tracer.Flush()
			traces, err := waitForPayload(payloads)
			require.NoError(t, err)
			p := traces[0][0]
			meta, ok := p["meta"].(map[string]any)
			require.True(t, ok)

			assert.Equal(t, 1.0, p["error"])
			for k, v := range tc.wantMeta {
				assert.Equal(t, v, meta[k], k)
			}
			if len(tc.attributes) > 0 {
				// The stack captured in End points at the bridge, not at the user's error.
				assert.NotContains(t, meta, ext.ErrorHandlingStack)
			} else {
				assert.Contains(t, meta, ext.ErrorHandlingStack)
			}
		})
	}
}

// This test verifies that setting the status of a span
// behaves accordingly to the Otel API spec
// (https://opentelemetry.io/docs/reference/specification/trace/api/#set-status)
// by checking the following:
//  1. attempts to set the value of `Unset` are ignored
//  2. description must only be used with `Error` value
//  3. setting the status to `Ok` is final and will override any
//     any prior or future status values
func TestSpanSetStatus(t *testing.T) {
	assert := assert.New(t)
	testData := []struct {
		code        codes.Code
		msg         string
		ignoredCode codes.Code
		ignoredMsg  string
	}{
		{
			code:        codes.Ok,
			msg:         "ok_description",
			ignoredCode: codes.Error,
			ignoredMsg:  "error_description",
		},
		{
			code:        codes.Error,
			msg:         "error_description",
			ignoredCode: codes.Unset,
			ignoredMsg:  "unset_description",
		},
	}
	_, payloads, cleanup := mockTracerProvider(t)
	tr := otel.Tracer("")
	defer cleanup()

	for _, test := range testData {
		t.Run(fmt.Sprintf("Setting Code: %d", test.code), func(t *testing.T) {
			var sp oteltrace.Span
			testStatus := func() {
				sp.End()
				tracer.Flush()
				traces, err := waitForPayload(payloads)
				if err != nil {
					t.Fatal(err.Error())
				}
				p := traces[0]
				// An error description is set IFF the span has an error
				// status code value. Messages related to any other status code
				// are ignored.
				meta := fmt.Sprintf("%v", p[0]["meta"])
				if test.code == codes.Error {
					assert.Contains(meta, test.msg)
				} else {
					assert.NotContains(meta, test.msg)
				}
				assert.NotContains(meta, test.ignoredCode)
			}
			_, sp = tr.Start(context.Background(), "test")
			sp.SetStatus(test.code, test.msg)
			sp.SetStatus(test.ignoredCode, test.ignoredMsg)
			testStatus()

			_, sp = tr.Start(context.Background(), "test")
			sp.SetStatus(test.code, test.msg)
			sp.SetStatus(test.ignoredCode, test.ignoredMsg)
			testStatus()
		})
	}
}

func TestSpanAddEvent(t *testing.T) {
	_, _, cleanup := mockTracerProvider(t)
	tr := otel.Tracer("")
	defer cleanup()

	t.Run("event with attributes", func(t *testing.T) {
		assert := assert.New(t)
		_, sp := tr.Start(context.Background(), "span_event")
		// When no timestamp option is provided, otel will generate a timestamp for the event
		// We can't know the exact time that the event is added, but we can create start and end "bounds" and assert
		// that the event's eventual timestamp is between those bounds
		timeStartBound := time.Now().UnixNano()
		sp.AddEvent("My event!", oteltrace.WithAttributes(
			attribute.Int("pid", 4328),
			attribute.String("signal", "SIGHUP"),
			// two attributes with same key, last-set attribute takes precedence
			attribute.Bool("condition", true),
			attribute.Bool("condition", false),
		))
		timeEndBound := time.Now().UnixNano()
		sp.End()
		dd := sp.(*span)

		// Assert event exists under span events
		assert.Len(dd.events, 1)
		e := dd.events[0]
		assert.Equal(e.name, "My event!")

		cfg := tracer.SpanEventConfig{}
		for _, opt := range e.options {
			opt(&cfg)
		}
		// assert event timestamp is [around] the expected time
		assert.True((cfg.Time.UnixNano()) >= timeStartBound && cfg.Time.UnixNano() <= timeEndBound)
		// Assert both attributes exist on the event
		assert.Len(cfg.Attributes, 3)
		// Assert attribute key-value fields
		// note that attribute.Int("pid", 4328) created an attribute with value int64(4328), hence why the `want` is in int64 format
		wantAttrs := map[string]any{
			"pid":       int64(4328),
			"signal":    "SIGHUP",
			"condition": false,
		}
		for k, v := range wantAttrs {
			assert.True(attributesContains(cfg.Attributes, k, v))
		}
	})
	t.Run("event with timestamp", func(t *testing.T) {
		assert := assert.New(t)
		_, sp := tr.Start(context.Background(), "span_event")
		// generate micro and nano second timestamps
		now := time.Now()
		timeMicro := now.UnixMicro()
		// pass microsecond timestamp into timestamp option
		sp.AddEvent("My event!", oteltrace.WithTimestamp(time.UnixMicro(timeMicro)))
		sp.End()

		dd := sp.(*span)
		assert.Len(dd.events, 1)
		e := dd.events[0]

		cfg := tracer.SpanEventConfig{}
		for _, opt := range e.options {
			opt(&cfg)
		}
		// assert resulting timestamp is in nanoseconds
		assert.Equal(timeMicro*1000, cfg.Time.UnixNano())
	})
	t.Run("mulitple events", func(t *testing.T) {
		assert := assert.New(t)
		_, sp := tr.Start(context.Background(), "sp")
		now := time.Now()
		sp.AddEvent("evt1", oteltrace.WithTimestamp(now))
		sp.AddEvent("evt2", oteltrace.WithTimestamp(now))
		sp.End()
		dd := sp.(*span)
		assert.Len(dd.events, 2)
	})
}

// attributesContains returns true if attrs contains an attribute.KeyValue with the provided key and val
func attributesContains(attrs map[string]any, key string, val any) bool {
	for k, v := range attrs {
		if k == key && v == val {
			return true
		}
	}
	return false
}

type recordErrorTestErr struct{ msg string }

func (e recordErrorTestErr) Error() string { return e.msg }

func TestSpanRecordError(t *testing.T) {
	_, _, cleanup := mockTracerProvider(t)
	tr := otel.Tracer("")
	defer cleanup()

	eventAttrs := func(sp oteltrace.Span) map[string]any {
		dd := sp.(*span)
		for _, ev := range dd.events {
			if ev.name == "exception" {
				cfg := tracer.SpanEventConfig{}
				for _, opt := range ev.options {
					opt(&cfg)
				}
				return cfg.Attributes
			}
		}
		return nil
	}

	t.Run("records exception event with type and message", func(t *testing.T) {
		assert := assert.New(t)
		_, sp := tr.Start(context.Background(), "span_record_error")
		sp.RecordError(errors.New("boom"))
		sp.End()
		dd := sp.(*span)

		assert.Len(dd.events, 1)
		assert.Equal("exception", dd.events[0].name)
		attrs := eventAttrs(sp)
		assert.True(attributesContains(attrs, "exception.type", "*errors.errorString"))
		assert.True(attributesContains(attrs, "exception.message", "boom"))
		// No stack trace unless explicitly requested.
		_, hasStack := attrs["exception.stacktrace"]
		assert.False(hasStack)
	})

	t.Run("records stack trace when requested", func(t *testing.T) {
		assert := assert.New(t)
		_, sp := tr.Start(context.Background(), "span_record_error_stack")
		sp.RecordError(errors.New("boom"), oteltrace.WithStackTrace(true))
		sp.End()

		attrs := eventAttrs(sp)
		stack, ok := attrs["exception.stacktrace"].(string)
		assert.True(ok)
		assert.NotEmpty(stack)
	})

	t.Run("named error type uses fully-qualified exception.type", func(t *testing.T) {
		assert := assert.New(t)
		_, sp := tr.Start(context.Background(), "span_record_error_named")
		sp.RecordError(recordErrorTestErr{"boom"})
		sp.End()

		attrs := eventAttrs(sp)
		// Named value types use the full pkg-path form, matching the OTel SDK.
		assert.True(attributesContains(attrs,
			"exception.type", "github.com/DataDog/dd-trace-go/v2/ddtrace/opentelemetry.recordErrorTestErr"))
	})

	t.Run("nil error is a no-op", func(t *testing.T) {
		assert := assert.New(t)
		_, sp := tr.Start(context.Background(), "span_record_error_nil")
		sp.RecordError(nil)
		sp.End()
		dd := sp.(*span)
		assert.Empty(dd.events)
	})

	t.Run("non-recording span is a no-op", func(t *testing.T) {
		assert := assert.New(t)
		_, sp := tr.Start(context.Background(), "span_record_error_finished")
		sp.End() // span is no longer recording
		assert.False(sp.IsRecording())
		sp.RecordError(errors.New("boom"))
		dd := sp.(*span)
		assert.Empty(dd.events)
	})
}

// TestSpanRecordErrorDoesNotSetStatus covers the spec contract that RecordError
// records an exception event but must NOT mark the span as errored — the error
// status is only set via SetStatus.
func TestSpanRecordErrorDoesNotSetStatus(t *testing.T) {
	assert := assert.New(t)
	_, payloads, cleanup := mockTracerProvider(t)
	tr := otel.Tracer("")
	defer cleanup()

	_, sp := tr.Start(context.Background(), "op")
	sp.RecordError(errors.New("boom"))
	sp.End()

	tracer.Flush()
	traces, err := waitForPayload(payloads)
	if err != nil {
		t.Fatal(err.Error())
	}
	p := traces[0]
	assert.NotEqual(1.0, p[0]["error"], "RecordError must not flag the span as errored")
	meta := fmt.Sprintf("%v", p[0]["meta"])
	assert.NotContains(meta, "error.message")
	assert.NotContains(meta, "error.type")
}

func TestSpanContextWithStartOptions(t *testing.T) {
	assert := assert.New(t)
	_, payloads, cleanup := mockTracerProvider(t)
	tr := otel.Tracer("")
	defer cleanup()

	startTime := time.Now()
	duration := time.Second * 5
	spanID := uint64(1234567890)
	ctx, sp := tr.Start(
		ContextWithStartOptions(context.Background(),
			tracer.ResourceName("persisted_ctx_rsc"),
			tracer.ServiceName("persisted_srv"),
			tracer.StartTime(startTime),
			tracer.WithSpanID(spanID),
		), "op_name",
		oteltrace.WithAttributes(
			attribute.String(ext.ResourceName, ""),
			attribute.String(ext.ServiceName, "discarded")),
		oteltrace.WithSpanKind(oteltrace.SpanKindProducer),
	)

	_, child := tr.Start(ctx, "child")
	ddChild := child.(*span)
	// this verifies that options passed to the parent, such as tracer.WithSpanID(spanID)
	// weren't passed down to the child
	assert.NotEqual(spanID, ddChild.DD.Context().SpanID())
	child.End()

	EndOptions(sp, tracer.FinishTime(startTime.Add(duration)))
	sp.End()

	tracer.Flush()
	traces, err := waitForPayload(payloads)
	if err != nil {
		t.Fatal(err.Error())
	}
	p := traces[0]
	t.Logf("%v", p[0])
	assert.Len(p, 2)
	assert.Equal("persisted_srv", p[0]["service"])
	assert.Equal("persisted_ctx_rsc", p[0]["resource"])
	assert.Equal(1234567890.0, p[0]["span_id"])
	assert.Equal("producer", p[0]["name"])
	meta := fmt.Sprintf("%v", p[0]["meta"])
	assert.Contains(meta, "producer")
	assert.Equal(float64(startTime.UnixNano()), p[0]["start"])
	assert.Equal(float64(duration.Nanoseconds()), p[0]["duration"])
	assert.NotContains(p, "discarded")
	assert.NotEqual(1234567890.0, p[1]["span_id"])
}

func TestSpanContextWithStartOptionsPriorityOrder(t *testing.T) {
	assert := assert.New(t)

	_, payloads, cleanup := mockTracerProvider(t)
	tr := otel.Tracer("")
	defer cleanup()

	startTime := time.Now()
	_, sp := tr.Start(
		ContextWithStartOptions(context.Background(),
			tracer.ResourceName("persisted_ctx_rsc"),
			tracer.ServiceName("persisted_srv"),
		), "op_name",
		oteltrace.WithTimestamp(startTime.Add(time.Second)),
		oteltrace.WithAttributes(attribute.String(ext.ServiceName, "discarded")),
		oteltrace.WithSpanKind(oteltrace.SpanKindProducer))
	sp.End()

	tracer.Flush()
	traces, err := waitForPayload(payloads)
	if err != nil {
		t.Fatal(err.Error())
	}
	p := traces[0]
	assert.Equal("persisted_srv", p[0]["service"])
	assert.Equal("persisted_ctx_rsc", p[0]["resource"])
	meta := fmt.Sprintf("%v", p[0]["meta"])
	assert.Contains(meta, "producer")
	assert.NotContains(p, "discarded")
}

func TestSpanEndOptionsPriorityOrder(t *testing.T) {
	assert := assert.New(t)

	_, payloads, cleanup := mockTracerProvider(t)
	tr := otel.Tracer("")
	defer cleanup()

	startTime := time.Now()
	_, sp := tr.Start(
		ContextWithStartOptions(context.Background(),
			tracer.ResourceName("ctx_rsc"),
			tracer.ServiceName("ctx_srv"),
			tracer.StartTime(startTime),
			tracer.WithSpanID(1234567890),
		), "op_name")

	EndOptions(sp, tracer.FinishTime(startTime.Add(time.Second)))
	// Next Calls to EndOptions do not keep previous options
	EndOptions(sp, tracer.FinishTime(startTime.Add(time.Second*5)))
	// EndOptions timestamp should prevail
	sp.End(oteltrace.WithTimestamp(startTime.Add(time.Second * 3)))
	duration := time.Second * 5
	// making sure end options don't have effect after the span has returned
	EndOptions(sp, tracer.FinishTime(startTime.Add(duration)))
	sp.End()

	tracer.Flush()
	traces, err := waitForPayload(payloads)
	if err != nil {
		t.Fatal(err.Error())
	}
	p := traces[0]
	assert.Equal(float64(duration.Nanoseconds()), p[0]["duration"])
}

func TestSpanEndOptions(t *testing.T) {
	assert := assert.New(t)

	_, payloads, cleanup := mockTracerProvider(t)
	tr := otel.Tracer("")
	defer cleanup()

	spanID := uint64(1234567890)
	startTime := time.Now()
	duration := time.Second * 5
	_, sp := tr.Start(
		ContextWithStartOptions(context.Background(),
			tracer.ResourceName("ctx_rsc"),
			tracer.ServiceName("ctx_srv"),
			tracer.StartTime(startTime),
			tracer.WithSpanID(spanID),
		), "op_name")
	EndOptions(sp, tracer.FinishTime(startTime.Add(duration)),
		tracer.WithError(errors.New("persisted_option")))
	sp.End()
	tracer.Flush()
	traces, err := waitForPayload(payloads)
	if err != nil {
		t.Fatal(err.Error())
	}
	p := traces[0]
	assert.Equal("ctx_srv", p[0]["service"])
	assert.Equal("ctx_rsc", p[0]["resource"])
	assert.Equal(1234567890.0, p[0]["span_id"])
	assert.Equal(float64(startTime.UnixNano()), p[0]["start"])
	assert.Equal(float64(duration.Nanoseconds()), p[0]["duration"])
	meta := fmt.Sprintf("%v", p[0]["meta"])
	assert.Contains(meta, "persisted_option")
	assert.Equal(1.0, p[0]["error"]) // this should be an error span
}

func TestSpanSetAttributes(t *testing.T) {
	assert := assert.New(t)

	_, payloads, cleanup := mockTracerProvider(t)
	tr := otel.Tracer("")
	defer cleanup()

	toBeIgnored := map[string]string{"k1": "v1_old"}
	attributes := map[string]string{
		"k2": "v2",
		"k1": "v1_new",
		// maps to 'name'
		"operation.name": "ops",
		// maps to 'service'
		"service.name": "srv",
		// maps to 'resource'
		"resource.name": "rsr",
		// maps to 'type'
		"span.type": "db",
	}

	_, sp := tr.Start(context.Background(), "test")
	for k, v := range toBeIgnored {
		sp.SetAttributes(attribute.String(k, v))
	}
	for k, v := range attributes {
		sp.SetAttributes(attribute.String(k, v))
	}
	// maps to '_dd1.sr.eausr'
	sp.SetAttributes(attribute.Int("analytics.event", 1))

	sp.End()
	tracer.Flush()
	traces, err := waitForPayload(payloads)
	if err != nil {
		t.Fatal(err.Error())
	}
	p := traces[0]
	meta := fmt.Sprintf("%v", p[0]["meta"])
	for k, v := range toBeIgnored {
		assert.NotContains(meta, fmt.Sprintf("%s:%s", k, v))
	}
	assert.Contains(meta, fmt.Sprintf("%s:%s", "k1", "v1_new"))
	assert.Contains(meta, fmt.Sprintf("%s:%s", "k2", "v2"))

	// reserved attributes
	assert.NotContains(meta, fmt.Sprintf("%s:%s", "name", "ops"))
	assert.NotContains(meta, fmt.Sprintf("%s:%s", "service", "srv"))
	assert.NotContains(meta, fmt.Sprintf("%s:%s", "resource", "rsr"))
	assert.NotContains(meta, fmt.Sprintf("%s:%s", "type", "db"))
	assert.Equal("ops", p[0]["name"])
	assert.Equal("srv", p[0]["service"])
	assert.Equal("rsr", p[0]["resource"])
	assert.Equal("db", p[0]["type"])
	metrics := fmt.Sprintf("%v", p[0]["metrics"])
	assert.Contains(metrics, fmt.Sprintf("%s:%s", "_dd1.sr.eausr", "1"))
}

func TestSpanSetAttributesWithRemapping(t *testing.T) {
	assert := assert.New(t)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_, payloads, cleanup := mockTracerProvider(t)
	tr := otel.Tracer("")
	defer cleanup()

	_, sp := tr.Start(ctx, "custom")
	sp.SetAttributes(attribute.String("graphql.operation.type", "subscription"))

	sp.End()

	tracer.Flush()
	traces, err := waitForPayload(payloads)
	if err != nil {
		t.Fatal(err.Error())
	}
	p := traces[0]
	assert.Equal("graphql.server.request", p[0]["name"])
}

func TestTracerStartOptions(t *testing.T) {
	assert := assert.New(t)

	_, payloads, cleanup := mockTracerProvider(t, tracer.WithEnv("test_env"), tracer.WithService("test_serv"))
	tr := otel.Tracer("")
	defer cleanup()

	_, sp := tr.Start(context.Background(), "test")
	sp.End()
	tracer.Flush()
	traces, err := waitForPayload(payloads)
	if err != nil {
		t.Fatal(err.Error())
	}
	p := traces[0]
	assert.Equal("test_serv", p[0]["service"])
	meta := fmt.Sprintf("%v", p[0]["meta"])
	assert.Contains(meta, fmt.Sprintf("%s:%s", "env", "test_env"))
}

func TestOperationNameRemapping(t *testing.T) {
	assert := assert.New(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_, payloads, cleanup := mockTracerProvider(t)
	tr := otel.Tracer("")
	defer cleanup()

	_, sp := tr.Start(ctx, "operation", oteltrace.WithAttributes(attribute.String("graphql.operation.type", "subscription")))
	sp.End()

	tracer.Flush()
	traces, err := waitForPayload(payloads)
	if err != nil {
		t.Fatal(err.Error())
	}
	p := traces[0]
	assert.Equal("graphql.server.request", p[0]["name"])
}
func TestRemapName(t *testing.T) {
	assert := assert.New(t)
	testCases := []struct {
		spanKind oteltrace.SpanKind
		in       []attribute.KeyValue
		out      string
	}{
		{
			in:  []attribute.KeyValue{attribute.String("operation.name", "Ops")},
			out: "ops",
		},
		{
			in:  []attribute.KeyValue{},
			out: "internal",
		},
		{
			in:       []attribute.KeyValue{attribute.String("http.request.method", "POST")},
			spanKind: oteltrace.SpanKindClient,
			out:      "http.client.request",
		},
		{
			in:       []attribute.KeyValue{attribute.String("http.request.method", "POST")},
			spanKind: oteltrace.SpanKindServer,
			out:      "http.server.request",
		},
		{
			in:       []attribute.KeyValue{attribute.String("db.system", "Redis")},
			spanKind: oteltrace.SpanKindClient,
			out:      "redis.query",
		},
		{
			in:       []attribute.KeyValue{attribute.String("messaging.system", "kafka"), attribute.String("messaging.operation", "receive")},
			spanKind: oteltrace.SpanKindProducer,
			out:      "kafka.receive",
		},
		{
			in:       []attribute.KeyValue{attribute.String("messaging.system", "kafka"), attribute.String("messaging.operation", "receive")},
			spanKind: oteltrace.SpanKindConsumer,
			out:      "kafka.receive",
		},
		{
			in:       []attribute.KeyValue{attribute.String("messaging.system", "kafka"), attribute.String("messaging.operation", "receive")},
			spanKind: oteltrace.SpanKindClient,
			out:      "kafka.receive",
		},
		{
			in:       []attribute.KeyValue{attribute.String("rpc.system", "aws-api"), attribute.String("rpc.service", "Example_Method")},
			spanKind: oteltrace.SpanKindClient,
			out:      "aws." + "example_method" + ".request",
		},
		{
			in:       []attribute.KeyValue{attribute.String("rpc.system", "aws-api"), attribute.String("rpc.service", "")},
			spanKind: oteltrace.SpanKindClient,
			out:      "aws.client.request",
		},
		{
			in:       []attribute.KeyValue{attribute.String("rpc.system", "myservice.EchoService")},
			spanKind: oteltrace.SpanKindClient,
			out:      "myservice.echoservice.client.request",
		},
		{
			in:       []attribute.KeyValue{attribute.String("rpc.system", "myservice.EchoService")},
			spanKind: oteltrace.SpanKindServer,
			out:      "myservice.echoservice.server.request",
		},
		{
			in:       []attribute.KeyValue{attribute.String("faas.invoked_provider", "some_provIDER"), attribute.String("faas.invoked_name", "some_NAME")},
			spanKind: oteltrace.SpanKindClient,
			out:      "some_provider.some_name.invoke",
		},
		{
			in:       []attribute.KeyValue{attribute.String("faas.trigger", "some_NAME")},
			spanKind: oteltrace.SpanKindServer,
			out:      "some_name.invoke",
		},
		{
			in:  []attribute.KeyValue{attribute.String("graphql.operation.type", "subscription")},
			out: "graphql.server.request",
		},
		{
			in:       []attribute.KeyValue{attribute.String("network.protocol.name", "amqp")},
			spanKind: oteltrace.SpanKindServer,
			out:      "amqp.server.request",
		},
		{
			in:       []attribute.KeyValue{attribute.String("network.protocol.name", "")},
			spanKind: oteltrace.SpanKindServer,
			out:      "server.request",
		},
		{
			in:       []attribute.KeyValue{attribute.String("network.protocol.name", "amqp")},
			spanKind: oteltrace.SpanKindClient,
			out:      "amqp.client.request",
		},
		{
			in:       []attribute.KeyValue{attribute.String("network.protocol.name", "")},
			spanKind: oteltrace.SpanKindClient,
			out:      "client.request",
		},
		{
			in:       []attribute.KeyValue{attribute.String("messaging.system", "kafka"), attribute.String("messaging.operation", "receive")},
			spanKind: oteltrace.SpanKindServer,
			out:      "kafka.receive",
		},
		{
			in:  []attribute.KeyValue{attribute.Int("operation.name", 2)},
			out: "internal",
		},
	}
	_, payloads, cleanup := mockTracerProvider(t, tracer.WithEnv("test_env"), tracer.WithService("test_serv"))
	tr := otel.Tracer("")
	defer cleanup()

	for _, test := range testCases {
		t.Run("", func(t *testing.T) {
			_, sp := tr.Start(context.Background(), "some_name",
				oteltrace.WithSpanKind(test.spanKind), oteltrace.WithAttributes(test.in...))
			sp.End()

			tracer.Flush()
			traces, err := waitForPayload(payloads)
			if err != nil {
				t.Fatal(err.Error())
			}
			p := traces[0]
			assert.Equal(test.out, p[0]["name"])
		})
	}
}

func TestRemapWithMultipleSetAttributes(t *testing.T) {
	assert := assert.New(t)

	_, payloads, cleanup := mockTracerProvider(t, tracer.WithEnv("test_env"), tracer.WithService("test_serv"))
	tr := otel.Tracer("")
	defer cleanup()

	_, sp := tr.Start(context.Background(), "otel_span_name",
		oteltrace.WithSpanKind(oteltrace.SpanKindServer))

	sp.SetAttributes(attribute.String("http.request.method", "GET"))
	sp.SetAttributes(attribute.String("resource.name", "new.name"))
	sp.SetAttributes(attribute.String("operation.name", "Overriden.name"))
	sp.SetAttributes(attribute.String("service.name", "new.service.name"))
	sp.SetAttributes(attribute.String("span.type", "new.span.type"))
	sp.SetAttributes(attribute.String("analytics.event", "true"))
	sp.SetAttributes(attribute.Int("http.response.status_code", 200))
	sp.End()

	tracer.Flush()
	traces, err := waitForPayload(payloads)
	if err != nil {
		t.Fatal(err.Error())
	}
	p := traces[0]
	assert.Equal("overriden.name", p[0]["name"])
	assert.Equal("new.name", p[0]["resource"])
	assert.Equal("new.service.name", p[0]["service"])
	assert.Equal("new.span.type", p[0]["type"])
	metrics := fmt.Sprintf("%v", p[0]["metrics"])
	assert.Contains(metrics, fmt.Sprintf("%s:%s", "_dd1.sr.eausr", "1"))
	meta := fmt.Sprintf("%v", p[0]["meta"])
	assert.Contains(meta, fmt.Sprintf("%s:%s", "http.status_code", "200"))
}

func TestToReservedAttributesOtelSemantics(t *testing.T) {
	assert := assert.New(t)

	// Under OTel semantics, reserved tags are passed through unchanged.
	k, v := toReservedAttributes("operation.name", attribute.StringValue("Op"), true)
	assert.Equal("operation.name", k)
	assert.Equal("Op", v)

	k, _ = toReservedAttributes("analytics.event", attribute.BoolValue(true), true)
	assert.Equal("analytics.event", k)

	k, v = toReservedAttributes("http.response.status_code", attribute.IntValue(500), true)
	assert.Equal("http.response.status_code", k)
	assert.Equal(int64(500), v)

	// Without OTel semantics, the same tags are remapped to Datadog conventions.
	k, _ = toReservedAttributes("operation.name", attribute.StringValue("Op"), false)
	assert.Equal(ext.SpanName, k)
	k, _ = toReservedAttributes("http.response.status_code", attribute.IntValue(500), false)
	assert.Equal("http.status_code", k)
}

// TestRemapStatusCodeOtelSemantics verifies that under OTel semantics the bridge keeps
// http.response.status_code instead of remapping it to the legacy http.status_code tag.
func TestRemapStatusCodeOtelSemantics(t *testing.T) {
	// Reload global config on cleanup so the flag doesn't leak; LIFO order runs this
	// after t.Setenv restores the env.
	t.Cleanup(func() { internalconfig.CreateNew() })
	t.Setenv("DD_TRACE_OTEL_SEMANTICS_ENABLED", "true")

	_, payloads, cleanup := mockOTLPTracerProvider(t, tracer.WithEnv("test_env"), tracer.WithService("test_serv"))
	tr := otel.Tracer("")
	defer cleanup()

	_, sp := tr.Start(context.Background(), "otel_span_name",
		oteltrace.WithSpanKind(oteltrace.SpanKindServer))
	sp.SetAttributes(attribute.Int("http.response.status_code", 200))
	sp.End()

	tracer.Flush()
	payload, err := waitForOTLPPayload(payloads)
	require.NoError(t, err)
	spans := spansFromOTLPPayload(payload)
	require.Len(t, spans, 1)

	statusCode, found := findOTLPAttribute(spans[0], "http.response.status_code")
	require.True(t, found)
	integer, ok := statusCode.Value.(*otlpcommon.AnyValue_IntValue)
	require.True(t, ok, "http.response.status_code must be an OTLP integer")
	assert.Equal(t, int64(200), integer.IntValue)
	_, found = findOTLPAttribute(spans[0], "http.status_code")
	assert.False(t, found)
}

// TestSpanEndErrorTypeOtelSemantics verifies that finishing an error-status span under
// OTel semantics marks it errored without injecting Datadog's error.type or
// error.handling_stack: an instrumentation-set error.type survives, and when none is set
// no reflect-type value is injected. (The non-semantics path is covered by TestSpanEnd.)
func TestSpanEndErrorTypeOtelSemantics(t *testing.T) {
	// Finish an error-status span under semantics, optionally with an
	// instrumentation-set error.type, and return the exported OTLP span.
	run := func(t *testing.T, instrumentationErrorType string) *otlptrace.Span {
		t.Cleanup(func() { internalconfig.CreateNew() })
		t.Setenv("DD_TRACE_OTEL_SEMANTICS_ENABLED", "true")

		_, payloads, cleanup := mockOTLPTracerProvider(t)
		tr := otel.Tracer("")
		defer cleanup()

		_, sp := tr.Start(context.Background(), "op")
		if instrumentationErrorType != "" {
			sp.SetAttributes(attribute.String(ext.ErrorType, instrumentationErrorType))
		}
		sp.SetStatus(codes.Error, "boom")
		sp.End()

		tracer.Flush()
		payload, err := waitForOTLPPayload(payloads)
		require.NoError(t, err)
		spans := spansFromOTLPPayload(payload)
		require.Len(t, spans, 1)
		return spans[0]
	}

	t.Run("preserves instrumentation error.type", func(t *testing.T) {
		span := run(t, "*net.OpError")
		assert.Equal(t, otlptrace.Status_STATUS_CODE_ERROR, span.Status.Code)
		errorType, found := findOTLPAttribute(span, ext.ErrorType)
		require.True(t, found)
		assert.Equal(t, "*net.OpError", errorType.GetStringValue())
		_, found = findOTLPAttribute(span, ext.ErrorHandlingStack)
		assert.False(t, found)
	})

	t.Run("injects no error.type when instrumentation sets none", func(t *testing.T) {
		span := run(t, "")
		assert.Equal(t, otlptrace.Status_STATUS_CODE_ERROR, span.Status.Code)
		_, found := findOTLPAttribute(span, ext.ErrorType)
		assert.False(t, found)
		_, found = findOTLPAttribute(span, ext.ErrorHandlingStack)
		assert.False(t, found)
	})
}

// TestSpanEndErrorTypeOtelSemanticsOTLPRoundTrip finishes a bridge span under OTel
// semantics with OTLP export enabled and asserts on the exported protobuf, so the bridge
// End() behavior and the OTLP conversion are verified as a composed whole rather than
// separately (End() via TestSpanEndErrorTypeOtelSemantics, conversion via
// TestConvertSpanAttributesOtelSemantics).
func TestSpanEndErrorTypeOtelSemanticsOTLPRoundTrip(t *testing.T) {
	assert := assert.New(t)

	// The OTLP writer builds its own HTTP client, so httpmem/WithHTTPClient cannot be
	// used here; it needs a real listener.
	bodies := make(chan []byte, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b, err := io.ReadAll(r.Body); err == nil && len(b) > 0 {
			select {
			case bodies <- b:
			default:
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// Reload global config on cleanup so the flags don't leak; LIFO order runs this
	// after t.Setenv restores the env.
	t.Cleanup(func() { internalconfig.CreateNew() })
	t.Setenv("DD_TRACE_OTEL_SEMANTICS_ENABLED", "true")
	t.Setenv("OTEL_TRACES_EXPORTER", "otlp")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", srv.URL)
	internalconfig.CreateNew()

	tp := NewTracerProvider()
	_, sp := tp.Tracer("").Start(context.Background(), "op")
	// Instrumentation sets the stable OTel error.type attribute (as otelhttp does on a
	// failed request), then reports the error status.
	sp.SetAttributes(attribute.String(ext.ErrorType, "*net.OpError"))
	sp.SetStatus(codes.Error, "boom")
	sp.End()
	// Shutdown drains the OTLP writer; tracer.Flush() does not cover it.
	if err := tp.Shutdown(); err != nil {
		t.Fatalf("Tracer Provider shutdown failure: %v", err)
	}

	var body []byte
	select {
	case body = <-bodies:
	case <-time.After(10 * time.Second):
		t.Fatal("Timed out waiting for the OTLP payload")
	}

	var td otlptrace.TracesData
	if err := proto.Unmarshal(body, &td); err != nil {
		t.Fatalf("Failed to unmarshal the OTLP payload: %v", err)
	}

	var found *otlptrace.Span
	for _, rs := range td.GetResourceSpans() {
		for _, ss := range rs.GetScopeSpans() {
			for _, s := range ss.GetSpans() {
				if s.GetName() == "op" {
					found = s
				}
			}
		}
	}
	if found == nil {
		t.Fatal("Exported OTLP payload contained no span named \"op\"")
	}

	attrs := make(map[string]string, len(found.GetAttributes()))
	for _, kv := range found.GetAttributes() {
		attrs[kv.GetKey()] = kv.GetValue().GetStringValue()
	}

	// The error state rides on the OTLP status, and the instrumentation-set error.type
	// survives as a span attribute.
	assert.Equal(otlptrace.Status_STATUS_CODE_ERROR, found.GetStatus().GetCode())
	assert.Equal("boom", found.GetStatus().GetMessage())
	assert.Equal("*net.OpError", attrs[ext.ErrorType])
	// DD-only tags stay out of the OTLP attributes.
	for _, k := range []string{ext.ErrorMsg, ext.ErrorStack, ext.ErrorHandlingStack, ext.SpanKind, "operation.name", ext.ResourceName} {
		_, ok := attrs[k]
		assert.Falsef(ok, "%q should not be exported under OTel semantics", k)
	}
}
