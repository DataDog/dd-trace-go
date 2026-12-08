// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package connectrpc

import (
	"context"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/wrapperspb"

	connecttrace "github.com/DataDog/dd-trace-go/contrib/connectrpc.com/connect/v2"

	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

type TestCaseMultiValueHandlers struct {
	standard, simple, streaming                server
	standardClient, simpleClient, streamClient *echoClient
	calls                                      atomic.Int32
}

func (tc *TestCaseMultiValueHandlers) standardArguments() (
	string,
	func(context.Context, *connect.Request[wrapperspb.StringValue]) (*connect.Response[wrapperspb.StringValue], error),
	connect.HandlerOption,
	connect.HandlerOption,
	connect.HandlerOption,
) {
	return unaryRPC.procedure, echo, countCalls(&tc.calls),
		connect.WithInterceptors(connecttrace.NewServerInterceptor(connecttrace.WithService("manual"))),
		countCalls(&tc.calls)
}

func (*TestCaseMultiValueHandlers) simpleArguments() (
	string,
	func(context.Context, *wrapperspb.StringValue) (*wrapperspb.StringValue, error),
) {
	return unaryRPC.procedure, func(_ context.Context, req *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
		return wrapperspb.String(req.GetValue()), nil
	}
}

func (*TestCaseMultiValueHandlers) streamArguments() (
	string,
	func(context.Context, *connect.Request[wrapperspb.StringValue], *connect.ServerStream[wrapperspb.StringValue]) error,
) {
	return serverStreamRPC.procedure, func(_ context.Context, req *connect.Request[wrapperspb.StringValue], stream *connect.ServerStream[wrapperspb.StringValue]) error {
		for _, suffix := range []string{"-1", "-2"} {
			if err := stream.Send(wrapperspb.String(req.Msg.GetValue() + suffix)); err != nil {
				return err
			}
		}
		return nil
	}
}

func (tc *TestCaseMultiValueHandlers) Setup(_ context.Context, t *testing.T) {
	tc.standard.start(t, connect.NewUnaryHandler(tc.standardArguments()))
	tc.simple.start(t, connect.NewUnaryHandlerSimple(tc.simpleArguments()))
	tc.streaming.start(t, connect.NewServerStreamHandler(tc.streamArguments()))
	tc.standardClient = newEchoServiceClient(tc.standard.srv.Client(), tc.standard.srv.URL)
	tc.simpleClient = newEchoServiceClient(tc.simple.srv.Client(), tc.simple.srv.URL)
	tc.streamClient = connect.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](
		tc.streaming.srv.Client(), tc.streaming.url(serverStreamRPC), connect.WithClientOptions(),
	)
}

func (tc *TestCaseMultiValueHandlers) Run(ctx context.Context, t *testing.T) {
	for _, client := range []*echoClient{tc.standardClient, tc.simpleClient} {
		res, err := client.CallUnary(ctx, connect.NewRequest(wrapperspb.String("hello")))
		require.NoError(t, err)
		require.Equal(t, "hello", res.Msg.GetValue())
	}
	callServerStream(ctx, t, tc.streamClient)
	tc.standard.stop()
	tc.simple.stop()
	tc.streaming.stop()
	require.Equal(t, int32(2), tc.calls.Load())
}

func (*TestCaseMultiValueHandlers) ExpectedSpanCount() int { return 20 }

func (tc *TestCaseMultiValueHandlers) ExpectedTraces() trace.Traces {
	traces := make(trace.Traces, 0, 3)
	for _, server := range []*server{&tc.standard, &tc.simple} {
		handler := serverCallSpan(unaryRPC, 0)
		if server == &tc.standard {
			handler.Tags["service"] = "manual"
		}
		traces = append(traces, server.clientCallSpan(unaryRPC, 0,
			server.httpClientSpan(unaryRPC,
				server.httpServerSpan(unaryRPC,
					handler,
				),
			),
		))
	}
	traces = append(traces, tc.streaming.clientCallSpan(serverStreamRPC, 4,
		tc.streaming.httpClientSpan(serverStreamRPC,
			tc.streaming.httpServerSpan(serverStreamRPC,
				serverCallSpan(serverStreamRPC, 4),
			),
		),
	))
	return traces
}
