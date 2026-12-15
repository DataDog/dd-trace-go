// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package connectrpc

import (
	"context"
	"net/http"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

// TestCaseSpreadOptions builds a handler with each of the seven handler constructors, passing the
// options as a spread slice. Every handler must get both the user's option and the server
// interceptor.
type TestCaseSpreadOptions struct {
	constructors
}

func (tc *TestCaseSpreadOptions) Setup(_ context.Context, t *testing.T) {
	opts := []connect.HandlerOption{tc.countingOption()}
	tc.serve(t, map[rpc]http.Handler{
		ctorUnaryRPC:              connect.NewUnaryHandler(ctorUnaryRPC.procedure, echo, opts...),
		ctorUnarySimpleRPC:        connect.NewUnaryHandlerSimple(ctorUnarySimpleRPC.procedure, echoSimple, opts...),
		ctorClientStreamRPC:       connect.NewClientStreamHandler(ctorClientStreamRPC.procedure, drainClientStream, opts...),
		ctorClientStreamSimpleRPC: connect.NewClientStreamHandlerSimple(ctorClientStreamSimpleRPC.procedure, drainClientStreamSimple, opts...),
		ctorServerStreamRPC:       connect.NewServerStreamHandler(ctorServerStreamRPC.procedure, emptyServerStream, opts...),
		ctorServerStreamSimpleRPC: connect.NewServerStreamHandlerSimple(ctorServerStreamSimpleRPC.procedure, emptyServerStreamSimple, opts...),
		ctorBidiStreamRPC:         connect.NewBidiStreamHandler(ctorBidiStreamRPC.procedure, emptyBidiStream, opts...),
	})
}

func (tc *TestCaseSpreadOptions) Run(ctx context.Context, t *testing.T) {
	tc.callAll(ctx, t)
	// The user's option is a unary interceptor, so only the two unary handlers count calls.
	require.Equal(t, int32(2), tc.handlerCalls.Load(), "user handler interceptor calls")
}

// ExpectedSpanCount is a net/http client span, a net/http server span and a connect.server span
// for each of the seven calls, plus the server message spans of the five streaming calls.
func (*TestCaseSpreadOptions) ExpectedSpanCount() int {
	return 31
}

func (tc *TestCaseSpreadOptions) ExpectedTraces() trace.Traces {
	return tc.expectedTraces()
}
