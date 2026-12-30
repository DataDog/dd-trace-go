// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package dsm

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils/dsmtest"
	"github.com/DataDog/dd-trace-go/v2/internal/datastreams"
	"github.com/DataDog/dd-trace-go/v2/internal/dsmhttp"
)

const (
	upstreamHeader = "H4OEGOxLc6SA5MeIumj058eIumg="
	upstreamHash   = uint64(11849898521937609503)
)

func serverSpan(ctx context.Context) (*tracer.Span, context.Context) {
	return tracer.StartSpanFromContext(ctx, "request", tracer.Tag("span.kind", "server"))
}

func clientSpan(ctx context.Context) (*tracer.Span, context.Context) {
	return tracer.StartSpanFromContext(ctx, "call", tracer.Tag("span.kind", "client"))
}

func serveHTTP(ctx context.Context, protoMajor int, h http.Header) context.Context {
	span, ctx := serverSpan(ctx)
	defer span.Finish()
	return ServerHTTP(ctx, span, http.MethodGet, protoMajor, h)
}

func serveGRPC(ctx context.Context, method, header string) context.Context {
	span, ctx := serverSpan(ctx)
	defer span.Finish()
	return ServerGRPC(ctx, span, method, header)
}

func newRequest(tb testing.TB, ctx context.Context, h http.Header) *http.Request {
	tb.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost", nil)
	require.NoError(tb, err)
	req.Header = h
	return req
}

func callHTTP(req *http.Request, propagate bool) (*http.Request, func()) {
	span, ctx := clientSpan(req.Context())
	defer span.Finish()
	return ClientHTTP(span, req.Clone(ctx), propagate)
}

func callGRPC(ctx context.Context, method, current string) (context.Context, string, func()) {
	span, ctx := clientSpan(ctx)
	defer span.Finish()
	return ClientGRPC(ctx, span, nil, method, current)
}

func TestServerHTTP(t *testing.T) {
	for _, tc := range []struct {
		name   string
		method string
		header http.Header
		none   bool
		parent uint64
	}{
		{name: "no header"},
		{name: "no headers at all", header: http.Header{}},
		{name: "header", header: http.Header{dsmtest.Header: {upstreamHeader}}, parent: upstreamHash},
		{name: "repeated header", header: http.Header{dsmtest.Header: {upstreamHeader, "nope"}}, parent: upstreamHash},
		{name: "bad header", header: http.Header{dsmtest.Header: {"nope"}}},
		{name: "http2 preface", method: "PRI", none: true},
		{name: "grpc", header: http.Header{"Content-Type": {"application/grpc"}}, none: true},
		{name: "grpc with a codec", header: http.Header{"Content-Type": {"application/grpc+proto"}}, none: true},
		{name: "grpc with a parameter", header: http.Header{"Content-Type": {"application/grpc; charset=utf-8"}}, none: true},
		{name: "grpc-web", header: http.Header{"Content-Type": {"application/grpc-web+proto"}, dsmtest.Header: {upstreamHeader}}, parent: upstreamHash},
		{name: "websocket", header: http.Header{"Upgrade": {"WebSocket"}}, none: true},
		{name: "h2c upgrade", header: http.Header{"Upgrade": {"h2c"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mt := dsmtest.Start(t)
			span, ctx := serverSpan(context.Background())
			ctx = ServerHTTP(ctx, span, tc.method, 1, tc.header)
			span.Finish()
			if tc.none {
				assert.Empty(t, mt.Checkpoints())
				assert.Equal(t, []string{""}, mt.SpanHashes("server"))
				return
			}
			assert.Equal(t, map[string]int{dsmtest.HTTPIn: 1}, mt.Counts())
			in := mt.Only(dsmtest.HTTPIn)
			assert.Equal(t, tc.parent, in.Parent)
			assert.Zero(t, in.PayloadSize)
			assert.Equal(t, []string{in.SpanTag()}, mt.SpanHashes("server"))
			p, ok := datastreams.PathwayFromContext(ctx)
			require.True(t, ok)
			assert.Equal(t, in.Hash, p.GetHash())
		})
	}
}

func TestServerIgnoresPathwayOfItsContext(t *testing.T) {
	mt := dsmtest.Start(t)
	ctx, ok := tracer.SetDataStreamsCheckpoint(context.Background(), "direction:in", "type:kafka", "topic:t")
	require.True(t, ok)

	serveHTTP(ctx, 1, nil)
	serveGRPC(ctx, "/s/M", "")
	assert.Zero(t, mt.Only(dsmtest.HTTPIn).Parent)
	assert.Zero(t, mt.Only(dsmtest.GRPCIn).Parent)
}

func TestNestedServers(t *testing.T) {
	for _, tc := range []struct {
		name         string
		outer, inner int
		innerHeader  http.Header
		want         int
	}{
		{"http1 in http1", 1, 1, nil, 1},
		{"http1 in http2", 2, 1, nil, 1},
		{"http2 in http2", 2, 2, nil, 1},
		{"http3 in http3", 3, 3, nil, 1},
		{"upgrade to h2c", 1, 2, http.Header{"Http2-Settings": {"AAMAAABkAAQAoAAAAAIAAAAA"}}, 1},
		{"later request on an h2c connection", 1, 2, nil, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mt := dsmtest.Start(t)
			ctx := serveHTTP(context.Background(), tc.outer, nil)
			ctx = serveHTTP(ctx, tc.inner, tc.innerHeader)
			assert.Equal(t, map[string]int{dsmtest.HTTPIn: tc.want}, mt.Counts())

			hash := mt.Only(dsmtest.HTTPIn).SpanTag()
			assert.Equal(t, []string{hash, hash}, mt.SpanHashes("server"))

			_, done := callHTTP(newRequest(t, ctx, nil), true)
			done()
			assert.Equal(t, mt.Only(dsmtest.HTTPIn).Hash, mt.Only(dsmtest.HTTPOut).Parent)
		})
	}
}

func TestNestedServerKeepsLaterPathway(t *testing.T) {
	mt := dsmtest.Start(t)
	ctx := serveHTTP(context.Background(), 1, nil)
	ctx, _ = tracer.SetDataStreamsCheckpoint(ctx, "direction:in", "type:kafka", "topic:t")
	want, _ := datastreams.PathwayFromContext(ctx)

	got, _ := datastreams.PathwayFromContext(serveHTTP(ctx, 1, nil))
	assert.Equal(t, want, got)
	assert.Equal(t, 1, mt.Counts()[dsmtest.HTTPIn])
}

func TestServerGRPC(t *testing.T) {
	mt := dsmtest.Start(t)
	ctx := serveGRPC(context.Background(), "/s/M", upstreamHeader)
	serveGRPC(ctx, "/s/M", upstreamHeader)
	assert.Equal(t, map[string]int{dsmtest.GRPCIn: 1}, mt.Counts())

	in := mt.Only(dsmtest.GRPCIn)
	assert.Equal(t, upstreamHash, in.Parent)
	assert.Equal(t, []string{in.SpanTag(), in.SpanTag()}, mt.SpanHashes("server"))
}

func TestGRPCInsideHTTP(t *testing.T) {
	mt := dsmtest.Start(t)
	ctx := serveHTTP(context.Background(), 2, nil)
	serveGRPC(ctx, "/s/M", upstreamHeader)
	assert.Equal(t, map[string]int{dsmtest.HTTPIn: 1, dsmtest.GRPCIn: 1}, mt.Counts())
	assert.Equal(t, upstreamHash, mt.Only(dsmtest.GRPCIn).Parent)
}

func TestGRPCWebInFrontOfAGRPCServer(t *testing.T) {
	mt := dsmtest.Start(t)
	h := http.Header{"Content-Type": {"application/grpc-web+proto"}, dsmtest.Header: {upstreamHeader}}
	serveGRPC(serveHTTP(context.Background(), 1, h), "/s/M", upstreamHeader)
	assert.Equal(t, map[string]int{dsmtest.HTTPIn: 1}, mt.Counts())
	assert.Equal(t, upstreamHash, mt.Only(dsmtest.HTTPIn).Parent)
}

func TestPubSubMethods(t *testing.T) {
	for method, counts := range map[string]bool{
		"/google.pubsub.v1.Publisher/Publish":            false,
		"/google.pubsub.v1.Subscriber/Pull":              false,
		"/google.pubsub.v1.Subscriber/StreamingPull":     false,
		"/google.pubsub.v1.Subscriber/Acknowledge":       false,
		"/google.pubsub.v1.Subscriber/ModifyAckDeadline": false,
		"/google.pubsub.v1.Publisher/CreateTopic":        true,
		"/other.Publisher/Publish":                       true,
	} {
		t.Run(method, func(t *testing.T) {
			mt := dsmtest.Start(t)
			serveGRPC(context.Background(), method, "")
			_, header, done := callGRPC(context.Background(), method, "")
			done()
			assert.Equal(t, counts, header != "")
			if counts {
				assert.Equal(t, map[string]int{dsmtest.GRPCIn: 1, dsmtest.GRPCOut: 1}, mt.Counts())
				return
			}
			assert.Empty(t, mt.Checkpoints())
			assert.Equal(t, []string{""}, mt.SpanHashes("client"))
		})
	}
}

func TestClientHTTP(t *testing.T) {
	mt := dsmtest.Start(t)
	ctx := serveHTTP(context.Background(), 1, nil)
	in := mt.Only(dsmtest.HTTPIn)

	sent := make([]uint64, 0, 3)
	for range 3 {
		req, done := callHTTP(newRequest(t, ctx, http.Header{"X-Many": {"a", "b"}}), true)
		done()
		assert.Equal(t, []string{"a", "b"}, req.Header["X-Many"])
		sent = append(sent, dsmtest.HeaderHash(t, req.Header[dsmtest.Header]))
	}
	out := mt.Only(dsmtest.HTTPOut)
	assert.Equal(t, 3, out.Count)
	assert.Equal(t, in.Hash, out.Parent)
	assert.Zero(t, out.PayloadSize)
	assert.Equal(t, []uint64{out.Hash, out.Hash, out.Hash}, sent)
	assert.Equal(t, []string{out.SpanTag(), out.SpanTag(), out.SpanTag()}, mt.SpanHashes("client"))
}

func TestClientWithoutRequest(t *testing.T) {
	mt := dsmtest.Start(t)
	req, done := callHTTP(newRequest(t, context.Background(), nil), true)
	done()
	_, header, done := callGRPC(context.Background(), "/s/M", "")
	done()
	assert.Zero(t, mt.Only(dsmtest.HTTPOut).Parent)
	assert.Zero(t, mt.Only(dsmtest.GRPCOut).Parent)
	assert.Equal(t, mt.Only(dsmtest.HTTPOut).Hash, dsmtest.HeaderHash(t, req.Header[dsmtest.Header]))
	assert.Equal(t, mt.Only(dsmtest.GRPCOut).Hash, dsmtest.HeaderHash(t, []string{header}))
}

func TestClientReplacesCopiedHeader(t *testing.T) {
	for _, h := range []http.Header{
		{dsmtest.Header: {upstreamHeader}},
		{dsmtest.Header: {upstreamHeader, upstreamHeader}},
		{PathwayKey: {upstreamHeader}},
		{PathwayKey: {upstreamHeader}, "DD-PATHWAY-CTX-BASE64": {"x"}, dsmtest.Header: {upstreamHeader}},
	} {
		mt := dsmtest.Start(t)
		req, done := callHTTP(newRequest(t, context.Background(), h), true)
		done()
		require.Len(t, req.Header, 1)
		assert.Equal(t, mt.Only(dsmtest.HTTPOut).Hash, dsmtest.HeaderHash(t, req.Header[dsmtest.Header]))
	}
}

func TestClientSkips(t *testing.T) {
	for name, h := range map[string]http.Header{
		"aws sdk v2":           {"Amz-Sdk-Invocation-Id": {"id"}},
		"aws sdk v1":           {"User-Agent": {"aws-sdk-go/1.44.327 (go1.26; linux; arm64)"}},
		"aws sdk v2 anonymous": {"User-Agent": {"aws-sdk-go-v2/1.41 os/linux"}},
		"aws signature v4":     {"Authorization": {"AWS4-HMAC-SHA256 Credential=x"}},
		"aws signature v4a":    {"Authorization": {"AWS4-ECDSA-P256-SHA256 Credential=x"}},
		"grpc":                 {"Content-Type": {"application/grpc"}},
		"websocket":            {"Upgrade": {"websocket"}},
	} {
		t.Run(name, func(t *testing.T) {
			mt := dsmtest.Start(t)
			req, done := callHTTP(newRequest(t, context.Background(), h), true)
			done()
			assert.Equal(t, h, req.Header)
			assert.Empty(t, mt.Checkpoints())
			assert.Equal(t, []string{""}, mt.SpanHashes("client"))
		})
	}
}

func TestStackedClients(t *testing.T) {
	mt := dsmtest.Start(t)
	outer, outerDone := callHTTP(newRequest(t, context.Background(), nil), true)
	inner, innerDone := callHTTP(outer, true)
	third, thirdDone := callHTTP(inner, true)
	thirdDone()
	innerDone()
	outerDone()

	out := mt.Only(dsmtest.HTTPOut)
	assert.Equal(t, 1, out.Count)
	assert.Equal(t, out.Hash, dsmtest.HeaderHash(t, third.Header[dsmtest.Header]))
	assert.Equal(t, []string{out.SpanTag(), out.SpanTag(), out.SpanTag()}, mt.SpanHashes("client"))
}

func TestRequestsBelowAnotherClient(t *testing.T) {
	for _, tc := range []struct {
		name  string
		below func(outer *http.Request, outerDone func())
		want  int
	}{
		{"nothing sent", func(*http.Request, func()) {}, 1},
		{"one attempt", func(outer *http.Request, _ func()) { callHTTP(outer, true) }, 1},
		{"retry", func(outer *http.Request, _ func()) {
			_, done := callHTTP(outer, true)
			done()
			callHTTP(outer, true)
		}, 2},
		{"two attempts at once", func(outer *http.Request, _ func()) {
			finished := make(chan struct{})
			go func() { defer close(finished); callHTTP(outer, true) }()
			callHTTP(outer, true)
			<-finished
		}, 2},
		{"another request first", func(outer *http.Request, _ func()) {
			other, _ := callHTTP(newRequest(t, outer.Context(), nil), true)
			assert.Equal(t, dsmtest.HeaderHash(t, outer.Header[dsmtest.Header]), dsmtest.HeaderHash(t, other.Header[dsmtest.Header]))
			callHTTP(outer, true)
		}, 2},
		{"only another request", func(outer *http.Request, _ func()) {
			callHTTP(newRequest(t, outer.Context(), nil), true)
		}, 2},
		{"sent again after the call", func(outer *http.Request, outerDone func()) {
			outerDone()
			callHTTP(outer, true)
		}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mt := dsmtest.Start(t)
			outer, outerDone := callHTTP(newRequest(t, serveHTTP(context.Background(), 1, nil), nil), true)
			tc.below(outer, outerDone)
			outerDone()
			out := mt.Only(dsmtest.HTTPOut)
			assert.Equal(t, tc.want, out.Count)
			assert.Equal(t, mt.Only(dsmtest.HTTPIn).Hash, out.Parent)
		})
	}
}

func TestPropagationOff(t *testing.T) {
	noHeader := func(t *testing.T, req *http.Request) {
		t.Helper()
		for k := range req.Header {
			assert.False(t, strings.EqualFold(k, dsmtest.Header), k)
		}
	}

	t.Run("one client", func(t *testing.T) {
		mt := dsmtest.Start(t)
		req, done := callHTTP(newRequest(t, context.Background(), http.Header{"X": {"1"}}), false)
		done()
		noHeader(t, req)
		assert.Equal(t, "1", req.Header.Get("X"))
		assert.Empty(t, mt.Checkpoints())
		assert.Equal(t, []string{""}, mt.SpanHashes("client"))
	})

	t.Run("clients below", func(t *testing.T) {
		mt := dsmtest.Start(t)
		outer, outerDone := callHTTP(newRequest(t, context.Background(), nil), false)
		inner, innerDone := callHTTP(outer, true)
		innerDone()
		noHeader(t, inner)
		outerDone()
		later, laterDone := callHTTP(outer, true)
		laterDone()
		noHeader(t, later)
		assert.Empty(t, mt.Checkpoints())
	})

	t.Run("rpc below", func(t *testing.T) {
		mt := dsmtest.Start(t)
		outer, _ := callHTTP(newRequest(t, context.Background(), nil), false)
		_, header, rpcDone := callGRPC(outer.Context(), "/s/M", "")
		rpcDone()
		inner, _ := callHTTP(outer, true)
		noHeader(t, inner)
		assert.Equal(t, map[string]int{dsmtest.GRPCOut: 1}, mt.Counts())
		assert.Equal(t, mt.Only(dsmtest.GRPCOut).Hash, dsmtest.HeaderHash(t, []string{header}))
		assert.Contains(t, mt.SpanHashes("client"), mt.Only(dsmtest.GRPCOut).SpanTag())
	})

	t.Run("header copied by the app", func(t *testing.T) {
		mt := dsmtest.Start(t)
		req, _ := callHTTP(newRequest(t, context.Background(), http.Header{PathwayKey: {upstreamHeader}, dsmtest.Header: {upstreamHeader}}), false)
		noHeader(t, req)
		assert.Empty(t, mt.Checkpoints())
	})

	t.Run("below a client that sends it", func(t *testing.T) {
		mt := dsmtest.Start(t)
		outer, _ := callHTTP(newRequest(t, context.Background(), nil), true)
		inner, _ := callHTTP(outer, false)
		noHeader(t, inner)
		assert.Equal(t, 1, mt.Only(dsmtest.HTTPOut).Count)
	})

	t.Run("aws request keeps its headers", func(t *testing.T) {
		dsmtest.Start(t)
		h := http.Header{"Authorization": {"AWS4-HMAC-SHA256 x"}, dsmtest.Header: {upstreamHeader}}
		req, _ := callHTTP(newRequest(t, context.Background(), h), false)
		assert.Equal(t, h, req.Header)
	})

	t.Run("server in the same process", func(t *testing.T) {
		mt := dsmtest.Start(t)
		outer, _ := callHTTP(newRequest(t, context.Background(), nil), false)
		ctx := serveHTTP(outer.Context(), 1, outer.Header)
		req, _ := callHTTP(newRequest(t, ctx, nil), true)
		assert.Equal(t, map[string]int{dsmtest.HTTPIn: 1, dsmtest.HTTPOut: 1}, mt.Counts())
		assert.Equal(t, mt.Only(dsmtest.HTTPIn).Hash, mt.Only(dsmtest.HTTPOut).Parent)
		dsmtest.HeaderHash(t, req.Header[dsmtest.Header])
	})
}

func TestServerInTheSameProcess(t *testing.T) {
	for name, tc := range map[string]struct {
		serve func(ctx context.Context, header string) context.Context
		call  func(ctx context.Context) (context.Context, string)
		in    string
		out   string
	}{
		"http": {
			serve: func(ctx context.Context, header string) context.Context {
				return serveHTTP(ctx, 1, http.Header{dsmtest.Header: {header}})
			},
			call: func(ctx context.Context) (context.Context, string) {
				req, _ := callHTTP(newRequest(t, ctx, nil), true)
				return req.Context(), req.Header.Get(dsmtest.Header)
			},
			in: dsmtest.HTTPIn, out: dsmtest.HTTPOut,
		},
		"grpc": {
			serve: func(ctx context.Context, header string) context.Context { return serveGRPC(ctx, "/s/M", header) },
			call: func(ctx context.Context) (context.Context, string) {
				ctx, header, _ := callGRPC(ctx, "/s/M", "")
				return ctx, header
			},
			in: dsmtest.GRPCIn, out: dsmtest.GRPCOut,
		},
	} {
		t.Run(name, func(t *testing.T) {
			mt := dsmtest.Start(t)
			ctx, sent := tc.call(tc.serve(context.Background(), ""))
			layer := tc.serve(tc.serve(ctx, sent), sent)
			_, last := tc.call(layer)

			assert.Equal(t, map[string]int{tc.in: 2, tc.out: 2}, mt.Counts())
			points := map[uint64]dsmtest.Checkpoint{}
			for _, c := range mt.Checkpoints() {
				points[c.Hash] = c
			}
			var chain []string
			for hash := dsmtest.HeaderHash(t, []string{last}); hash != 0 && len(chain) < 5; hash = points[hash].Parent {
				chain = append(chain, points[hash].Tags)
			}
			assert.Equal(t, []string{tc.out, tc.in, tc.out, tc.in}, chain)
		})
	}

	t.Run("forward with the context of a call", func(t *testing.T) {
		mt := dsmtest.Start(t)
		h := http.Header{dsmtest.Header: {upstreamHeader}}
		req, done := callHTTP(newRequest(t, serveHTTP(context.Background(), 1, h), nil), true)
		done()
		serveHTTP(req.Context(), 1, h)
		assert.Equal(t, 1, mt.Only(dsmtest.HTTPIn).Count)
	})

	t.Run("forward with the context of a call without propagation", func(t *testing.T) {
		mt := dsmtest.Start(t)
		h := http.Header{dsmtest.Header: {upstreamHeader}}
		off, done := callHTTP(newRequest(t, serveHTTP(context.Background(), 1, h), nil), false)
		done()
		req, _ := callHTTP(newRequest(t, serveHTTP(off.Context(), 1, h), nil), true)
		assert.Equal(t, map[string]int{dsmtest.HTTPIn: 1, dsmtest.HTTPOut: 1}, mt.Counts())
		assert.Equal(t, mt.Only(dsmtest.HTTPIn).Hash, mt.Only(dsmtest.HTTPOut).Parent)
		dsmtest.HeaderHash(t, req.Header[dsmtest.Header])
	})
}

func TestClientGRPC(t *testing.T) {
	mt := dsmtest.Start(t)
	ctx := serveGRPC(context.Background(), "/s/M", "")
	outer, first, outerDone := callGRPC(ctx, "/s/M", "")
	inner, second, innerDone := callGRPC(outer, "/s/M", first)
	innerDone()
	outerDone()

	out := mt.Only(dsmtest.GRPCOut)
	assert.Equal(t, 1, out.Count)
	assert.Equal(t, mt.Only(dsmtest.GRPCIn).Hash, out.Parent)
	assert.Equal(t, out.Hash, dsmtest.HeaderHash(t, []string{first}))
	assert.Equal(t, first, second)

	callGRPC(inner, "/s/Other", second)
	callGRPC(ctx, "/s/Other", upstreamHeader)
	assert.Equal(t, 3, mt.Only(dsmtest.GRPCOut).Count)
}

func TestRPCInsideRPC(t *testing.T) {
	type conn struct{ name string }
	first, second := &conn{"first"}, &conn{"second"}
	for _, tc := range []struct {
		name          string
		outer, target any
		method        string
		same          bool
	}{
		{"same rpc", first, first, "/s/M", true},
		{"same rpc without a connection", first, nil, "/s/M", true},
		{"other connection", first, second, "/s/M", false},
		{"other method", first, first, "/s/Other", false},
		{"other method without a connection", first, nil, "/s/Other", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mt := dsmtest.Start(t)
			outerSpan, ctx := clientSpan(serveHTTP(context.Background(), 1, nil))
			defer outerSpan.Finish()
			ctx, sent, done := ClientGRPC(ctx, outerSpan, tc.outer, "/s/M", "")
			defer done()

			kept := UntracedGRPC(ctx, tc.target, tc.method, sent)
			for _, current := range []string{upstreamHeader, ""} {
				want := current
				if tc.same {
					want = sent
				}
				assert.Equal(t, want, UntracedGRPC(ctx, tc.target, tc.method, current))
			}
			span, inner := clientSpan(ctx)
			defer span.Finish()
			inner, header, innerDone := ClientGRPC(inner, span, tc.target, tc.method, sent)
			defer innerDone()
			_, third, thirdDone := ClientGRPC(inner, span, tc.target, tc.method, header)
			thirdDone()
			assert.Equal(t, header, third)

			out := mt.Only(dsmtest.GRPCOut)
			assert.Equal(t, mt.Only(dsmtest.HTTPIn).Hash, out.Parent)
			assert.Equal(t, out.Hash, dsmtest.HeaderHash(t, []string{header}))
			if tc.same {
				assert.Equal(t, 1, out.Count)
				assert.Equal(t, sent, kept)
				return
			}
			assert.Equal(t, 2, out.Count)
			assert.Empty(t, kept)

			_, last, lastDone := ClientGRPC(ctx, span, tc.outer, "/s/M", upstreamHeader)
			lastDone()
			assert.Equal(t, sent, last)
			assert.Equal(t, 2, mt.Only(dsmtest.GRPCOut).Count)

			done()
			assert.Empty(t, UntracedGRPC(ctx, tc.outer, "/s/M", sent))
			assert.Equal(t, upstreamHeader, UntracedGRPC(ctx, tc.outer, "/s/M", upstreamHeader))
		})
	}
}

func TestHTTPCallInsideRPC(t *testing.T) {
	mt := dsmtest.Start(t)
	ctx, sent, done := callGRPC(context.Background(), "/s/M", "")
	defer done()
	req, _ := callHTTP(newRequest(t, ctx, http.Header{dsmtest.Header: {sent}}), true)
	assert.Equal(t, map[string]int{dsmtest.GRPCOut: 1, dsmtest.HTTPOut: 1}, mt.Counts())
	assert.Equal(t, mt.Only(dsmtest.HTTPOut).Hash, dsmtest.HeaderHash(t, req.Header[dsmtest.Header]))
}

func TestPropagationStyleNone(t *testing.T) {
	t.Setenv("DD_TRACE_PROPAGATION_STYLE_INJECT", "none")
	mt := dsmtest.Start(t)
	const queue = "direction:out,topic:t,type:kafka"
	h := http.Header{dsmtest.Header: {upstreamHeader}}
	ctx := serveHTTP(context.Background(), 1, h)

	req, done := callHTTP(newRequest(t, ctx, h), true)
	done()
	assert.Empty(t, req.Header)
	inner, _ := callHTTP(req, true)
	assert.Empty(t, inner.Header)
	_, header, _ := callGRPC(ctx, "/s/M", upstreamHeader)
	assert.Empty(t, header)
	assert.Equal(t, map[string]int{dsmtest.HTTPIn: 1}, mt.Counts())
	assert.Equal(t, upstreamHash, mt.Only(dsmtest.HTTPIn).Parent)

	serveGRPC(context.Background(), "/s/M", upstreamHeader)
	assert.Equal(t, upstreamHash, mt.Only(dsmtest.GRPCIn).Parent)
	_, ok := tracer.SetDataStreamsCheckpoint(ctx, "direction:out", "type:kafka", "topic:t")
	require.True(t, ok)
	assert.Equal(t, mt.Only(dsmtest.HTTPIn).Hash, mt.Only(queue).Parent)
	assert.Equal(t, map[string]int{dsmtest.HTTPIn: 1, dsmtest.GRPCIn: 1, queue: 1}, mt.Counts())
}

func TestCallAfterProduce(t *testing.T) {
	mt := dsmtest.Start(t)
	ctx := serveHTTP(context.Background(), 1, nil)
	ctx, _ = tracer.SetDataStreamsCheckpoint(ctx, "direction:out", "type:kafka", "topic:t")
	callHTTP(newRequest(t, ctx, nil), true)
	callGRPC(ctx, "/s/M", "")
	in := mt.Only(dsmtest.HTTPIn).Hash
	assert.Equal(t, in, mt.Only("direction:out,topic:t,type:kafka").Parent)
	assert.Equal(t, in, mt.Only(dsmtest.HTTPOut).Parent)
	assert.Equal(t, in, mt.Only(dsmtest.GRPCOut).Parent)
}

func TestCallAfterConsume(t *testing.T) {
	mt := dsmtest.Start(t)
	ctx, _ := tracer.SetDataStreamsCheckpoint(context.Background(), "direction:in", "type:kafka", "topic:t")
	callHTTP(newRequest(t, ctx, nil), true)
	assert.Equal(t, mt.Only("direction:in,topic:t,type:kafka").Hash, mt.Only(dsmtest.HTTPOut).Parent)
}

func TestRequestContext(t *testing.T) {
	dsmtest.Start(t)
	assert.Equal(t, context.Background(), RequestContext(nil)) //nolint:staticcheck

	consumed, _ := tracer.SetDataStreamsCheckpoint(context.Background(), "direction:in", "type:kafka", "topic:t")
	assert.Equal(t, context.Background(), RequestContext(consumed))

	for _, ctx := range []context.Context{
		serveHTTP(context.Background(), 1, nil),
		serveGRPC(context.Background(), "/s/M", ""),
	} {
		assert.Equal(t, ctx, RequestContext(ctx))
	}
}

func TestServerMark(t *testing.T) {
	mt := dsmtest.Start(t)
	_, mark := ServerMark(context.Background())
	assert.Nil(t, mark)

	key, mark := ServerMark(serveHTTP(context.Background(), 1, nil))
	require.NotNil(t, mark)
	marked := context.WithValue(context.Background(), key, mark)
	p, ok := datastreams.PathwayFromContext(RequestContext(marked))
	assert.True(t, ok)
	assert.Equal(t, mt.Only(dsmtest.HTTPIn).Hash, p.GetHash())
	callHTTP(newRequest(t, marked, nil), true)
	callGRPC(marked, "/s/M", "")
	assert.Equal(t, mt.Only(dsmtest.HTTPIn).Hash, mt.Only(dsmtest.GRPCOut).Parent)
	ctx := serveHTTP(marked, 1, nil)
	assert.Equal(t, 1, mt.Counts()[dsmtest.HTTPIn])
	callHTTP(newRequest(t, ctx, nil), true)
	assert.Equal(t, mt.Only(dsmtest.HTTPIn).Hash, mt.Only(dsmtest.HTTPOut).Parent)
}

func TestSkippedContext(t *testing.T) {
	mt := dsmtest.Start(t)
	ctx := dsmhttp.Skip(context.Background())
	assert.Equal(t, []any{nil, nil}, []any{
		serveHTTP(ctx, 1, nil).Value(serverKey{}),
		serveGRPC(ctx, "/s/M", "").Value(serverKey{}),
	})
	req, _ := callHTTP(newRequest(t, ctx, http.Header{}), true)
	_, header, _ := callGRPC(ctx, "/s/M", "")
	assert.Empty(t, req.Header)
	assert.Empty(t, header)
	assert.Empty(t, mt.Checkpoints())
}

func TestTurnedOff(t *testing.T) {
	for _, tc := range []struct{ name, dsm, http string }{
		{"dsm unset", "", ""},
		{"dsm off", "false", ""},
		{"dsm off, http on", "false", "true"},
		{"http off", "true", "false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.dsm != "" {
				t.Setenv("DD_DATA_STREAMS_ENABLED", tc.dsm)
			}
			if tc.http != "" {
				t.Setenv("DD_DATA_STREAMS_HTTP_ENABLED", tc.http)
			}
			mt := dsmtest.StartWithEnv(t)
			assert.False(t, Enabled())

			in := http.Header{dsmtest.Header: {upstreamHeader}}
			ctx := serveHTTP(context.Background(), 1, in)
			ctx = serveGRPC(ctx, "/s/M", upstreamHeader)
			_, ok := datastreams.PathwayFromContext(ctx)
			assert.False(t, ok)
			req, _ := callHTTP(newRequest(t, ctx, http.Header{}), true)
			_, header, _ := callGRPC(ctx, "/s/M", "")
			assert.Empty(t, req.Header)
			assert.Empty(t, header)
			assert.Empty(t, mt.Checkpoints())
			assert.Equal(t, []string{"", ""}, mt.SpanHashes("server"))
			assert.Equal(t, []string{"", ""}, mt.SpanHashes("client"))

			span, ctx := serverSpan(context.Background())
			defer span.Finish()
			req = newRequest(t, ctx, http.Header{})
			assert.Zero(t, testing.AllocsPerRun(100, func() {
				ServerHTTP(ctx, span, http.MethodGet, 1, in)
				ServerGRPC(ctx, span, "/s/M", upstreamHeader)
				ClientHTTP(span, req, true)
				ClientHTTP(span, req, false)
				ClientGRPC(ctx, span, nil, "/s/M", "")
			}))
		})
	}
}

func TestWithoutTracer(t *testing.T) {
	dsmhttp.SetEnabled(true)
	defer dsmhttp.SetEnabled(false)
	ctx := ServerHTTP(context.Background(), nil, http.MethodGet, 1, http.Header{dsmtest.Header: {upstreamHeader}})
	ctx = ServerGRPC(ctx, nil, "/s/M", upstreamHeader)
	assert.Equal(t, context.Background(), ctx)
	req, _ := ClientHTTP(nil, newRequest(t, ctx, http.Header{}), true)
	assert.Empty(t, req.Header)
	_, header, _ := ClientGRPC(ctx, nil, nil, "/s/M", "")
	assert.Empty(t, header)
}
