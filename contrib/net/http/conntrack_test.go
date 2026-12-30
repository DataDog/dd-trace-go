// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package http

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/instrumentation"
)

type connRecorder struct {
	instrumentation.HTTPSemconvRecorder
	mu        sync.Mutex
	open      map[instrumentation.HTTPConnState]int64
	attrs     []instrumentation.HTTPClientAttrs
	durations []time.Duration
}

func (r *connRecorder) AddClientActiveRequests(instrumentation.HTTPClientAttrs, int64) {}

func (r *connRecorder) RecordClientResponseBodySize(instrumentation.HTTPClientRequestAttrs, int64) {
}

func (r *connRecorder) AddOpenConnections(attrs instrumentation.HTTPClientAttrs, state instrumentation.HTTPConnState, delta int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.attrs = append(r.attrs, attrs)
	r.open[state] += delta
}

func (r *connRecorder) RecordConnectionDuration(_ instrumentation.HTTPClientAttrs, d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.durations = append(r.durations, d)
}

// counts returns the idle and active connections and the closed ones.
func (r *connRecorder) counts() [3]int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return [3]int64{
		r.open[instrumentation.HTTPConnIdle],
		r.open[instrumentation.HTTPConnActive],
		int64(len(r.durations)),
	}
}

func useConnTracking(t *testing.T, enabled bool) *connRecorder {
	t.Helper()
	rec := &connRecorder{open: map[instrumentation.HTTPConnState]int64{}}
	previousRecorder, previousEnabled := semconvRecorder, semconvExperimentalEnabled
	semconvRecorder = func() instrumentation.HTTPSemconvRecorder { return rec }
	semconvExperimentalEnabled = func() bool { return enabled }
	t.Cleanup(func() { semconvRecorder, semconvExperimentalEnabled = previousRecorder, previousEnabled })
	return rec
}

func TestConnectionTracking(t *testing.T) {
	newServer := func(t *testing.T, protocol string) (*httptest.Server, chan struct{}) {
		release := make(chan struct{})
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, r.Proto)
			w.(http.Flusher).Flush()
			if r.URL.Path == "/hold" {
				<-release
			}
		}))
		switch protocol {
		case "HTTP/2.0":
			srv.EnableHTTP2 = true
			srv.StartTLS()
		default:
			srv.Start()
		}
		t.Cleanup(srv.Close)
		return srv, release
	}
	get := func(t *testing.T, client *http.Client, url string) *http.Response {
		t.Helper()
		resp, err := client.Get(url)
		require.NoError(t, err)
		return resp
	}
	read := func(t *testing.T, resp *http.Response) string {
		t.Helper()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		return string(body)
	}
	assertCounts := func(t *testing.T, rec *connRecorder, idle, active, closed int64) {
		t.Helper()
		assert.EventuallyWithT(t, func(c *assert.CollectT) {
			assert.Equal(c, [3]int64{idle, active, closed}, rec.counts())
		}, 2*time.Second, time.Millisecond)
	}

	for _, protocol := range []string{"HTTP/1.1", "HTTP/2.0"} {
		t.Run(protocol, func(t *testing.T) {
			rec := useConnTracking(t, true)
			srv, release := newServer(t, protocol)
			client := WrapClient(&http.Client{Transport: srv.Client().Transport})

			assert.Equal(t, protocol, read(t, get(t, client, srv.URL))) //nolint:bodyclose // closed by read, or no response
			assertCounts(t, rec, 1, 0, 0)

			held := get(t, client, srv.URL+"/hold") //nolint:bodyclose // closed by read, or no response
			assertCounts(t, rec, 0, 1, 0)
			close(release)
			read(t, held)
			assertCounts(t, rec, 1, 0, 0)

			client.CloseIdleConnections()
			assertCounts(t, rec, 0, 0, 1)

			host, port, err := net.SplitHostPort(srv.Listener.Addr().String())
			require.NoError(t, err)
			n, err := strconv.Atoi(port)
			require.NoError(t, err)
			assert.Equal(t, instrumentation.HTTPClientAttrs{Address: host, Port: n}, rec.attrs[0])
		})
	}

	// HTTP/2 must survive a transport that enabled it only by default.
	t.Run("keeps default HTTP/2", func(t *testing.T) {
		rec := useConnTracking(t, true)
		srv, _ := newServer(t, "HTTP/2.0")
		roots := srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
		transport := &http.Transport{}
		// Using the transport once lets it configure HTTP/2 and its TLS config.
		transport.CloseIdleConnections()
		transport.TLSClientConfig.RootCAs = roots
		client := WrapClient(&http.Client{Transport: transport})

		assert.Equal(t, "HTTP/2.0", read(t, get(t, client, srv.URL))) //nolint:bodyclose // closed by read, or no response
		assertCounts(t, rec, 1, 0, 0)
	})

	t.Run("leaves the transport of the user unchanged", func(t *testing.T) {
		useConnTracking(t, true)
		var dialed int
		transport := &http.Transport{Dial: func(network, addr string) (net.Conn, error) { //nolint:staticcheck // deprecated but honored by net/http
			dialed++
			return net.Dial(network, addr)
		}}
		srv, _ := newServer(t, "HTTP/1.1")

		wrapped := WrapRoundTripper(transport)
		read(t, get(t, &http.Client{Transport: wrapped}, srv.URL)) //nolint:bodyclose // closed by read, or no response

		assert.Equal(t, 1, dialed)
		assert.Nil(t, transport.DialContext)
		assert.Same(t, transport, wrapped.(interface{ Unwrap() http.RoundTripper }).Unwrap())
		assert.Same(t, transport, WrapRoundTripper(wrapped).(interface{ Unwrap() http.RoundTripper }).Unwrap())
	})

	t.Run("shares one clone of the default transport", func(t *testing.T) {
		useConnTracking(t, true)
		first := WrapRoundTripper(nil).(*connTrackingRoundTripper)
		second := WrapRoundTripper(nil).(*connTrackingRoundTripper)
		assert.Same(t, first.transport, second.transport)
	})

	t.Run("does not track custom round trippers", func(t *testing.T) {
		useConnTracking(t, true)
		assert.IsType(t, &roundTripper{}, WrapRoundTripper(RoundTripperFunc(http.DefaultTransport.RoundTrip)))
	})

	t.Run("does not clone a transport with its own protocol upgrades", func(t *testing.T) {
		useConnTracking(t, true)
		transport := &http.Transport{TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{
			"h2": func(string, *tls.Conn) http.RoundTripper { return nil },
		}}
		assert.IsType(t, &roundTripper{}, WrapRoundTripper(transport))
	})

	t.Run("disabled", func(t *testing.T) {
		useConnTracking(t, false)
		rt := WrapRoundTripper(nil)
		require.IsType(t, &roundTripper{}, rt)
		assert.Same(t, http.DefaultTransport, rt.(*roundTripper).base)
	})

	t.Run("a failed dial opens no connection", func(t *testing.T) {
		rec := useConnTracking(t, true)
		transport := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, net.ErrClosed
		}}
		resp, err := WrapClient(&http.Client{Transport: transport}).Get("http://example.com") //nolint:bodyclose // closed by read, or no response
		require.ErrorIs(t, err, net.ErrClosed)
		require.Nil(t, resp)
		assert.Equal(t, [3]int64{}, rec.counts())
	})
}

type RoundTripperFunc func(*http.Request) (*http.Response, error)

func (f RoundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
