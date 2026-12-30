// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package tracer

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	tinternal "github.com/DataDog/dd-trace-go/v2/ddtrace/tracer/internal"
)

func newHTTPTestSpan(spanType string, meta map[string]string, metrics map[string]float64) *Span {
	return &Span{
		spanType: spanType,
		start:    time.Now().UnixNano(),
		duration: int64(50 * time.Millisecond),
		meta:     tinternal.NewSpanMetaFromMap(meta),
		metrics:  metrics,
	}
}

func serverSpanMeta() map[string]string {
	return map[string]string{
		ext.SpanKind:               ext.SpanKindServer,
		ext.HTTPRequestMethod:      "GET",
		ext.URLScheme:              "https",
		ext.HTTPResponseStatusCode: "200",
		ext.HTTPRoute:              "/users/{id}",
	}
}

func clientSpanMeta() map[string]string {
	return map[string]string{
		ext.SpanKind:               ext.SpanKindClient,
		ext.HTTPRequestMethod:      "POST",
		ext.ServerAddress:          "example.com",
		ext.HTTPResponseStatusCode: "201",
	}
}

func TestHTTPSemconvPointSelection(t *testing.T) {
	without := func(meta map[string]string, key string) map[string]string {
		delete(meta, key)
		return meta
	}
	with := func(meta map[string]string, key, value string) map[string]string {
		meta[key] = value
		return meta
	}
	for _, tt := range []struct {
		name string
		span *Span
		want httpSemconvMetric
		ok   bool
	}{
		{"server", newHTTPTestSpan(ext.SpanTypeWeb, serverSpanMeta(), nil), httpServerDuration, true},
		{"client", newHTTPTestSpan(ext.SpanTypeHTTP, clientSpanMeta(), nil), httpClientDuration, true},
		{"inferred proxy", newHTTPTestSpan(ext.SpanTypeWeb, serverSpanMeta(), map[string]float64{"_dd.inferred_span": 1}), 0, false},
		{"no span type", newHTTPTestSpan("", serverSpanMeta(), nil), 0, false},
		{"datadog tags only", newHTTPTestSpan(ext.SpanTypeWeb, with(without(serverSpanMeta(), ext.HTTPRequestMethod), ext.HTTPMethod, "GET"), nil), 0, false},
		{"web client span", newHTTPTestSpan(ext.SpanTypeWeb, clientSpanMeta(), nil), 0, false},
		{"http server span", newHTTPTestSpan(ext.SpanTypeHTTP, serverSpanMeta(), nil), 0, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p, ok := newHTTPSemconvPoint(tt.span)
			require.Equal(t, tt.ok, ok)
			if !tt.ok {
				assert.Nil(t, p)
				return
			}
			assert.Equal(t, tt.want, p.metric)
			assert.Equal(t, tt.span.duration, p.duration)
			assert.Equal(t, tt.span.start+tt.span.duration, p.end)
		})
	}
}

func TestHTTPSemconvPointAttributes(t *testing.T) {
	attrs := func(t *testing.T, s *Span) httpSemconvAttrs {
		p, ok := newHTTPSemconvPoint(s)
		require.True(t, ok)
		return p.attrs
	}
	t.Run("server", func(t *testing.T) {
		meta := serverSpanMeta()
		meta[ext.ServerAddress] = "ignored.example.com"
		got := attrs(t, newHTTPTestSpan(ext.SpanTypeWeb, meta, map[string]float64{ext.ServerPort: 443}))
		assert.Equal(t, httpSemconvAttrs{method: "GET", scheme: "https", route: "/users/{id}", statusCode: 200}, got)
	})
	t.Run("server without route", func(t *testing.T) {
		meta := serverSpanMeta()
		delete(meta, ext.HTTPRoute)
		meta[ext.HTTPEndpoint] = "/users/{param:int}"
		got := attrs(t, newHTTPTestSpan(ext.SpanTypeWeb, meta, nil))
		assert.Equal(t, httpSemconvAttrs{method: "GET", scheme: "https", statusCode: 200}, got)
	})
	t.Run("client", func(t *testing.T) {
		meta := clientSpanMeta()
		meta[ext.URLScheme] = "https"
		got := attrs(t, newHTTPTestSpan(ext.SpanTypeHTTP, meta, map[string]float64{ext.ServerPort: 443}))
		assert.Equal(t, httpSemconvAttrs{method: "POST", address: "example.com", port: 443, statusCode: 201}, got)
	})
	t.Run("client without port", func(t *testing.T) {
		got := attrs(t, newHTTPTestSpan(ext.SpanTypeHTTP, clientSpanMeta(), nil))
		assert.Equal(t, httpSemconvAttrs{method: "POST", address: "example.com", statusCode: 201}, got)
	})
}

func TestHTTPSemconvErrorType(t *testing.T) {
	for _, tt := range []struct {
		name      string
		spanError int32
		errorType string
		want      string
	}{
		{"no error", 0, "500", ""},
		{"status string", 1, "500", "500"},
		{"go type name", 1, "*net.OpError", "*net.OpError"},
		{"other", 1, "", "_OTHER"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			meta := serverSpanMeta()
			if tt.errorType != "" {
				meta[ext.ErrorType] = tt.errorType
			}
			s := newHTTPTestSpan(ext.SpanTypeWeb, meta, nil)
			s.error = tt.spanError
			p, ok := newHTTPSemconvPoint(s)
			require.True(t, ok)
			assert.Equal(t, tt.want, p.attrs.errorType)
		})
	}
}
