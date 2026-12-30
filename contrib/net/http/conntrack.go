// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package http

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"sync"
	"time"

	internal "github.com/DataDog/dd-trace-go/contrib/net/http/v2/internal/config"

	"github.com/DataDog/dd-trace-go/v2/instrumentation"
)

// Replaced in tests.
var (
	semconvRecorder            = internal.Instrumentation.HTTPSemconvRecorder
	semconvExperimentalEnabled = internal.Instrumentation.HTTPSemconvExperimentalEnabled
)

// connTrackingRoundTripper is a traced roundTripper that sends requests over a
// clone of the transport of the user, in order to observe its connections.
type connTrackingRoundTripper struct {
	*roundTripper
	user      *http.Transport
	transport *http.Transport
}

// Unwrap returns the original http.RoundTripper.
func (rt *connTrackingRoundTripper) Unwrap() http.RoundTripper {
	return rt.user
}

// CloseIdleConnections closes the idle connections of the clone.
func (rt *connTrackingRoundTripper) CloseIdleConnections() {
	rt.transport.CloseIdleConnections()
}

// defaultTransportClone is shared so that wrapping http.DefaultTransport more
// than once does not give every wrapper its own connection pool.
var defaultTransportClone struct {
	sync.Mutex
	original *http.Transport // +checklocks:Mutex
	clone    *http.Transport // +checklocks:Mutex
}

// trackedTransport returns a clone of t whose connections are tracked, or nil
// when cloning t would change how it behaves.
func trackedTransport(t *http.Transport) *http.Transport {
	if http.RoundTripper(t) != http.DefaultTransport {
		return cloneTrackingConns(t)
	}
	defaultTransportClone.Lock()
	defer defaultTransportClone.Unlock()
	if defaultTransportClone.original != t {
		defaultTransportClone.original, defaultTransportClone.clone = t, cloneTrackingConns(t)
	}
	return defaultTransportClone.clone
}

func cloneTrackingConns(t *http.Transport) *http.Transport {
	clone := t.Clone()
	// Clone keeps TLSNextProto only when the user set it. Its upgrade functions
	// may be bound to t, so such a transport cannot be cloned safely.
	if len(clone.TLSNextProto) > 0 {
		return nil
	}
	// Setting a dialer disables the HTTP/2 support that net/http enables by
	// default, so ask for it again when t has it.
	if clone.TLSNextProto == nil && t.TLSNextProto["h2"] != nil && clone.Protocols == nil {
		clone.ForceAttemptHTTP2 = true
	}
	clone.DialContext = trackDials(dialer(clone))
	return clone
}

type dialFunc = func(ctx context.Context, network, addr string) (net.Conn, error)

// dialer returns the function that t uses to open connections. DialTLSContext
// is left alone: net/http requires the *tls.Conn it returns to be unwrapped.
func dialer(t *http.Transport) dialFunc {
	if t.DialContext != nil {
		return t.DialContext
	}
	if dial := t.Dial; dial != nil { //nolint:staticcheck // deprecated but honored by net/http
		return func(_ context.Context, network, addr string) (net.Conn, error) { return dial(network, addr) }
	}
	return new(net.Dialer).DialContext
}

func trackDials(dial dialFunc) dialFunc {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		recorder := semconvRecorder()
		if err != nil || recorder == nil {
			return conn, err
		}
		host, port, splitErr := net.SplitHostPort(addr)
		if splitErr != nil {
			host = addr
		}
		n, _ := strconv.Atoi(port)
		c := &trackedConn{
			Conn:     conn,
			recorder: recorder,
			attrs:    instrumentation.HTTPClientAttrs{Address: host, Port: n},
			opened:   time.Now(),
		}
		recorder.AddOpenConnections(c.attrs, instrumentation.HTTPConnIdle, 1)
		return c, nil
	}
}

// trackedConn is idle until a request uses it. An HTTP/2 connection may be used
// by many requests at once.
type trackedConn struct {
	net.Conn
	recorder instrumentation.HTTPSemconvRecorder
	attrs    instrumentation.HTTPClientAttrs
	opened   time.Time

	mu       sync.Mutex
	inFlight int  // +checklocks:mu
	closed   bool // +checklocks:mu
}

// +checklocks:c.mu
func (c *trackedConn) state() instrumentation.HTTPConnState {
	if c.inFlight > 0 {
		return instrumentation.HTTPConnActive
	}
	return instrumentation.HTTPConnIdle
}

func (c *trackedConn) addInFlight(delta int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	before := c.state()
	c.inFlight += delta
	if after := c.state(); after != before {
		c.recorder.AddOpenConnections(c.attrs, before, -1)
		c.recorder.AddOpenConnections(c.attrs, after, 1)
	}
}

func (c *trackedConn) Close() error {
	err := c.Conn.Close()
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.closed = true
		c.recorder.AddOpenConnections(c.attrs, c.state(), -1)
		c.recorder.RecordConnectionDuration(c.attrs, time.Since(c.opened))
	}
	return err
}

// trackedConnOf returns the tracked connection below conn, which may be wrapped
// in TLS once or, behind an HTTPS proxy, twice.
func trackedConnOf(conn net.Conn) *trackedConn {
	for {
		switch c := conn.(type) {
		case *trackedConn:
			return c
		case interface{ NetConn() net.Conn }:
			conn = c.NetConn()
		default:
			return nil
		}
	}
}

// connUse is the use of a connection by one request.
type connUse struct {
	mu   sync.Mutex
	conn *trackedConn // +checklocks:mu
	done bool         // +checklocks:mu
}

// got is called again when the transport retries on another connection.
func (u *connUse) got(info httptrace.GotConnInfo) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.done {
		return
	}
	if u.conn != nil {
		u.conn.addInFlight(-1)
	}
	if u.conn = trackedConnOf(info.Conn); u.conn != nil {
		u.conn.addInFlight(1)
	}
}

func (u *connUse) end() {
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.done && u.conn != nil {
		u.conn.addInFlight(-1)
	}
	u.done = true
}

// connTracker marks the connection of a request active until its response body
// is consumed.
type connTracker struct {
	transport *http.Transport
}

func (t connTracker) RoundTrip(req *http.Request) (*http.Response, error) {
	use := &connUse{}
	ctx := httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{GotConn: use.got})
	resp, err := t.transport.RoundTrip(req.WithContext(ctx))
	if err != nil {
		use.end()
		return resp, err
	}
	// A writable body is an upgraded connection, active until it is closed.
	if _, upgraded := resp.Body.(io.Writer); upgraded {
		return resp, nil
	}
	if resp.Body == http.NoBody {
		use.end()
		return resp, nil
	}
	resp.Body = &connUseBody{ReadCloser: resp.Body, use: use}
	return resp, nil
}

type connUseBody struct {
	io.ReadCloser
	use *connUse
}

func (b *connUseBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.use.end()
	}
	return n, err
}

func (b *connUseBody) Close() error {
	err := b.ReadCloser.Close()
	b.use.end()
	return err
}
