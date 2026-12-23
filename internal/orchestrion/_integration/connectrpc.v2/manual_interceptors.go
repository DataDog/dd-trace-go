// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package connectrpc

import (
	"context"
	"testing"

	"connectrpc.com/connect/v2"

	connecttrace "github.com/DataDog/dd-trace-go/contrib/connectrpc.com/connect.v2/v2"

	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

const (
	manualServerService = "manual-server"
	manualClientService = "manual-client"
)

// TestCaseManualInterceptors adds the contrib's interceptors by hand, with non-default options, to
// a client and a server that are also instrumented automatically. The automatic interceptors come
// last, inside the manual ones, and pass the calls through: each side of each RPC, unary or
// streaming, must still produce a single call span and a single span per message, with the
// options of the manual interceptor.
type TestCaseManualInterceptors struct {
	server
	client *echoServiceClient
}

func (tc *TestCaseManualInterceptors) Setup(_ context.Context, t *testing.T) {
	srv := connect.NewServer(connecttrace.NewServerInterceptor(connecttrace.WithService(manualServerService)))
	registerEchoServiceHandler(srv, echoService{})
	tc.start(t, srv)
	tc.client = newEchoServiceClient(connect.NewClient(tc.transport(),
		connecttrace.NewClientInterceptor(connecttrace.WithService(manualClientService)),
	))
}

func (tc *TestCaseManualInterceptors) Run(ctx context.Context, t *testing.T) {
	callEcho(ctx, t, tc.client)
	callChat(ctx, t, tc.client)
	tc.stop()
}

// ExpectedSpanCount is the 4 spans of the unary RPC and the 14 of the bidi one, as without the
// manual interceptors.
func (*TestCaseManualInterceptors) ExpectedSpanCount() int { return 18 }

func (tc *TestCaseManualInterceptors) ExpectedTraces() trace.Traces {
	return trace.Traces{
		tc.manualRPCTrace(unaryRPC, 0, 0),
		// Each side: Send x2 and Receive x3 (two messages and the EOF).
		tc.manualRPCTrace(bidiStreamRPC, 5, 5),
	}
}

// manualRPCTrace is rpcTrace with the services of the manual interceptors: the client's on the
// connect.client span, its message spans and the HTTP client span, which inherits it, and the
// server's on the connect.server span and its message spans.
func (tc *TestCaseManualInterceptors) manualRPCTrace(r rpc, clientMessages, serverMessages int) *trace.Trace {
	httpClient := tc.httpClientSpan(r,
		tc.httpServerSpan(r,
			withService(serverCallSpan(r, serverMessages), manualServerService),
		),
	)
	httpClient.Tags["service"] = manualClientService
	return withService(tc.clientCallSpan(r, clientMessages, httpClient), manualClientService)
}

// withService sets service on span, a call span, and on its message spans.
func withService(span *trace.Trace, service string) *trace.Trace {
	span.Tags["service"] = service
	for _, child := range span.Children {
		if child.Tags["name"] == "connect.message" {
			child.Tags["service"] = service
		}
	}
	return span
}
