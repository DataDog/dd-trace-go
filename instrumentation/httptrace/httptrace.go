// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

// Package httptrace provides functionalities to trace HTTP requests that are commonly required and used across
// contrib/** integrations.
package httptrace

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/baggage"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"
	appsechttpsec "github.com/DataDog/dd-trace-go/v2/instrumentation/appsec/httpsec"
	"github.com/DataDog/dd-trace-go/v2/internal/clientip"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
	"github.com/DataDog/dd-trace-go/v2/internal/telemetry"
)

var (
	instr = instrumentation.Load(instrumentation.PackageNetHTTP)
	cfg   = newConfig()
)

var reportTelemetryConfigOnce sync.Once

type inferredSpanCreatedCtxKey struct{}

type FinishSpanFunc = func(status int, errorFn func(int) bool, opts ...tracer.FinishOption)

// requestSpanTagsSizeHint pre-sizes the tag map built for every request span.
// Both semantic modes set several fixed tags; request attributes, AppSec header
// tags, IP tags, and baggage tags add a variable amount. This only needs to
// cover the common case to avoid early map growth, not be exact.
//
// The value must be at least 9: the runtime rounds any map hint of 8 or less
// down to a single 8-slot group, so make(map, 8) is identical to make(map) and
// reserves nothing. 9 is the smallest hint that reserves a second group.
const requestSpanTagsSizeHint = 9

// StartRequestSpan starts a server-side HTTP request span. When DD_TRACE_OTEL_SEMANTICS_ENABLED is true,
// it uses OpenTelemetry HTTP attributes and a normalized method resource; otherwise, it uses Datadog HTTP tags.
// Options in opts take precedence over these defaults.
func StartRequestSpan(r *http.Request, opts ...tracer.StartSpanOption) (*tracer.Span, context.Context, FinishSpanFunc) {
	var ipTags map[string]string
	if cfg.traceClientIP {
		_, clientIP := clientip.Resolve(r.Header, true, r.RemoteAddr)
		ipTags = clientip.TagsFor(r.RemoteAddr, clientIP)
	}
	return startRequestSpan(r, ipTags, opts...)
}

// startRequestSpan exists so that callers which resolve the client identity
// themselves do not trigger a second resolution here.
func startRequestSpan(r *http.Request, ipTags map[string]string, opts ...tracer.StartSpanOption) (*tracer.Span, context.Context, FinishSpanFunc) {
	// Append our span options before the given ones so that the caller can "overwrite" them.
	// TODO(): rework span start option handling (https://github.com/DataDog/dd-trace-go/issues/1352)

	// we cannot track the configuration in newConfig because it's called during init() and the telemetry client
	// is not initialized yet
	reportTelemetryConfigOnce.Do(func() {
		telemetry.RegisterAppConfig("inferred_proxy_services_enabled", cfg.inferredProxyServicesEnabled, telemetry.OriginEnvVar)
		log.Debug("internal/httptrace: telemetry.RegisterAppConfig called with cfg: %s", cfg)
	})

	var inferredProxySpan *tracer.Span
	otelSemanticsEnabled := cfg.otelSemanticsEnabled

	requestContext := r.Context()
	if cfg.inferredProxyServicesEnabled {
		inferredProxySpanCreated := false

		if created, ok := requestContext.Value(inferredSpanCreatedCtxKey{}).(bool); ok {
			inferredProxySpanCreated = created
		}

		if !inferredProxySpanCreated {
			inferredProxySpan = startInferredSpanFromRequest(r, ipTags, otelSemanticsEnabled)
		}
	}

	parentCtx, extractErr := tracer.Extract(tracer.HTTPHeadersCarrier(r.Header))
	if extractErr == nil && parentCtx != nil {
		var items map[string]string
		parentCtx.ForeachBaggageItem(func(k, v string) bool {
			if items == nil {
				items = make(map[string]string)
			}
			items[k] = v
			return true
		})
		if len(items) > 0 {
			requestContext = baggage.SetAll(requestContext, items)
		}
	}

	nopts := make([]tracer.StartSpanOption, 0, len(opts)+1)
	nopts = append(nopts,
		func(ssCfg *tracer.StartSpanConfig) {
			if ssCfg.Tags == nil {
				ssCfg.Tags = make(map[string]any, requestSpanTagsSizeHint)
			}
			ssCfg.Tags[ext.SpanType] = ext.SpanTypeWeb
			ssCfg.Tags["_dd.measured"] = 1
			if otelSemanticsEnabled {
				setOTelServerRequestTags(ssCfg.Tags, r, ipTags)
			} else {
				ssCfg.Tags[ext.HTTPMethod] = r.Method
				ssCfg.Tags[ext.HTTPURL] = URLFromRequest(r, cfg.queryString)
				ssCfg.Tags[ext.HTTPUserAgent] = r.UserAgent()
				if r.Host != "" {
					ssCfg.Tags["http.host"] = r.Host
				}
				for k, v := range ipTags {
					ssCfg.Tags[k] = v
				}
			}
			appsechttpsec.SetSecurityTestingHeaderTags(ssCfg.Tags, r.Header)

			if inferredProxySpan != nil {
				ssCfg.Parent = inferredProxySpan.Context()
			} else if extractErr == nil && parentCtx != nil {
				if links := parentCtx.SpanLinks(); len(links) > 0 {
					ssCfg.SpanLinks = append(ssCfg.SpanLinks, links...)
				}
				ssCfg.Parent = parentCtx
			}

			parentCtx.ForeachBaggageItem(func(k, v string) bool {
				if cfg.tagBaggageKey(k) {
					ssCfg.Tags["baggage."+k] = v
				}
				return true
			})

		})
	nopts = append(nopts, opts...)

	if inferredProxySpan != nil {
		requestContext = context.WithValue(requestContext, inferredSpanCreatedCtxKey{}, true)
	}

	span, ctx := tracer.StartSpanFromContext(requestContext, instr.OperationName(instrumentation.ComponentServer, nil), nopts...)
	return span, ctx, func(status int, errorFn func(int) bool, opts ...tracer.FinishOption) {
		finishRequestSpan(span, status, errorFn, otelSemanticsEnabled, opts...)
		if inferredProxySpan != nil {
			finishRequestSpan(inferredProxySpan, status, errorFn, otelSemanticsEnabled, opts...)
		}
	}
}

// FinishRequestSpan finishes an HTTP request span. When DD_TRACE_OTEL_SEMANTICS_ENABLED is true, it sets
// http.response.status_code and sets error.type to the status code for responses classified as errors; otherwise,
// it sets http.status_code. A non-nil errorFn replaces the configured server status check.
func FinishRequestSpan(s *tracer.Span, status int, errorFn func(int) bool, opts ...tracer.FinishOption) {
	finishRequestSpan(s, status, errorFn, cfg.otelSemanticsEnabled, opts...)
}

func formatHTTPStatus(status int) string {
	switch status {
	case http.StatusOK:
		return "200"
	case http.StatusCreated:
		return "201"
	case http.StatusAccepted:
		return "202"
	case http.StatusNoContent:
		return "204"
	case http.StatusMovedPermanently:
		return "301"
	case http.StatusFound:
		return "302"
	case http.StatusNotModified:
		return "304"
	case http.StatusBadRequest:
		return "400"
	case http.StatusUnauthorized:
		return "401"
	case http.StatusForbidden:
		return "403"
	case http.StatusNotFound:
		return "404"
	case http.StatusConflict:
		return "409"
	case http.StatusTooManyRequests:
		return "429"
	case http.StatusInternalServerError:
		return "500"
	case http.StatusBadGateway:
		return "502"
	case http.StatusServiceUnavailable:
		return "503"
	case http.StatusGatewayTimeout:
		return "504"
	default:
		return strconv.Itoa(status)
	}
}

func finishRequestSpan(s *tracer.Span, status int, errorFn func(int) bool, otelSemanticsEnabled bool, opts ...tracer.FinishOption) {
	var statusStr string
	if errorFn == nil {
		errorFn = cfg.isStatusError
	}
	statusError := errorFn(status)
	// if status is 0, treat it like 200 unless 0 was called out in DD_TRACE_HTTP_SERVER_ERROR_STATUSES
	if status == 0 {
		if statusError {
			statusStr = "0"
			s.SetTag(ext.ErrorNoStackTrace, fmt.Errorf("%s: %s", statusStr, http.StatusText(status)))
		} else {
			statusStr = "200"
		}
	} else {
		statusStr = formatHTTPStatus(status)
		if statusError {
			s.SetTag(ext.ErrorNoStackTrace, fmt.Errorf("%s: %s", statusStr, http.StatusText(status)))
		}
	}
	if len(opts) == 0 {
		if otelSemanticsEnabled {
			s.SetTag(ext.HTTPResponseStatusCode, statusStr)
			if statusError {
				s.SetTag(ext.ErrorType, statusStr)
			}
		} else {
			s.SetTag(ext.HTTPCode, statusStr)
		}
		s.Finish()
		return
	}
	fc := &tracer.FinishConfig{}
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		opt(fc)
	}
	if fc.NoDebugStack {
		// This is a workaround to ensure that the error stack is not set when NoDebugStack is true.
		// This is required because the error stack is set when we call `s.SetTag(ext.Error, err)` just
		// a few lines above.
		// This is also caused by the fact that the error stack generation is controlled by `tracer.WithDebugStack` (globally)
		// or `tracer.NoDebugStack` (per span, but only when we finish the span). These two options don't allow to control
		// the error stack generation per span that happens in `FinishRequestSpan` before calling `s.Finish`.
		s.SetTag("error.stack", "")
	}
	if otelSemanticsEnabled {
		s.SetTag(ext.HTTPResponseStatusCode, statusStr)
		if statusError {
			s.SetTag(ext.ErrorType, statusStr)
		}
	} else {
		s.SetTag(ext.HTTPCode, statusStr)
	}
	s.Finish(tracer.WithFinishConfig(fc))
}

// URLFromRequest returns the full URL from the HTTP request for server-side spans. If queryString is true, params are
// collected and obfuscated either by the default query string obfuscator or a custom one provided via
// DD_TRACE_OBFUSCATION_QUERY_STRING_REGEXP. When DD_TRACE_HTTP_URL_QUERY_STRING_ALLOWLIST_SERVER is set it takes
// precedence and bypasses the obfuscator; otherwise DD_TRACE_HTTP_URL_QUERY_STRING_ALLOWLIST is used.
// When DD_TRACE_OBFUSCATION_QUERY_STRING_REGEXP is not a valid regexp, the query string is not collected, also when
// an allowlist is set.
// When DD_TRACE_OBFUSCATION_QUERY_STRING_REGEXP is set to an empty value, the obfuscation is disabled: the query
// string is collected as-is, with no redaction of sensitive values. An allowlist still applies.
// When DD_TRACE_OBFUSCATION_QUERY_STRING_REGEXP is a custom regexp and the query string is longer than
// DD_HTTP_SERVER_TAG_QUERY_STRING_SIZE bytes (default 5000, 0 means no limit), the query string is <redacted>.
// See https://docs.datadoghq.com/tracing/configure_data_security/?tab=net#redact-query-strings for more information.
func URLFromRequest(r *http.Request, queryString bool) string {
	return urlFromRequest(r, queryString, false, r.Host)
}

// URLFromClientRequest returns the full URL from the HTTP request for client-side spans. If queryString is true, params
// are collected and obfuscated either by the default query string obfuscator or a custom one provided via
// DD_TRACE_OBFUSCATION_QUERY_STRING_REGEXP. When DD_TRACE_HTTP_URL_QUERY_STRING_ALLOWLIST_CLIENT is set it takes
// precedence and bypasses the obfuscator; otherwise DD_TRACE_HTTP_URL_QUERY_STRING_ALLOWLIST is used.
// When DD_TRACE_OBFUSCATION_QUERY_STRING_REGEXP is not a valid regexp, the query string is not collected, also when
// an allowlist is set.
// When DD_TRACE_OBFUSCATION_QUERY_STRING_REGEXP is set to an empty value, the obfuscation is disabled: the query
// string is collected as-is, with no redaction of sensitive values. An allowlist still applies.
// When DD_TRACE_OBFUSCATION_QUERY_STRING_REGEXP is a custom regexp and the query string is longer than
// DD_HTTP_SERVER_TAG_QUERY_STRING_SIZE bytes (default 5000, 0 means no limit), the query string is <redacted>.
// See https://docs.datadoghq.com/tracing/configure_data_security/?tab=net#redact-query-strings for more information.
func URLFromClientRequest(r *http.Request, queryString bool) string {
	return urlFromRequest(r, queryString, true, r.Host)
}

// URLFullFromClientRequest returns the OpenTelemetry url.full, identifying which URL
// the client asked for, the Request.URL, falling back to Request.Host.
// In contrast, [ServerAddressPortFromClientRequest] returns the resolved
// destination authority, which can differ (e.g virtual host, reverse proxy).
// The URL userinfo is replaced with REDACTED:REDACTED.
func URLFullFromClientRequest(r *http.Request, queryString bool) string {
	authority := r.URL.Host
	if authority == "" {
		authority = r.Host
	}
	if authority != "" {
		authorityURL := url.URL{Host: authority}
		if r.URL.User != nil {
			authorityURL.User = url.UserPassword("REDACTED", "REDACTED")
		}
		authority = strings.TrimPrefix(authorityURL.String(), "//")
	}
	return urlFromRequest(r, queryString, true, authority)
}

// obfuscateQueryStringConfig holds the settings for one call to ObfuscateQueryString.
type obfuscateQueryStringConfig struct {
	isClient bool
	// checkCollection reports whether the call consults DD_TRACE_HTTP_URL_QUERY_STRING_DISABLED before
	// obfuscating. URLFromRequest and URLFromClientRequest make that decision themselves through their
	// queryString argument, so they disable this check.
	checkCollection bool
}

// An ObfuscateQueryStringOption customizes ObfuscateQueryString.
type ObfuscateQueryStringOption func(*obfuscateQueryStringConfig)

// withClientAllowlist selects the client allowlist (DD_TRACE_HTTP_URL_QUERY_STRING_ALLOWLIST_CLIENT)
// instead of the server one.
func withClientAllowlist(c *obfuscateQueryStringConfig) {
	c.isClient = true
}

// ForClientSpan makes ObfuscateQueryString use the rules of HTTP client spans, like URLFromClientRequest: it
// selects the client allowlist (DD_TRACE_HTTP_URL_QUERY_STRING_ALLOWLIST_CLIENT) instead of the server one, and
// it ignores DD_TRACE_HTTP_URL_QUERY_STRING_DISABLED, which only applies to server spans. Use it for HTTP client
// integrations whose request type is not a *http.Request.
func ForClientSpan() ObfuscateQueryStringOption {
	return forClientSpan
}

func forClientSpan(c *obfuscateQueryStringConfig) {
	withClientAllowlist(c)
	skipCollectionCheck(c)
}

// skipCollectionCheck makes the call ignore DD_TRACE_HTTP_URL_QUERY_STRING_DISABLED.
func skipCollectionCheck(c *obfuscateQueryStringConfig) {
	c.checkCollection = false
}

// ObfuscateQueryString returns rawQuery with sensitive query parameters obfuscated, following the same rules
// as URLFromRequest. It returns "" when query string collection is disabled, when
// DD_TRACE_OBFUSCATION_QUERY_STRING_REGEXP is not a valid regexp, or when rawQuery is empty. When
// DD_TRACE_OBFUSCATION_QUERY_STRING_REGEXP is set to an empty value, the obfuscation is disabled: it returns
// rawQuery as-is, with no redaction of sensitive values. An allowlist still applies. When
// DD_TRACE_OBFUSCATION_QUERY_STRING_REGEXP is a custom regexp and rawQuery is longer than
// DD_HTTP_SERVER_TAG_QUERY_STRING_SIZE bytes (default 5000, 0 means no limit), it returns "<redacted>".
// Use it for integrations whose request type is not a *http.Request, such as fasthttp.
func ObfuscateQueryString(rawQuery string, opts ...ObfuscateQueryStringOption) string {
	config := obfuscateQueryStringConfig{checkCollection: true}
	for _, opt := range opts {
		if opt != nil {
			opt(&config)
		}
	}
	if rawQuery == "" || (config.checkCollection && !cfg.queryString) {
		return ""
	}
	if cfg.dropQueryString {
		// Fail closed: the configured regexp is not valid, thus the query string
		// cannot be obfuscated.
		return ""
	}
	if allowlist := cfg.getQueryStringAllowlist(config.isClient); allowlist != nil {
		// When an allowlist is configured, only keep the specified parameter keys.
		// This avoids running the expensive obfuscation regex entirely.
		return filterQueryStringByAllowlist(rawQuery, allowlist)
	}
	if cfg.useDefaultObfuscator {
		if cfg.replaceJWTDelimiter {
			return obfuscateQueryStringDefaultLiteral(rawQuery)
		}
		return obfuscateQueryStringDefault(rawQuery)
	}
	if cfg.queryStringRegexp != nil {
		if cfg.queryStringSizeLimit > 0 && len(rawQuery) > cfg.queryStringSizeLimit {
			// Bound the cost of the custom regexp: it cannot stop before it
			// is done. Do not truncate: the tail can contain a secret.
			return "<redacted>"
		}
		return cfg.queryStringRegexp.ReplaceAllLiteralString(rawQuery, "<redacted>")
	}
	return rawQuery
}

func urlFromRequest(r *http.Request, queryString bool, isClient bool, authority string) string {
	// Quoting net/http comments about net.Request.URL on server requests:
	// "For most requests, fields other than Path and RawQuery will be
	// empty. (See RFC 7230, Section 5.3)"
	// This is why we can't rely entirely on url.URL.String(), url.URL.Host, url.URL.Scheme, etc...
	var url string
	path := r.URL.EscapedPath()
	scheme := "http"
	if s := r.URL.Scheme; s != "" {
		scheme = s
	} else if r.TLS != nil {
		scheme = "https"
	}
	if authority != "" {
		url = scheme + "://" + authority + path
	} else {
		url = path
	}
	if query := queryStringFromRequest(r, queryString, isClient); query != "" {
		url = url + "?" + query
	}
	if frag := r.URL.EscapedFragment(); frag != "" {
		url = url + "#" + frag
	}
	return url
}

// queryStringFromRequest returns "" when queryString is false or the request has no query.
// Otherwise, it applies the client or server allowlist. Without an allowlist, the built-in
// obfuscator applies unless DD_TRACE_OBFUSCATION_QUERY_STRING_REGEXP overrides it.
func queryStringFromRequest(r *http.Request, queryString, isClient bool) string {
	if !queryString || r.URL == nil {
		return ""
	}
	opts := []ObfuscateQueryStringOption{skipCollectionCheck}
	if isClient {
		opts = append(opts, withClientAllowlist)
	}
	return ObfuscateQueryString(r.URL.RawQuery, opts...)
}

// filterQueryStringByAllowlist parses a raw query string and returns only the key=value
// pairs whose keys are in the allowlist. It operates on the raw string (splitting on & and =)
// to avoid unnecessary allocations from net/url.ParseQuery.
func filterQueryStringByAllowlist(rawQuery string, allowlist map[string]struct{}) string {
	var b strings.Builder
	for rawQuery != "" {
		// Split on "&" to isolate each key=value pair.
		var pair string
		if before, after, found := strings.Cut(rawQuery, "&"); found {
			pair, rawQuery = before, after
		} else {
			pair, rawQuery = rawQuery, ""
		}
		// Extract the key portion before "=" (or the whole pair if there's no value).
		key, _, _ := strings.Cut(pair, "=")
		if _, ok := allowlist[key]; ok {
			if b.Len() > 0 {
				b.WriteByte('&')
			}
			b.WriteString(pair)
		}
	}
	return b.String()
}

// HeaderTagsFromRequest matches req headers to user-defined list of header tags
// and creates span tags based on the header tag target and the req header value
func HeaderTagsFromRequest(req *http.Request, headerTags instrumentation.HeaderTags) tracer.StartSpanOption {
	var tags []struct {
		key string
		val string
	}

	headerTags.Iter(func(header, tag string) {
		if vs, ok := req.Header[header]; ok {
			tags = append(tags, struct {
				key string
				val string
			}{tag, strings.TrimSpace(strings.Join(vs, ","))})
		}
	})

	return func(cfg *tracer.StartSpanConfig) {
		for _, t := range tags {
			cfg.Tags[t.key] = t.val
		}
	}
}
