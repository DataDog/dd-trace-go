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
	"github.com/DataDog/dd-trace-go/v2/internal/otelc"
)

// echoSimpleGeneric is not instantiated at the call site. Go can infer its type arguments only
// from the explicit type arguments of the handler constructor.
func echoSimpleGeneric[T any](_ context.Context, req *T) (*T, error) {
	return req, nil
}

// unaryHandlerArgs returns both arguments of a handler constructor from one call.
func unaryHandlerArgs() (string, func(context.Context, *connect.Request[stringValue]) (*connect.Response[stringValue], error)) {
	return ctorUnaryRPC.procedure, echo
}

// TestCaseAppendArgsEdgeCases checks calls that the interceptor option must be appended to
// without rewriting the call: a multi-result argument, an uninstantiated generic callback with
// explicit type arguments, and a spread slice with spare capacity that must not be overwritten.
// Orchestrion does not match these calls, so it only runs under otelc.
type TestCaseAppendArgsEdgeCases struct {
	constructors
	opts []connect.HandlerOption
}

func (tc *TestCaseAppendArgsEdgeCases) Setup(_ context.Context, t *testing.T) {
	if !otelc.Enabled() {
		t.Skip("orchestrion does not instrument these handler constructor calls")
	}
	tc.opts = make([]connect.HandlerOption, 1, 2)
	tc.opts[0] = tc.countingOption()
	opts := tc.opts
	//orchestrion:ignore
	tc.serve(t, map[rpc]http.Handler{
		ctorUnaryRPC:              connect.NewUnaryHandler(unaryHandlerArgs()),
		ctorUnarySimpleRPC:        connect.NewUnaryHandlerSimple[stringValue, stringValue](ctorUnarySimpleRPC.procedure, echoSimpleGeneric, opts...),
		ctorClientStreamRPC:       connect.NewClientStreamHandler(ctorClientStreamRPC.procedure, drainClientStream, opts...),
		ctorClientStreamSimpleRPC: connect.NewClientStreamHandlerSimple(ctorClientStreamSimpleRPC.procedure, drainClientStreamSimple, opts...),
		ctorServerStreamRPC:       connect.NewServerStreamHandler(ctorServerStreamRPC.procedure, emptyServerStream, opts...),
		ctorServerStreamSimpleRPC: connect.NewServerStreamHandlerSimple(ctorServerStreamSimpleRPC.procedure, emptyServerStreamSimple, opts...),
		ctorBidiStreamRPC:         connect.NewBidiStreamHandler(ctorBidiStreamRPC.procedure, emptyBidiStream, opts...),
	})
}

func (tc *TestCaseAppendArgsEdgeCases) Run(ctx context.Context, t *testing.T) {
	tc.callAll(ctx, t)
	// Only the unary simple handler has the user's option and is a unary handler.
	require.Equal(t, int32(1), tc.handlerCalls.Load(), "user handler interceptor calls")
	require.Nil(t, tc.opts[:2][1], "spare capacity of the caller's slice was overwritten")
}

// ExpectedSpanCount is the same as for TestCaseSpreadOptions.
func (*TestCaseAppendArgsEdgeCases) ExpectedSpanCount() int {
	return 31
}

func (tc *TestCaseAppendArgsEdgeCases) ExpectedTraces() trace.Traces {
	return tc.expectedTraces()
}
