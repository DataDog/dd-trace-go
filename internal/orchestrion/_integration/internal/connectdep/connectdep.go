// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package connectdep creates a Connect client and handler inside a dependency module.
package connectdep

import (
	"context"
	"net/http"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// Procedure is the procedure that Handler serves.
const Procedure = "/example.echo.v1.EchoService/Echo"

// Handler echoes the request. It is built in a package-level var, before any
// init function of this package runs.
var Handler http.Handler = connect.NewUnaryHandler(Procedure, echo)

func echo(_ context.Context, req *connect.Request[wrapperspb.StringValue]) (*connect.Response[wrapperspb.StringValue], error) {
	return connect.NewResponse(wrapperspb.String(req.Msg.GetValue())), nil
}

// NewClient returns a client of Procedure at baseURL.
func NewClient(httpClient connect.HTTPClient, baseURL string) *connect.Client[wrapperspb.StringValue, wrapperspb.StringValue] {
	return connect.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](httpClient, baseURL+Procedure, connect.WithClientOptions())
}
