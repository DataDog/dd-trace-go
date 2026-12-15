// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package connectrpc

import (
	"context"
	"testing"

	connectv1 "connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

// TestCaseAliasedImport checks that a client and a handler are traced when connect is imported
// under another name.
type TestCaseAliasedImport struct {
	server
	client *echoClient
}

func (tc *TestCaseAliasedImport) Setup(_ context.Context, t *testing.T) {
	tc.start(t, connectv1.NewUnaryHandler(unaryRPC.procedure, echo))
	tc.client = connectv1.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](tc.srv.Client(), tc.url(unaryRPC), connectv1.WithClientOptions())
}

func (tc *TestCaseAliasedImport) Run(ctx context.Context, t *testing.T) {
	res, err := tc.client.CallUnary(ctx, connectv1.NewRequest(wrapperspb.String("hello")))
	require.NoError(t, err)
	require.Equal(t, "hello", res.Msg.GetValue())
	tc.stop()
}

// ExpectedSpanCount is the connect.client, net/http client, net/http server and connect.server
// spans.
func (*TestCaseAliasedImport) ExpectedSpanCount() int {
	return 4
}

func (tc *TestCaseAliasedImport) ExpectedTraces() trace.Traces {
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
