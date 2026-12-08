// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package connectrpc

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"example.com/connectdep"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

// TestCaseDependency checks that a client and a handler created in a dependency module, not in the
// module being built, are traced. The handler is built in a package-level var.
type TestCaseDependency struct {
	server
	client *echoClient
}

func (tc *TestCaseDependency) Setup(_ context.Context, t *testing.T) {
	tc.start(t, connectdep.Handler)
	tc.client = connectdep.NewClient(tc.srv.Client(), tc.srv.URL)
}

func (tc *TestCaseDependency) Run(ctx context.Context, t *testing.T) {
	res, err := tc.client.CallUnary(ctx, connect.NewRequest(wrapperspb.String("hello")))
	require.NoError(t, err)
	require.Equal(t, "hello", res.Msg.GetValue())
	tc.stop()
}

// ExpectedSpanCount is the connect.client, net/http client, net/http server and connect.server
// spans.
func (*TestCaseDependency) ExpectedSpanCount() int {
	return 4
}

func (tc *TestCaseDependency) ExpectedTraces() trace.Traces {
	return trace.Traces{
		tc.clientCallSpan(unaryRPC, 0,
			tc.httpClientSpan(unaryRPC,
				tc.httpServerSpan(unaryRPC,
					serverCallSpan(unaryRPC, 0),
				),
			),
		),
	}
}
