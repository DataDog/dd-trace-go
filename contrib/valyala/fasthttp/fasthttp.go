// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

// Package fasthttp provides functions to trace the valyala/fasthttp package (https://github.com/valyala/fasthttp)
package fasthttp // import "github.com/DataDog/dd-trace-go/contrib/valyala/fasthttp/v2"

import (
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
// If AppSec blocks a request after the application hijacked the connection,
// the block response goes out through RequestCtx.TimeoutErrorWithResponse.
// Then fasthttp does not reuse the RequestCtx, and the instrumentation is done
// with the request:
//   - WrapHandler, TimeoutHandler, and TimeoutWithCodeHandler calls that start
//     later on the same request call their handler directly. They start no
//     span, run no AppSec checks, and enforce no deadline.
//   - The context user values keep the span and AppSec operation of the
//     blocking handler, because the hijacked handler can still read them. So
//     tracer.SpanFromContext returns the span of the blocking handler. That
//     span is finished. Do not enable span pooling with [tracer.WithSpanPool]:
//     the tracer can recycle the span while the hijacked handler still uses it.
//   - If application code calls ctx.TimeoutError* after the block, fasthttp
//     sends that response instead of the block. Spans and AppSec still report
//     the block.
//
// Enclosing spans report the status of the block response that fasthttp sends,
// also if enclosing code changes ctx.Response later.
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
		if cfg.ignoreRequest(fctx) || requestDetached(fctx) {
			h(fctx)
			return
		}
		if layer, ok := fctx.UserValue(timeoutContextKey{}).(*timeoutLayer); ok {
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
