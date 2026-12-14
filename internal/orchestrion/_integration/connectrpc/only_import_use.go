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

	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

// TestCaseOnlyImportUse serves a handler built in a file whose only use of the connect import is
// the handler constructor call.
type TestCaseOnlyImportUse struct {
	server
	client *echoClient
}

func (tc *TestCaseOnlyImportUse) Setup(_ context.Context, t *testing.T) {
	tc.start(t, newOnlyImportUseHandler())
	tc.client = connect.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](tc.srv.Client(), tc.url(unaryRPC))
}

func (tc *TestCaseOnlyImportUse) Run(ctx context.Context, t *testing.T) {
	res, err := tc.client.CallUnary(ctx, connect.NewRequest(wrapperspb.String("hello")))
	require.NoError(t, err)
	require.Equal(t, "hello", res.Msg.GetValue())
	tc.stop()
}

// ExpectedSpanCount is the net/http client, net/http server and connect.server spans.
func (*TestCaseOnlyImportUse) ExpectedSpanCount() int {
	return 3
}

func (tc *TestCaseOnlyImportUse) ExpectedTraces() trace.Traces {
	return trace.Traces{
		tc.httpClientSpan(unaryRPC,
			tc.httpServerSpan(unaryRPC,
				serverCallSpan(unaryRPC, 0),
			),
		),
	}
}
