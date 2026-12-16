// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package connectrpc

import (
	"context"
	"io"
	"net/http"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

// One procedure for each of connect's seven handler constructors.
var (
	ctorUnaryRPC              = rpc{procedure: "/example.echo.v1.EchoService/Unary", method: "Unary", kind: "unary"}
	ctorUnarySimpleRPC        = rpc{procedure: "/example.echo.v1.EchoService/UnarySimple", method: "UnarySimple", kind: "unary"}
	ctorClientStreamRPC       = rpc{procedure: "/example.echo.v1.EchoService/ClientStream", method: "ClientStream", kind: "client_streaming"}
	ctorClientStreamSimpleRPC = rpc{procedure: "/example.echo.v1.EchoService/ClientStreamSimple", method: "ClientStreamSimple", kind: "client_streaming"}
	ctorServerStreamRPC       = rpc{procedure: "/example.echo.v1.EchoService/ServerStream", method: "ServerStream", kind: "server_streaming"}
	ctorServerStreamSimpleRPC = rpc{procedure: "/example.echo.v1.EchoService/ServerStreamSimple", method: "ServerStreamSimple", kind: "server_streaming"}
	ctorBidiStreamRPC         = rpc{procedure: "/example.echo.v1.EchoService/BidiStream", method: "BidiStream", kind: "bidi_streaming"}
)

func echoSimple(_ context.Context, req *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
	return wrapperspb.String(req.GetValue()), nil
}

func drainClientStream(_ context.Context, stream *connect.ClientStream[wrapperspb.StringValue]) (*connect.Response[wrapperspb.StringValue], error) {
	for stream.Receive() {
	}
	return connect.NewResponse(wrapperspb.String("done")), stream.Err()
}

func drainClientStreamSimple(_ context.Context, stream *connect.ClientStream[wrapperspb.StringValue]) (*wrapperspb.StringValue, error) {
	for stream.Receive() {
	}
	return wrapperspb.String("done"), stream.Err()
}

func emptyServerStream(context.Context, *connect.Request[wrapperspb.StringValue], *connect.ServerStream[wrapperspb.StringValue]) error {
	return nil
}

func emptyServerStreamSimple(context.Context, *wrapperspb.StringValue, *connect.ServerStream[wrapperspb.StringValue]) error {
	return nil
}

func emptyBidiStream(context.Context, *connect.BidiStream[wrapperspb.StringValue, wrapperspb.StringValue]) error {
	return nil
}

// constructors serves one handler from each handler constructor, and calls each of them once with
// a client that is not traced.
type constructors struct {
	server
	handlerCalls atomic.Int32
}

// countingOption is a handler option that counts the calls of the handlers it is passed to.
func (c *constructors) countingOption() connect.HandlerOption {
	return countCalls(&c.handlerCalls)
}

func (c *constructors) serve(t *testing.T, handlers map[rpc]http.Handler) {
	require.Len(t, handlers, 7)
	mux := http.NewServeMux()
	for r, h := range handlers {
		mux.Handle(r.procedure, h)
	}
	c.start(t, mux)
}

func (c *constructors) client(r rpc) *echoClient {
	return connect.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](c.srv.Client(), c.url(r))
}

func (c *constructors) callAll(ctx context.Context, t *testing.T) {
	for _, r := range []rpc{ctorUnaryRPC, ctorUnarySimpleRPC} {
		res, err := c.client(r).CallUnary(ctx, connect.NewRequest(wrapperspb.String("hello")))
		require.NoError(t, err)
		require.Equal(t, "hello", res.Msg.GetValue())
	}

	for _, r := range []rpc{ctorClientStreamRPC, ctorClientStreamSimpleRPC} {
		stream := c.client(r).CallClientStream(ctx)
		require.NoError(t, stream.Send(wrapperspb.String("hello")))
		res, err := stream.CloseAndReceive()
		require.NoError(t, err)
		require.Equal(t, "done", res.Msg.GetValue())
	}

	for _, r := range []rpc{ctorServerStreamRPC, ctorServerStreamSimpleRPC} {
		stream, err := c.client(r).CallServerStream(ctx, connect.NewRequest(wrapperspb.String("hello")))
		require.NoError(t, err)
		require.False(t, stream.Receive())
		require.NoError(t, stream.Err())
		require.NoError(t, stream.Close())
	}

	bidi := c.client(ctorBidiStreamRPC).CallBidiStream(ctx)
	require.NoError(t, bidi.CloseRequest())
	_, err := bidi.Receive()
	require.ErrorIs(t, err, io.EOF)
	require.NoError(t, bidi.CloseResponse())

	c.stop()
}

// expectedTraces has a connect.server span under the net/http server span of every procedure. The
// client is not traced, so the net/http client span is the root.
func (c *constructors) expectedTraces() trace.Traces {
	rpcs := []rpc{
		ctorUnaryRPC, ctorUnarySimpleRPC,
		ctorClientStreamRPC, ctorClientStreamSimpleRPC,
		ctorServerStreamRPC, ctorServerStreamSimpleRPC,
		ctorBidiStreamRPC,
	}
	traces := make(trace.Traces, 0, len(rpcs))
	for _, r := range rpcs {
		traces = append(traces, c.httpClientSpan(r, c.httpServerSpan(r, serverCallSpan(r, 0))))
	}
	return traces
}
