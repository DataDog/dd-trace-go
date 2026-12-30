// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

// Package fasthttp provides functions to trace the valyala/fasthttp package (https://github.com/valyala/fasthttp)
package fasthttp // import "github.com/DataDog/dd-trace-go/contrib/valyala/fasthttp/v2"

import (
	"net/textproto"
	"strings"

	"github.com/valyala/fasthttp"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"
	appsechttpsec "github.com/DataDog/dd-trace-go/v2/instrumentation/appsec/httpsec"
	instrhttptrace "github.com/DataDog/dd-trace-go/v2/instrumentation/httptrace"
)

var instr *instrumentation.Instrumentation

func init() {
	instr = instrumentation.Load(instrumentation.PackageValyalaFastHTTP)
}

// WrapHandler wraps a fasthttp.RequestHandler with tracing and AppSec middleware.
// For timeouts, use this package's TimeoutHandler or TimeoutWithCodeHandler.
// They support both wrapper orders and coordinate cleanup with the worker.
//
// When AppSec blocks a hijacked request, it sends the block through
// RequestCtx.TimeoutErrorWithResponse so fasthttp does not reuse the context
// while the hijacked handler may still read it. Later WrapHandler,
// TimeoutHandler, and TimeoutWithCodeHandler calls on the same request return
// without calling their handler. Do not enable [tracer.WithSpanPool] with
// hijacked requests, because the hijacked handler may still read the finished
// span from the context.
func WrapHandler(h fasthttp.RequestHandler, opts ...Option) fasthttp.RequestHandler {
	return wrapHandler(h, opts...)
}

// wrapHandlerWithDefaults is used by go:linkname in orchestrion aspects
// to avoid circular dependencies. It has a simple signature without variadic
// arguments so it can be safely referenced via linkname.
func wrapHandlerWithDefaults(h fasthttp.RequestHandler) fasthttp.RequestHandler {
	return wrapHandler(h)
}

func wrapHandler(h fasthttp.RequestHandler, opts ...Option) fasthttp.RequestHandler {
	cfg := newConfig()
	for _, fn := range opts {
		fn.apply(cfg)
	}
	instr.Logger().Debug("contrib/valyala/fasthttp.v1: Configuring Middleware: cfg: %#v", cfg)
	return func(fctx *fasthttp.RequestCtx) {
		if requestDetached(fctx) {
			// AppSec already blocked this request. fasthttp drops what h writes.
			return
		}
		if cfg.ignoreRequest(fctx) {
			h(fctx)
			return
		}
		if layer := activeTimeoutLayer(fctx); layer != nil {
			layer.wrapHandler(fctx, h, cfg)
			return
		}
		scope := startHandlerScope(fctx, cfg)
		// Do not recover the panic: the caller must get it without change.
		returned := false
		defer func() {
			scope.panicked = !returned
			scope.finish()
		}()
		if !scope.handled {
			h(fctx)
		}
		returned = true
	}
}

func defaultSpanOptions(fctx *fasthttp.RequestCtx) []tracer.StartSpanOption {
	opts := []tracer.StartSpanOption{
		tracer.Tag(ext.Component, instrumentation.PackageValyalaFastHTTP),
		tracer.Tag(ext.SpanKind, ext.SpanKindServer),
		tracer.SpanType(ext.SpanTypeWeb),
		tracer.Tag(ext.HTTPMethod, string(fctx.Method())),
		tracer.Tag(ext.HTTPURL, httpURLTag(fctx)),
		tracer.Tag(ext.HTTPUserAgent, string(fctx.UserAgent())),
		tracer.Measured(),
	}
	if host := string(fctx.Host()); len(host) > 0 {
		opts = append(opts, tracer.Tag("http.host", host))
	}
	opts = appsechttpsec.AppendSecurityTestingHeaderTagsFromBytes(opts, fctx.Request.Header.VisitAll)
	return opts
}

// headerTagOptions returns the span tags for the request headers selected by
// headerTags. Header names are matched in their canonical form, so the match
// does not depend on the server's header name normalization.
func headerTagOptions(fctx *fasthttp.RequestCtx, headerTags instrumentation.HeaderTags) []tracer.StartSpanOption {
	if headerTags == nil {
		return nil
	}
	tagFor := make(map[string]string)
	headerTags.Iter(func(header, tag string) {
		tagFor[textproto.CanonicalMIMEHeaderKey(header)] = tag
	})
	if len(tagFor) == 0 {
		return nil
	}
	// Group the values by canonical header name, so that headers whose tag
	// names collide are never merged into one value.
	values := make(map[string][]string)
	// The key is normalized into a stack buffer, so that a header that matches
	// no tag does not allocate.
	var buf [64]byte
	for key, value := range fctx.Request.Header.All() {
		norm := fasthttp.AppendNormalizedHeaderKeyBytes(buf[:0], key)
		if _, ok := tagFor[string(norm)]; ok {
			name := string(norm)
			values[name] = append(values[name], string(value))
		}
	}
	if len(values) == 0 {
		return nil
	}
	tags := make(map[string]any, len(values))
	for name, vs := range values {
		tags[tagFor[name]] = strings.TrimSpace(strings.Join(vs, ","))
	}
	return []tracer.StartSpanOption{tracer.WithTags(tags)}
}

// httpURLTag builds the http.url span tag. It obfuscates the query string because
// fctx.URI().FullURI() returns it verbatim.
func httpURLTag(fctx *fasthttp.RequestCtx) string {
	uri := fctx.URI()
	url := string(uri.Scheme()) + "://" + string(uri.Host()) + string(uri.PathOriginal())
	if query := instrhttptrace.ObfuscateQueryString(string(uri.QueryString())); query != "" {
		url += "?" + query
	}
	return url
}
