// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package connectrpc

import (
	"context"
	"testing"

	"connectrpc.com/connect/v2/connectinprocess"
	"example.com/connectv2dep"

	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

// TestCaseDependency checks that a server and a client created in a dependency module, not in the
// module being built, are traced.
type TestCaseDependency struct {
	client *echoServiceClient
}

func (tc *TestCaseDependency) Setup(context.Context, *testing.T) {
	srv := connectv2dep.NewServer()
	registerEchoServiceHandler(srv, echoService{})
	tc.client = newEchoServiceClient(connectv2dep.NewClient(connectinprocess.New(srv)))
}

func (tc *TestCaseDependency) Run(ctx context.Context, t *testing.T) {
	callEcho(ctx, t, tc.client)
}

func (*TestCaseDependency) ExpectedSpanCount() int { return 2 }

func (*TestCaseDependency) ExpectedTraces() trace.Traces {
	return trace.Traces{
		inProcessClientCallSpan(unaryRPC, 0, serverCallSpan(unaryRPC, 0)),
	}
}
