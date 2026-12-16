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
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
	"github.com/DataDog/dd-trace-go/v2/internal/otelc"
)

type stringValue = wrapperspb.StringValue

// TestCaseExplicitTypeArgs builds a handler with each of the seven handler constructors, with
// explicit type arguments, one option and no option. Orchestrion does not match these calls, so it
// only runs under otelc.
type TestCaseExplicitTypeArgs struct {
	constructors
}

func (tc *TestCaseExplicitTypeArgs) Setup(_ context.Context, t *testing.T) {
	if !otelc.Enabled() {
		t.Skip("orchestrion does not instrument handler constructors called with explicit type arguments")
	}
	opt := tc.countingOption()
	tc.serve(t, map[rpc]http.Handler{
		ctorUnaryRPC:              connect.NewUnaryHandler[stringValue, stringValue](ctorUnaryRPC.procedure, echo, opt),
		ctorUnarySimpleRPC:        connect.NewUnaryHandlerSimple[stringValue, stringValue](ctorUnarySimpleRPC.procedure, echoSimple),
		ctorClientStreamRPC:       connect.NewClientStreamHandler[stringValue, stringValue](ctorClientStreamRPC.procedure, drainClientStream, opt),
		ctorClientStreamSimpleRPC: connect.NewClientStreamHandlerSimple[stringValue, stringValue](ctorClientStreamSimpleRPC.procedure, drainClientStreamSimple),
		ctorServerStreamRPC:       connect.NewServerStreamHandler[stringValue, stringValue](ctorServerStreamRPC.procedure, emptyServerStream, opt),
		ctorServerStreamSimpleRPC: connect.NewServerStreamHandlerSimple[stringValue, stringValue](ctorServerStreamSimpleRPC.procedure, emptyServerStreamSimple),
		ctorBidiStreamRPC:         connect.NewBidiStreamHandler[stringValue, stringValue](ctorBidiStreamRPC.procedure, emptyBidiStream, opt),
	})
}

func (tc *TestCaseExplicitTypeArgs) Run(ctx context.Context, t *testing.T) {
	tc.callAll(ctx, t)
	// The user's option is a unary interceptor, so only the unary handler that has it counts calls.
	require.Equal(t, int32(1), tc.handlerCalls.Load(), "user handler interceptor calls")
}

// ExpectedSpanCount is the same as for TestCaseSpreadOptions.
func (*TestCaseExplicitTypeArgs) ExpectedSpanCount() int {
	return 31
}

func (tc *TestCaseExplicitTypeArgs) ExpectedTraces() trace.Traces {
	return tc.expectedTraces()
}
