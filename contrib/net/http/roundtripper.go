// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package http

import (
	"net/http"

	internal "github.com/DataDog/dd-trace-go/contrib/net/http/v2/internal/config"
	"github.com/DataDog/dd-trace-go/contrib/net/http/v2/internal/wrap"
)

type roundTripper struct {
	base http.RoundTripper
	cfg  *internal.RoundTripperConfig
}

func (rt *roundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	req, after, err := wrap.ObserveRoundTrip(rt.cfg, req)
	if err != nil {
		return nil, err
	}
	resp, err := rt.base.RoundTrip(req)
	return after(resp, err)
}

// Unwrap returns the original http.RoundTripper.
func (rt *roundTripper) Unwrap() http.RoundTripper {
	return rt.base
}

// WrapRoundTripper returns a new RoundTripper which traces all requests sent
// over the transport.
//
// When the tracer records the experimental OTel HTTP metrics, requests of an
// *http.Transport are sent over a clone of it, in order to count its
// connections. The clone has its own idle connections, does not see later
// changes to the original transport, and does not inherit the protocols added
// with RegisterProtocol. Connections of other RoundTrippers, of transports with
// their own TLSNextProto entries, and those opened by DialTLSContext are not
// counted.
func WrapRoundTripper(rt http.RoundTripper, opts ...RoundTripperOption) http.RoundTripper {
	if rt == nil {
		rt = http.DefaultTransport
	}
	cfg := newRoundTripperConfig()
	cfg.ApplyOpts(opts...)
	switch wrapped := rt.(type) {
	case *roundTripper:
		rt = wrapped.base
	case *connTrackingRoundTripper:
		rt = wrapped.user
	}
	if t, ok := rt.(*http.Transport); ok && semconvExperimentalEnabled() {
		if clone := trackedTransport(t); clone != nil {
			return &connTrackingRoundTripper{
				roundTripper: &roundTripper{base: connTracker{transport: clone}, cfg: cfg},
				user:         t,
				transport:    clone,
			}
		}
	}
	return &roundTripper{
		base: rt,
		cfg:  cfg,
	}
}

// WrapClient modifies the given client's transport to augment it with tracing and returns it.
// See [WrapRoundTripper] for the connection metrics.
func WrapClient(c *http.Client, opts ...RoundTripperOption) *http.Client {
	if c.Transport == nil {
		c.Transport = http.DefaultTransport
	}
	c.Transport = WrapRoundTripper(c.Transport, opts...)
	return c
}
