// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

// Package vault contains functions to construct or augment an [*http.Client] that
// will integrate with the [github.com/hashicorp/vault/api] and collect traces to
// send to Datadog.
//
// The easiest way to use this package is to create an [*http.Client] with
// [NewHTTPClient], and put it in the Vault [api.Config] that is passed to
// [api.NewClient].
//
// If you are already using your own [*http.Client] with the Vault API, you can
// use the [WrapHTTPClient] function to wrap the client with the tracer code.
// Your [*http.Client] will continue to work as before, but will also capture
// traces.
package vault

import (
	"fmt"
	"net"
	"net/http"
	"sync"

	httptrace "github.com/DataDog/dd-trace-go/contrib/net/http/v2"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"

	"github.com/hashicorp/vault/api"
	"github.com/hashicorp/vault/sdk/helper/consts"
)

var instr *instrumentation.Instrumentation

func init() {
	instr = instrumentation.Load(instrumentation.PackageHashicorpVaultAPI)
}

// NewHTTPClient returns an [*http.Client] for use in the Vault API config
// [*api.Client]. A set of options can be passed in for further configuration.
func NewHTTPClient(opts ...Option) *http.Client {
	dc := api.DefaultConfig()
	c := dc.HttpClient
	WrapHTTPClient(c, opts...)
	return c
}

// NewClient calls [api.NewClient] with c, then traces the [*http.Client] in c
// unless [NewHTTPClient] or [WrapHTTPClient] already traced it, in which case
// opts are ignored. A nil c is replaced by [api.DefaultConfig]. Tracing starts
// after [api.NewClient] returns, so Vault sets its default client and transport
// and parses the address with its own transport first.
func NewClient(c *api.Config, opts ...Option) (*api.Client, error) {
	if c == nil {
		c = api.DefaultConfig()
	}
	client, err := api.NewClient(c)
	if err != nil {
		return nil, err
	}
	if _, ok := c.HttpClient.Transport.(*transport); !ok {
		WrapHTTPClient(c.HttpClient, opts...)
	}
	return client, nil
}

// transport marks a round tripper traced by this package. base is the round
// tripper it traces. mu guards the settings that the helpers below read and
// write on base, since they cannot take the lock of the Vault config.
type transport struct {
	http.RoundTripper
	base http.RoundTripper
	mu   sync.Mutex
}

// Unwrap returns the traced round tripper.
func (t *transport) Unwrap() http.RoundTripper {
	return t.RoundTripper
}

// WrapHTTPClient takes an existing [*http.Client] and wraps the underlying
// transport with tracing.
func WrapHTTPClient(c *http.Client, opts ...Option) *http.Client {
	if t, ok := c.Transport.(*transport); ok {
		c.Transport = t.base
	}
	if c.Transport == nil {
		c.Transport = http.DefaultTransport
	}
	var conf config
	defaults(&conf)
	for _, o := range opts {
		o.apply(&conf)
	}
	base := c.Transport
	c.Transport = &transport{base: base, RoundTripper: httptrace.WrapRoundTripper(base,
		httptrace.WithSpanOptions(instrumentation.ServiceNameWithSource(conf.serviceName, conf.serviceSource)),
		httptrace.WithAnalyticsRate(conf.analyticsRate),
		httptrace.WithSpanNamer(func(_ *http.Request) string {
			return conf.spanName
		}),
		httptrace.WithBefore(func(r *http.Request, s *tracer.Span) {
			s.SetTag(ext.KeyServiceSource, instrumentation.ServiceOverride{Name: conf.serviceName, Source: conf.serviceSource})
			s.SetTag(ext.HTTPURL, r.URL.Path)
			s.SetTag(ext.HTTPMethod, r.Method)
			s.SetTag(ext.ResourceName, r.Method+" "+r.URL.Path)
			s.SetTag(ext.SpanType, ext.SpanTypeHTTP)
			s.SetTag(ext.Component, "hashicorp/vault")
			s.SetTag(ext.SpanKind, ext.SpanKindClient)
			if host, _, err := net.SplitHostPort(r.Host); err == nil {
				s.SetTag(ext.NetworkDestinationName, host)
			}

			if ns := r.Header.Get(consts.NamespaceHeaderName); ns != "" {
				s.SetTag("vault.namespace", ns)
			}
		}),
		httptrace.WithAfter(func(res *http.Response, s *tracer.Span) {
			if res == nil {
				// An error occurred during the request.
				return
			}
			s.SetTag(ext.HTTPCode, res.StatusCode)
			if res.StatusCode >= 400 {
				s.SetTag(ext.Error, true)
				s.SetTag(ext.ErrorMsg, fmt.Sprintf("%d: %s", res.StatusCode, http.StatusText(res.StatusCode)))
			}
		}),
	)}
	return c
}

// nativeTransport returns the round tripper that this package put in the
// client of c and the *http.Transport under it, if any.
func nativeTransport(c *api.Client) (*transport, *http.Transport, bool) {
	t, ok := c.CloneConfig().HttpClient.Transport.(*transport)
	if !ok {
		return nil, nil, false
	}
	ht, ok := t.base.(*http.Transport)
	return t, ht, ok
}

// SetMaxIdleConnections works like [api.Client.SetMaxIdleConnections],
// and also on a client traced by this package, where the Vault method panics.
// Orchestrion and otelc rewrite direct calls of the Vault method to this
// helper. Calls through a method value, a method expression or an interface
// are not rewritten and still panic on a traced client.
func SetMaxIdleConnections(c *api.Client, idle int) {
	if t, ht, ok := nativeTransport(c); ok {
		t.mu.Lock()
		defer t.mu.Unlock()
		ht.MaxIdleConns = idle
		return
	}
	c.SetMaxIdleConnections(idle)
}

// MaxIdleConnections works like [api.Client.MaxIdleConnections],
// and also on a client traced by this package, where the Vault method panics.
// Orchestrion and otelc rewrite direct calls of the Vault method to this
// helper. Calls through a method value, a method expression or an interface
// are not rewritten and still panic on a traced client.
func MaxIdleConnections(c *api.Client) int {
	if t, ht, ok := nativeTransport(c); ok {
		t.mu.Lock()
		defer t.mu.Unlock()
		return ht.MaxIdleConns
	}
	return c.MaxIdleConnections()
}

// SetDisableKeepAlives works like [api.Client.SetDisableKeepAlives],
// and also on a client traced by this package, where the Vault method panics.
// Orchestrion and otelc rewrite direct calls of the Vault method to this
// helper. Calls through a method value, a method expression or an interface
// are not rewritten and still panic on a traced client.
func SetDisableKeepAlives(c *api.Client, disable bool) {
	if t, ht, ok := nativeTransport(c); ok {
		t.mu.Lock()
		defer t.mu.Unlock()
		ht.DisableKeepAlives = disable
		return
	}
	c.SetDisableKeepAlives(disable)
}

// DisableKeepAlives works like [api.Client.DisableKeepAlives],
// and also on a client traced by this package, where the Vault method panics.
// Orchestrion and otelc rewrite direct calls of the Vault method to this
// helper. Calls through a method value, a method expression or an interface
// are not rewritten and still panic on a traced client.
func DisableKeepAlives(c *api.Client) bool {
	if t, ht, ok := nativeTransport(c); ok {
		t.mu.Lock()
		defer t.mu.Unlock()
		return ht.DisableKeepAlives
	}
	return c.DisableKeepAlives()
}
