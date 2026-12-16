// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package echo

import (
	"net/http"
	"strings"

	"github.com/DataDog/dd-trace-go/v2/appsec"
	"github.com/DataDog/dd-trace-go/v2/appsec/events"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/appsec/emitter/httpsec"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/appsec/trace"

	"github.com/labstack/echo/v4"
)

func withAppSec(next echo.HandlerFunc, span trace.TagSetter) echo.HandlerFunc {
	return func(c echo.Context) error {
		// Hijack the context with monitoring methods...
		c = appsecContext{c}

		params := make(map[string]string)
		for _, n := range c.ParamNames() {
			params[n] = c.Param(n)
		}
		var err error
		handler := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			c.SetRequest(r)
			err = next(c)
			// If the error is a monitoring one, it means appsec actions will take care of writing the response
			// and handling the error. Don't call the echo error handler in this case
			if _, ok := err.(*events.BlockingSecurityEvent); !ok && err != nil {
				c.Error(err)
			}
		})
		// Wrap the echo response to allow monitoring of the response status code in httpsec.WrapHandler()
		httpsec.WrapHandler(handler, span, &httpsec.Config{
			Framework:     "github.com/labstack/echo/v4",
			Route:         c.Path(),
			RouteInferred: routeInferred(c),
			RouteParams:   params,
		}).ServeHTTP(&statusResponseWriter{Response: c.Response()}, c.Request())
		// If an error occurred, wrap it under an echo.HTTPError. We need to do this so that APM doesn't override
		// the response code tag with 500 in case it doesn't recognize the error type.
		if _, ok := err.(*echo.HTTPError); !ok && err != nil {
			// We call the echo error handlers in our wrapper when an error occurs, so we know that the response
			// status won't change anymore at this point in the execution
			err = echo.NewHTTPError(c.Response().Status, err.Error())
		}
		return err
	}

}

// routeInferred reports that c.Path() is not the route of the request. The router
// answers 405, or OPTIONS, for a path whose routes have other methods (the
// methods of Allow), with the path of one of these routes. It is the route of the
// request only when the router finds that same path for each of these methods:
// routes that echo matches alike can name their parameters differently
// (/jobs/:id and /jobs/:jobID). A path that leads to the routes that matched the
// request shows it: the path of the request, unless a middleware changed it after
// routing, or the path of the route, with its escaped ":" unescaped, unless a
// static route matches its text. A path that leads elsewhere cannot show it. With
// host routers, c.Path() is never the route of such an answer.
func routeInferred(c echo.Context) bool {
	allow, miss := c.Get(echo.ContextKeyHeaderAllow).(string)
	if !miss {
		return false
	}
	e, req := c.Echo(), c.Request()
	if len(e.Routers()) > 0 {
		// A middleware can change the host that selected the router: the router
		// that answered is unknown.
		return true
	}
	for _, path := range [...]string{echo.GetPath(req), strings.ReplaceAll(c.Path(), "\\:", ":")} {
		if findsRoute(e, req, allow, path, c.Path()) {
			return false
		}
	}
	return true
}

// findsRoute reports that the router of e finds route for path with each method
// of allow.
func findsRoute(e *echo.Echo, req *http.Request, allow, path, route string) bool {
	for method := range strings.SplitSeq(allow, ",") {
		probe := e.NewContext(req, nil)
		e.Router().Find(strings.TrimSpace(method), path, probe)
		if probe.Path() != route {
			return false
		}
	}
	return true
}

// statusResponseWriter wraps an echo response to allow tracking/retrieving its status code through a Status() method
// without having to rely on the echo error handlers
type statusResponseWriter struct {
	*echo.Response
}

// Status returns the status code of the response.
func (w *statusResponseWriter) Status() int {
	return w.Response.Status
}

// Committed reports whether Echo committed the response.
func (w *statusResponseWriter) Committed() bool {
	return w.Response.Committed
}

type appsecContext struct {
	echo.Context
}

func (c appsecContext) Bind(in any) error {
	err := c.Context.Bind(in)
	if err == nil {
		err = appsec.MonitorParsedHTTPBody(c.Request().Context(), in)
	}
	return err
}

func (c appsecContext) JSON(code int, i any) error {
	if err := appsec.MonitorHTTPResponseBody(c.Request().Context(), i); err != nil {
		return err
	}
	return c.Context.JSON(code, i)
}

func (c appsecContext) JSONPretty(code int, i any, indent string) error {
	if err := appsec.MonitorHTTPResponseBody(c.Request().Context(), i); err != nil {
		return err
	}
	return c.Context.JSONPretty(code, i, indent)
}

func (c appsecContext) JSONP(code int, callback string, i any) error {
	if err := appsec.MonitorHTTPResponseBody(c.Request().Context(), i); err != nil {
		return err
	}
	return c.Context.JSONP(code, callback, i)
}

func (c appsecContext) XML(code int, i any) error {
	if err := appsec.MonitorHTTPResponseBody(c.Request().Context(), i); err != nil {
		return err
	}
	return c.Context.XML(code, i)
}

func (c appsecContext) XMLPretty(code int, i any, indent string) error {
	if err := appsec.MonitorHTTPResponseBody(c.Request().Context(), i); err != nil {
		return err
	}
	return c.Context.XMLPretty(code, i, indent)
}
