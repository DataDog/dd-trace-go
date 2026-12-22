// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package connectrpc

import (
	"context"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect/v2"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

type TestCaseMultiValueConstructors struct {
	server
	client      *echoServiceClient
	serverCalls atomic.Int32
	clientCalls atomic.Int32
}

func (tc *TestCaseMultiValueConstructors) serverArguments() (connect.ServerInterceptor, connect.ServerInterceptor) {
	return countServerCalls(&tc.serverCalls), countServerCalls(&tc.serverCalls)
}

func (tc *TestCaseMultiValueConstructors) clientArguments() (connect.Transport, connect.ClientInterceptor) {
	return tc.transport(), countClientCalls(&tc.clientCalls)
}

func (tc *TestCaseMultiValueConstructors) Setup(_ context.Context, t *testing.T) {
	srv := connect.NewServer(tc.serverArguments())
	registerEchoServiceHandler(srv, echoService{})
	tc.start(t, srv)
	tc.client = newEchoServiceClient(connect.NewClient(tc.clientArguments()))
}

func (tc *TestCaseMultiValueConstructors) Run(ctx context.Context, t *testing.T) {
	callEcho(ctx, t, tc.client)
	tc.stop()
	require.Equal(t, int32(2), tc.serverCalls.Load())
	require.Equal(t, int32(1), tc.clientCalls.Load())
}

func (*TestCaseMultiValueConstructors) ExpectedSpanCount() int { return 4 }

func (tc *TestCaseMultiValueConstructors) ExpectedTraces() trace.Traces {
	return trace.Traces{tc.rpcTrace(unaryRPC, 0, 0)}
}
