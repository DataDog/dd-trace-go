// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package fiber

import (
	"context"
	"errors"
	"html"
	"iter"
	"maps"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"weak"

	"github.com/gofiber/fiber/v2"
	"github.com/valyala/fasthttp"

	"github.com/DataDog/dd-trace-go/v2/instrumentation/appsec/dyngo"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/appsec/emitter/httpsec"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/appsec/emitter/waf/actions"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/appsec/trace"
)

const appsecFramework = "github.com/gofiber/fiber/v2"

type appsecRequestKey struct{}

type appsecRequest struct {
	ctx     context.Context
	blocked atomic.Bool
	route   *fiber.Route
	params  map[string]string

	// entryPath is the path when the request reached the tracing middleware, and
	// path the path when fiber last dispatched it to the route dispatched: a
	// handler can change the path without routing the request again.
	entryPath  string
	dispatched *fiber.Route
	path       string
}

// guardRouteParams runs after Fiber's matcher has set the route and parameters,
// but before the user handler. Every handler is guarded so an ignored blocking
// error followed by another c.Next() cannot enter a later handler. fiber
// dispatches a request to the first handler of its route: its guard (first)
// records the path that fiber matched. A root middleware registered after Wrap
// joins the route of Wrap's tracing middleware, which has no guard and does not
// change the path: the guard of the first handler that runs records it then.
func guardRouteParams(next fiber.Handler, first bool) fiber.Handler {
	return func(c *fiber.Ctx) error {
		request, ok := c.Locals(appsecRequestKey{}).(*appsecRequest)
		if !ok {
			return next(c)
		}
		if request.blocked.Load() {
			return nil
		}
		route := c.Route()
		if first || route != request.dispatched {
			request.dispatched, request.path = route, strings.Clone(c.Path())
		}
		if len(route.Params) != 0 {
			params := c.AllParams()
			if route != request.route || !maps.Equal(params, request.params) {
				// Fiber can reuse its path buffer on RestartRouting. Keep a copy
				// so changed parameters on the same route still reach the WAF.
				for key, value := range params {
					params[key] = strings.Clone(value)
				}
				request.route, request.params = route, params
				if err := httpsec.RouteMatched(request.ctx, route.Path, params); err != nil {
					return err
				}
			}
		}
		return next(c)
	}
}

// useAppSec runs next under AppSec monitoring. It returns the handler error for
// span tagging and whether the response is already handled. A block suppresses
// the handler error so Fiber cannot replace the blocking response.
func useAppSec(c *fiber.Ctx, span trace.TagSetter, next func() error, detached *bool) (err error, handledResponse bool) {
	if detached == nil {
		detached = new(bool)
	}
	fctx := c.Context()
	req := convertRequest(c.UserContext(), fctx)

	w := &responseWriter{fctx: fctx, isHead: fctx.IsHead()}
	_, tr, afterHandle, handled := httpsec.BeforeHandle(w, req, span, &httpsec.Config{
		Framework: appsecFramework,
		// Give the WAF all the cookie and query pairs that fasthttp parses.
		// Fiber reads its values (c.Cookies, c.Query) from them. net/http drops some values that
		// fasthttp accepts, such as a cookie value with non-ASCII bytes.
		Cookies:     collectArgs(fctx.Request.Header.Cookies()),
		QueryParams: collectArgs(fctx.QueryArgs().All()),
		OnBlock:     []func(){w.discardHandlerResponse},
		// The fiber handler chain writes to the fasthttp response directly
		// rather than through w, so the headers AppSec reports have to be read
		// back from there instead of from w.
		ResponseHeaderCopier: func(http.ResponseWriter) http.Header { return responseHeaders(fctx) },
	})
	// afterHandle reports the response to the WAF and writes any pending
	// blocking response. The defer also releases monitoring state on an
	// unrecovered panic. Recovery must run inside next for the WAF to inspect
	// the rendered error response before finishing.
	var restoreLocals func()
	defer func() {
		if restoreLocals != nil && !*detached {
			restoreLocals()
		}
	}()
	finish := sync.OnceFunc(func() {
		finished := false
		defer func() {
			if w.detachBlock(!finished) {
				*detached = true
			}
		}()
		afterHandle()
		finished = true
	})
	defer finish()

	if handled {
		return nil, true
	}

	// Make the operation reachable from the handler chain so that the AppSec
	// SDK (appsec.MonitorParsedHTTPBody and friends) can find it.
	ctx := tr.Context()
	c.SetUserContext(ctx)

	// A late block must take priority over Fiber's error handler, including
	// when the application ignores a blocking SDK error and returns another one.
	request := &appsecRequest{ctx: ctx, entryPath: strings.Clone(c.Path())}
	previous := c.Locals(appsecRequestKey{})
	c.Locals(appsecRequestKey{}, request)
	restoreLocals = func() { c.Locals(appsecRequestKey{}, previous) }
	if op, ok := dyngo.FindOperation[httpsec.HandlerOperation](ctx); ok {
		dyngo.OnData(op, func(*actions.BlockHTTP) { request.blocked.Store(true) })
	}

	err = next()
	reportRoute(ctx, c, request, err)

	if err != nil && !request.blocked.Load() {
		// Fiber normally renders errors after middleware returns. Render here
		// so the WAF can inspect the final status and headers, then prevent a
		// second call to the error handler in Fiber's outer request handler.
		if c.App().ErrorHandler(c, err) != nil {
			_ = c.SendStatus(http.StatusInternalServerError)
		}
		handledResponse = true
	}

	finish()
	if w.wroteHeader {
		return nil, true
	}
	return err, handledResponse
}

// reportRoute reports the route of the request after the handler chain ran.
// Wrap's route guards already report parameters before user code: this is the
// fallback for global Middleware users and routes without parameters. A blocked
// request gets no WAF evaluation here. On a router miss, the last route is a
// middleware: the WAF gets its parameters, but API Security gets no route.
// Otherwise, API Security gets the last route that fiber ran, also when a route
// guard or the handler blocked the request.
func reportRoute(ctx context.Context, c *fiber.Ctx, request *appsecRequest, err error) {
	route := c.Route()
	if route == nil || route.Path == "" {
		httpsec.ReportMatchedRoute(ctx, httpsec.MatchedRoute{})
		return
	}
	params := c.AllParams()
	for key, value := range params {
		params[key] = strings.Clone(value)
	}
	if route != request.route && !request.blocked.Load() {
		if blockErr := httpsec.RouteMatched(ctx, route.Path, params); blockErr != nil {
			instr.Logger().Debug("gofiber/fiber.v2: request blocked on route parameters: %s", blockErr.Error())
		}
	}
	if isNoRouteError(c, route, err) || answeredByRootMiddleware(c, route, err, request.blocked.Load()) {
		httpsec.ReportMatchedRoute(ctx, httpsec.MatchedRoute{})
		return
	}
	// fiber matches c.Path(), the unescaped path with UnescapePath, where the %
	// of the route is static text. Without StrictRouting, it matches a prefix
	// route also without its trailing "/". The rest of the path of a prefix
	// route and its "/" come from the path that fiber matched: the guard of the
	// route records it. A route without a guard (Middleware without Wrap) was
	// matched on the path at entry or at return, the path at return if a
	// middleware routed the request again, the path at entry if the handler
	// changed it: when they differ, a prefix route gets no route.
	cfg := c.App().Config()
	middleware := isMiddlewareRoute(c.App(), route)
	path := c.Path()
	if route == request.dispatched {
		path = request.path
	} else if middleware && path != request.entryPath {
		httpsec.ReportMatchedRoute(ctx, httpsec.MatchedRoute{})
		return
	}
	httpsec.ReportMatchedRoute(ctx, httpsec.MatchedRoute{
		Route:                 route.Path,
		Params:                params,
		Path:                  path,
		LiteralPercent:        cfg.UnescapePath,
		OptionalTrailingSlash: !cfg.StrictRouting && middleware,
	})
}

// isNoRouteError reports whether err is the error that fiber's router returns
// when no route handles the request: 404 with a message that names the method
// and the path, or 405 with the Allow header that the router sets for the
// methods that have routes. route, the last route that fiber ran, is then a
// middleware that called c.Next: it is not the route of the request. An endpoint
// that returns its own 404 or 405 has a route, and so has a prefix handler (Use)
// that returns another error. A prefix handler that returns the router's 404, or
// sets Allow and returns 405, cannot be told from a middleware before a router
// miss: it gets no route.
func isNoRouteError(c *fiber.Ctx, route *fiber.Route, err error) bool {
	if errors.Is(err, fiber.ErrMethodNotAllowed) {
		return len(c.Response().Header.Peek(fiber.HeaderAllow)) > 0 && isMiddlewareRoute(c.App(), route)
	}
	var ferr *fiber.Error
	return errors.As(err, &ferr) && ferr.Code == fiber.StatusNotFound &&
		ferr.Message == "Cannot "+c.Method()+" "+html.EscapeString(string(c.Request().URI().PathOriginal())) &&
		isMiddlewareRoute(c.App(), route)
}

// middlewareRoutes caches whether a route was registered with Use (or Static, or
// a mount), which fiber does not export. The routes of an app do not change
// kind, so each is classified once, and leaves the cache when it is collected.
var middlewareRoutes sync.Map // weak.Pointer[fiber.Route] -> bool

// isMiddlewareRoute reports whether route was registered with Use (or Static, or
// a mount): GetRoutes(true) leaves these routes out, and its routes are copies
// that share the handlers of the app's routes. Routes can share handlers, as with
// the same slice of handlers for a Group and an endpoint.
func isMiddlewareRoute(app *fiber.App, route *fiber.Route) bool {
	key := weak.Make(route)
	if middleware, found := middlewareRoutes.Load(key); found {
		return middleware.(bool)
	}
	middleware := len(route.Handlers) > 0
	for _, r := range app.GetRoutes(true) {
		if middleware && r.Method == route.Method && r.Path == route.Path &&
			len(r.Handlers) == len(route.Handlers) && &r.Handlers[0] == &route.Handlers[0] {
			middleware = false
			break
		}
	}
	if _, loaded := middlewareRoutes.LoadOrStore(key, middleware); !loaded {
		runtime.AddCleanup(route, func(key weak.Pointer[fiber.Route]) { middlewareRoutes.Delete(key) }, key)
	}
	return middleware
}

// answeredByRootMiddleware reports whether a middleware without a path prefix
// (Use without a path) answered a request for another path than "/" with an
// error, or AppSec blocked it there: before routing, or after a router miss whose
// error it handled. Its route is not the route of the request then. A route "/"
// that is not a middleware matches only "/". A block is written after this check:
// the status does not show it yet.
func answeredByRootMiddleware(c *fiber.Ctx, route *fiber.Route, err error, blocked bool) bool {
	return route.Path == "/" && c.Path() != "/" &&
		(err != nil || blocked || c.Response().StatusCode() >= http.StatusBadRequest)
}

// convertRequest builds the net/http request AppSec expects out of a fasthttp
// one. The body is deliberately left out: the WAF entry point never reads it,
// and copying it in would force the whole body to be buffered on every request.
func convertRequest(ctx context.Context, fctx *fasthttp.RequestCtx) *http.Request {
	// String conversions here are all copies of fasthttp's zero-copy views into
	// the connection buffer, which is reused for a later request. AppSec puts
	// these values on the span, which outlives the request, so aliasing them
	// would let a subsequent request corrupt a reported attack.
	requestURI := string(fctx.RequestURI())
	uri := fctx.URI()
	// Never reject the raw path here: doing so would let a malformed escape
	// disable all monitoring. URL contains normalized values; raw-target
	// inspection must use RequestURI. The WAF gets the query values from
	// fasthttp through httpsec.Config.QueryParams, not from URL.
	u := &url.URL{
		Scheme:   string(uri.Scheme()),
		Host:     string(uri.Host()),
		Path:     string(uri.Path()),
		RawQuery: string(uri.QueryString()),
	}

	header := make(http.Header, fctx.Request.Header.Len())
	for k, v := range fctx.Request.Header.All() {
		header.Add(string(k), string(v))
	}

	req := &http.Request{
		Method:     string(fctx.Method()),
		URL:        u,
		RequestURI: requestURI,
		Host:       string(fctx.Host()),
		RemoteAddr: fctx.RemoteAddr().String(),
		Header:     header,
	}
	return req.WithContext(ctx)
}

// collectArgs copies fasthttp's decoded key/value pairs. It returns nil if
// there are no pairs. httpsec then parses the converted request with net/http.
// That fallback is defensive: if net/http finds a value that fasthttp drops,
// the WAF still sees it.
func collectArgs(all iter.Seq2[[]byte, []byte]) map[string][]string {
	var values map[string][]string
	for k, v := range all {
		if values == nil {
			values = make(map[string][]string)
		}
		key := string(k)
		values[key] = append(values[key], string(v))
	}
	return values
}

func responseHeaders(fctx *fasthttp.RequestCtx) http.Header {
	header := make(http.Header, fctx.Response.Header.Len())
	for k, v := range fctx.Response.Header.All() {
		header.Add(string(k), string(v))
	}
	return header
}

// responseWriter adapts a fasthttp response to the net/http interface AppSec
// needs in order to write a blocking response.
type responseWriter struct {
	fctx        *fasthttp.RequestCtx
	header      http.Header
	wroteHeader bool
	// blockDone tells that httpsec delivered a block response through this
	// writer. httpsec can apply a second block (for example, from a response
	// rule that matches the first block response). That block must not change
	// the first block response, also when the first block has no body (for
	// example, a redirect of a POST request).
	blockDone bool
	// detach tells that a block stopped a pending hijack handler. The block
	// response must then go out through TimeoutErrorWithResponse, so that
	// fasthttp does not reuse the context. See stopHijack.
	detach bool
	// isHead records whether the incoming request method was HEAD before the
	// handler chain ran, so a handler rewriting the request header cannot omit
	// the block body on a non-HEAD request.
	isHead bool
}

func (w *responseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header, 2)
	}
	return w.header
}

func (w *responseWriter) WriteHeader(status int) {
	if w.wroteHeader || w.blockDone {
		return
	}
	// Request-phase blocks are written before OnBlock runs. Clear any response
	// prepared by earlier middleware before copying the block's headers/body.
	w.discardHandlerResponse()
	w.wroteHeader = true
	for k, values := range w.header {
		for _, v := range values {
			w.fctx.Response.Header.Add(k, v)
		}
	}
	w.fctx.Response.SetStatusCode(status)
}

func (w *responseWriter) Write(b []byte) (int, error) {
	if w.blockDone {
		// A block response was already delivered. Do not append a second body.
		return len(b), nil
	}
	w.WriteHeader(http.StatusOK)
	w.fctx.Response.AppendBody(b)
	return len(b), nil
}

// AppSecCommitBlockResponse implements the interface httpsec calls after a
// block handler wrote its response. The response is complete, so later writes
// are ignored.
func (w *responseWriter) AppSecCommitBlockResponse() error {
	w.blockDone = true
	return nil
}

// Status implements the interface httpsec uses to report the response status
// code. The fiber handler chain bypasses this writer, so the value comes from
// the fasthttp response rather than from what was written here.
func (w *responseWriter) Status() int {
	return w.fctx.Response.StatusCode()
}

// Committed implements the interface httpsec uses to check whether it can still
// replace the response. Without this method, httpsec uses Status, which is
// never zero for a fasthttp response, and then it never writes a block.
//
// fasthttp sends the live response only after the handler chain returns, so a
// block can replace it. But if the application calls TimeoutError* on the
// fasthttp context, fasthttp sends the timeout response instead of the live
// response. A block written into the live response then does not reach the
// client, so the response is committed.
//
// After a block response is delivered, the response is committed too. httpsec
// then reports a later block as failed, because the client gets the first
// block response (for example, a redirect) and not the later one.
//
// The reverse order is a residual risk. When TimeoutError* runs after httpsec
// delivers a block, fasthttp sends the timeout response instead of the live
// response. The client then never receives the block, although httpsec
// reported the block as applied. Middleware above tracing can call
// TimeoutError* after c.Next() returns, and the fasthttp timeout timer can
// fire before the send. fasthttp offers no way to clear the timeout response.
func (w *responseWriter) Committed() bool {
	return w.blockDone || w.fctx.LastTimeoutErrorResponse() != nil
}

// discardHandlerResponse drops whatever the handler already wrote so that a
// blocking response replaces it instead of being appended to it. It also stops
// the hijack handler of the application, so that the blocking response is the
// last thing that the client gets.
//
// It does nothing when the block failed, because the response is committed:
// another goroutine can still use the context, and fasthttp sends the timeout
// response from a new context.
//
// It does not reset the response once the blocking response itself has been
// written, because httpsec runs the OnBlock callbacks again after an early
// block it has already served.
func (w *responseWriter) discardHandlerResponse() {
	if w.Committed() {
		return
	}
	if !w.wroteHeader {
		w.fctx.Response.ResetBody()
		// Reset would also clear fasthttp's connection and header-format settings,
		// including its private noDefaultDate flag. Delete only the header values.
		header := &w.fctx.Response.Header
		closeConnection := header.ConnectionClose()
		keys := make([]string, 0, header.Len())
		for key := range header.All() {
			keys = append(keys, string(key))
		}
		for _, key := range keys {
			header.Del(key)
		}
		header.SetStatusMessage(nil)
		if closeConnection {
			header.SetConnectionClose()
		}
	}
	w.stopHijack()
}

// stopHijack makes sure that the blocking response reaches the client and that
// a pending hijack handler does not run.
//
// fasthttp has no API to cancel a hijack handler, and since v1.82.0 it resets
// and reuses the context when it skips one. Because a hijacked handler (such
// as fasthttpadaptor) can still read the context, stopHijack closes the
// connection and marks the block for TimeoutErrorWithResponse (see
// detachBlock) so fasthttp sends a copy from a new context and does not reuse
// this one.
func (w *responseWriter) stopHijack() {
	ctx := w.fctx
	ctx.HijackSetNoResponse(false)
	if !ctx.Hijacked() {
		return
	}
	instr.Logger().Debug("gofiber/fiber.v2: AppSec blocked the request: the connection closes after the block response and the application hijack handler does not run")
	ctx.Response.SetConnectionClose()
	w.detach = true
}

// detachBlock sends the live response through TimeoutErrorWithResponse when a
// block stopped a hijack handler. Call it after AppSec finishes, so that the
// copy holds the final block response. If panicked is true, AppSec did not
// finish writing the block, so detachBlock sends a 500 response instead.
func (w *responseWriter) detachBlock(panicked bool) bool {
	if !w.detach {
		return false
	}
	if w.fctx.LastTimeoutErrorResponse() != nil {
		return true
	}
	resp := &w.fctx.Response
	if panicked {
		// AppSec panicked before finishing the block response. Send a safe
		// error response so fasthttp does not reuse the context or send a
		// partial block.
		var errResp fasthttp.Response
		errResp.SetStatusCode(fasthttp.StatusInternalServerError)
		errResp.SetBodyString(fasthttp.StatusMessage(fasthttp.StatusInternalServerError))
		errResp.SetConnectionClose()
		resp = &errResp
	}
	// fasthttp sends the copy from a new context, which has no request. So it
	// cannot see that this is a HEAD request, and it sends the body.
	if w.isHead {
		resp.SkipBody = true
	}
	w.fctx.TimeoutErrorWithResponse(resp)
	return true
}
