// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package connectrpc

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/wrapperspb"

	connecttrace "github.com/DataDog/dd-trace-go/contrib/connectrpc.com/connect/v2"

	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

// TestCaseManualInterceptors adds the contrib's interceptors by hand, with non-default options, to
// a client and a handler that are also instrumented automatically. Each side must still produce a
// single span, and it must keep the options of the manual interceptor.
const (
	manualServerService = "manual-server"
	manualClientService = "manual-client"
)

type TestCaseManualInterceptors struct {
	server
	client *echoClient
}

func (tc *TestCaseManualInterceptors) Setup(_ context.Context, t *testing.T) {
	tc.start(t, connect.NewUnaryHandler(unaryRPC.procedure, echo,
		connect.WithInterceptors(connecttrace.NewServerInterceptor(connecttrace.WithService(manualServerService))),
	))
	tc.client = connect.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](tc.srv.Client(), tc.url(unaryRPC),
		connect.WithClientOptions(connect.WithInterceptors(connecttrace.NewClientInterceptor(connecttrace.WithService(manualClientService)))),
	)
}

func (tc *TestCaseManualInterceptors) Run(ctx context.Context, t *testing.T) {
	res, err := tc.client.CallUnary(ctx, connect.NewRequest(wrapperspb.String("hello")))
	require.NoError(t, err)
	require.Equal(t, "hello", res.Msg.GetValue())
	tc.stop()
}

// ExpectedSpanCount is the connect.client, net/http client, net/http server and connect.server
// spans.
func (*TestCaseManualInterceptors) ExpectedSpanCount() int {
	return 4
}

func (tc *TestCaseManualInterceptors) ExpectedTraces() trace.Traces {
	srv := serverCallSpan(unaryRPC, 0)
	srv.Tags["service"] = manualServerService
	httpClient := tc.httpClientSpan(unaryRPC, tc.httpServerSpan(unaryRPC, srv))
	httpClient.Tags["service"] = manualClientService
	client := tc.clientCallSpan(unaryRPC, 0, httpClient)
	client.Tags["service"] = manualClientService
	return trace.Traces{client}
}
