// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

// Package echo provides functions to trace the labstack/echo package (https://github.com/labstack/echo).
package echo

import (
	"fmt"
	"math"
	"net/http"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/httptrace"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/options"

	"github.com/labstack/echo/v4"
)

var instr *instrumentation.Instrumentation

func init() {
	instr = instrumentation.Load(instrumentation.PackageLabstackEchoV4)
}

// Wrap configures the provided [echo.Echo] and returns it. This is a
// convenience function that calls [echo.Echo.Use] with the [Middleware] and
// overwrites [echo.Echo.OnAddRouteHandler] to [OnAddRouteHandler]. It is recommended
// to use this if you want to benefit from future tracer features that require
// additional properties to be configured without having to update your code.
func Wrap(e *echo.Echo, opts ...Option) *echo.Echo {
	e.Use(Middleware(opts...))
	e.OnAddRouteHandler = OnAddRouteHandler
	return e
}

// Middleware returns echo middleware which will trace incoming requests.
//
// Deprecated: Use of the [Wrap] function is recommended instead of directly calling
// [echo.Echo.Use] with this middleware function, as [Wrap] activates all
// available features automatically.
func Middleware(opts ...Option) echo.MiddlewareFunc {
	cfg := new(config)
	defaults(cfg)
	for _, fn := range opts {
		fn.apply(cfg)
	}
	instr.Logger().Debug("contrib/labstack/echo.v4: Configuring Middleware: %#v", cfg)
	spanOpts := make([]tracer.StartSpanOption, 0, 3+len(cfg.tags))
	spanOpts = append(spanOpts, instrumentation.ServiceNameWithSource(cfg.serviceName, cfg.serviceSource))
	for k, v := range cfg.tags {
		spanOpts = append(spanOpts, tracer.Tag(k, v))
	}
	spanOpts = append(spanOpts,
		tracer.Tag(ext.Component, instrumentation.PackageLabstackEchoV4),
		tracer.Tag(ext.SpanKind, ext.SpanKindServer),
	)

	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			// Skip tracing when an ignored route matches, or when the ignoreRequestFunc does.
			if isIgnoredRoute(cfg, c) || (cfg.ignoreRequestFunc != nil && cfg.ignoreRequestFunc(c)) {
				return next(c)
			}

			request := c.Request()
			route := c.Path()
			var resource string
			if cfg.otelEnabled {
				resource = httptrace.ServerSpanName(request.Method, route)
			} else {
				resource = request.Method + " " + route
			}
			opts := options.Copy(spanOpts) // opts must be a copy of spanOpts, locally scoped, to avoid races.
			if !math.IsNaN(cfg.analyticsRate) {
				opts = append(opts, tracer.Tag(ext.EventSampleRate, cfg.analyticsRate))
			}
			opts = append(opts, tracer.ResourceName(resource))
			if cfg.otelEnabled {
				opts = append(opts, httptrace.HTTPEndpointTag(route, request))
			} else {
				opts = append(opts, tracer.Tag(ext.HTTPRoute, route))
			}
			opts = append(opts, httptrace.HeaderTagsFromRequest(request, cfg.headerTags))

			var finishOpts []tracer.FinishOption
			if cfg.noDebugStack {
				finishOpts = []tracer.FinishOption{tracer.NoDebugStack()}
			}

			span, ctx, finishSpans := httptrace.StartRequestSpan(request, opts...)

			// pass the span through the request context
			c.SetRequest(request.WithContext(ctx))

			next := next // avoid modifying the value of next in the outer closure scope
			if instr.AppSecEnabled() {
				next = withAppSec(next, httptrace.AppSecSpanTagSetter(span, cfg.otelEnabled))
			}
			// serve the request to the next middleware
			err := serve(cfg, c, next, span, finishSpans, finishOpts)
			var echoStatus int
			// errIgnored is set when WithErrorCheck excludes err. The status is still
			// the one err produces, only the error is not reported. A response that
			// is already committed keeps its status, because echo's error handler
			// leaves it unchanged and the client sees that status.
			errIgnored := err != nil && shouldIgnoreError(cfg, err)
			if err != nil && !(errIgnored && c.Response().Committed) {
				// It is impossible to determine what the final status code of a request is in echo.
				// This is the best we can do.
				if echoErr, ok := cfg.translateError(err); ok {
					if !errIgnored && cfg.isStatusError(echoErr.Code) {
						finishOpts = append(finishOpts, tracer.WithError(err))
					}
					echoStatus = echoErr.Code

				} else {
					// Any error that is not an *echo.HTTPError will be treated as an error with 500 status code.
					if !errIgnored && cfg.isStatusError(500) {
						finishOpts = append(finishOpts, tracer.WithError(err))
					}
					echoStatus = 500
				}
			} else if status := c.Response().Status; status > 0 {
				if !errIgnored && cfg.isStatusError(status) {
					if statusErr := errorFromStatusCode(status); !shouldIgnoreError(cfg, statusErr) && !cfg.otelEnabled {
						finishOpts = append(finishOpts, tracer.WithError(statusErr))
					}
				}
				echoStatus = status
			} else {
				if cfg.isStatusError(200) {
					if statusErr := errorFromStatusCode(200); !shouldIgnoreError(cfg, statusErr) && !cfg.otelEnabled {
						finishOpts = append(finishOpts, tracer.WithError(statusErr))
					}
				}
				echoStatus = 200
			}
			defer func() {
				finishSpans(echoStatus, func(status int) bool {
					if !errIgnored && cfg.isStatusError(status) {
						if statusErr := errorFromStatusCode(status); !shouldIgnoreError(cfg, statusErr) {
							return true
						}
					}
					return false
				}, finishOpts...)
			}()
			return err
		}
	}
}

// serve calls next. If next panics or calls runtime.Goexit, it finishes the
// request span while the stack unwinds, because the caller never gets to do it.
func serve(cfg *config, c echo.Context, next echo.HandlerFunc, span *tracer.Span, finishSpans httptrace.FinishSpanFunc, finishOpts []tracer.FinishOption) (err error) {
	var (
		returned, panicked bool
		recovered          any
	)
	defer func() {
		if returned {
			return
		}
		status := c.Response().Status
		committed := c.Response().Committed
		if panicked && recovered != http.ErrAbortHandler {
			if !committed {
				status = http.StatusInternalServerError
			}
			if recovered == nil {
				httptrace.RecordPanic(span, recovered)
			}
		}
		finishSpans(status, func(status int) bool {
			return cfg.isStatusError(status) && !shouldIgnoreError(cfg, errorFromStatusCode(status))
		}, finishOpts...)
		if panicked && recovered == nil {
			panic(recovered)
		}
	}()
	func() {
		defer func() {
			if returned {
				return
			}
			// recover returns nil for runtime.Goexit and, with GODEBUG=panicnil=1,
			// for panic(nil). Goexit keeps unwinding past this function.
			if recovered = recover(); recovered != nil {
				panicked = true
				httptrace.RecordPanic(span, recovered)
				panic(recovered)
			}
		}()
		err = next(c)
		returned = true
	}()
	// Only a return or a hidden panic(nil) gets here.
	panicked = !returned
	return err
}

func errorFromStatusCode(statusCode int) error {
	return fmt.Errorf("%d: %s", statusCode, http.StatusText(statusCode))
}

func shouldIgnoreError(cfg *config, err error) bool {
	return cfg.errCheck != nil && !cfg.errCheck(err)
}
