// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package otelc holds the otelc rules and hooks for net/http. It is the otelc
// counterpart of ../orchestrion.client.yml and ../orchestrion.server.yml.
package otelc

import (
	"net"
	"net/http"
	_ "unsafe" // for go:linkname

	"go.opentelemetry.io/otelc/pkg/hook"

	// Links in ../internal/orchestrion, which the declarations below point at.
	_ "github.com/DataDog/dd-trace-go/contrib/net/http/v2"
)

type afterRoundTrip = func(*http.Response, error) (*http.Response, error)

// The hook module cannot import ../internal/orchestrion, so it links to it the
// way ../orchestrion.client.yml and ../orchestrion.server.yml do.
//
//go:linkname observeRoundTrip github.com/DataDog/dd-trace-go/contrib/net/http/v2/internal/orchestrion.ObserveRoundTrip
func observeRoundTrip(*http.Request) (*http.Request, afterRoundTrip, error)

//go:linkname wrapHandler github.com/DataDog/dd-trace-go/contrib/net/http/v2/internal/orchestrion.WrapHandler
func wrapHandler(http.Handler) http.Handler

// Parameter indices as otelc numbers them: a method's receiver is 0 and the
// declared parameters follow.
const (
	roundTripRequestParam = 1

	roundTripResponseResult = 0
	roundTripErrorResult    = 1
)

// BeforeServe wraps the server's handler, the port of the Server.Serve aspect.
// ListenAndServe, ListenAndServeTLS and http.Serve all funnel through
// (*Server).Serve, so hooking it covers them too.
func BeforeServe(_ hook.HookContext, srv *http.Server, _ net.Listener) {
	if srv == nil {
		return
	}
	if srv.Handler == nil {
		srv.Handler = wrapHandler(http.DefaultServeMux)
		return
	}
	srv.Handler = wrapHandler(srv.Handler)
}

// BeforeRoundTrip starts the client span and swaps in the request carrying the
// propagation headers, the port of the Transport.RoundTrip aspect.
func BeforeRoundTrip(ctx hook.HookContext, _ *http.Transport, req *http.Request) {
	if req == nil {
		return
	}

	traced, after, err := observeRoundTrip(req)
	if err != nil {
		// AppSec blocked the request: skip the real round trip and return the
		// error from AfterRoundTrip.
		ctx.SetSkipCall(true)
		ctx.SetData(err)
		return
	}

	// Replace the original request with the traced one.
	ctx.SetParam(roundTripRequestParam, traced)
	ctx.SetData(after)
}

// AfterRoundTrip finishes the span BeforeRoundTrip started.
func AfterRoundTrip(ctx hook.HookContext, resp *http.Response, err error) {
	switch data := ctx.GetData().(type) {
	case afterRoundTrip:
		// The caller owns the response body.
		//nolint:bodyclose
		resp, err = data(resp, err)
		ctx.SetReturnVal(roundTripResponseResult, resp)
		ctx.SetReturnVal(roundTripErrorResult, err)
	case error:
		ctx.SetReturnVal(roundTripResponseResult, nil)
		ctx.SetReturnVal(roundTripErrorResult, data)
	}
}
