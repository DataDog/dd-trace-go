// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package grpc

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DataDog/dd-trace-go/contrib/google.golang.org/grpc/v2/internal/grpcutil"
	"github.com/DataDog/dd-trace-go/instrumentation/testutils/grpc/v2/fixturepb"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tinylib/msgp/msgp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

func TestUnary(t *testing.T) {
	assert := assert.New(t)

	for name, tt := range map[string]struct {
		message     string
		error       bool
		wantMessage string
		wantCode    codes.Code
		wantReqTag  string
	}{
		"OK": {
			message:     "pass",
			error:       false,
			wantMessage: "passed",
			wantCode:    codes.OK,
			wantReqTag:  "{\"name\":\"pass\"}",
		},
		"Invalid": {
			message:     "invalid",
			error:       true,
			wantMessage: "",
			wantCode:    codes.InvalidArgument,
			wantReqTag:  "{\"name\":\"invalid\"}",
		},
	} {
		t.Run(name, func(t *testing.T) {
			rig, err := newRig(true, WithService("grpc"), WithRequestTags())
			require.NoError(t, err, "error setting up rig")
			defer func() { assert.NoError(rig.Close()) }()
			client := rig.client

			mt := mocktracer.Start()
			defer mt.Stop()

			span, ctx := tracer.StartSpanFromContext(context.Background(), "a", tracer.ServiceName("b"), tracer.ResourceName("c"))

			resp, err := client.Ping(ctx, &fixturepb.FixtureRequest{Name: tt.message})
			span.Finish()
			if tt.error {
				assert.Error(err)
			} else {
				assert.NoError(err)
				assert.Equal(tt.wantMessage, resp.Message)
			}

			spans := mt.FinishedSpans()
			assert.Len(spans, 3)

			var serverSpan, clientSpan, rootSpan *mocktracer.Span

			for _, s := range spans {
				// order of traces in buffer is not garanteed
				switch s.OperationName() {
				case "grpc.server":
					serverSpan = s
				case "grpc.client":
					clientSpan = s
				case "a":
					rootSpan = s
				}
			}

			assert.NotNil(serverSpan)
			assert.NotNil(clientSpan)
			assert.NotNil(rootSpan)

			// this tag always contains the resolved address
			assert.Equal("127.0.0.1", clientSpan.Tag(ext.TargetHost))
			assert.Equal("localhost", clientSpan.Tag(ext.PeerHostname))
			assert.Equal(rig.port, clientSpan.Tag(ext.TargetPort))
			assert.Equal(tt.wantCode.String(), clientSpan.Tag(tagCode))
			assert.Equal(rootSpan.TraceID(), clientSpan.TraceID())
			assert.Equal(methodKindUnary, clientSpan.Tag(tagMethodKind))
			assert.Equal("google.golang.org/grpc", clientSpan.Tag(ext.Component))
			assert.Equal(componentName, clientSpan.Integration())
			assert.Equal(ext.SpanKindClient, clientSpan.Tag(ext.SpanKind))
			assert.Equal("grpc", clientSpan.Tag(ext.RPCSystem))
			assert.Equal("grpc.Fixture", clientSpan.Tag(ext.RPCService))
			assert.Equal("/grpc.Fixture/Ping", clientSpan.Tag(ext.GRPCFullMethod))

			assert.Equal("grpc", serverSpan.Tag(ext.ServiceName))
			assert.Equal("/grpc.Fixture/Ping", serverSpan.Tag(ext.ResourceName))
			assert.Equal(tt.wantCode.String(), serverSpan.Tag(tagCode))
			assert.Equal(rootSpan.TraceID(), serverSpan.TraceID())
			assert.Equal(methodKindUnary, serverSpan.Tag(tagMethodKind))
			assert.Equal(tt.wantReqTag, serverSpan.Tag(tagRequest))
			assert.Equal("google.golang.org/grpc", serverSpan.Tag(ext.Component))
			assert.Equal(ext.SpanKindServer, serverSpan.Tag(ext.SpanKind))
			assert.Equal("grpc", serverSpan.Tag(ext.RPCSystem))
			assert.Equal("grpc.Fixture", serverSpan.Tag(ext.RPCService))
			assert.Equal("/grpc.Fixture/Ping", serverSpan.Tag(ext.GRPCFullMethod))
		})
	}
}

func TestStreaming(t *testing.T) {
	// creates a stream, then sends/recvs two pings, then closes the stream
	runPings := func(t *testing.T, ctx context.Context, client fixturepb.FixtureClient) {
		stream, err := client.StreamPing(ctx)
		assert.NoError(t, err)

		for i := 0; i < 2; i++ {
			err = stream.Send(&fixturepb.FixtureRequest{Name: "pass"})
			assert.NoError(t, err)

			resp, err := stream.Recv()
			assert.NoError(t, err)
			assert.Equal(t, "passed", resp.Message)
		}
		stream.CloseSend()
		// to flush the spans
		stream.Recv()
	}

	checkSpans := func(t *testing.T, rig *rig, spans []*mocktracer.Span) {
		var rootSpan *mocktracer.Span
		for _, span := range spans {
			if span.OperationName() == "a" {
				rootSpan = span
			}
		}
		assert.NotNil(t, rootSpan)
		for _, span := range spans {
			if span != rootSpan {
				assert.Equal(t, rootSpan.TraceID(), span.TraceID(),
					"expected span to to have its trace id set to the root trace id (%d): %v",
					rootSpan.TraceID(), span)
				assert.Equal(t, ext.AppTypeRPC, span.Tag(ext.SpanType),
					"expected span type to be rpc in span: %v",
					span)
				assert.Equal(t, "grpc", span.Tag(ext.ServiceName),
					"expected service name to be grpc in span: %v",
					span)
				assert.Equal(t, "grpc", span.Tag(ext.RPCSystem))
				assert.Equal(t, "/grpc.Fixture/StreamPing", span.Tag(ext.GRPCFullMethod))
			}
			switch span.OperationName() {
			case "grpc.client":
				assert.Equal(t, "127.0.0.1", span.Tag(ext.TargetHost),
					"expected target host tag to be set in span: %v", span)
				assert.Equal(t, "localhost", span.Tag(ext.PeerHostname))
				assert.Equal(t, rig.port, span.Tag(ext.TargetPort),
					"expected target host port to be set in span: %v", span)
				fallthrough
			case "grpc.server":
				assert.Equal(t, methodKindBidiStream, span.Tag(tagMethodKind),
					"expected tag %s == %s, but found %s.",
					tagMethodKind, methodKindBidiStream, span.Tag(tagMethodKind))
				fallthrough
			case "grpc.message":
				if span.Tag(ext.ErrorMsg) == nil {
					assert.Equal(t, codes.OK.String(), span.Tag(tagCode),
						"expected grpc code to be set in span: %v", span)
				} else {
					assert.NotEqual(t, codes.OK.String(), span.Tag(tagCode),
						"expected grpc code to be set in span: %v", span)
				}
				assert.Equal(t, "/grpc.Fixture/StreamPing", span.Tag(ext.ResourceName),
					"expected resource name to be set in span: %v", span)
				assert.Equal(t, "/grpc.Fixture/StreamPing", span.Tag(tagMethodName),
					"expected grpc method name to be set in span: %v", span)
			}

			switch span.OperationName() { //checks spankind and component without fallthrough
			case "grpc.client":
				assert.Equal(t, "google.golang.org/grpc", span.Tag(ext.Component),
					" expected component to be grpc-go in span %v", span)
				assert.Equal(t, ext.SpanKindClient, span.Tag(ext.SpanKind),
					" expected spankind to be client in span %v", span)
				assert.Equal(t, componentName, span.Integration())
			case "grpc.server":
				assert.Equal(t, "google.golang.org/grpc", span.Tag(ext.Component),
					" expected component to be grpc-go in span %v", span)
				assert.Equal(t, ext.SpanKindServer, span.Tag(ext.SpanKind),
					" expected spankind to be server in span %v, %v", span, span.OperationName())
				assert.Equal(t, componentName, span.Integration())
			case "grpc.message":
				assert.Equal(t, "google.golang.org/grpc", span.Tag(ext.Component),
					" expected component to be grpc-go in span %v", span)
				assert.NotContains(t, span.Tags(), ext.SpanKind,
					" expected no spankind tag to be in span %v", span)
				assert.Equal(t, componentName, span.Integration())
			}

		}
	}

	t.Run("All", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		rig, err := newRig(true, WithService("grpc"))
		require.NoError(t, err, "error setting up rig")
		defer func() { assert.NoError(t, rig.Close()) }()

		span, ctx := tracer.StartSpanFromContext(context.Background(), "a",
			tracer.ServiceName("b"),
			tracer.ResourceName("c"))

		runPings(t, ctx, rig.client)

		span.Finish()

		waitForSpans(mt, 13)

		spans := mt.FinishedSpans()
		assert.Len(t, spans, 13,
			"expected 4 client messages + 4 server messages + 1 server call + 1 client call + 1 error from empty recv + 1 parent ctx, but got %v",
			len(spans))
		checkSpans(t, rig, spans)
	})

	t.Run("CallsOnly", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		rig, err := newRig(true, WithService("grpc"), WithStreamMessages(false))
		require.NoError(t, err, "error setting up rig")
		defer func() { assert.NoError(t, rig.Close()) }()

		span, ctx := tracer.StartSpanFromContext(context.Background(), "a",
			tracer.ServiceName("b"),
			tracer.ResourceName("c"))

		runPings(t, ctx, rig.client)

		span.Finish()

		waitForSpans(mt, 3)

		spans := mt.FinishedSpans()
		assert.Len(t, spans, 3,
			"expected 1 server call + 1 client call + 1 parent ctx, but got %v",
			len(spans))
		checkSpans(t, rig, spans)
	})

	t.Run("MessagesOnly", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		rig, err := newRig(true, WithService("grpc"), WithStreamCalls(false))
		require.NoError(t, err, "error setting up rig")
		defer func() { assert.NoError(t, rig.Close()) }()

		span, ctx := tracer.StartSpanFromContext(context.Background(), "a",
			tracer.ServiceName("b"),
			tracer.ResourceName("c"))

		runPings(t, ctx, rig.client)

		span.Finish()

		waitForSpans(mt, 11)

		spans := mt.FinishedSpans()
		assert.Len(t, spans, 11,
			"expected 4 client messages + 4 server messages + 1 error from empty recv + 1 parent ctx, but got %v",
			len(spans))
		checkSpans(t, rig, spans)
	})
}

func TestSpanTree(t *testing.T) {
	assertSpan := func(t *testing.T, span, parent *mocktracer.Span, operationName, resourceName string) {
		require.NotNil(t, span)
		assert.Zero(t, span.Tag(ext.ErrorMsg))
		assert.Equal(t, operationName, span.OperationName())
		assert.Equal(t, "grpc", span.Tag(ext.ServiceName))
		assert.Equal(t, resourceName, span.Tag(ext.ResourceName))
		assert.True(t, span.FinishTime().Sub(span.StartTime()) >= 0)

		if parent == nil {
			return
		}
		assert.Equal(t, parent.SpanID(), span.ParentID(), "unexpected parent id")
	}

	t.Run("unary", func(t *testing.T) {
		assert := assert.New(t)
		mt := mocktracer.Start()
		defer mt.Stop()

		rig, err := newRig(true, WithService("grpc"))
		require.NoError(t, err, "error setting up rig")
		defer func() { assert.NoError(rig.Close()) }()

		{
			// Unary Ping rpc leading to trace:
			//   root span -> client Ping span -> server Ping span -> child span
			rootSpan, ctx := tracer.StartSpanFromContext(context.Background(), "root")
			client := rig.client
			resp, err := client.Ping(ctx, &fixturepb.FixtureRequest{Name: "child"})
			assert.NoError(err)
			assert.Equal("child", resp.Message)
			rootSpan.Finish()
		}

		assert.Empty(mt.OpenSpans())
		spans := mt.FinishedSpans()
		assert.Len(spans, 4)

		rootSpan := spans[3]
		clientPingSpan := spans[2]
		serverPingSpan := spans[1]
		serverPingChildSpan := spans[0]

		assert.Zero(0, rootSpan.ParentID())
		assertSpan(t, serverPingChildSpan, serverPingSpan, "child", "child")
		assertSpan(t, serverPingSpan, clientPingSpan, "grpc.server", "/grpc.Fixture/Ping")
		assertSpan(t, clientPingSpan, rootSpan, "grpc.client", "/grpc.Fixture/Ping")
	})

	t.Run("stream", func(t *testing.T) {
		assert := assert.New(t)
		mt := mocktracer.Start()
		defer mt.Stop()

		rig, err := newRig(true, WithService("grpc"), WithRequestTags(), WithMetadataTags())
		require.NoError(t, err, "error setting up rig")
		defer func() { assert.NoError(rig.Close()) }()
		client := rig.client

		{
			rootSpan, ctx := tracer.StartSpanFromContext(context.Background(), "root")

			// Streaming RPC leading to trace:
			// root -> client stream -> client send message -> server stream
			//  -> server receive message -> server send message
			//  -> client receive message
			ctx, cancel := context.WithCancel(ctx)
			ctx = metadata.AppendToOutgoingContext(ctx, "custom_metadata_key", "custom_metadata_value")
			stream, err := client.StreamPing(ctx)
			assert.NoError(err)
			err = stream.SendMsg(&fixturepb.FixtureRequest{Name: "break"})
			assert.NoError(err)
			resp, err := stream.Recv()
			assert.Nil(err)
			assert.Equal("passed", resp.Message)
			err = stream.CloseSend()
			assert.NoError(err)
			cancel()

			// Wait until the client stream tracer goroutine gets awoken by the context
			// cancellation and finishes its span
			waitForSpans(mt, 6)

			rootSpan.Finish()
		}

		assert.Empty(mt.OpenSpans())
		spans := mt.FinishedSpans()
		require.Len(t, spans, 7)

		var rootSpan, clientStreamSpan, serverStreamSpan *mocktracer.Span
		var messageSpans []*mocktracer.Span
		for _, s := range spans {
			switch n := s.OperationName(); n {
			case "root":
				rootSpan = s
			case "grpc.client":
				clientStreamSpan = s
			case "grpc.server":
				serverStreamSpan = s
			case "grpc.message":
				messageSpans = append(messageSpans, s)
			}
		}
		require.NotNil(t, rootSpan)
		require.NotNil(t, clientStreamSpan)
		require.NotNil(t, serverStreamSpan)

		assert.Zero(rootSpan.ParentID())
		assertSpan(t, clientStreamSpan, rootSpan, "grpc.client", "/grpc.Fixture/StreamPing")
		assertSpan(t, serverStreamSpan, clientStreamSpan, "grpc.server", "/grpc.Fixture/StreamPing")
		var clientSpans, serverSpans int
		var reqMsgFound bool
		for _, ms := range messageSpans {
			if ms.ParentID() == clientStreamSpan.SpanID() {
				assertSpan(t, ms, clientStreamSpan, "grpc.message", "/grpc.Fixture/StreamPing")
				clientSpans++
			} else {
				assertSpan(t, ms, serverStreamSpan, "grpc.message", "/grpc.Fixture/StreamPing")
				serverSpans++
				if !reqMsgFound {
					assert.Equal("{\"name\":\"break\"}", ms.Tag(tagRequest))
					metadataTag := ms.Tag(tagMetadataPrefix + "custom_metadata_key.0")
					assert.Equal("custom_metadata_value", metadataTag)
					reqMsgFound = true
				}
			}
		}
		assert.Equal(2, clientSpans)
		assert.Equal(2, serverSpans)
	})
}

// TestStreamPeerFromContext checks that callers can read the transport peer
// and the stream call span from the context of a traced client stream.
// Unary calls use the grpc.Peer call option; stream callers depend on
// peer.FromContext(stream.Context()). This guards the fix for
// https://github.com/DataDog/dd-trace-go/issues/5469.
func TestStreamPeerFromContext(t *testing.T) {
	roundTrip := func(t *testing.T, stream fixturepb.Fixture_StreamPingClient) {
		require.NoError(t, stream.Send(&fixturepb.FixtureRequest{Name: "pass"}))
		require.NoError(t, stream.CloseSend())
		_, err := stream.Recv()
		require.NoError(t, err)
	}
	assertPeer := func(t *testing.T, sctx context.Context, wantPort string) {
		p, ok := peer.FromContext(sctx)
		require.True(t, ok, "the stream context must carry the transport peer")
		require.NotNil(t, p.Addr)
		_, port, err := net.SplitHostPort(p.Addr.String())
		require.NoError(t, err)
		assert.Equal(t, wantPort, port)
	}

	t.Run("no client interceptor", func(t *testing.T) {
		rig, err := newRig(false)
		require.NoError(t, err, "error setting up rig")
		defer func() { require.NoError(t, rig.Close()) }()

		stream, err := rig.client.StreamPing(context.Background())
		require.NoError(t, err)
		roundTrip(t, stream)
		assertPeer(t, stream.Context(), rig.port)
	})

	t.Run("traced client stream", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		rig, err := newRig(true)
		require.NoError(t, err, "error setting up rig")
		defer func() { require.NoError(t, rig.Close()) }()

		root, ctx := tracer.StartSpanFromContext(context.Background(), "root")
		defer root.Finish()

		stream, err := rig.client.StreamPing(ctx)
		require.NoError(t, err)
		roundTrip(t, stream)
		assertPeer(t, stream.Context(), rig.port)

		// The stream context must also carry the stream call span so that code
		// which wraps the stream parents new spans to the grpc.client span
		// instead of starting a new trace.
		span, ok := tracer.SpanFromContext(stream.Context())
		require.True(t, ok, "the stream context must carry the stream call span")
		var found bool
		for _, s := range mt.OpenSpans() {
			if s.OperationName() == "grpc.client" && s.SpanID() == span.Context().SpanID() {
				found = true
			}
		}
		require.True(t, found, "the stream context must carry the grpc.client span, got span id %d", span.Context().SpanID())
	})
}

// TestStreamMessagePeerTags checks that client grpc.message spans carry the
// peer host and port tags. The rig runs without the server interceptor so
// every grpc.message span comes from the client stream wrapper.
func TestStreamMessagePeerTags(t *testing.T) {
	t.Run("traced calls", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		rig, err := newRigWithInterceptors(nil, []grpc.DialOption{
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithStreamInterceptor(StreamClientInterceptor()),
		})
		require.NoError(t, err, "error setting up rig")
		defer func() { require.NoError(t, rig.Close()) }()

		stream, err := rig.client.StreamPing(context.Background())
		require.NoError(t, err)
		require.NoError(t, stream.Send(&fixturepb.FixtureRequest{Name: "pass"}))
		require.NoError(t, stream.CloseSend())
		_, err = stream.Recv()
		require.NoError(t, err)

		var msgSpans []*mocktracer.Span
		for _, s := range mt.FinishedSpans() {
			if s.OperationName() == "grpc.message" {
				msgSpans = append(msgSpans, s)
			}
		}
		require.NotEmpty(t, msgSpans)
		for _, s := range msgSpans {
			assert.Equal(t, "127.0.0.1", s.Tag(ext.TargetHost), "grpc.message span must carry the peer host tag")
			assert.Equal(t, rig.port, s.Tag(ext.TargetPort), "grpc.message span must carry the peer port tag")
		}
	})

	// With call tracing disabled, the interceptor never reads the transport
	// context at stream creation, so transparent retries stay enabled until
	// the first receive returns. Message spans must respect that window: the
	// span of the first send carries no peer tags, every later span does.
	t.Run("messages only", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		rig, err := newRigWithInterceptors(nil, []grpc.DialOption{
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithStreamInterceptor(StreamClientInterceptor(WithStreamCalls(false))),
		})
		require.NoError(t, err, "error setting up rig")
		defer func() { require.NoError(t, rig.Close()) }()

		stream, err := rig.client.StreamPing(context.Background())
		require.NoError(t, err)
		require.NoError(t, stream.Send(&fixturepb.FixtureRequest{Name: "pass"}))
		_, err = stream.Recv()
		require.NoError(t, err)
		require.NoError(t, stream.Send(&fixturepb.FixtureRequest{Name: "pass"}))
		_, err = stream.Recv()
		require.NoError(t, err)

		var msgSpans []*mocktracer.Span
		for _, s := range mt.FinishedSpans() {
			if s.OperationName() == "grpc.message" {
				msgSpans = append(msgSpans, s)
			}
		}
		// The spans finish in order: send, receive, send, receive.
		require.Len(t, msgSpans, 4)
		assert.Nil(t, msgSpans[0].Tag(ext.TargetHost), "the first send must not read the transport context before any receive returned")
		assert.Nil(t, msgSpans[0].Tag(ext.TargetPort))
		for _, s := range msgSpans[1:] {
			assert.Equal(t, "127.0.0.1", s.Tag(ext.TargetHost), "grpc.message span must carry the peer host tag")
			assert.Equal(t, rig.port, s.Tag(ext.TargetPort), "grpc.message span must carry the peer port tag")
		}
	})

	// Context and Header commits the stream attempt as well. A caller that
	// calls either method closes the retry window itself, so message spans
	// after that point may read the transport context.
	t.Run("messages only after Context and Header", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		rig, err := newRigWithInterceptors(nil, []grpc.DialOption{
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithStreamInterceptor(StreamClientInterceptor(WithStreamCalls(false))),
		})
		require.NoError(t, err, "error setting up rig")
		defer func() { require.NoError(t, rig.Close()) }()

		stream, err := rig.client.StreamPing(context.Background())
		require.NoError(t, err)
		// The caller closes the retry window through Context before the first
		// send, so the send span may already read the transport context.
		_ = stream.Context()
		require.NoError(t, stream.Send(&fixturepb.FixtureRequest{Name: "pass"}))
		_, err = stream.Recv()
		require.NoError(t, err)
		// The headers arrived with the first reply, so Header returns at once.
		// The call commits the attempt, so the send span after it may read the
		// transport context as well.
		_, err = stream.Header()
		require.NoError(t, err)
		require.NoError(t, stream.Send(&fixturepb.FixtureRequest{Name: "pass"}))
		_, err = stream.Recv()
		require.NoError(t, err)

		var msgSpans []*mocktracer.Span
		for _, s := range mt.FinishedSpans() {
			if s.OperationName() == "grpc.message" {
				msgSpans = append(msgSpans, s)
			}
		}
		// The spans finish in order: send, receive, send, receive.
		require.Len(t, msgSpans, 4)
		for _, s := range msgSpans {
			assert.Equal(t, "127.0.0.1", s.Tag(ext.TargetHost), "grpc.message span must carry the peer host tag")
			assert.Equal(t, rig.port, s.Tag(ext.TargetPort), "grpc.message span must carry the peer port tag")
		}
	})
}

func TestPass(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()

	rig, err := newRig(false, WithService("grpc"))
	require.NoError(t, err, "error setting up rig")
	defer func() { assert.NoError(rig.Close()) }()
	client := rig.client

	ctx := context.Background()
	ctx = metadata.AppendToOutgoingContext(ctx, "test-key", "test-value")
	resp, err := client.Ping(ctx, &fixturepb.FixtureRequest{Name: "pass"})
	assert.Nil(err)
	assert.Equal("passed", resp.Message)

	spans := mt.FinishedSpans()
	assert.Len(spans, 1)

	s := spans[0]
	assert.Zero(s.Tag(ext.ErrorMsg))
	assert.Equal("grpc.server", s.OperationName())
	assert.Equal("grpc", s.Tag(ext.ServiceName))
	assert.Equal("/grpc.Fixture/Ping", s.Tag(ext.ResourceName))
	assert.Equal(ext.AppTypeRPC, s.Tag(ext.SpanType))
	assert.NotContains(s.Tags(), tagRequest)
	assert.NotContains(s.Tags(), tagMetadataPrefix+"test-key")
	assert.True(s.FinishTime().Sub(s.StartTime()) >= 0)
	assert.Equal("grpc", s.Tag(ext.RPCSystem))
	assert.Equal("/grpc.Fixture/Ping", s.Tag(ext.GRPCFullMethod))
	assert.Equal(codes.OK.String(), s.Tag(tagCode))
}

func TestPreservesMetadata(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	rig, err := newRig(true, WithMetadataTags())
	if err != nil {
		t.Fatalf("error setting up rig: %s", err)
	}
	defer func() { assert.NoError(t, rig.Close()) }()

	ctx := context.Background()
	ctx = metadata.AppendToOutgoingContext(ctx, "test-key", "test-value")
	span, ctx := tracer.StartSpanFromContext(ctx, "x", tracer.ServiceName("y"), tracer.ResourceName("z"))
	rig.client.Ping(ctx, &fixturepb.FixtureRequest{Name: "pass"})
	span.Finish()

	md := rig.fixtureServer.LastRequestMetadata.Load().(metadata.MD)
	assert.Equal(t, []string{"test-value"}, md.Get("test-key"),
		"existing metadata should be preserved")

	spans := mt.FinishedSpans()
	s := spans[0]
	assert.NotContains(t, s.Tags(), tagMetadataPrefix+"x-datadog-trace-id")
	assert.NotContains(t, s.Tags(), tagMetadataPrefix+"x-datadog-parent-id")
	assert.NotContains(t, s.Tags(), tagMetadataPrefix+"x-datadog-sampling-priority")
	assert.Equal(t, "test-value", s.Tag(tagMetadataPrefix+"test-key.0"))
}

func TestStreamSendsErrorCode(t *testing.T) {
	wantCode := codes.InvalidArgument.String()

	mt := mocktracer.Start()
	defer mt.Stop()

	rig, err := newRig(true)
	require.NoError(t, err, "error setting up rig")
	defer func() { assert.NoError(t, rig.Close()) }()

	ctx := context.Background()

	stream, err := rig.client.StreamPing(ctx)
	require.NoError(t, err, "no error should be returned after creating stream client")

	err = stream.Send(&fixturepb.FixtureRequest{Name: "invalid"})
	require.NoError(t, err, "no error should be returned after sending message")

	resp, err := stream.Recv()
	assert.Error(t, err, "should return error")
	assert.Nil(t, resp, "received message should be nil because of error")

	err = stream.CloseSend()
	require.NoError(t, err, "should not return error after closing stream")

	// Poll as a guard. The interceptor finishes the server span before
	// grpc-go writes the status, so the span is normally present already.
	hasServerErrorSpan := func() bool {
		for _, s := range mt.FinishedSpans() {
			if s.Tag(ext.SpanKind) == ext.SpanKindServer && s.Tag(tagCode) == wantCode {
				return true
			}
		}
		return false
	}
	if !assert.Eventuallyf(t, hasServerErrorSpan, 5*time.Second, 10*time.Millisecond,
		"no server span has %s=%s", tagCode, wantCode) {
		t.Logf("finished spans:\n%v", mt.FinishedSpans())
	}
}

// rig contains all of the servers and connections we'd need for a
// grpc integration test
type rig struct {
	fixtureServer *fixturepb.FixtureSrv
	server        *grpc.Server
	port          string
	listener      net.Listener
	conn          *grpc.ClientConn
	client        fixturepb.FixtureClient
}

func (r *rig) Close() error {
	defer r.server.GracefulStop()
	return r.conn.Close()
}

func newRigWithInterceptors(
	serverInterceptors []grpc.ServerOption,
	clientInterceptors []grpc.DialOption,
) (*rig, error) {
	server := grpc.NewServer(serverInterceptors...)
	fixtureSrv := fixturepb.NewFixtureServer()
	fixturepb.RegisterFixtureServer(server, fixtureSrv)

	li, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	_, port, _ := net.SplitHostPort(li.Addr().String())
	// start our test fixtureServer.
	go server.Serve(li)

	conn, err := grpc.Dial("localhost:"+port, clientInterceptors...)
	if err != nil {
		return nil, fmt.Errorf("error dialing: %s", err)
	}
	return &rig{
		fixtureServer: fixtureSrv,
		listener:      li,
		port:          port,
		server:        server,
		conn:          conn,
		client:        fixturepb.NewFixtureClient(conn),
	}, err
}

func newRig(traceClient bool, opts ...Option) (*rig, error) {
	serverInterceptors := []grpc.ServerOption{
		grpc.UnaryInterceptor(UnaryServerInterceptor(opts...)),
		grpc.StreamInterceptor(StreamServerInterceptor(opts...)),
	}
	clientInterceptors := []grpc.DialOption{
		grpc.WithInsecure(),
	}
	if traceClient {
		clientInterceptors = append(clientInterceptors,
			grpc.WithUnaryInterceptor(UnaryClientInterceptor(opts...)),
			grpc.WithStreamInterceptor(StreamClientInterceptor(opts...)),
		)
	}
	return newRigWithInterceptors(serverInterceptors, clientInterceptors)
}

// waitForSpans polls the mock tracer until the expected number of spans
// appears
func waitForSpans(mt mocktracer.Tracer, sz int) {
	for len(mt.FinishedSpans()) < sz {
		time.Sleep(time.Millisecond * 100)
	}
}

func TestWithErrorCheck(t *testing.T) {
	t.Run("unary", func(t *testing.T) {
		for name, tt := range map[string]struct {
			errCheck    func(method string, err error) bool
			message     string
			withError   bool
			wantCode    string
			wantMessage string
		}{
			"Invalid_with_no_error": {
				message: "invalid",
				errCheck: func(method string, err error) bool {
					// Treat InvalidArgument on this method as a non-error.
					if status.Code(err) == codes.InvalidArgument && method == "/grpc.Fixture/Ping" {
						return false
					}
					return true
				},
				withError:   false,
				wantCode:    codes.InvalidArgument.String(),
				wantMessage: "invalid",
			},
			"Invalid_with_error": {
				message: "invalid",
				errCheck: func(method string, err error) bool {
					// Only InvalidArgument on this (non-matching) method would be a non-error.
					if status.Code(err) == codes.InvalidArgument && method == "/some/endpoint" {
						return false
					}
					return true
				},
				withError:   true,
				wantCode:    codes.InvalidArgument.String(),
				wantMessage: "invalid",
			},
			"Invalid_with_error_without_errCheck": {
				message:     "invalid",
				errCheck:    nil,
				withError:   true,
				wantCode:    codes.InvalidArgument.String(),
				wantMessage: "invalid",
			},
		} {
			t.Run(name, func(t *testing.T) {
				mt := mocktracer.Start()
				defer mt.Stop()

				var ops []Option
				if tt.errCheck != nil {
					ops = append(ops, WithErrorCheck(tt.errCheck))
				}
				rig, err := newRig(true, ops...)
				if err != nil {
					t.Fatalf("error setting up rig: %s", err)
				}

				client := rig.client
				_, err = client.Ping(context.Background(), &fixturepb.FixtureRequest{Name: tt.message})
				assert.Error(t, err)
				assert.Equal(t, tt.wantCode, status.Code(err).String())
				assert.Equal(t, tt.wantMessage, status.Convert(err).Message())

				spans := mt.FinishedSpans()
				assert.Len(t, spans, 2)

				var serverSpan, clientSpan *mocktracer.Span

				for _, s := range spans {
					// order of traces in buffer is not guaranteed
					switch s.OperationName() {
					case "grpc.server":
						serverSpan = s
					case "grpc.client":
						clientSpan = s
					}
				}

				if tt.withError {
					assert.NotNil(t, clientSpan.Tag(ext.ErrorMsg))
					assert.NotNil(t, serverSpan.Tag(ext.ErrorMsg))
				} else {
					assert.Nil(t, clientSpan.Tag(ext.ErrorMsg))
					assert.Nil(t, serverSpan.Tag(ext.ErrorMsg))
				}

				rig.Close()
				mt.Reset()
			})
		}
	})

	t.Run("stream", func(t *testing.T) {
		for name, tt := range map[string]struct {
			errCheck    func(method string, err error) bool
			message     string
			withError   bool
			wantCode    string
			wantMessage string
		}{
			"Invalid_with_no_error": {
				message: "invalid",
				errCheck: func(method string, err error) bool {
					// Treat InvalidArgument on this method as a non-error.
					if status.Code(err) == codes.InvalidArgument && method == "/grpc.Fixture/StreamPing" {
						return false
					}
					return true
				},
				withError:   false,
				wantCode:    codes.InvalidArgument.String(),
				wantMessage: "invalid",
			},
			"Invalid_with_error": {
				message: "invalid",
				errCheck: func(method string, err error) bool {
					// Only InvalidArgument on this (non-matching) method would be a non-error.
					if status.Code(err) == codes.InvalidArgument && method == "/some/endpoint" {
						return false
					}
					return true
				},
				withError:   true,
				wantCode:    codes.InvalidArgument.String(),
				wantMessage: "invalid",
			},
			"Invalid_with_error_without_errCheck": {
				message:     "invalid",
				errCheck:    nil,
				withError:   true,
				wantCode:    codes.InvalidArgument.String(),
				wantMessage: "invalid",
			},
		} {
			t.Run(name, func(t *testing.T) {
				mt := mocktracer.Start()
				defer mt.Stop()
				var opts []Option
				if tt.errCheck != nil {
					opts = append(opts, WithErrorCheck(tt.errCheck))
				}
				rig, err := newRig(true, opts...)
				if err != nil {
					t.Fatalf("error setting up rig: %s", err)
				}

				ctx, done := context.WithCancel(context.Background())
				client := rig.client
				stream, err := client.StreamPing(ctx)
				assert.NoError(t, err)

				err = stream.Send(&fixturepb.FixtureRequest{Name: tt.message})
				assert.NoError(t, err)

				_, err = stream.Recv()
				assert.Error(t, err)
				assert.Equal(t, tt.wantCode, status.Code(err).String())
				assert.Equal(t, tt.wantMessage, status.Convert(err).Message())

				assert.NoError(t, stream.CloseSend())
				done() // close stream from client side
				rig.Close()

				waitForSpans(mt, 5)

				spans := mt.FinishedSpans()
				assert.Len(t, spans, 5)

				var hasErrorTag bool
				for _, s := range spans {
					if s.Tag(ext.ErrorMsg) != nil {
						hasErrorTag = true
						break
					}
				}
				assert.Equal(t, tt.withError, hasErrorTag)

				mt.Reset()
			})
		}
	})
}

func TestAnalyticsSettings(t *testing.T) {
	assertRate := func(t *testing.T, mt mocktracer.Tracer, rate interface{}, opts ...Option) {
		rig, err := newRig(true, opts...)
		if err != nil {
			t.Fatalf("error setting up rig: %s", err)
		}
		defer func() { assert.NoError(t, rig.Close()) }()

		client := rig.client
		resp, err := client.Ping(context.Background(), &fixturepb.FixtureRequest{Name: "pass"})
		assert.Nil(t, err)
		assert.Equal(t, "passed", resp.Message)

		spans := mt.FinishedSpans()
		assert.Len(t, spans, 2)

		var serverSpan, clientSpan *mocktracer.Span

		for _, s := range spans {
			// order of traces in buffer is not garanteed
			switch s.OperationName() {
			case "grpc.server":
				serverSpan = s
			case "grpc.client":
				clientSpan = s
			}
		}

		assert.Equal(t, rate, clientSpan.Tag(ext.EventSampleRate))
		assert.Equal(t, rate, serverSpan.Tag(ext.EventSampleRate))
	}

	t.Run("defaults", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		assertRate(t, mt, nil)
	})

	t.Run("global", func(t *testing.T) {
		t.Skip("global flag disabled")
		mt := mocktracer.Start()
		defer mt.Stop()

		testutils.SetGlobalAnalyticsRate(t, 0.4)

		assertRate(t, mt, 0.4)
	})

	t.Run("enabled", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		assertRate(t, mt, 1.0, WithAnalytics(true))
	})

	t.Run("disabled", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		assertRate(t, mt, nil, WithAnalytics(false))
	})

	t.Run("override", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		testutils.SetGlobalAnalyticsRate(t, 0.4)

		assertRate(t, mt, 0.23, WithAnalyticsRate(0.23))
	})

	t.Run("spanOpts", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		assertRate(t, mt, 0.23, WithAnalyticsRate(0.33), WithSpanOptions(tracer.AnalyticsRate(0.23)))
	})
}

func TestUntracedMethods(t *testing.T) {
	t.Run("unary", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()
		for _, c := range []struct {
			ignore []string
			exp    int
		}{
			{ignore: []string{}, exp: 2},
			{ignore: []string{"/some/endpoint"}, exp: 2},
			{ignore: []string{"/grpc.Fixture/Ping"}, exp: 0},
			{ignore: []string{"/grpc.Fixture/Ping", "/additional/endpoint"}, exp: 0},
		} {
			rig, err := newRig(true, WithUntracedMethods(c.ignore...))
			if err != nil {
				t.Fatalf("error setting up rig: %s", err)
			}
			client := rig.client
			resp, err := client.Ping(context.Background(), &fixturepb.FixtureRequest{Name: "pass"})
			assert.Nil(t, err)
			assert.Equal(t, "passed", resp.Message)

			spans := mt.FinishedSpans()
			assert.Len(t, spans, c.exp)
			rig.Close()
			mt.Reset()
		}
	})

	t.Run("stream", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()
		for _, c := range []struct {
			ignore []string
			exp    int
		}{
			// client span: 1 send + 1 recv(OK) + 1 stream finish (OK)
			// server span: 1 send + 2 recv(OK + EOF) + 1 stream finish(EOF)
			{ignore: []string{}, exp: 7},
			{ignore: []string{"/some/endpoint"}, exp: 7},
			{ignore: []string{"/grpc.Fixture/StreamPing"}, exp: 0},
			{ignore: []string{"/grpc.Fixture/StreamPing", "/additional/endpoint"}, exp: 0},
		} {
			rig, err := newRig(true, WithUntracedMethods(c.ignore...))
			if err != nil {
				t.Fatalf("error setting up rig: %s", err)
			}

			ctx, done := context.WithCancel(context.Background())
			client := rig.client
			stream, err := client.StreamPing(ctx)
			assert.NoError(t, err)

			err = stream.Send(&fixturepb.FixtureRequest{Name: "pass"})
			assert.NoError(t, err)

			resp, err := stream.Recv()
			assert.NoError(t, err)
			assert.Equal(t, "passed", resp.Message)

			assert.NoError(t, stream.CloseSend())
			done() // close stream from client side
			rig.Close()

			waitForSpans(mt, c.exp)

			spans := mt.FinishedSpans()
			assert.Len(t, spans, c.exp)
			mt.Reset()
		}
	})
}

func TestIgnoredMetadata(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()
	for _, c := range []struct {
		ignore []string
		exp    int
	}{
		{ignore: []string{}, exp: 8},
		{ignore: []string{"test-key"}, exp: 7},
		{ignore: []string{"test-key", "test-key2"}, exp: 6},
	} {
		rig, err := newRig(true, WithMetadataTags(), WithIgnoredMetadata(c.ignore...))
		if err != nil {
			t.Fatalf("error setting up rig: %s", err)
		}
		ctx := context.Background()
		ctx = metadata.AppendToOutgoingContext(ctx, "test-key", "test-value", "test-key2", "test-value2")
		span, ctx := tracer.StartSpanFromContext(ctx, "x", tracer.ServiceName("y"), tracer.ResourceName("z"))
		rig.client.Ping(ctx, &fixturepb.FixtureRequest{Name: "pass"})
		span.Finish()

		spans := mt.FinishedSpans()

		var serverSpan *mocktracer.Span
		for _, s := range spans {
			switch s.OperationName() {
			case "grpc.server":
				serverSpan = s
			}
		}

		var cnt int
		for k := range serverSpan.Tags() {
			if strings.HasPrefix(k, tagMetadataPrefix) {
				cnt++
			}
		}
		assert.Equal(t, c.exp, cnt)
		rig.Close()
		mt.Reset()
	}
}

// WithMetadataTags must never write credential-bearing or binary metadata keys
// into span tags, regardless of user-supplied WithIgnoredMetadata options.
func TestMetadataCredentialLeakPrevention(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	rig, err := newRig(false, WithMetadataTags())
	require.NoError(t, err)
	defer rig.Close()

	sensitiveKeys := []string{
		"authorization",
		"proxy-authorization",
		"cookie",
		"set-cookie",
		"x-api-key",
		"x-auth-token",
	}

	md := metadata.MD{
		"authorization":           []string{"Bearer secret-token"},
		"proxy-authorization":     []string{"Basic secret"},
		"cookie":                  []string{"session=secret"},
		"set-cookie":              []string{"id=secret; HttpOnly"},
		"x-api-key":               []string{"secret-api-key"},
		"x-auth-token":            []string{"secret-auth-token"},
		"grpc-status-details-bin": []string{"binary-data"},
		"safe-key":                []string{"visible"},
	}
	ctx := metadata.NewOutgoingContext(context.Background(), md)
	_, err = rig.client.Ping(ctx, &fixturepb.FixtureRequest{Name: "pass"})
	require.NoError(t, err)

	waitForSpans(mt, 1)

	var serverSpan *mocktracer.Span
	for _, s := range mt.FinishedSpans() {
		if s.OperationName() == "grpc.server" {
			serverSpan = s
			break
		}
	}
	require.NotNil(t, serverSpan, "grpc.server span not found")

	for _, key := range sensitiveKeys {
		assert.Nil(t, serverSpan.Tag(tagMetadataPrefix+key), "credential key %q must not appear as span tag", key)
		assert.Nil(t, serverSpan.Tag(tagMetadataPrefix+key+".0"), "credential key %q must not appear as span tag", key)
	}

	// Binary metadata must also be suppressed.
	assert.Nil(t, serverSpan.Tag(tagMetadataPrefix+"grpc-status-details-bin"), "binary metadata must not appear as span tag")
	assert.Nil(t, serverSpan.Tag(tagMetadataPrefix+"grpc-status-details-bin.0"), "binary metadata must not appear as span tag")

	// Non-sensitive keys must still be tagged.
	safeTag := serverSpan.Tag(tagMetadataPrefix + "safe-key")
	if safeTag == nil {
		safeTag = serverSpan.Tag(tagMetadataPrefix + "safe-key.0")
	}
	assert.NotNil(t, safeTag, "non-sensitive metadata key must still be tagged")
}

func TestSpanOpts(t *testing.T) {
	t.Run("unary", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()
		rig, err := newRig(true, WithSpanOptions(tracer.Tag("foo", "bar")))
		if err != nil {
			t.Fatalf("error setting up rig: %s", err)
		}
		client := rig.client
		resp, err := client.Ping(context.Background(), &fixturepb.FixtureRequest{Name: "pass"})
		assert.Nil(t, err)
		assert.Equal(t, "passed", resp.Message)

		spans := mt.FinishedSpans()
		assert.Len(t, spans, 2)

		for _, span := range spans {
			assert.Equal(t, "bar", span.Tags()["foo"])
		}
		rig.Close()
		mt.Reset()
	})

	t.Run("stream", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()
		rig, err := newRig(true, WithSpanOptions(tracer.Tag("foo", "bar")))
		if err != nil {
			t.Fatalf("error setting up rig: %s", err)
		}

		ctx, done := context.WithCancel(context.Background())
		client := rig.client
		stream, err := client.StreamPing(ctx)
		assert.NoError(t, err)

		err = stream.Send(&fixturepb.FixtureRequest{Name: "pass"})
		assert.NoError(t, err)

		resp, err := stream.Recv()
		assert.NoError(t, err)
		assert.Equal(t, "passed", resp.Message)

		assert.NoError(t, stream.CloseSend())
		done() // close stream from client side
		rig.Close()

		waitForSpans(mt, 7)

		spans := mt.FinishedSpans()
		assert.Len(t, spans, 7)
		for _, span := range spans {
			assert.Equal(t, "bar", span.Tags()["foo"])
		}
		mt.Reset()
	})
}

func TestCustomTag(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()
	for _, c := range []struct {
		key   string
		value interface{}
	}{
		{key: "foo", value: "bar"},
		{key: "val", value: float64(123)},
	} {
		rig, err := newRig(true, WithCustomTag(c.key, c.value))
		if err != nil {
			t.Fatalf("error setting up rig: %s", err)
		}
		ctx := context.Background()
		span, ctx := tracer.StartSpanFromContext(ctx, "x", tracer.ServiceName("y"), tracer.ResourceName("z"))
		rig.client.Ping(ctx, &fixturepb.FixtureRequest{Name: "pass"})
		span.Finish()

		spans := mt.FinishedSpans()

		var serverSpan *mocktracer.Span
		for _, s := range spans {
			switch s.OperationName() {
			case "grpc.server":
				serverSpan = s
			}
		}

		assert.NotNil(t, serverSpan)
		assert.Equal(t, c.value, serverSpan.Tag(c.key))
		rig.Close()
		mt.Reset()
	}
}

func TestWithErrorDetailTags(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()
	for _, c := range []struct {
		opts     []Option
		details0 interface{}
		details1 interface{}
		details2 interface{}
	}{
		{opts: []Option{WithErrorDetailTags()}, details0: "message:\"a\"", details1: "message:\"b\"", details2: nil},
		{opts: []Option{}, details0: nil, details1: nil, details2: nil},
	} {
		rig, err := newRig(true, c.opts...)
		if err != nil {
			t.Fatalf("error setting up rig: %s", err)
		}
		ctx := context.Background()
		span, ctx := tracer.StartSpanFromContext(ctx, "x", tracer.ServiceName("y"), tracer.ResourceName("z"))
		rig.client.Ping(ctx, &fixturepb.FixtureRequest{Name: "errorDetails"})
		span.Finish()

		spans := mt.FinishedSpans()

		var serverSpan *mocktracer.Span
		for _, s := range spans {
			switch s.OperationName() {
			case "grpc.server":
				serverSpan = s
			}
		}

		assert.NotNil(t, serverSpan)
		assert.Equal(t, c.details0, serverSpan.Tag("grpc.status_details._0"))
		assert.Equal(t, c.details1, serverSpan.Tag("grpc.status_details._1"))
		assert.Equal(t, c.details2, serverSpan.Tag("grpc.status_details._2"))
		rig.Close()
		mt.Reset()
	}
}

func BenchmarkUnaryServerInterceptor(b *testing.B) {
	// need to use the real tracer to get representative measurments
	tracer.Start(tracer.WithLogger(testutils.DiscardLogger()),
		tracer.WithEnv("test"),
		tracer.WithServiceVersion("0.1.2"))
	defer tracer.Stop()

	doNothingOKGRPCHandler := func(_ context.Context, _ interface{}) (interface{}, error) {
		return nil, nil
	}

	unknownErr := status.Error(codes.Unknown, "some unknown error")
	doNothingErrorGRPCHandler := func(_ context.Context, _ interface{}) (interface{}, error) {
		return nil, unknownErr
	}

	// Add gRPC metadata to ctx to get resonably accurate performance numbers. From a production
	// application, there can be quite a few key/value pairs. A number of these are added by
	// gRPC itself, and others by Datadog tracing
	md := metadata.Pairs(
		":authority", "example-service-name.example.com:12345",
		"content-type", "application/grpc",
		"user-agent", "grpc-go/1.32.0",
		"x-datadog-sampling-priority", "1",
	)
	mdWithParent := metadata.Join(md, metadata.Pairs(
		"x-datadog-trace-id", "9219028207762307503",
		"x-datadog-parent-id", "7525005002014855056",
	))
	ctx := context.Background()
	ctxWithMetadataNoParent := metadata.NewIncomingContext(ctx, md)
	ctxWithMetadataWithParent := metadata.NewIncomingContext(ctx, mdWithParent)

	methodInfo := &grpc.UnaryServerInfo{FullMethod: "/package.MyService/ExampleMethod"}
	interceptor := UnaryServerInterceptor()
	b.Run("ok_no_metadata", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			interceptor(ctx, "ignoredRequestValue", methodInfo, doNothingOKGRPCHandler)
		}
	})

	b.Run("ok_with_metadata_no_parent", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			interceptor(ctxWithMetadataNoParent, "ignoredRequestValue", methodInfo, doNothingOKGRPCHandler)
		}
	})

	b.Run("ok_with_metadata_with_parent", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			interceptor(ctxWithMetadataWithParent, "ignoredRequestValue", methodInfo, doNothingOKGRPCHandler)
		}
	})

	interceptorWithRate := UnaryServerInterceptor(WithAnalyticsRate(0.5))
	b.Run("ok_no_metadata_with_analytics_rate", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			interceptorWithRate(ctx, "ignoredRequestValue", methodInfo, doNothingOKGRPCHandler)
		}
	})

	b.Run("error_no_metadata", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			interceptor(ctx, "ignoredRequestValue", methodInfo, doNothingErrorGRPCHandler)
		}
	})
	interceptorNoStack := UnaryServerInterceptor(NoDebugStack())
	b.Run("error_no_metadata_no_stack", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			interceptorNoStack(ctx, "ignoredRequestValue", methodInfo, doNothingErrorGRPCHandler)
		}
	})
}

type roundTripper struct {
	assertSpanFromRequest func(r *http.Request)
}

func (rt *roundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	rt.assertSpanFromRequest(r)
	return http.DefaultTransport.RoundTrip(r)
}

func TestIssue2050(t *testing.T) {
	// https://github.com/DataDog/dd-trace-go/issues/2050
	t.Setenv("DD_SERVICE", "some-dd-service")

	spansFound := make(chan bool, 1)

	httpClient := &http.Client{
		Transport: &roundTripper{
			assertSpanFromRequest: func(r *http.Request) {
				if r.URL.Path != "/v0.4/traces" && r.URL.Path != "/v1.0/traces" {
					return
				}
				req := r.Clone(context.Background())
				defer req.Body.Close()

				buf, err := io.ReadAll(req.Body)
				require.NoError(t, err)

				if r.URL.Path == "/v1.0/traces" {
					var trace map[string]interface{}
					trace = testutils.DecodeV1Traces(t, buf)
					chunks, ok := trace["11"].([]interface{})
					if !ok || len(chunks) == 0 {
						return
					}
					require.Len(t, chunks, 2)
					getFirstSpan := func(c interface{}) map[string]interface{} {
						return c.(map[string]interface{})["4"].([]interface{})[0].(map[string]interface{})
					}
					s0 := getFirstSpan(chunks[0])
					s1 := getFirstSpan(chunks[1])
					assert.Equal(t, "some-dd-service", s0["1"])
					assert.Equal(t, "grpc.client", s1["1"])
					assert.EqualValues(t, 2, s0["16"]) // server
					assert.EqualValues(t, 3, s1["16"]) // client
				} else {
					// allow fallback to v0.4
					var payload bytes.Buffer
					_, err = msgp.UnmarshalAsJSON(&payload, buf)
					require.NoError(t, err)

					var trace [][]map[string]interface{}
					err = json.Unmarshal(payload.Bytes(), &trace)
					require.NoError(t, err)

					if len(trace) == 0 {
						return
					}
					require.Len(t, trace, 2)
					s0 := trace[0][0]
					s1 := trace[1][0]

					assert.Equal(t, "server", s0["meta"].(map[string]interface{})["span.kind"])
					assert.Equal(t, "some-dd-service", s0["service"])

					assert.Equal(t, "client", s1["meta"].(map[string]interface{})["span.kind"])
					assert.Equal(t, "grpc.client", s1["service"])
				}
				close(spansFound)
			},
		},
	}
	serverInterceptors := []grpc.ServerOption{
		grpc.UnaryInterceptor(UnaryServerInterceptor()),
		grpc.StreamInterceptor(StreamServerInterceptor()),
	}
	clientInterceptors := []grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithUnaryInterceptor(UnaryClientInterceptor()),
		grpc.WithStreamInterceptor(StreamClientInterceptor()),
	}
	rig, err := newRigWithInterceptors(serverInterceptors, clientInterceptors)
	require.NoError(t, err)
	defer func() { assert.NoError(t, rig.Close()) }()

	// call tracer.Start after integration is initialized, to reproduce the issue
	tracer.Start(tracer.WithHTTPClient(httpClient), tracer.WithLogger(testutils.DiscardLogger()))
	defer tracer.Stop()

	_, err = rig.client.Ping(context.Background(), &fixturepb.FixtureRequest{Name: "pass"})
	require.NoError(t, err)

	select {
	case <-spansFound:
		return
	}
}

// hasControlByte reports whether s contains a raw CR, LF, or NUL byte -- the
// bytes an attacker needs to smuggle extra header lines into a carrier that
// writes header values without validation.
func hasControlByte(s string) bool {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\r', '\n', 0x00:
			return true
		}
	}
	return false
}

// otBaggageEntries returns the subset of md whose keys carry the legacy
// OpenTracing baggage prefix. gRPC metadata keys are already lowercased by
// MDCarrier.Set, matching the (also lowercase) DefaultBaggageHeaderPrefix.
func otBaggageEntries(md metadata.MD) metadata.MD {
	out := metadata.MD{}
	for k, vals := range md {
		if strings.HasPrefix(k, tracer.DefaultBaggageHeaderPrefix) {
			out[k] = vals
		}
	}
	return out
}

// TestBaggageControlCharsNotInjectedOverGRPC reproduces the outbound impact
// of a poisoned baggage value over gRPC: "v\r\nX-Evil:1" is exactly what an
// upstream "baggage: k=v%0D%0AX-Evil:1" header decodes to. gRPC metadata
// values may legally contain arbitrary bytes, so the secure behavior here is
// that the tracer itself never re-emits a raw control byte under the legacy
// ot-baggage-* prefix, regardless of what the transport would otherwise allow.
func TestBaggageControlCharsNotInjectedOverGRPC(t *testing.T) {
	t.Setenv("DD_TRACE_PROPAGATION_STYLE", "datadog,tracecontext,baggage")

	mt := mocktracer.Start()
	defer mt.Stop()

	rig, err := newRig(true)
	require.NoError(t, err)
	defer func() { assert.NoError(t, rig.Close()) }()

	span, ctx := tracer.StartSpanFromContext(context.Background(), "x")
	span.SetBaggageItem("k", "v\r\nX-Evil:1")
	_, err = rig.client.Ping(ctx, &fixturepb.FixtureRequest{Name: "pass"})
	span.Finish()
	require.NoError(t, err, "the RPC must not fail because of a poisoned ot-baggage-* metadata value")

	md := rig.fixtureServer.LastRequestMetadata.Load().(metadata.MD)
	baggage := otBaggageEntries(md)
	for k, vals := range baggage {
		for _, v := range vals {
			assert.False(t, hasControlByte(v), "%s must not carry a raw control byte, got %q", k, v)
		}
	}
	assert.NotEmpty(t, baggage, "expected an ot-baggage-* metadata entry on the outbound request")
}

// TestOTBaggageEnforcesLimitsOverGRPC covers the ot-baggage-* prefix path
// over the gRPC client interceptor: unlike the W3C "baggage" header, this
// path currently has no item-count or byte-size cap, so an attacker-sized
// baggage set is fully delivered as outbound gRPC metadata.
func TestOTBaggageEnforcesLimitsOverGRPC(t *testing.T) {
	t.Setenv("DD_TRACE_PROPAGATION_STYLE", "datadog,tracecontext,baggage")

	mt := mocktracer.Start()
	defer mt.Stop()

	rig, err := newRig(true)
	require.NoError(t, err)
	defer func() { assert.NoError(t, rig.Close()) }()

	span, ctx := tracer.StartSpanFromContext(context.Background(), "x")
	for i := range 100 {
		span.SetBaggageItem(fmt.Sprintf("k%d", i), "x")
	}
	_, err = rig.client.Ping(ctx, &fixturepb.FixtureRequest{Name: "pass"})
	span.Finish()
	require.NoError(t, err)

	md := rig.fixtureServer.LastRequestMetadata.Load().(metadata.MD)
	count, totalBytes := 0, 0
	for k, vals := range otBaggageEntries(md) {
		for _, v := range vals {
			count++
			totalBytes += len(k) + len(v)
		}
	}
	assert.LessOrEqual(t, count, 64)
	assert.LessOrEqual(t, totalBytes, 8192)
}

// TestW3COpaqueBaggageKeyDoesNotFailGRPC verifies that extracting a valid W3C
// baggage key containing '%' (for example, "tenant%41") and making an outbound
// instrumented gRPC call does not fail with codes.Internal. The legacy
// ot-baggage-tenant%2541 metadata entry cannot be represented as a gRPC
// metadata name, so MDCarrier omits it while preserving the opaque W3C key in
// the "baggage" metadata header and still emitting valid legacy baggage keys.
func TestW3COpaqueBaggageKeyDoesNotFailGRPC(t *testing.T) {
	t.Setenv("DD_TRACE_PROPAGATION_STYLE", "datadog,tracecontext,baggage")

	mt := mocktracer.Start()
	defer mt.Stop()

	rig, err := newRig(true)
	require.NoError(t, err)
	defer func() { assert.NoError(t, rig.Close()) }()

	extracted, err := tracer.Extract(tracer.TextMapCarrier{
		tracer.DefaultTraceIDHeader:  "1234",
		tracer.DefaultParentIDHeader: "5678",
		tracer.DefaultBaggageHeader:  "tenant%41=v,normal_key=ok",
	})
	require.NoError(t, err)

	span, ctx := tracer.StartSpanFromContext(context.Background(), "x", tracer.ChildOf(extracted))
	_, err = rig.client.Ping(ctx, &fixturepb.FixtureRequest{Name: "pass"})
	span.Finish()
	require.NoError(t, err, "outbound gRPC call must not fail when baggage contains an opaque W3C key with '%'")

	md := rig.fixtureServer.LastRequestMetadata.Load().(metadata.MD)
	otBaggage := otBaggageEntries(md)
	assert.NotContains(t, otBaggage, tracer.DefaultBaggageHeaderPrefix+"tenant%2541")
	assert.Equal(t, []string{"ok"}, otBaggage[tracer.DefaultBaggageHeaderPrefix+"normal_key"])

	baggageVals := md.Get(tracer.DefaultBaggageHeader)
	require.NotEmpty(t, baggageVals)
	assert.Contains(t, baggageVals[0], "tenant%41=v")

	downstream, err := tracer.Extract(grpcutil.MDCarrier(md))
	require.NoError(t, err)
	got := map[string]string{}
	downstream.ForeachBaggageItem(func(k, v string) bool {
		got[k] = v
		return true
	})
	assert.Equal(t, "v", got["tenant%41"], "W3C baggage key must remain opaque across the gRPC hop")
	assert.Equal(t, "ok", got["normal_key"])
}

// TestUnknownServiceHandlerResourceName checks that calls served by
// grpc.UnknownServiceHandler do not use the client-chosen method as the
// span resource name, which would make resource cardinality unbounded.
func TestUnknownServiceHandlerResourceName(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	server := grpc.NewServer(
		grpc.StreamInterceptor(StreamServerInterceptor()),
		grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
			return status.Error(codes.Unimplemented, "catch-all")
		}),
	)
	li, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go server.Serve(li)
	defer server.Stop()

	conn, err := grpc.NewClient(li.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer conn.Close()

	methods := []string{"/junk.A/One", "/junk.B/Two", "/junk.C/Three"}
	for _, m := range methods {
		_ = conn.Invoke(context.Background(), m, &fixturepb.FixtureRequest{}, &fixturepb.FixtureReply{})
	}

	resources := map[any]struct{}{}
	for _, s := range mt.FinishedSpans() {
		if s.OperationName() == "grpc.server" {
			resources[s.Tag(ext.ResourceName)] = struct{}{}
		}
	}
	require.NotEmpty(t, resources)
	for _, m := range methods {
		assert.NotContains(t, resources, m, "client-chosen method must not become the resource name")
	}
}

// TestUnknownServiceDetectionWithServiceInfo checks WithServiceInfo behavior.
// A registered bidi method with a nil implementation keeps its own resource
// on call and message spans, while unregistered methods use "_OTHER". The
// WithServiceInfo callback runs once across multiple calls.
func TestUnknownServiceDetectionWithServiceInfo(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	const registered = "/test.Echo/Chat"
	var calls atomic.Int32
	var server *grpc.Server
	server = grpc.NewServer(
		grpc.StreamInterceptor(StreamServerInterceptor(
			WithStreamMessages(true),
			WithServiceInfo(func() map[string]grpc.ServiceInfo {
				calls.Add(1)
				return server.GetServiceInfo()
			}),
		)),
		grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
			return status.Error(codes.Unimplemented, "catch-all")
		}),
	)
	server.RegisterService(&grpc.ServiceDesc{
		ServiceName: "test.Echo",
		HandlerType: (*any)(nil),
		Streams: []grpc.StreamDesc{{
			StreamName:    "Chat",
			ServerStreams: true,
			ClientStreams: true,
			Handler: func(_ any, stream grpc.ServerStream) error {
				var req fixturepb.FixtureRequest
				if err := stream.RecvMsg(&req); err != nil {
					return err
				}
				return stream.SendMsg(&fixturepb.FixtureReply{})
			},
		}},
	}, nil)
	li, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go server.Serve(li)
	defer server.Stop()

	conn, err := grpc.NewClient(li.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer conn.Close()

	desc := &grpc.StreamDesc{ServerStreams: true, ClientStreams: true}
	for range 2 {
		cs, err := conn.NewStream(context.Background(), desc, registered)
		require.NoError(t, err)
		require.NoError(t, cs.SendMsg(&fixturepb.FixtureRequest{}))
		require.NoError(t, cs.RecvMsg(&fixturepb.FixtureReply{}))
	}
	unknownMethods := []string{"/junk.A/One", "/junk.B/Two"}
	for _, m := range unknownMethods {
		_ = conn.Invoke(context.Background(), m, &fixturepb.FixtureRequest{}, &fixturepb.FixtureReply{})
	}

	require.Eventually(t, func() bool {
		n := 0
		for _, s := range mt.FinishedSpans() {
			if s.OperationName() == "grpc.server" {
				n++
			}
		}
		return n == 4
	}, 5*time.Second, 10*time.Millisecond)

	var known, knownMsgs int
	var unknown []any
	for _, s := range mt.FinishedSpans() {
		switch {
		case s.OperationName() == "grpc.server" && s.Tag(ext.ResourceName) == registered:
			known++
		case s.OperationName() == "grpc.server" && s.Tag(ext.ResourceName) == resourceUnknownMethod:
			unknown = append(unknown, s.Tag(tagMethodOriginal))
		case s.OperationName() == "grpc.message" && s.Tag(ext.ResourceName) == registered:
			knownMsgs++
		}
	}
	assert.Equal(t, 2, known)
	assert.ElementsMatch(t, unknownMethods, unknown)
	assert.Positive(t, knownMsgs)
	assert.Equal(t, int32(1), calls.Load())
}

// TestUnknownServiceHandlerMessageSpans checks that call and message spans of
// unknown-service calls use "_OTHER" and keep the requested method in
// rpc.method_original, also when only messages are traced.
func TestUnknownServiceHandlerMessageSpans(t *testing.T) {
	const method = "/junk.A/Echo"
	for _, tc := range []struct {
		name  string
		calls bool
	}{{"calls+messages", true}, {"messages-only", false}} {
		t.Run(tc.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()

			server := grpc.NewServer(
				grpc.StreamInterceptor(StreamServerInterceptor(WithStreamCalls(tc.calls), WithStreamMessages(true))),
				grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
					var req fixturepb.FixtureRequest
					if err := stream.RecvMsg(&req); err != nil {
						return err
					}
					return stream.SendMsg(&fixturepb.FixtureReply{})
				}),
			)
			li, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			go server.Serve(li)
			defer server.Stop()

			conn, err := grpc.NewClient(li.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
			require.NoError(t, err)
			defer conn.Close()
			require.NoError(t, conn.Invoke(context.Background(), method, &fixturepb.FixtureRequest{}, &fixturepb.FixtureReply{}))

			want := 2
			if tc.calls {
				want = 3
			}
			require.Eventually(t, func() bool { return len(mt.FinishedSpans()) >= want }, 5*time.Second, 10*time.Millisecond)
			var calls, msgs int
			for _, s := range mt.FinishedSpans() {
				switch s.OperationName() {
				case "grpc.server":
					calls++
				case "grpc.message":
					msgs++
				default:
					continue
				}
				assert.Equal(t, resourceUnknownMethod, s.Tag(ext.ResourceName))
				assert.Equal(t, method, s.Tag(tagMethodOriginal))
			}
			assert.Equal(t, 2, msgs)
			if tc.calls {
				assert.Equal(t, 1, calls)
			} else {
				assert.Zero(t, calls)
			}
		})
	}
}

// startResourceSampler records the resource of each root span when the
// tracer samples it, at span start.
type startResourceSampler struct {
	mu        sync.Mutex
	resources map[string][]string // operation name -> resources
}

func (s *startResourceSampler) Sample(span *tracer.Span) bool {
	m := span.AsMap()
	op, _ := m[ext.SpanName].(string)
	res, _ := m[ext.ResourceName].(string)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resources[op] = append(s.resources[op], res)
	return true
}

func (s *startResourceSampler) get(op string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.resources[op]...)
}

// TestUnknownServiceResourceAtSpanStart checks that the resource is set when
// the span starts, not changed after. The tracer reads it at start for
// profiler endpoint counts.
func TestUnknownServiceResourceAtSpanStart(t *testing.T) {
	const registered = "/test.Echo/Chat"
	echo := func(_ any, stream grpc.ServerStream) error {
		var req fixturepb.FixtureRequest
		if err := stream.RecvMsg(&req); err != nil {
			return err
		}
		return stream.SendMsg(&fixturepb.FixtureReply{})
	}
	for _, tc := range []struct {
		name   string
		calls  bool
		method string
		op     string
		want   string
	}{
		{"unknown call root", true, "/junk.A/One", "grpc.server", resourceUnknownMethod},
		{"unknown message-only roots", false, "/junk.A/One", "grpc.message", resourceUnknownMethod},
		{"registered call root", true, registered, "grpc.server", registered},
		{"registered message-only roots", false, registered, "grpc.message", registered},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &startResourceSampler{resources: map[string][]string{}}
			require.NoError(t, tracer.Start(
				tracer.WithSampler(s),
				tracer.WithAgentAddr("127.0.0.1:1"),
				tracer.WithLogStartup(false),
			))
			defer tracer.Stop()

			var server *grpc.Server
			server = grpc.NewServer(
				grpc.StreamInterceptor(StreamServerInterceptor(
					WithStreamCalls(tc.calls),
					WithStreamMessages(true),
					WithServiceInfo(func() map[string]grpc.ServiceInfo { return server.GetServiceInfo() }),
				)),
				grpc.UnknownServiceHandler(echo),
			)
			server.RegisterService(&grpc.ServiceDesc{
				ServiceName: "test.Echo",
				HandlerType: (*any)(nil),
				Streams: []grpc.StreamDesc{{
					StreamName:    "Chat",
					ServerStreams: true,
					ClientStreams: true,
					Handler:       echo,
				}},
			}, nil)
			li, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			go server.Serve(li)
			defer server.Stop()

			conn, err := grpc.NewClient(li.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
			require.NoError(t, err)
			defer conn.Close()
			require.NoError(t, conn.Invoke(context.Background(), tc.method, &fixturepb.FixtureRequest{}, &fixturepb.FixtureReply{}))

			want := 1
			if !tc.calls {
				want = 2
			}
			require.Eventually(t, func() bool { return len(s.get(tc.op)) >= want }, 5*time.Second, 10*time.Millisecond)
			for _, r := range s.get(tc.op) {
				assert.Equal(t, tc.want, r)
			}
		})
	}
}
