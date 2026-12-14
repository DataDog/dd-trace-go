// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package cloudevents

import (
	"context"
	"errors"
	"net"
	"net/http"
	"testing"

	"github.com/DataDog/orchestrion/runtime/built"
	cloudeventssdk "github.com/cloudevents/sdk-go/v2"
	"github.com/cloudevents/sdk-go/v2/client"
	cehttp "github.com/cloudevents/sdk-go/v2/protocol/http"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cloudeventstrace "github.com/DataDog/dd-trace-go/contrib/cloudevents/sdk-go.v2/v2"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/x/agenttest"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/x/tracertest"
	"github.com/DataDog/dd-trace-go/v2/internal/otelc"
)

const componentName = "cloudevents/sdk-go.v2"

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// accepted answers every request with 200 OK without a network call.
var accepted = roundTripFunc(func(req *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: req}, nil
})

func httpOptions() []cehttp.Option {
	return []cehttp.Option{cehttp.WithTarget("http://cloudevents.invalid/"), cehttp.WithRoundTripper(accepted)}
}

func senderAndOption() (any, client.Option) {
	return sender{}, client.WithUUIDs()
}

// TestConstructors checks that each way to build a client sends exactly one
// traced event.
func TestConstructors(t *testing.T) {
	require.True(t, built.WithOrchestrion || otelc.Enabled(),
		"this test must be run with either orchestrion or otelc enabled")

	for _, tc := range []struct {
		name string
		// otelcOnly marks constructors that orchestrion does not wrap: it wraps
		// direct calls to client.New only.
		otelcOnly bool
		build     func() (client.Client, error)
	}{
		{name: "client.New", build: func() (client.Client, error) { return client.New(sender{}) }},
		{name: "client.New/spread", build: func() (client.Client, error) {
			opts := []client.Option{client.WithUUIDs()}
			return client.New(sender{}, opts...)
		}},
		{name: "client.New/multi-value", build: func() (client.Client, error) { return client.New(senderAndOption()) }},
		{name: "client.New/protocol", build: func() (client.Client, error) {
			p, err := cehttp.New(httpOptions()...)
			require.NoError(t, err)
			return client.New(p)
		}},
		{name: "client.New/contrib service", build: func() (client.Client, error) {
			return client.New(sender{}, client.WithObservabilityService(cloudeventstrace.New()))
		}},
		{name: "contrib NewClient", build: func() (client.Client, error) { return cloudeventstrace.NewClient(sender{}) }},
		{name: "client.NewObserved", otelcOnly: true, build: func() (client.Client, error) { return client.NewObserved(sender{}) }},
		{name: "client.NewHTTP", otelcOnly: true, build: func() (client.Client, error) { return client.NewHTTP(httpOptions()...) }},
		{name: "client.NewDefault", otelcOnly: true, build: func() (client.Client, error) { return client.NewDefault(httpOptions()...) }},
		{name: "cloudevents.NewClient", otelcOnly: true, build: func() (client.Client, error) { return cloudeventssdk.NewClient(sender{}) }},
		{name: "cloudevents.NewClientObserved", otelcOnly: true, build: func() (client.Client, error) {
			return cloudeventssdk.NewClientObserved(sender{})
		}},
		{name: "cloudevents.NewClientHTTP", otelcOnly: true, build: func() (client.Client, error) {
			return cloudeventssdk.NewClientHTTP(httpOptions()...)
		}},
		{name: "cloudevents.NewDefaultClient", otelcOnly: true, build: func() (client.Client, error) {
			return cloudeventssdk.NewDefaultClient(httpOptions()...)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.otelcOnly && !otelc.Enabled() {
				t.Skip("orchestrion wraps direct client.New calls only")
			}
			spans := traced(t, func(ctx context.Context) {
				root, ctx := tracer.StartSpanFromContext(ctx, "test.root")
				defer root.Finish()
				c, err := tc.build()
				require.NoError(t, err)
				require.True(t, cloudeventssdk.IsACK(c.Send(ctx, newEvent())))
			})
			root := requireOne(t, spans, "test.root")
			send := requireOne(t, spans, "cloudevents.send")
			require.Len(t, spans, 2)
			assert.Equal(t, root.SpanID, send.ParentID)
			assert.Equal(t, "com.example.created", send.Resource)
		})
	}
}

// TestConstructorError checks that a constructor error reaches the caller
// unchanged.
func TestConstructorError(t *testing.T) {
	require.True(t, built.WithOrchestrion || otelc.Enabled(),
		"this test must be run with either orchestrion or otelc enabled")
	errOption := errors.New("option failed")
	c, err := client.New(sender{}, func(any) error { return errOption })
	assert.Nil(t, c)
	assert.ErrorIs(t, err, errOption)
}

// TestReceive checks the send and process spans of an event delivered over
// HTTP to a receiver.
func TestReceive(t *testing.T) {
	require.True(t, built.WithOrchestrion || otelc.Enabled(),
		"this test must be run with either orchestrion or otelc enabled")
	spans := traced(t, func(ctx context.Context) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		rp, err := cehttp.New(cehttp.WithListener(l))
		require.NoError(t, err)
		receiver, err := client.New(rp)
		require.NoError(t, err)

		received := make(chan struct{})
		recvCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() {
			done <- receiver.StartReceiver(recvCtx, func(context.Context, cloudeventssdk.Event) {
				close(received)
			})
		}()

		sp, err := cehttp.New(cehttp.WithTarget("http://" + l.Addr().String() + "/"))
		require.NoError(t, err)
		sendClient, err := client.New(sp)
		require.NoError(t, err)

		root, sendCtx := tracer.StartSpanFromContext(ctx, "test.root")
		require.True(t, cloudeventssdk.IsACK(sendClient.Send(sendCtx, newEvent())))
		root.Finish()
		<-received
		cancel()
		require.NoError(t, <-done)
	})
	root := requireOne(t, spans, "test.root")
	send := requireOne(t, spans, "cloudevents.send")
	process := requireOne(t, spans, "cloudevents.process")
	require.Len(t, spans, 3)
	assert.Equal(t, root.SpanID, send.ParentID)
	assert.Zero(t, process.ParentID, "the process span starts a new trace")
	assert.NotEqual(t, send.TraceID, process.TraceID)
	assert.Equal(t, "com.example.created", process.Resource)
}

func newEvent() cloudeventssdk.Event {
	event := cloudeventssdk.NewEvent()
	event.SetID("event-id")
	event.SetType("com.example.created")
	event.SetSource("https://example.test/source")
	return event
}

// traced runs fn with a fresh tracer and returns the cloudevents and test.root
// spans it reported. Spans of other components, such as net/http, are dropped.
func traced(t *testing.T, fn func(context.Context)) []*agenttest.Span {
	t.Helper()
	tr, agent, err := tracertest.Bootstrap(t,
		tracer.WithSampler(tracer.NewAllSampler()),
		tracer.WithLogStartup(false),
	)
	require.NoError(t, err)
	fn(context.Background())
	tr.Stop()
	lister, ok := agent.(agenttest.SpanLister)
	require.True(t, ok, "the test agent must list its spans")
	var spans []*agenttest.Span
	for _, s := range lister.Spans() {
		if s.Operation == "test.root" || s.Meta["component"] == componentName {
			spans = append(spans, s)
		}
	}
	return spans
}

func filter(spans []*agenttest.Span, operation string) []*agenttest.Span {
	var out []*agenttest.Span
	for _, s := range spans {
		if s.Operation == operation {
			out = append(out, s)
		}
	}
	return out
}

func requireOne(t *testing.T, spans []*agenttest.Span, operation string) *agenttest.Span {
	t.Helper()
	found := filter(spans, operation)
	require.Len(t, found, 1, "%s spans", operation)
	return found[0]
}
