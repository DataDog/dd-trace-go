// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package connectrpc

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

// TestCaseWebSocket calls the bidi RPC over a WebSocket, on a server that lists no request header
// with connecthttp.WithWebSocketAllowedHeaders: the RPC succeeds only if the client sends no trace
// headers in its first WebSocket message.
type TestCaseWebSocket struct {
	server
	client *echoServiceClient
	// served is done once the server's HTTP handlers, and their spans, have finished: the server
	// doesn't wait for a hijacked connection when it closes.
	served sync.WaitGroup
}

func (tc *TestCaseWebSocket) Setup(_ context.Context, t *testing.T) {
	srv := connect.NewServer()
	registerEchoServiceHandler(srv, echoService{})
	mounted := http.NewServeMux()
	connecthttp.Mount(mounted, srv, connecthttp.WithWebSocket())
	// The server's ServeMux routes the procedure, with the pattern that connecthttp.Mount registers,
	// as in the other test cases: the HTTP server span gets it as its route.
	mux := http.NewServeMux()
	mux.HandleFunc(bidiStreamRPC.procedure(), func(w http.ResponseWriter, r *http.Request) {
		// net/http cancels the request's context once the server's handler, which finishes the
		// HTTP server span, has returned.
		tc.served.Add(1)
		context.AfterFunc(r.Context(), tc.served.Done)
		mounted.ServeHTTP(w, r)
	})
	// The WebSocket handshake uses HTTP/1.1.
	tc.srv = httptest.NewServer(mux)
	t.Cleanup(tc.srv.Close)
	tc.client = newEchoServiceClient(connect.NewClient(tc.transport(connecthttp.WithWebSocket())))
}

func (tc *TestCaseWebSocket) Run(ctx context.Context, t *testing.T) {
	callChat(ctx, t, tc.client)
	tc.served.Wait()
	tc.stop()
}

func (*TestCaseWebSocket) ExpectedSpanCount() int { return 14 }

// ExpectedTraces is the trace of an RPC over HTTP, except that the HTTP spans are the WebSocket
// handshake's: the server span joins the trace through the trace headers that the woven HTTP client
// injects into the handshake, which the server accepts.
func (tc *TestCaseWebSocket) ExpectedTraces() trace.Traces {
	r := bidiStreamRPC
	return trace.Traces{
		tc.clientCallSpan(r, 5,
			asHandshake(tc.httpClientSpan(r,
				asHandshake(tc.httpServerSpan(r,
					serverCallSpan(r, 5),
				)),
			)),
		),
	}
}

// asHandshake retags span, an HTTP span of an RPC, as the WebSocket handshake's: a GET request,
// answered with 101 Switching Protocols. Its URL isn't checked: its query holds the time left
// before the deadline of the RPC's context.
func asHandshake(span *trace.Trace) *trace.Trace {
	span.Tags["resource"] = strings.Replace(span.Tags["resource"].(string), "POST ", "GET ", 1)
	span.Meta["http.method"] = "GET"
	span.Meta["http.status_code"] = "101"
	delete(span.Meta, "http.url")
	return span
}
