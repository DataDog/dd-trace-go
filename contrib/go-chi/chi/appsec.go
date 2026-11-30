// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package chi

import (
	"context"
	"net/http"
	"reflect"
	"strings"
	"sync"

	"github.com/DataDog/dd-trace-go/v2/instrumentation/appsec/emitter/httpsec"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/appsec/trace"

	"github.com/go-chi/chi"
	"github.com/go-chi/chi/middleware"
)

// withAppsec returns the handler that runs the AppSec operation of a request.
// The handler expects the chi response writer that [Middleware] creates.
//
// With Use before routing, chi has not selected the route when this middleware
// starts. The WAF gets the route and the path parameters that chi knows at that
// time, as before the route was reported. They can block: an endpoint middleware
// (r.With(Middleware())) and a Use in a sub-router know the parameters of the route
// or of the parent mount, and a Use at the root knows none. The middleware adds no
// newly discovered path parameters, so a rule on path parameters does not match
// with a Use at the root.
//
// After the handler, it reports the route that chi selected when it is not the start
// route (RouteMatched without parameters): API Security uses the route as the
// sampling key, and api_security.missing_route counts the requests without it. The
// report sends only the route and causes no additional native WAF evaluation. The
// route as chi's patterns declare it and the path parameters of the selected route
// go to API Security only (ReportMatchedRoute), for the normalized route; the WAF
// does not get them. The route that chi knows at the start is reported too, as an
// early block finishes the operation without running the handler. A late block
// replaces the response only if it is not sent yet (see "Late blocks and route
// reports in HTTP contribs" in internal/appsec/README.md).
//
// The response writer is wrapped in a commitTracker (see writer_appsec.go) to know
// if the response is sent.
func withAppsec(next http.Handler, span trace.TagSetter, mounts *sync.Map) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cfg := &httpsec.Config{Framework: "github.com/go-chi/chi"}

		tw := w
		if ww, ok := w.(middleware.WrapResponseWriter); ok {
			tw = newCommitTracker(ww)
		}

		rctx := chi.RouteContext(r.Context())
		if rctx == nil {
			httpsec.WrapHandler(next, span, cfg).ServeHTTP(tw, r)
			return
		}

		// What chi knows now (for example with r.With(Middleware())): the input of
		// AppSec before the route was reported.
		route, params := rctx.RoutePattern(), knownParams(rctx)
		cfg.Route, cfg.RouteParams = route, params

		tw, tr, afterHandle, handled := httpsec.BeforeHandle(tw, r, span, cfg)
		defer afterHandle()
		reportDeclaredRoute(tr.Context(), rctx, mounts)
		if handled {
			return
		}
		// Deferred, so that the normalized route of a request whose handler panics
		// is the route that chi selected.
		defer reportDeclaredRoute(tr.Context(), rctx, mounts)
		next.ServeHTTP(tw, tr)

		if finalRoute := rctx.RoutePattern(); finalRoute != route {
			// The error is ignored: afterHandle applies the stored action, and the
			// commitTracker tells if the response can still be replaced.
			_ = httpsec.RouteMatched(tr.Context(), finalRoute, nil)
		}
	})
}

// reportDeclaredRoute reports the route that chi selected so far, as its patterns
// declare it, with its parameters, to API Security only.
func reportDeclaredRoute(ctx context.Context, rctx *chi.Context, mounts *sync.Map) {
	route := declaredRoute(rctx)
	httpsec.ReportMatchedRoute(ctx, httpsec.MatchedRoute{Route: route, Params: selectedParams(rctx, route, mounts)})
}

// declaredRoute returns the route that chi selected, as its patterns declare it.
// Unlike RoutePattern, it keeps a declared trailing "/": /users/{id}/. The root
// route "/" of a router mounted without a trailing "/" adds none, as chi serves
// it for the mount path with and without "/". A mounted chi router that has no
// route for the request leaves the route of its mount.
func declaredRoute(rctx *chi.Context) string {
	n := len(rctx.RoutePatterns)
	if n == 0 {
		return ""
	}
	// A mount matches the patterns of the mounted router with its "*", from the
	// "/" that starts them: /api/* and /users/{id} are /api/users/{id}, and
	// /api/ and /* are /api/*.
	var route string
	for _, pattern := range rctx.RoutePatterns {
		route = strings.TrimSuffix(strings.TrimSuffix(route, "*"), "/") + pattern
	}
	if n > 1 && rctx.RoutePatterns[n-1] == "/" && !strings.HasSuffix(rctx.RoutePatterns[n-2], "*") {
		route = strings.TrimRight(route, "/")
	}
	if route == "" {
		return "/"
	}
	return route
}

// selectedParams returns the parameters of route, the route that chi selected,
// when it ends with "*": the normalized route needs no other value. As
// knownParams does, the catch-all of a route in a mounted router is the last
// "*". A route that ends with "*" keeps the value that chi bound, also an empty
// one. When the route table shows that the mount of the last pattern served the
// request, chi cleared its "*": it gets the rest of the path that the mount
// matched.
func selectedParams(rctx *chi.Context, route string, mounts *sync.Map) map[string]string {
	if !strings.HasSuffix(route, "*") {
		return nil
	}
	params := knownParams(rctx)
	if params == nil {
		return nil
	}
	if served := servedMount(rctx, mounts); served.mount {
		params["*"] = mountRest(rctx, served.router)
	}
	return params
}

// mountRest returns the rest of the path that the "*" of the mount that served
// the request matched. Mount gives it to the mounted handler, after a "/", in
// RoutePath, which a middleware or the handler can change after. chi keeps it in
// the parameters of its last match, which it does not export: Mount computes
// RoutePath from them, and nothing changes them after. A chi router, mounted or in
// the mounted handler, replaces them when it routes the request: when it has no
// route for it, its parameters have no "*", and its RoutePath is the one that Mount
// set.
func mountRest(rctx *chi.Context, router bool) string {
	if !router {
		if rest, ok := matchedRest(rctx); ok {
			return rest
		}
	}
	return strings.TrimPrefix(rctx.RoutePath, "/")
}

// matchedRest returns the value of the "*" that ends the last match of chi, when
// that match ends with one.
func matchedRest(rctx *chi.Context) (string, bool) {
	params := reflect.ValueOf(rctx).Elem().FieldByName("routeParams")
	if params.Kind() != reflect.Struct {
		return "", false
	}
	keys, values := params.FieldByName("Keys"), params.FieldByName("Values")
	if keys.Kind() != reflect.Slice || values.Kind() != reflect.Slice || values.Type().Elem().Kind() != reflect.String {
		return "", false
	}
	n := keys.Len() - 1
	if n < 0 || values.Len() <= n || keys.Index(n).String() != "*" {
		return "", false
	}
	return values.Index(n).String(), true
}

// mountServed tells, for the last pattern that chi matched, whether chi served
// the request with the handler that Mount registers, and whether that mount is a
// chi router.
type mountServed struct{ mount, router bool }

// servedMount returns what served the last pattern that chi matched, which ends
// with "*", as the route tables of rctx.Routes and of the routers mounted in it
// tell. The answer is cached per method and patterns: Routes builds the route
// table of a router on each call.
func servedMount(rctx *chi.Context, mounts *sync.Map) mountServed {
	// NUL is never in a method or a pattern.
	key := rctx.RouteMethod + "\x00" + strings.Join(rctx.RoutePatterns, "\x00")
	if served, ok := mounts.Load(key); ok {
		return served.(mountServed)
	}
	var served mountServed
	routes := rctx.Routes
	for i, pattern := range rctx.RoutePatterns {
		route, ok := findRoute(routes, pattern)
		if !ok {
			break
		}
		if i == len(rctx.RoutePatterns)-1 && isMountHandler(route.Handlers[rctx.RouteMethod]) {
			served = mountServed{mount: true, router: route.SubRoutes != nil}
		}
		routes = route.SubRoutes
	}
	mounts.Store(key, served)
	return served
}

// findRoute returns the route of pattern in the route table of routes. The table
// leaves out the aliases /api and /api/ that Mount adds for /api/*: after them,
// the mounted router routes "/", and its "*" is empty either way.
func findRoute(routes chi.Routes, pattern string) (chi.Route, bool) {
	if routes == nil {
		return chi.Route{}, false
	}
	for _, route := range routes.Routes() {
		if route.Pattern == pattern {
			return route, true
		}
	}
	return chi.Route{}, false
}

// mountHandlerCode is the code of the handler that Mount registers, which all
// mounts share.
var mountHandlerCode = sync.OnceValue(func() uintptr {
	router := chi.NewRouter()
	router.Mount("/", http.NotFoundHandler())
	if routes := router.Routes(); len(routes) == 1 {
		return handlerCode(routes[0].Handlers["*"])
	}
	return 0
})

// isMountHandler reports that h is the handler that Mount registers. A router
// with inline middlewares (With, Group) wraps it in a ChainHandler.
func isMountHandler(h http.Handler) bool {
	for {
		chain, ok := h.(*chi.ChainHandler)
		if !ok {
			break
		}
		h = chain.Endpoint
	}
	code := handlerCode(h)
	return code != 0 && code == mountHandlerCode()
}

// handlerCode returns the code of h when it is a function, or 0.
func handlerCode(h http.Handler) uintptr {
	if v := reflect.ValueOf(h); v.Kind() == reflect.Func {
		return v.Pointer()
	}
	return 0
}

// knownParams returns the parameters that chi matched so far, as AppSec read them
// before the route was reported: the last value of a name that is used at several
// levels wins.
func knownParams(rctx *chi.Context) map[string]string {
	keys, values := rctx.URLParams.Keys, rctx.URLParams.Values
	if len(keys) == 0 || len(keys) != len(values) {
		return nil
	}
	params := make(map[string]string, len(keys))
	for i, key := range keys {
		params[key] = values[i]
	}
	return params
}
