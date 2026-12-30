// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package http

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/appsec/events"
	"github.com/DataDog/dd-trace-go/v2/datastreams"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils/dsmtest"
)

type upstream struct {
	*httptest.Server
	mu   sync.Mutex
	seen []http.Header
}

func newUpstream(t *testing.T) *upstream {
	t.Helper()
	u := &upstream{}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		u.mu.Lock()
		u.seen = append(u.seen, r.Header.Clone())
		first := len(u.seen) == 1
		u.mu.Unlock()
		switch {
		case r.URL.Path == "/redirect":
			http.Redirect(w, r, "/landed", http.StatusFound)
		case r.URL.Path == "/flaky" && first:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(u.Close)
	return u
}

func (u *upstream) headers() [][]string {
	u.mu.Lock()
	defer u.mu.Unlock()
	values := make([][]string, 0, len(u.seen))
	for _, h := range u.seen {
		values = append(values, h[dsmtest.Header])
	}
	return values
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func layers(outer []RoundTripperOption, inner http.RoundTripper) http.RoundTripper {
	return WrapRoundTripper(roundTripperFunc(inner.RoundTrip), outer...)
}

func tracedClient(opts ...RoundTripperOption) *http.Client {
	return WrapClient(&http.Client{}, opts...)
}

func get(ctx context.Context, t *testing.T, c *http.Client, url string) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	require.NoError(t, err)
	do(t, c, req)
}

func do(t *testing.T, c *http.Client, req *http.Request) {
	t.Helper()
	resp, err := c.Do(req)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	require.NoError(t, resp.Body.Close())
}

func pathwayHeader(t *testing.T, topic string) (header string, hash uint64) {
	t.Helper()
	ctx, ok := tracer.SetDataStreamsCheckpoint(context.Background(), "direction:out", "type:kafka", "topic:"+topic)
	require.True(t, ok)
	carrier := http.Header{}
	datastreams.InjectToBase64Carrier(ctx, tracer.HTTPHeadersCarrier(carrier))
	return carrier.Get(dsmtest.Header), dsmtest.HeaderHash(t, carrier[dsmtest.Header])
}

func TestDataStreamsServerAndClient(t *testing.T) {
	mt := dsmtest.Start(t)
	target := newUpstream(t)
	client := tracedClient()
	srv := httptest.NewServer(WrapHandler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		get(r.Context(), t, client, target.URL)
		get(r.Context(), t, client, target.URL)
		var wg sync.WaitGroup
		for range 3 {
			wg.Go(func() { get(r.Context(), t, client, target.URL) })
		}
		wg.Wait()
	}), "service", "resource"))
	defer srv.Close()

	header, hash := pathwayHeader(t, "upstream")
	req, err := http.NewRequest(http.MethodGet, srv.URL, nil)
	require.NoError(t, err)
	req.Header["dD-pathway-CTX-base64"] = []string{header}
	do(t, http.DefaultClient, req)

	in, out := mt.Only(dsmtest.HTTPIn), mt.Only(dsmtest.HTTPOut)
	assert.Equal(t, 1, in.Count)
	assert.Equal(t, hash, in.Parent)
	assert.Equal(t, 5, out.Count)
	assert.Equal(t, in.Hash, out.Parent)
	for _, sent := range target.headers() {
		assert.Equal(t, out.Hash, dsmtest.HeaderHash(t, sent))
	}
	assert.Equal(t, []string{in.SpanTag()}, mt.SpanHashes("server"))
	assert.Equal(t, []string{out.SpanTag(), out.SpanTag(), out.SpanTag(), out.SpanTag(), out.SpanTag()}, mt.SpanHashes("client"))
}

func TestDataStreamsRequestsStayApart(t *testing.T) {
	const requests, calls = 40, 3
	mt := dsmtest.Start(t)
	var sent sync.Map
	target := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		sent.Store(r.URL.Path+"/"+r.URL.RawQuery, r.Header[dsmtest.Header])
	}))
	defer target.Close()
	client := tracedClient()
	handler := WrapHandler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var wg sync.WaitGroup
		for i := range calls {
			wg.Go(func() { get(r.Context(), t, client, target.URL+r.URL.Path+"?"+strconv.Itoa(i)) })
		}
		wg.Wait()
	}), "service", "resource")
	for _, http2 := range []bool{false, true} {
		srv := httptest.NewUnstartedServer(handler)
		srv.EnableHTTP2 = http2
		srv.StartTLS()
		defer srv.Close()
		parents := make([]uint64, requests)
		var wg sync.WaitGroup
		for i := range requests {
			req, err := http.NewRequest(http.MethodGet, srv.URL+"/"+strconv.FormatBool(http2)+strconv.Itoa(i), nil)
			require.NoError(t, err)
			if i%4 != 0 {
				var header string
				header, parents[i] = pathwayHeader(t, strconv.FormatBool(http2)+strconv.Itoa(i))
				req.Header.Set(dsmtest.Header, header)
			}
			wg.Go(func() { do(t, srv.Client(), req) })
		}
		wg.Wait()

		byHash := map[uint64]dsmtest.Checkpoint{}
		for _, c := range mt.Checkpoints() {
			byHash[c.Hash] = c
		}
		for i, parent := range parents {
			for call := range calls {
				header, ok := sent.Load("/" + strconv.FormatBool(http2) + strconv.Itoa(i) + "/" + strconv.Itoa(call))
				require.True(t, ok)
				out := byHash[dsmtest.HeaderHash(t, header.([]string))]
				assert.Equal(t, dsmtest.HTTPOut, out.Tags)
				assert.Equal(t, dsmtest.HTTPIn, byHash[out.Parent].Tags)
				assert.Equal(t, parent, byHash[out.Parent].Parent)
			}
		}
	}
	assert.Equal(t, 2*requests, mt.Counts()[dsmtest.HTTPIn])
	assert.Equal(t, 2*requests*calls, mt.Counts()[dsmtest.HTTPOut])
}

func TestDataStreamsKeepAlive(t *testing.T) {
	mt := dsmtest.Start(t)
	client, target := tracedClient(), newUpstream(t)
	srv := httptest.NewServer(WrapHandler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		get(r.Context(), t, client, target.URL)
	}), "service", "resource"))
	defer srv.Close()

	header, hash := pathwayHeader(t, "upstream")
	for i := range 6 {
		req, err := http.NewRequest(http.MethodGet, srv.URL, nil)
		require.NoError(t, err)
		if i%2 == 0 {
			req.Header.Set(dsmtest.Header, header)
		}
		do(t, srv.Client(), req)
	}
	get(context.Background(), t, client, target.URL)

	parents, outs := map[uint64]int{}, map[uint64]int{}
	for _, c := range mt.Checkpoints() {
		switch c.Tags {
		case dsmtest.HTTPIn:
			parents[c.Parent] += c.Count
		case dsmtest.HTTPOut:
			outs[c.Parent] += c.Count
		}
	}
	assert.Equal(t, map[uint64]int{0: 3, hash: 3}, parents)
	assert.Len(t, outs, 3)
	assert.Equal(t, 1, outs[0])
}

func TestDataStreamsEveryOutcomeCounts(t *testing.T) {
	mt := dsmtest.Start(t)
	mux := NewServeMux()
	mux.HandleFunc("/ok", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("/error", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) })
	mux.HandleFunc("/panic", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	for _, path := range []string{"/ok", "/error", "/not-found", "/panic"} {
		resp, err := http.Post(srv.URL+path, "text/plain", strings.NewReader("body"))
		if path == "/panic" {
			require.Error(t, err)
			continue
		}
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
	}
	assert.Equal(t, map[string]int{dsmtest.HTTPIn: 4}, mt.Counts())
	hash := mt.Only(dsmtest.HTTPIn).SpanTag()
	assert.Equal(t, []string{hash, hash, hash, hash}, mt.SpanHashes("server"))
}

func TestDataStreamsNestedHandlers(t *testing.T) {
	inner := NewServeMux()
	inner.HandleFunc("/", func(http.ResponseWriter, *http.Request) {})
	forward := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next, err := http.NewRequestWithContext(r.Context(), http.MethodGet, "http://internal/next", nil)
		if !assert.NoError(t, err) {
			return
		}
		inner.ServeHTTP(w, next)
	})
	for name, handler := range map[string]http.Handler{
		"handler around mux":     WrapHandler(inner, "service", "resource"),
		"three handlers":         WrapHandler(WrapHandler(inner, "service", "resource"), "service", "resource"),
		"forward in the process": WrapHandler(forward, "service", "resource"),
	} {
		for _, http2 := range []bool{false, true} {
			t.Run(name+" http2="+strconv.FormatBool(http2), func(t *testing.T) {
				mt := dsmtest.Start(t)
				srv := httptest.NewUnstartedServer(handler)
				srv.EnableHTTP2 = http2
				srv.StartTLS()
				defer srv.Close()
				do(t, srv.Client(), httptestRequest(t, srv.URL))
				assert.Equal(t, map[string]int{dsmtest.HTTPIn: 1}, mt.Counts())
				hashes := mt.SpanHashes("server")
				require.Greater(t, len(hashes), 1)
				for _, hash := range hashes {
					assert.Equal(t, mt.Only(dsmtest.HTTPIn).SpanTag(), hash)
				}
			})
		}
	}
}

func httptestRequest(t *testing.T, url string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	require.NoError(t, err)
	return req
}

func TestDataStreamsH2C(t *testing.T) {
	mt := dsmtest.Start(t)
	srv := httptest.NewUnstartedServer(WrapHandler(http.NotFoundHandler(), "service", "resource"))
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	defer srv.Close()
	transport := &http.Transport{Protocols: srv.Config.Protocols}
	defer transport.CloseIdleConnections()
	for range 3 {
		do(t, &http.Client{Transport: transport}, httptestRequest(t, srv.URL))
	}
	assert.Equal(t, map[string]int{dsmtest.HTTPIn: 3}, mt.Counts())
}

func TestDataStreamsH2CBelowATracedHandler(t *testing.T) {
	mt := dsmtest.Start(t)
	inner := WrapHandler(http.NotFoundHandler(), "service", "resource")
	outer := WrapHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for range 3 {
			r := r.Clone(r.Context())
			r.Proto, r.ProtoMajor, r.ProtoMinor = "HTTP/2.0", 2, 0
			inner.ServeHTTP(w, r)
		}
		inner.ServeHTTP(w, r)
	}), "service", "resource")
	outer.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	assert.Equal(t, map[string]int{dsmtest.HTTPIn: 4}, mt.Counts())
}

func TestDataStreamsClientCalls(t *testing.T) {
	for _, tc := range []struct {
		name string
		path string
		wrap func(base http.RoundTripper) http.RoundTripper
		want int
	}{
		{name: "one layer", want: 1, wrap: func(base http.RoundTripper) http.RoundTripper {
			return WrapRoundTripper(base)
		}},
		{name: "two layers", want: 1, wrap: func(base http.RoundTripper) http.RoundTripper {
			return layers(nil, WrapRoundTripper(base))
		}},
		{name: "redirect", path: "/redirect", want: 2, wrap: func(base http.RoundTripper) http.RoundTripper {
			return WrapRoundTripper(base)
		}},
		{name: "redirect with two layers", path: "/redirect", want: 2, wrap: func(base http.RoundTripper) http.RoundTripper {
			return layers(nil, WrapRoundTripper(base))
		}},
		{name: "retry above the client", path: "/flaky", want: 2, wrap: func(base http.RoundTripper) http.RoundTripper {
			return retry(WrapRoundTripper(base))
		}},
		{name: "retry between two layers", path: "/flaky", want: 2, wrap: func(base http.RoundTripper) http.RoundTripper {
			return WrapRoundTripper(retry(WrapRoundTripper(base)))
		}},
		{name: "retry below the client", path: "/flaky", want: 1, wrap: func(base http.RoundTripper) http.RoundTripper {
			return WrapRoundTripper(retry(base))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mt := dsmtest.Start(t)
			target := newUpstream(t)
			get(context.Background(), t, &http.Client{Transport: tc.wrap(http.DefaultTransport)}, target.URL+tc.path)
			out := mt.Only(dsmtest.HTTPOut)
			assert.Equal(t, tc.want, out.Count)
			assert.Zero(t, out.Parent)
			for _, sent := range target.headers() {
				assert.Equal(t, out.Hash, dsmtest.HeaderHash(t, sent))
			}
		})
	}
}

func retry(next http.RoundTripper) http.RoundTripper {
	return roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		resp, err := next.RoundTrip(r)
		if err != nil || resp.StatusCode != http.StatusServiceUnavailable {
			return resp, err
		}
		resp.Body.Close()
		return next.RoundTrip(r)
	})
}

func TestDataStreamsRequestSentAgain(t *testing.T) {
	mt := dsmtest.Start(t)
	target := newUpstream(t)
	client := &http.Client{Transport: layers(nil, WrapRoundTripper(http.DefaultTransport))}
	resp, err := client.Get(target.URL)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	do(t, client, resp.Request)
	do(t, client, resp.Request.Clone(context.Background()))
	assert.Equal(t, 3, mt.Only(dsmtest.HTTPOut).Count)
}

func TestDataStreamsCallsThatFail(t *testing.T) {
	mt := dsmtest.Start(t)
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	resp, err := tracedClient().Get(closed.URL)
	if !assert.Error(t, err) {
		resp.Body.Close()
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, closed.URL, nil)
	require.NoError(t, err)
	resp, err = tracedClient().Do(req)
	if !assert.ErrorIs(t, err, context.Canceled) && resp != nil {
		resp.Body.Close()
	}
	assert.Equal(t, 2, mt.Only(dsmtest.HTTPOut).Count)
}

func TestDataStreamsHeadersOfTheApp(t *testing.T) {
	mt := dsmtest.Start(t)
	target := newUpstream(t)
	client := tracedClient()
	shared := http.Header{
		"X-Many":                {"a", "b"},
		"dd-pathway-ctx-base64": {"copied"},
		dsmtest.Header:          {"copied", "twice"},
	}
	before := shared.Clone()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			req := httptestRequest(t, target.URL)
			req.Header = shared
			do(t, client, req)
		})
	}
	wg.Wait()
	assert.Equal(t, before, shared)

	out := mt.Only(dsmtest.HTTPOut)
	assert.Equal(t, 8, out.Count)
	for _, seen := range target.seen {
		assert.Equal(t, []string{"a", "b"}, seen["X-Many"])
		assert.Equal(t, out.Hash, dsmtest.HeaderHash(t, seen[dsmtest.Header]))
	}
}

func TestDataStreamsHeaderAddedBetweenLayers(t *testing.T) {
	inner := WrapRoundTripper(http.DefaultTransport)
	for name, add := range map[string]func(h http.Header){
		"same spelling":  func(h http.Header) { h.Add(dsmtest.Header, "copied") },
		"other spelling": func(h http.Header) { h["dd-pathway-ctx-base64"] = []string{"copied"} },
	} {
		t.Run(name, func(t *testing.T) {
			mt := dsmtest.Start(t)
			target := newUpstream(t)
			client := &http.Client{Transport: WrapRoundTripper(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				r = r.Clone(r.Context())
				add(r.Header)
				return inner.RoundTrip(r)
			}))}
			get(context.Background(), t, client, target.URL)
			out := mt.Only(dsmtest.HTTPOut)
			assert.Equal(t, 1, out.Count)
			require.Len(t, target.headers(), 1)
			assert.Equal(t, out.Hash, dsmtest.HeaderHash(t, target.headers()[0]))
		})
	}
}

func TestDataStreamsIgnoredRequests(t *testing.T) {
	ignore := WithIgnoreRequest(func(*http.Request) bool { return true })
	mt := dsmtest.Start(t)
	target := newUpstream(t)
	client := tracedClient(ignore)
	mux := NewServeMux(ignore)
	mux.HandleFunc("/", func(_ http.ResponseWriter, r *http.Request) { get(r.Context(), t, client, target.URL) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	get(context.Background(), t, http.DefaultClient, srv.URL)
	assert.Empty(t, mt.Checkpoints())
	assert.Equal(t, [][]string{nil}, target.headers())
}

func TestDataStreamsWithoutPropagation(t *testing.T) {
	off := WithPropagation(false)
	for name, transport := range map[string]http.RoundTripper{
		"one layer":            WrapRoundTripper(http.DefaultTransport, off),
		"above a second layer": layers([]RoundTripperOption{off}, WrapRoundTripper(http.DefaultTransport)),
		"above two layers":     layers([]RoundTripperOption{off}, layers(nil, WrapRoundTripper(http.DefaultTransport))),
		"above a retry":        WrapRoundTripper(retry(WrapRoundTripper(http.DefaultTransport)), off),
	} {
		t.Run(name, func(t *testing.T) {
			mt := dsmtest.Start(t)
			target := newUpstream(t)
			req := httptestRequest(t, target.URL+"/flaky")
			req.Header.Set(dsmtest.Header, "copied by a proxy")
			do(t, &http.Client{Transport: transport}, req)
			require.NotEmpty(t, target.seen)
			for _, sent := range target.headers() {
				assert.Empty(t, sent)
			}
			assert.Empty(t, mt.Checkpoints())
			for _, hash := range mt.SpanHashes("client") {
				assert.Empty(t, hash)
			}
			assert.Equal(t, "copied by a proxy", req.Header.Get(dsmtest.Header))
		})
	}

	t.Run("request in the background", func(t *testing.T) {
		mt := dsmtest.Start(t)
		target := newUpstream(t)
		below := WrapRoundTripper(http.DefaultTransport)
		returned, refreshed := make(chan struct{}), make(chan struct{})
		cache := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			go func() {
				defer close(refreshed)
				<-returned
				resp, err := below.RoundTrip(r)
				if assert.NoError(t, err) {
					resp.Body.Close()
				}
			}()
			return below.RoundTrip(r)
		})
		get(context.Background(), t, &http.Client{Transport: WrapRoundTripper(cache, off)}, target.URL)
		close(returned)
		<-refreshed
		assert.Equal(t, [][]string{nil, nil}, target.headers())
		assert.Empty(t, mt.Checkpoints())
	})

	t.Run("server in the same process", func(t *testing.T) {
		mt := dsmtest.Start(t)
		target := newUpstream(t)
		client := tracedClient()
		handler := WrapHandler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			get(r.Context(), t, client, target.URL)
		}), "service", "resource")
		direct := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			return w.Result(), nil
		})
		get(context.Background(), t, &http.Client{Transport: WrapRoundTripper(direct, off)}, "http://internal")
		assert.Equal(t, map[string]int{dsmtest.HTTPIn: 1, dsmtest.HTTPOut: 1}, mt.Counts())
		assert.Equal(t, mt.Only(dsmtest.HTTPIn).Hash, mt.Only(dsmtest.HTTPOut).Parent)
	})
}

func TestDataStreamsServerBehindATransport(t *testing.T) {
	for name, tc := range map[string]struct {
		opts []RoundTripperOption
		out  int
	}{
		"client that sends the header": {nil, 2},
		"client without propagation":   {[]RoundTripperOption{WithPropagation(false)}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			mt := dsmtest.Start(t)
			target := newUpstream(t)
			inner := WrapHandler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				get(r.Context(), t, tracedClient(), target.URL)
			}), "service", "resource")
			direct := &http.Client{Transport: WrapRoundTripper(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				inner.ServeHTTP(w, r)
				return w.Result(), nil
			}), tc.opts...)}
			outer := WrapHandler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				get(r.Context(), t, direct, "http://internal")
			}), "service", "resource")
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			header, hash := pathwayHeader(t, "upstream")
			r.Header.Set(dsmtest.Header, header)
			outer.ServeHTTP(httptest.NewRecorder(), r)

			assert.Equal(t, 2, mt.Counts()[dsmtest.HTTPIn])
			assert.Equal(t, tc.out, mt.Counts()[dsmtest.HTTPOut])
			parents := map[uint64]uint64{}
			for _, c := range mt.Checkpoints() {
				parents[c.Hash] = c.Parent
			}
			require.Len(t, target.headers(), 1)
			steps := 0
			for at := dsmtest.HeaderHash(t, target.headers()[0]); at != 0 && at != hash && steps < 5; steps++ {
				at = parents[at]
			}
			assert.Equal(t, 2*tc.out, steps)
		})
	}
}

func TestDataStreamsPropagationStyleNone(t *testing.T) {
	for _, setting := range []string{"DD_TRACE_PROPAGATION_STYLE_INJECT", "DD_TRACE_PROPAGATION_STYLE"} {
		t.Run(setting, func(t *testing.T) {
			t.Setenv(setting, "none")
			mt := dsmtest.Start(t)
			target := newUpstream(t)
			client := &http.Client{Transport: layers([]RoundTripperOption{WithPropagation(true)}, WrapRoundTripper(http.DefaultTransport))}
			outer := WrapHandler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, target.URL+"/redirect", nil)
				if !assert.NoError(t, err) {
					return
				}
				req.Header = r.Header.Clone()
				do(t, client, req)
			}), "service", "resource")
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			header, hash := pathwayHeader(t, "upstream")
			r.Header.Set(dsmtest.Header, header)
			outer.ServeHTTP(httptest.NewRecorder(), r)

			assert.Equal(t, [][]string{nil, nil}, target.headers())
			assert.Zero(t, mt.Counts()[dsmtest.HTTPOut])
			assert.Equal(t, 1, mt.Only(dsmtest.HTTPIn).Count)
			assert.Equal(t, hash, mt.Only(dsmtest.HTTPIn).Parent)
			for _, hash := range mt.SpanHashes("client") {
				assert.Empty(t, hash)
			}
		})
	}
}

func TestDataStreamsAWSRequest(t *testing.T) {
	mt := dsmtest.Start(t)
	target := newUpstream(t)
	req := httptestRequest(t, target.URL)
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=x")
	do(t, &http.Client{Transport: layers(nil, WrapRoundTripper(http.DefaultTransport))}, req)
	assert.Len(t, mt.SpanHashes("client"), 2)
	assert.Empty(t, mt.Checkpoints())
	assert.Equal(t, [][]string{nil}, target.headers())
}

func TestDataStreamsTurnedOff(t *testing.T) {
	for _, tc := range []struct{ name, dsm, http string }{
		{"default", "", ""},
		{"dsm off", "false", ""},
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
			target := newUpstream(t)
			client := tracedClient()
			srv := httptest.NewServer(WrapHandler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				get(r.Context(), t, client, target.URL)
			}), "service", "resource"))
			defer srv.Close()
			req := httptestRequest(t, srv.URL)
			req.Header.Set(dsmtest.Header, "H4OEGOxLc6SA5MeIumj058eIumg=")
			do(t, http.DefaultClient, req)
			assert.Equal(t, [][]string{nil}, target.headers())
			assert.Empty(t, mt.Checkpoints())
			assert.Equal(t, []string{""}, mt.SpanHashes("server"))
			assert.Equal(t, []string{""}, mt.SpanHashes("client"))
		})
	}
}

func TestDataStreamsCallBlockedByAppSec(t *testing.T) {
	t.Setenv("DD_APPSEC_RULES", "../../../internal/appsec/testdata/rasp.json")
	t.Setenv("DD_APPSEC_RASP_ENABLED", "true")
	mt := dsmtest.Start(t)
	testutils.StartAppSec(t)

	client := WrapRoundTripper(&emptyRoundTripper{})
	r := httptest.NewRequest(http.MethodGet, "/?value=169.254.169.254", nil)
	TraceAndServe(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, "http://169.254.169.254", nil)
		if !assert.NoError(t, err) {
			return
		}
		resp, err := client.RoundTrip(req)
		if !assert.True(t, events.IsSecurityError(err)) && resp != nil {
			resp.Body.Close()
		}
	}), httptest.NewRecorder(), r, &ServeConfig{Service: "service", Resource: "resource"})
	assert.Equal(t, map[string]int{dsmtest.HTTPIn: 1}, mt.Counts())
}
