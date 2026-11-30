// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2022 Datadog, Inc.

package gin

import (
	"net/http"
	"strings"

	"github.com/DataDog/dd-trace-go/v2/appsec"
	"github.com/DataDog/dd-trace-go/v2/appsec/events"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/appsec/dyngo"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/appsec/emitter/httpsec"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/appsec/trace"

	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/binding"
)

// AppsecBinding wraps a [binding.BindingBody] to add AppSec monitoring of the parsed request body.
// It is used to override the default bindings in the gin binding package at init time.
// Keep in mind that this does not cover all the ways to bind a request in gin because of the
// [binding.BindingBody.BindBody] method that we do not wrap because we would be missing the request context.
// You can also you it manually by wrapping any [binding.BindingBody] you want and using it with [gin.Context.MustBindWith]
// or [gin.Context.BindWith].
type AppsecBinding struct {
	binding.BindingBody
}

func (b AppsecBinding) Bind(req *http.Request, obj any) error {
	err := b.BindingBody.Bind(req, obj)
	if err != nil || !instr.AppSecEnabled() {
		return err
	}

	err = appsec.MonitorParsedHTTPBody(req.Context(), obj)
	if events.IsSecurityError(err) {
		// Write the blocking response NOW instead of waiting for the end of the request
		// because the function just on top of us will write a 400 Bad Request "Could not parse request body"
		op, ok := dyngo.FindOperation[httpsec.HandlerOperation](req.Context())
		if !ok {
			instr.Logger().Debug("Unknown operation in context, cannot block")
			return nil // Don't return the blocking error, as we cannot block ourselves which would trigger a 400
		}

		dyngo.EmitData(op, httpsec.EarlyBlock{})
	}
	return err
}

func init() {
	// Override the default bindings to add AppSec monitoring of the parsed request body
	binding.JSON = AppsecBinding{BindingBody: binding.JSON}
	binding.XML = AppsecBinding{BindingBody: binding.XML}
	binding.ProtoBuf = AppsecBinding{BindingBody: binding.ProtoBuf}
	binding.MsgPack = AppsecBinding{BindingBody: binding.MsgPack}
	binding.YAML = AppsecBinding{BindingBody: binding.YAML}
	binding.TOML = AppsecBinding{BindingBody: binding.TOML}
}

// useAppSec executes the AppSec logic related to the operation start
func useAppSec(c *gin.Context, span trace.TagSetter) {
	// gin binds every parameter of its route: an empty map tells the route that
	// it has none.
	params := make(map[string]string, len(c.Params))
	for _, p := range c.Params {
		params[p.Key] = p.Value
	}
	httpWrapper := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		c.Request = r
		c.Next()
	})
	httpsec.WrapHandler(httpWrapper, span, &httpsec.Config{
		Framework: "github.com/gin-gonic/gin",
		OnBlock:   []func(){func() { c.Abort() }},
		Route:     c.FullPath(),
		// The route is still the API Security sampling key.
		RouteInferred: hidesEscapedColon(c.FullPath(), c.Params),
		RouteParams:   params,
	}).ServeHTTP(c.Writer, c.Request)
}

// hidesEscapedColon reports that route, as gin reports it, has ":name" more times
// than gin bound name with a ":" parameter, while gin bound name: gin (v1.11+)
// reports an escaped "\:" as ":", so the escaped text cannot be told from the
// parameter (/build\:id/:id is /build:id/:id). The catch-all at the end of the
// route ("/*name") binds its name too. A name that gin did not bind is text.
func hidesEscapedColon(route string, params gin.Params) bool {
	colonBound := len(params)
	catchAll := ""
	if i := strings.LastIndex(route, "/*"); i >= 0 {
		catchAll = route[i+2:]
		colonBound--
	}
	if strings.Count(route, ":") <= colonBound {
		return false
	}
	bound := make(map[string]int, len(params))
	for _, p := range params {
		bound[p.Key]++
	}
	seen := make(map[string]int, len(bound))
	for rest := route; ; {
		i := strings.IndexByte(rest, ':')
		if i < 0 {
			return false
		}
		rest = rest[i+1:]
		name, _, _ := strings.Cut(rest, "/")
		colons := bound[name]
		if name == catchAll {
			colons--
		}
		if seen[name]++; bound[name] > 0 && seen[name] > colons {
			return true
		}
	}
}

// AsciiJSON is a wrapper around the [gin.Context.AsciiJSON] method that also performs
// appsec HTTP response body monitoring.
func AsciiJSON(c *gin.Context, code int, obj any) {
	if err := appsec.MonitorHTTPResponseBody(c.Request.Context(), obj); err != nil {
		instr.Logger().Debug("appsec: monitoring of response body resulted in error: %s", err.Error())
	}
	c.AsciiJSON(code, obj)
}

// IndentedJSON is a wrapper around the [gin.Context.IndentedJSON] method that also performs
// appsec HTTP response body monitoring.
func IndentedJSON(c *gin.Context, code int, obj any) {
	if err := appsec.MonitorHTTPResponseBody(c.Request.Context(), obj); err != nil {
		instr.Logger().Debug("appsec: monitoring of response body resulted in error: %s", err.Error())
	}
	c.IndentedJSON(code, obj)
}

// JSON is a wrapper around the [gin.Context.JSON] method that also performs
// appsec HTTP response body monitoring.
func JSON(c *gin.Context, code int, obj any) {
	if err := appsec.MonitorHTTPResponseBody(c.Request.Context(), obj); err != nil {
		instr.Logger().Debug("appsec: monitoring of response body resulted in error: %s", err.Error())
	}
	c.JSON(code, obj)
}

// JSONP is a wrapper around the [gin.Context.JSONP] method that also performs
// appsec HTTP response body monitoring.
func JSONP(c *gin.Context, code int, obj any) {
	if err := appsec.MonitorHTTPResponseBody(c.Request.Context(), obj); err != nil {
		instr.Logger().Debug("appsec: monitoring of response body resulted in error: %s", err.Error())
	}
	c.JSONP(code, obj)
}

// PureJSON is a wrapper around the [gin.Context.PureJSON] method that also performs
// appsec HTTP response body monitoring.
func PureJSON(c *gin.Context, code int, obj any) {
	if err := appsec.MonitorHTTPResponseBody(c.Request.Context(), obj); err != nil {
		instr.Logger().Debug("appsec: monitoring of response body resulted in error: %s", err.Error())
	}
	c.PureJSON(code, obj)
}

// SecureJSON is a wrapper around the [gin.Context.SecureJSON] method that also performs
// appsec HTTP response body monitoring.
func SecureJSON(c *gin.Context, code int, obj any) {
	if err := appsec.MonitorHTTPResponseBody(c.Request.Context(), obj); err != nil {
		instr.Logger().Debug("appsec: monitoring of response body resulted in error: %s", err.Error())
	}
	c.SecureJSON(code, obj)
}

// XML is a wrapper around the [gin.Context.XML] method that also performs
// appsec HTTP response body monitoring.
func XML(c *gin.Context, code int, obj any) {
	if err := appsec.MonitorHTTPResponseBody(c.Request.Context(), obj); err != nil {
		instr.Logger().Debug("appsec: monitoring of response body resulted in error: %s", err.Error())
	}
	c.XML(code, obj)
}

// YAML is a wrapper around the [gin.Context.YAML] method that also performs
// appsec HTTP response body monitoring.
func YAML(c *gin.Context, code int, obj any) {
	if err := appsec.MonitorHTTPResponseBody(c.Request.Context(), obj); err != nil {
		instr.Logger().Debug("appsec: monitoring of response body resulted in error: %s", err.Error())
	}
	c.YAML(code, obj)
}

// TOML is a wrapper around the [gin.Context.TOML] method that also performs
// appsec HTTP response body monitoring.
func TOML(c *gin.Context, code int, obj any) {
	if err := appsec.MonitorHTTPResponseBody(c.Request.Context(), obj); err != nil {
		instr.Logger().Debug("appsec: monitoring of response body resulted in error: %s", err.Error())
	}
	c.TOML(code, obj)
}

// ProtoBuf is a wrapper around the [gin.Context.ProtoBuf] method that also performs
// appsec HTTP response body monitoring.
func ProtoBuf(c *gin.Context, code int, obj any) {
	if err := appsec.MonitorHTTPResponseBody(c.Request.Context(), obj); err != nil {
		instr.Logger().Debug("appsec: monitoring of response body resulted in error: %s", err.Error())
	}
	c.ProtoBuf(code, obj)
}
