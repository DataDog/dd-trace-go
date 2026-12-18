// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package connectrpc

import (
	"context"
	"net/http"
	"testing"

	connectv1 "connectrpc.com/connect"
	connectv2 "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

// TestCaseBothMajors builds clients of both Connect majors in one file, which the rules of both
// contribs then rewrite: the imports that they add must not clash. The Connect v1 client is only
// built.
type TestCaseBothMajors struct {
	client *echoServiceClient
}

func (tc *TestCaseBothMajors) Setup(context.Context, *testing.T) {
	_ = connectv1.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](http.DefaultClient, "http://localhost", connectv1.WithClientOptions())
	srv := connectv2.NewServer()
	registerEchoServiceHandler(srv, echoService{})
	tc.client = newEchoServiceClient(connectv2.NewClient(connectinprocess.New(srv)))
}

func (tc *TestCaseBothMajors) Run(ctx context.Context, t *testing.T) {
	callEcho(ctx, t, tc.client)
}

func (*TestCaseBothMajors) ExpectedSpanCount() int { return 2 }

func (*TestCaseBothMajors) ExpectedTraces() trace.Traces {
	return trace.Traces{inProcessClientCallSpan(unaryRPC, 0, serverCallSpan(unaryRPC, 0))}
}
