// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

// Package fiber provides tracing functions for tracing the fiber package (https://github.com/gofiber/fiber).
//
// With Fiber's default config (Immutable: false), request values are zero-copy
// views of buffers that fasthttp reuses after the handler returns, so this
// package copies them before storing them on spans.
package fiber // import "github.com/DataDog/dd-trace-go/contrib/gofiber/fiber.v2/v2"

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"
	appsechttpsec "github.com/DataDog/dd-trace-go/v2/instrumentation/appsec/httpsec"

	"github.com/gofiber/fiber/v2"
)

const componentName = "gofiber/fiber.v2"

var instr *instrumentation.Instrumentation

func init() {
	instr = instrumentation.Load(instrumentation.PackageGoFiberV2)
}

// Middleware returns middleware that will trace incoming requests.
// With AppSec enabled, pending blocks take priority over the error handler.
// Other returned errors are rendered through the application's error handler
// before the WAF inspects the response. Handled errors are not returned to
// earlier middleware. The original error is recorded on the span unless the
// response is blocked; then the block is reported instead.
//
// Register panic-recovery middleware immediately after this middleware, before
// other middleware and routes, so it runs inside the monitored handler chain.
// Recovery outside it happens too late for
// AppSec to inspect the rendered error response or preserve a pending block.
// This middleware does not recover panics itself.
//
// Use [Wrap] for whole-app instrumentation. A global Middleware runs before
// Fiber matches the endpoint and can only check its path parameters afterward;
// it cannot prevent handler side effects from a path-parameter attack.
//
// When AppSec blocks a hijacked request, it sends the block through
// fasthttp's RequestCtx.TimeoutErrorWithResponse so fasthttp does not reuse
// the context while the hijacked handler may still read it. Response changes
// made by middleware registered before this middleware do not apply to that
// detached block response. Register this middleware first or use [Wrap]. Do
// not enable [tracer.WithSpanPool] with hijacked requests, because the hijacked
// handler may still read the finished span from the context.
func Middleware(opts ...Option) func(c *fiber.Ctx) error {
	cfg := new(config)
	defaults(cfg)
	for _, fn := range opts {
		fn.apply(cfg)
	}
	return middleware(cfg)
}

func middleware(cfg *config) fiber.Handler {
	run := middlewareWithDetach(cfg)
	return func(c *fiber.Ctx) error {
		return run(c, nil)
	}
}

func middlewareWithDetach(cfg *config) func(c *fiber.Ctx, detached *bool) error {
	instr.Logger().Debug(
		"gofiber/fiber.v2: Middleware configured (span_opts=%d, has_resource_namer=%t, has_ignore_request=%t, analytics_enabled=%t)",
		len(cfg.spanOpts),
		cfg.resourceNamer != nil,
		cfg.ignoreRequest != nil,
		!math.IsNaN(cfg.analyticsRate),
	)
	return func(c *fiber.Ctx, detached *bool) error {
		if cfg.ignoreRequest(c) {
			return c.Next()
		}

		opts := []tracer.StartSpanOption{
			tracer.SpanType(ext.SpanTypeWeb),
			instrumentation.ServiceNameWithSource(cfg.serviceName, cfg.serviceSource),
			// c.Method() aliases fasthttp's connection buffer (zero-copy); clone it so the
			// tag remains valid after fasthttp reuses the buffer for a later request.
			tracer.Tag(ext.HTTPMethod, strings.Clone(c.Method())),
			tracer.Tag(ext.HTTPURL, string(c.Request().URI().PathOriginal())),
			tracer.Measured(),
		}
		if !math.IsNaN(cfg.analyticsRate) {
			opts = append(opts, tracer.Tag(ext.EventSampleRate, cfg.analyticsRate))
		}
		// Create a http.Header object so that a parent trace can be extracted. Fiber uses a non-standard header carrier
		h := http.Header{}
		for k, headers := range c.GetReqHeaders() {
			// GetReqHeaders returns keys and values that alias fasthttp's connection buffer
			// (zero-copy); clone them since h may be used to populate span tags, and the
			// buffer can be reused by fasthttp for a later request before spans are flushed.
			k = strings.Clone(k)
			for _, v := range headers {
				// GetReqHeaders returns a list of headers associated with the given key.
				// http.Header.Add supports appending multiple values, so the previous
				// value will not be overwritten.
				h.Add(k, strings.Clone(v))
			}
		}
		if spanctx, err := tracer.Extract(tracer.HTTPHeadersCarrier(h)); err == nil {
			// If there are span links as a result of context extraction, add them as a StartSpanOption
			if spanctx != nil && spanctx.SpanLinks() != nil {
				opts = append(opts, tracer.WithSpanLinks(spanctx.SpanLinks()))
			}
			opts = append(opts, tracer.ChildOf(spanctx))
		}
		opts = appsechttpsec.AppendSecurityTestingHeaderTags(opts, h)
		opts = append(opts, cfg.spanOpts...)
		opts = append(opts,
			tracer.Tag(ext.Component, componentName),
			tracer.Tag(ext.SpanKind, ext.SpanKindServer),
		)
		span, ctx := tracer.StartSpanFromContext(c.UserContext(), cfg.spanName, opts...)

		defer span.Finish()

		// pass the span through the request UserContext
		c.SetUserContext(ctx)

		// pass the execution down the line
		var err error
		var handledResponse bool
		if instr.AppSecEnabled() {
			err, handledResponse = useAppSec(c, span, c.Next, detached)
		} else {
			err = c.Next()
		}

		span.SetTag(ext.ResourceName, cfg.resourceNamer(c))
		span.SetTag(ext.HTTPRoute, c.Route().Path)

		status := c.Response().StatusCode()
		// on the off chance we don't yet have a status after the rest of the things have run
		if status == 0 {
			// 0 - means we do not have a status code at this point
			// in case the response was returned by a middleware without one
			status = http.StatusOK
		}
		if err != nil && !handledResponse && status < http.StatusBadRequest {
			// Fiber renders a returned error only after the middleware chain
			// unwinds, so the response still has its default status here.
			// Report the status Fiber's default error handler will send.
			status = http.StatusInternalServerError
			if fe, ok := errors.AsType[*fiber.Error](err); ok && fe != nil {
				status = fe.Code
			}
		}
		span.SetTag(ext.HTTPCode, strconv.Itoa(status))

		if err != nil {
			span.SetTag(ext.Error, err)
		} else if cfg.isStatusError(status) {
			// mark 5xx server error
			span.SetTag(ext.ErrorNoStackTrace, fmt.Errorf("%d: %s", status, http.StatusText(status)))
		}
		if handledResponse {
			return nil
		}
		return err
	}
}
