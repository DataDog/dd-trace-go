// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024 Datadog, Inc.

package httptrace

import (
	"net/http"
	"net/netip"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/appsec/emitter/httpsec"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/options"
	"github.com/DataDog/dd-trace-go/v2/internal"
	"github.com/DataDog/dd-trace-go/v2/internal/appsec"
	"github.com/DataDog/dd-trace-go/v2/internal/clientip"
	"github.com/DataDog/dd-trace-go/v2/internal/httpsemconv"
)

// ServeConfig specifies the tracing configuration when using TraceAndServe.
type ServeConfig struct {
	// Framework is the name of the framework or library being used (optional).
	Framework string
	// Service specifies the service name to use. If left blank, the global service name
	// will be inherited.
	Service string
	// ServiceSource specifies the origin of the service name (e.g. "opt.wrap_handler", "opt.with_service")
	// and is used to populate the _dd.svc_src tag for service name precedence decisions.
	ServiceSource string
	// Resource optionally specifies the resource name for this request.
	Resource string
	// QueryParams should be true in order to append the URL query values to the  "http.url" tag.
	QueryParams bool
	// Route is the low-cardinality route path template selected for the request, if available.
	// A non-empty Route is recorded as http.route. Route must not contain the raw request path.
	Route string
	// RouteSet reports whether a router resolved Route, including an empty result when no route matched.
	// When true, TraceAndServe does not infer an OpenTelemetry route from Request.Pattern.
	RouteSet bool
	// Endpoint is the http.endpoint value when the caller already computed it with [HTTPEndpoint], for
	// example from a cleaned request path. When empty, it is computed from Route and the request.
	Endpoint string
	// Internal: This field exists to avoid per-request global lookups.
	// For internal use, it must match the resolved global config DD_TRACE_OTEL_SEMANTICS_ENABLED,
	// as this option is not configurable per-request.
	// Library users must set it to nil and let us resolve DD_TRACE_OTEL_SEMANTICS_ENABLED internally.

	// OTelSemanticsEnabled selects OpenTelemetry rather than Datadog semantic conventions.
	// Must be left nil.
	OTelSemanticsEnabled *bool
	// RouteParams specifies framework-specific route parameters (e.g. for route /user/:id coming
	// in as /user/123 we'll have {"id": "123"}). This field is optional and is used for monitoring
	// by AppSec. It is only taken into account when AppSec is enabled.
	RouteParams map[string]string
	// ClientIP is the client identity supplied by an integration. When invalid,
	// the default resolver determines it. DD_TRACE_CLIENT_IP_HEADER outranks this
	// value.
	ClientIP netip.Addr
	// FinishOpts specifies any options to be used when finishing the request span.
	FinishOpts []tracer.FinishOption
	// SpanOpts specifies any options to be applied to the request starting span.
	SpanOpts []tracer.StartSpanOption
	// isStatusError allows customization of error code determination.
	IsStatusError func(int) bool
}

// BeforeHandle contains functionality that should be executed before a http.Handler runs.
// It returns the "traced" http.ResponseWriter and http.Request, an additional afterHandle function
// that should be executed after the Handler runs, and a handled bool that instructs if the request has been handled
// or not - in case it was handled, the original handler should not run.
//
// A deferred afterHandle records a panic of the handler with [RecordPanic] and panics again with the same value.
//
// The returned writer records a Flush or a Hijack as "response started", so
// that AppSec does not write a block response after a response that is already
// sent. This applies when the handler calls Flush or Hijack on the returned
// writer, directly or through [http.ResponseController]. A Flush counts only
// when it is known to be on the wire: the writer directly under it is a known
// server writer (net/http, golang.org/x/net/http2, httptest.ResponseRecorder),
// or another writer from BeforeHandle that recorded it. A successful Hijack
// always counts. In all other cases the behavior is unchanged. For example,
// these are not counted: a pass-through writer between the server and
// BeforeHandle that forwards Flush, and an Unwrap-only writer there that lets a
// [http.ResponseController] go around the returned writer.
func BeforeHandle(cfg *ServeConfig, w http.ResponseWriter, r *http.Request) (http.ResponseWriter, *http.Request, func(), bool) {
	if cfg == nil {
		cfg = new(ServeConfig)
	}
	opts := options.Expand(cfg.SpanOpts, 2, 3)
	// Pre-append span.kind, component and http.route tags to the options so that they can be overridden.
	opts[0] = tracer.Tag(ext.SpanKind, ext.SpanKindServer)
	opts[1] = tracer.Tag(ext.Component, "net/http")
	if cfg.Service != "" {
		opts = append(opts, tracer.Tag(ext.KeyServiceSource, internal.ServiceOverride{Name: cfg.Service, Source: cfg.ServiceSource}))
	}
	if cfg.Resource != "" {
		opts = append(opts, tracer.ResourceName(cfg.Resource))
	}
	endpointOpt, endpointFn := handleHTTPEndpoint(cfg.Route, cfg.Endpoint, r)
	opts = append(opts, endpointOpt)

	appsecEnabled := appsec.Enabled()
	clientIP := cfg.ClientIP
	if clientip.CustomHeaderConfigured() {
		clientIP = netip.Addr{}
	}
	if !clientIP.IsValid() && (traceClientIPEnabled() || appsecEnabled) {
		_, clientIP = clientip.Resolve(r.Header, true, r.RemoteAddr)
	}
	var ipTags map[string]string
	if traceClientIPEnabled() {
		ipTags = clientip.TagsFor(r.RemoteAddr, clientIP)
	}

	span, ctx, finishSpans := startRequestSpan(r, ipTags, opts...)
	rw, ddrw := wrapResponseWriter(w)
	rt := r.WithContext(ctx)
	var observation *serverObservation
	if recorder := httpsemconv.Get(); recorder != nil {
		observation = observeServerRequest(recorder, ddrw, rt)
	}
	var secAfterHandle func()
	handled := false
	if appsecEnabled {
		appsecConfig := &httpsec.Config{
			Framework:     cfg.Framework,
			Route:         renamedRoute(cfg.Route, endpointFn(), r.URL.EscapedPath()),
			RouteInferred: cfg.Route == "",
			RouteParams:   cfg.RouteParams,
			ClientIP:      clientIP,
		}

		rw, rt, secAfterHandle, handled = httpsec.BeforeHandle(rw, rt, AppSecSpanTagSetter(span, otelSemanticsEnabled()), appsecConfig)
	}
	afterHandle := func() {
		var v any
		if !recoverHidesNilPanics() {
			v = recover()
		}
		panicked := v != nil && v != http.ErrAbortHandler
		if panicked {
			recordPanic(span, v, noDebugStackFinishOpts(cfg.FinishOpts))
		}
		if secAfterHandle != nil {
			secAfterHandle()
		}
		status := ddrw.Status()
		if panicked && !ddrw.Committed() {
			status = http.StatusInternalServerError
		}
		if observation != nil {
			observation.finish(span)
		}
		finishSpans(status, cfg.IsStatusError, cfg.FinishOpts...)
		if v != nil {
			panic(v)
		}
	}
	return rw, rt, afterHandle, handled
}

// HTTPEndpointTag returns a start option that sets http.route (when non-empty) and http.endpoint,
// using HTTPEndpoint to select the endpoint value.
func HTTPEndpointTag(route string, r *http.Request) tracer.StartSpanOption {
	opt, _ := handleHTTPEndpoint(route, "", r)
	return opt
}

// HTTPEndpoint returns the endpoint selected by resource-renaming configuration.
// The route takes precedence over the simplified request path unless
// DD_TRACE_RESOURCE_RENAMING_ALWAYS_SIMPLIFIED_ENDPOINT is enabled. The boolean
// is false when endpoint resource renaming is disabled.
func HTTPEndpoint(route string, r *http.Request) (string, bool) {
	// This feature is currently disabled by default, except when AppSec is enabled at startup. It can be explicitly
	// enabled or disabled for all requests by setting the value of DD_TRACE_RESOURCE_RENAMING_ENABLED.
	if (cfg.resourceRenamingEnabled != nil && !*cfg.resourceRenamingEnabled) || (cfg.resourceRenamingEnabled == nil && !cfg.appsecEnabledMode()) {
		return "", false
	}

	httpURL := r.URL.EscapedPath()
	if cfg.resourceRenamingAlwaysSimplifiedEndpoint || route == "" {
		return simplifyHTTPUrl(httpURL), true
	}
	return route, true
}

// handleHTTPEndpoint tags the span with http.endpoint and returns the endpoint. A non-empty endpoint is used
// as is; otherwise it is computed from the resource renaming configuration.
func handleHTTPEndpoint(route, endpoint string, r *http.Request) (tracer.StartSpanOption, func() string) {
	return func(sc *tracer.StartSpanConfig) {
			if sc.Tags == nil {
				return
			}
			if route != "" {
				sc.Tags[ext.HTTPRoute] = route
			}

			if endpoint == "" {
				var ok bool
				if endpoint, ok = HTTPEndpoint(route, r); !ok {
					return
				}
			}
			sc.Tags[ext.HTTPEndpoint] = endpoint
		}, func() string {
			return endpoint
		}
}

// renamedRoute returns the key value to use for the API Security sampler.
// If no route or endpoint are available, the key is computed based on the url.
func renamedRoute(route string, endpoint string, url string) string {
	if route != "" {
		return route
	}
	if endpoint != "" {
		return endpoint
	}
	return simplifyHTTPUrl(url)
}
