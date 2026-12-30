// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package tracer

import (
	"strconv"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
)

type httpSemconvMetric uint8

const (
	httpServerDuration httpSemconvMetric = iota
	httpClientDuration
	httpSemconvMetricCount
)

const (
	keyInferredSpan  = "_dd.inferred_span"
	errorTypeUnknown = "_OTHER"
)

// httpSemconvAttrs holds the attributes of an OTel HTTP semantic-convention
// data point. A zero value means the attribute is absent.
type httpSemconvAttrs struct {
	method, scheme, route, address, errorType string
	port, statusCode                          int
}

type httpSemconvPoint struct {
	metric   httpSemconvMetric
	attrs    httpSemconvAttrs
	duration int64 // nanoseconds
	end      int64 // nanoseconds since the Unix epoch
}

// newHTTPSemconvPoint returns the data point for s, and false when s is not an
// HTTP server or client span tagged with OTel semantic conventions.
//
// +checklocksignore — Post-finish: reads finished span fields during stats computation.
func newHTTPSemconvPoint(s *Span) (*httpSemconvPoint, bool) {
	kind, _ := s.meta.Get(ext.SpanKind)
	var metric httpSemconvMetric
	switch {
	case s.spanType == ext.SpanTypeWeb && kind == ext.SpanKindServer:
		if _, inferred := s.metrics[keyInferredSpan]; inferred {
			return nil, false
		}
		metric = httpServerDuration
	case s.spanType == ext.SpanTypeHTTP && kind == ext.SpanKindClient:
		metric = httpClientDuration
	default:
		return nil, false
	}
	method, _ := s.meta.Get(ext.HTTPRequestMethod)
	if method == "" {
		return nil, false
	}

	attrs := httpSemconvAttrs{method: method}
	status, _ := s.meta.Get(ext.HTTPResponseStatusCode)
	attrs.statusCode, _ = strconv.Atoi(status)
	if metric == httpServerDuration {
		attrs.scheme, _ = s.meta.Get(ext.URLScheme)
		attrs.route, _ = s.meta.Get(ext.HTTPRoute)
	} else {
		attrs.address, _ = s.meta.Get(ext.ServerAddress)
		attrs.port = int(s.metrics[ext.ServerPort])
	}
	if s.error != 0 {
		attrs.errorType, _ = s.meta.Get(ext.ErrorType)
		if attrs.errorType == "" {
			attrs.errorType = errorTypeUnknown
		}
	}
	return &httpSemconvPoint{
		metric:   metric,
		attrs:    attrs,
		duration: s.duration,
		end:      s.start + s.duration,
	}, true
}
