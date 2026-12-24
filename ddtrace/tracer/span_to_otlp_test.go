// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package tracer

import (
	"encoding/binary"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tinylib/msgp/msgp"
	otlpcommon "go.opentelemetry.io/proto/otlp/common/v1"
	otlpresource "go.opentelemetry.io/proto/otlp/resource/v1"
	otlptrace "go.opentelemetry.io/proto/otlp/trace/v1"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	tinternal "github.com/DataDog/dd-trace-go/v2/ddtrace/tracer/internal"
	internalconfig "github.com/DataDog/dd-trace-go/v2/internal/config"
	"github.com/DataDog/dd-trace-go/v2/internal/samplernames"
	"github.com/DataDog/dd-trace-go/v2/internal/version"
)

func TestBuildResource(t *testing.T) {
	t.Run("nil config", func(t *testing.T) {
		r := buildResource(nil)
		require.NotNil(t, r)
		assert.Empty(t, r.Attributes)
	})

	t.Run("populated", func(t *testing.T) {
		cfg := internalconfig.CreateNew()
		cfg.SetServiceName("my-service", internalconfig.OriginCode)
		cfg.SetEnv("prod", internalconfig.OriginCode)
		cfg.SetVersion("1.2.3", internalconfig.OriginCode)

		r := buildResource(cfg)
		attrs := keyValuesToMap(r.Attributes)

		assert.Equal(t, "my-service", attrs["service.name"])
		assert.Equal(t, "prod", attrs["deployment.environment.name"])
		assert.Equal(t, "1.2.3", attrs["service.version"])
		assert.Equal(t, "go", attrs["telemetry.sdk.language"])
		assert.Equal(t, "datadog", attrs["telemetry.sdk.name"])
		assert.Equal(t, version.Tag, attrs["telemetry.sdk.version"])
	})

	t.Run("adoption markers", func(t *testing.T) {
		for _, tc := range []struct {
			otelSemantics bool
			want          string
		}{
			{otelSemantics: true, want: "otel"},
			{otelSemantics: false, want: "datadog"},
		} {
			cfg := internalconfig.CreateNew()
			cfg.SetOTelSemanticsEnabled(tc.otelSemantics, internalconfig.OriginCode)

			attrs := keyValuesToMap(buildResource(cfg).Attributes)
			assert.Equal(t, "true", attrs[keySDKOTLPExport])
			assert.Equal(t, tc.want, attrs["datadog.sdk.semantics"])
		}
	})

	t.Run("global tags", func(t *testing.T) {
		cfg := internalconfig.CreateNew()
		cfg.SetServiceName("svc", internalconfig.OriginCode)
		for k, v := range map[string]any{
			"team":            "core",
			"k8s.pod.name":    "pod-1",
			"service":         "other",
			"env":             "prod",
			"version":         "1.0",
			"service.name":    "user-svc",
			"ENV":             "staging",
			"service.version": "2.0",
			"sampling.rate":   0.5,
		} {
			cfg.SetGlobalTag(k, v, internalconfig.OriginCode)
		}

		r := buildResource(cfg)
		attrs := keyValuesToMap(r.Attributes)
		assert.Equal(t, "core", attrs["team"])
		assert.Equal(t, "pod-1", attrs["k8s.pod.name"])
		assert.Equal(t, "svc", attrs["service.name"], "global tags don't override tracer-written attributes")
		for _, k := range []string{"service", "env", "ENV", "version", "service.version", "sampling.rate"} {
			assert.NotContains(t, attrs, k, "ignored (case-insensitively) and non-string tags are skipped")
		}

		var tagKeys []string
		for _, kv := range r.Attributes {
			if kv.Key == "team" || kv.Key == "k8s.pod.name" {
				tagKeys = append(tagKeys, kv.Key)
			}
		}
		assert.Equal(t, []string{"k8s.pod.name", "team"}, tagKeys, "global tags are sorted")
	})

	t.Run("stats computed", func(t *testing.T) {
		cfg := internalconfig.CreateNew()
		cfg.SetOTLPSpanMetricsEnabled(true, internalconfig.OriginCode)
		assert.Equal(t, "true", keyValuesToMap(buildResource(cfg).Attributes)["_dd.stats_computed"])
	})

	t.Run("otel semantics keeps integer keys on spans", func(t *testing.T) {
		for _, otelSemantics := range []bool{true, false} {
			cfg := internalconfig.CreateNew()
			cfg.SetOTelSemanticsEnabled(otelSemantics, internalconfig.OriginCode)
			cfg.SetGlobalTag(ext.ServerPort, "8080", internalconfig.OriginCode)
			resource := buildResource(cfg)

			s := newBasicSpan("op")
			s.meta = tinternal.NewSpanMetaFromMap(map[string]string{ext.ServerPort: "8080"})
			spanAttrs := keyValuesToMap(convertSpanAttributes(s, "", otelSemantics, resourceStringAttrs(resource)))
			resourceAttrs := keyValuesToMap(resource.Attributes)
			if otelSemantics {
				assert.NotContains(t, resourceAttrs, ext.ServerPort)
				assert.Equal(t, int64(8080), spanAttrs[ext.ServerPort])
			} else {
				assert.Equal(t, "8080", resourceAttrs[ext.ServerPort])
				assert.NotContains(t, spanAttrs, ext.ServerPort)
			}
		}
	})

	t.Run("otel semantics omits datadog-only keys", func(t *testing.T) {
		for _, otelSemantics := range []bool{true, false} {
			cfg := internalconfig.CreateNew()
			cfg.SetOTelSemanticsEnabled(otelSemantics, internalconfig.OriginCode)
			for _, k := range []string{ext.SpanKind, ext.ErrorMsg, ext.ErrorStack, ext.ErrorHandlingStack} {
				cfg.SetGlobalTag(k, "v", internalconfig.OriginCode)
			}
			attrs := keyValuesToMap(buildResource(cfg).Attributes)
			for _, k := range []string{ext.SpanKind, ext.ErrorMsg, ext.ErrorStack, ext.ErrorHandlingStack} {
				if otelSemantics {
					assert.NotContains(t, attrs, k)
				} else {
					assert.Equal(t, "v", attrs[k])
				}
			}
		}
	})

	t.Run("span field keys ignored", func(t *testing.T) {
		cfg := internalconfig.CreateNew()
		keys := []string{ext.SpanName, ext.ResourceName, ext.SpanType, ext.Error, ext.ErrorNoStackTrace}
		for _, k := range keys {
			cfg.SetGlobalTag(k, "v", internalconfig.OriginCode)
		}
		attrs := keyValuesToMap(buildResource(cfg).Attributes)
		for _, k := range keys {
			assert.NotContains(t, attrs, k, "the tracer turns %s into a span field, so spans never carry it", k)
		}
	})

	t.Run("optional fields omitted when empty", func(t *testing.T) {
		cfg := internalconfig.CreateNew()
		cfg.SetServiceName("svc", internalconfig.OriginCode)

		r := buildResource(cfg)
		attrs := keyValuesToMap(r.Attributes)

		assert.Equal(t, "svc", attrs["service.name"])
		_, hasEnv := attrs["deployment.environment.name"]
		assert.False(t, hasEnv, "deployment.environment.name should be absent when env is empty")
		_, hasVer := attrs["service.version"]
		assert.False(t, hasVer, "service.version should be absent when version is empty")
	})
}

func TestConvertSpan(t *testing.T) {
	s := newSpan("op", "svc", "my-resource", 100, 200, 50)
	s.start = 1000
	s.duration = 100
	s.meta.Set(ext.SpanKind, ext.SpanKindServer)
	s.meta.Set("meta.key", "meta.val")
	s.metrics["metric.key"] = 42.5
	s.error = 1
	s.meta.Set(ext.ErrorMsg, "something failed")

	otlp := convertSpan(s, "svc", false, nil)
	require.NotNil(t, otlp)

	// DD resource → OTLP name (spec: "resource field must be encoded as the OTLP span's name field")
	assert.Equal(t, "my-resource", otlp.Name)

	assert.Equal(t, uint64(1000), otlp.StartTimeUnixNano)
	assert.Equal(t, uint64(1100), otlp.EndTimeUnixNano)
	assert.Equal(t, otlptrace.Span_SPAN_KIND_SERVER, otlp.Kind)

	// parent_span_id
	assert.Equal(t, uint64(50), binary.BigEndian.Uint64(otlp.ParentSpanId))

	// trace_id and span_id are populated
	assert.Len(t, otlp.TraceId, 16)
	assert.Len(t, otlp.SpanId, 8)
	assert.Equal(t, uint64(100), binary.BigEndian.Uint64(otlp.SpanId))

	// Status
	require.NotNil(t, otlp.Status)
	assert.Equal(t, otlptrace.Status_STATUS_CODE_ERROR, otlp.Status.Code)
	assert.Equal(t, "something failed", otlp.Status.Message)

	// Attributes: meta as strings, metrics as doubles
	attrs := keyValuesToMap(otlp.Attributes)
	assert.Equal(t, "meta.val", attrs["meta.key"])
	assert.Equal(t, 42.5, attrs["metric.key"])
}

func TestConvertSpanExportsHTTPStatusErrorsWithoutStatusDescription(t *testing.T) {
	s := newSpan("http.request", "svc", "POST", 100, 200, 0)
	s.error = 1
	s.meta.Set(ext.SpanKind, ext.SpanKindClient)
	s.meta.Set("http.request.method", "POST")
	s.meta.Set("http.response.status_code", "500")
	s.meta.Set(ext.ErrorType, "500")

	otlp := convertSpan(s, "svc", true, nil)
	require.NotNil(t, otlp)
	assert.Equal(t, "POST", otlp.Name)
	assert.Equal(t, otlptrace.Span_SPAN_KIND_CLIENT, otlp.Kind)
	assert.Equal(t, otlptrace.Status_STATUS_CODE_ERROR, otlp.Status.Code)
	assert.Empty(t, otlp.Status.Message)

	attrs := keyValuesToMap(otlp.Attributes)
	assert.Equal(t, "POST", attrs["http.request.method"])
	assert.Equal(t, int64(500), attrs["http.response.status_code"])
	assert.Equal(t, "500", attrs[ext.ErrorType])
	assert.NotContains(t, attrs, ext.ErrorMsg)
}

func TestConvertSpanPreservesIndependentHTTPErrorStatusDescription(t *testing.T) {
	s := newSpan("http.request", "svc", "POST", 100, 200, 0)
	s.error = 1
	s.meta.Set(ext.HTTPResponseStatusCode, "500")
	s.meta.Set(ext.ErrorType, "500")
	s.meta.Set(ext.ErrorMsg, "upstream rejected request")

	otlp := convertSpan(s, "svc", true, nil)
	require.NotNil(t, otlp)
	assert.Equal(t, otlptrace.Status_STATUS_CODE_ERROR, otlp.Status.Code)
	assert.Equal(t, "upstream rejected request", otlp.Status.Message)
}

func TestConvertSpanPreservesStatusDescriptionForTransportErrors(t *testing.T) {
	s := newSpan("http.request", "svc", "GET", 100, 200, 0)
	s.error = 1
	s.meta.Set(ext.ErrorType, "net.OpError")
	s.meta.Set(ext.ErrorMsg, "connection refused")

	otlp := convertSpan(s, "svc", true, nil)
	require.NotNil(t, otlp)
	assert.Equal(t, otlptrace.Status_STATUS_CODE_ERROR, otlp.Status.Code)
	assert.Equal(t, "connection refused", otlp.Status.Message)
}

func TestConvertSpanParentSpanId(t *testing.T) {
	t.Run("set when parent_id is non-zero", func(t *testing.T) {
		s := newSpan("op", "svc", "res", 100, 200, 50)
		otlp := convertSpan(s, "svc", false, nil)
		require.NotNil(t, otlp.ParentSpanId)
		assert.Equal(t, uint64(50), binary.BigEndian.Uint64(otlp.ParentSpanId))
	})

	t.Run("omitted when parent_id is zero", func(t *testing.T) {
		s := newSpan("op", "svc", "res", 100, 200, 0)
		otlp := convertSpan(s, "svc", false, nil)
		assert.Nil(t, otlp.ParentSpanId, "ParentSpanId must be omitted for root spans")
	})
}

func TestConvertSpanFiltersUnsampled(t *testing.T) {
	tests := []struct {
		name     string
		priority int
		wantNil  bool
	}{
		{"auto-reject", ext.PriorityAutoReject, true},
		{"auto-keep", ext.PriorityAutoKeep, false},
		{"user-keep", ext.PriorityUserKeep, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newSpan("op", "svc", "res", 1, 1, 0)
			s.context.setSamplingPriority(tt.priority, samplernames.Unknown)
			result := convertSpan(s, "svc", false, nil)
			if tt.wantNil {
				assert.Nil(t, result)
			} else {
				assert.NotNil(t, result)
			}
		})
	}
}

func TestConvertSpanPriorityUnset(t *testing.T) {
	s := newSpan("op", "svc", "res", 1, 1, 0)
	// priority is not set — span should be included (not dropped)
	result := convertSpan(s, "", false, nil)
	assert.NotNil(t, result)
}

func TestConvertSpanServiceNameOverride(t *testing.T) {
	t.Run("same as default - no service.name attribute", func(t *testing.T) {
		s := newSpan("op", "my-service", "res", 1, 1, 0)
		otlp := convertSpan(s, "my-service", false, nil)
		require.NotNil(t, otlp)
		attrs := keyValuesToMap(otlp.Attributes)
		_, hasServiceName := attrs["service.name"]
		assert.False(t, hasServiceName)
	})

	t.Run("different from default - service.name attribute added", func(t *testing.T) {
		s := newSpan("op", "other-service", "res", 1, 1, 0)
		otlp := convertSpan(s, "my-service", false, nil)
		require.NotNil(t, otlp)
		attrs := keyValuesToMap(otlp.Attributes)
		assert.Equal(t, "other-service", attrs["service.name"])
	})
}

func TestConvertSpanKind(t *testing.T) {
	tests := []struct {
		dd   string
		want otlptrace.Span_SpanKind
	}{
		{ext.SpanKindInternal, otlptrace.Span_SPAN_KIND_INTERNAL},
		{ext.SpanKindServer, otlptrace.Span_SPAN_KIND_SERVER},
		{ext.SpanKindClient, otlptrace.Span_SPAN_KIND_CLIENT},
		{ext.SpanKindProducer, otlptrace.Span_SPAN_KIND_PRODUCER},
		{ext.SpanKindConsumer, otlptrace.Span_SPAN_KIND_CONSUMER},
		{"", otlptrace.Span_SPAN_KIND_UNSPECIFIED},
		{"unknown", otlptrace.Span_SPAN_KIND_UNSPECIFIED},
	}
	for _, tt := range tests {
		t.Run(tt.dd, func(t *testing.T) {
			got := convertSpanKind(tt.dd)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestConvertSpanStatus(t *testing.T) {
	t.Run("unset", func(t *testing.T) {
		s := newBasicSpan("op")
		s.error = 0
		st := convertSpanStatus(s)
		require.NotNil(t, st)
		assert.Equal(t, otlptrace.Status_STATUS_CODE_UNSET, st.Code)
	})

	t.Run("error", func(t *testing.T) {
		s := newBasicSpan("op")
		s.error = 1
		s.meta = tinternal.NewSpanMetaFromMap(map[string]string{ext.ErrorMsg: "err msg"})
		st := convertSpanStatus(s)
		require.NotNil(t, st)
		assert.Equal(t, otlptrace.Status_STATUS_CODE_ERROR, st.Code)
		assert.Equal(t, "err msg", st.Message)
	})
}

func TestResourceStringAttrs(t *testing.T) {
	r := &otlpresource.Resource{Attributes: []*otlpcommon.KeyValue{
		otlpKeyValue("team", otlpStringValue("core")),
		otlpKeyValue("count", otlpIntValue(3)),
	}}
	assert.Equal(t, map[string]string{"team": "core"}, resourceStringAttrs(r))
}

func TestConvertSpanAttributesSkipsResourceAttrs(t *testing.T) {
	s := newBasicSpan("op")
	s.meta = tinternal.NewSpanMetaFromMap(map[string]string{
		"team":   "core",
		"region": "eu1",
		"tag":    "val",
	})
	s.metrics = map[string]float64{"shard": 3}
	resourceAttrs := map[string]string{"team": "core", "region": "us1", "shard": "3"}

	m := keyValuesToMap(convertSpanAttributes(s, "", false, resourceAttrs))
	assert.NotContains(t, m, "team", "tags carried by the resource with the same value are not repeated")
	assert.Equal(t, "eu1", m["region"], "span values that differ from the resource are kept")
	assert.Equal(t, "val", m["tag"])
	assert.Equal(t, 3.0, m["shard"], "metrics keep their type on the span")
}

func TestConvertSpanAttributes(t *testing.T) {
	s := newBasicSpan("op")
	s.meta = tinternal.NewSpanMetaFromMap(map[string]string{"tag": "val", "env": "test"})
	s.metrics = map[string]float64{"count": 10, "rate": 0.5}

	attrs := convertSpanAttributes(s, "", false, nil)
	m := keyValuesToMap(attrs)
	assert.Equal(t, "val", m["tag"])
	assert.Equal(t, "test", m["env"])
	assert.Equal(t, 10.0, m["count"])
	assert.Equal(t, 0.5, m["rate"])
	assert.Equal(t, "op", m["operation.name"])
	assert.Contains(t, m, "resource.name")
	assert.Contains(t, m, "span.type")
}

// TestConvertSpanAttributesIntEncoding verifies that attributes the OTel semantic
// conventions define as integers are exported as OTLP int, while other numeric
// metrics remain doubles.
func TestConvertSpanAttributesIntEncoding(t *testing.T) {
	s := newBasicSpan("op")
	s.metrics = map[string]float64{
		"http.response.status_code": 200,
		"server.port":               8080,
		"network.peer.port":         54321,
		"http.response.body.size":   1024,
		"custom.metric":             1.5,
	}

	m := keyValuesToMap(convertSpanAttributes(s, "", false, nil))

	assert.Equal(t, int64(200), m["http.response.status_code"])
	assert.Equal(t, int64(8080), m["server.port"])
	assert.Equal(t, int64(54321), m["network.peer.port"])
	assert.Equal(t, int64(1024), m["http.response.body.size"])
	// Non-semconv-int metrics stay doubles.
	assert.Equal(t, 1.5, m["custom.metric"])
}

// TestConvertSpanAttributesEncodesSemanticIntegerMetadataAsOTLPIntegers verifies that semantic
// integer attributes stored as metadata strings are typed during OTLP conversion.
func TestConvertSpanAttributesEncodesSemanticIntegerMetadataAsOTLPIntegers(t *testing.T) {
	s := newBasicSpan("op")
	s.meta = tinternal.NewSpanMetaFromMap(map[string]string{
		"http.response.status_code": "500",
		"server.port":               "8443",
		"http.request.body.size":    "unknown",
	})
	s.metrics = map[string]float64{
		"http.response.status_code": 200,
		"server.port":               9443,
	}

	attrs := convertSpanAttributes(s, "", true, nil)
	m := keyValuesToMap(attrs)
	assert.Equal(t, int64(500), m["http.response.status_code"])
	assert.Equal(t, int64(8443), m["server.port"])
	assert.Equal(t, "unknown", m["http.request.body.size"], "unparsable values remain strings")

	counts := make(map[string]int)
	for _, attr := range attrs {
		counts[attr.Key]++
	}
	assert.Equal(t, 1, counts["http.response.status_code"])
	assert.Equal(t, 1, counts["server.port"])

	legacySpan := newBasicSpan("op")
	legacySpan.meta.Set("http.response.status_code", "500")
	legacy := keyValuesToMap(convertSpanAttributes(legacySpan, "", false, nil))
	assert.Equal(t, "500", legacy["http.response.status_code"], "legacy metadata remains a string")
}

// TestConvertSpanAttributesOtelSemantics verifies that under OTel semantics the OTLP
// exporter omits Datadog-specific attributes while preserving semantic and explicitly
// supplied attributes.
func TestConvertSpanAttributesOtelSemantics(t *testing.T) {
	s := newBasicSpan("op")
	s.meta = tinternal.NewSpanMetaFromMap(map[string]string{
		"http.request.method":  "GET",
		ext.ErrorMsg:           "boom",
		ext.ErrorType:          "*net.OpError",
		"peer.service":         "explicit-peer",
		ext.ErrorStack:         "goroutine 1 ...",
		ext.ErrorHandlingStack: "goroutine 1 ...",
		ext.SpanKind:           ext.SpanKindServer,
	})
	m := keyValuesToMap(convertSpanAttributes(s, "", true, nil))

	// DD-only span-identity, error message/stack, and span.kind attributes are suppressed.
	for _, k := range []string{
		"operation.name", "resource.name", "span.type",
		ext.ErrorMsg, ext.ErrorStack, ext.ErrorHandlingStack, ext.SpanKind,
	} {
		_, ok := m[k]
		assert.Falsef(t, ok, "%q should be suppressed when OTel semantics is enabled", k)
	}

	assert.Equal(t, "GET", m["http.request.method"])
	assert.Equal(t, "*net.OpError", m[ext.ErrorType])
	assert.Equal(t, "explicit-peer", m["peer.service"])
}

func TestConvertSpanAttributesOtelSemanticsFiltersDatadogOnlyMetrics(t *testing.T) {
	keys := []string{ext.ErrorMsg, ext.ErrorStack, ext.ErrorHandlingStack, ext.SpanKind}

	t.Run("metric only", func(t *testing.T) {
		s := newBasicSpan("op")
		for i, key := range keys {
			s.SetTag(key, i+1)
		}

		m := keyValuesToMap(convertSpanAttributes(s, "", true, nil))
		for _, key := range keys {
			assert.NotContains(t, m, key)
		}
	})

	t.Run("metadata and metric", func(t *testing.T) {
		s := newBasicSpan("op")
		s.metrics = make(map[string]float64, len(keys))
		for i, key := range keys {
			s.meta.Set(key, "datadog-only")
			s.metrics[key] = float64(i + 1)
		}

		m := keyValuesToMap(convertSpanAttributes(s, "", true, nil))
		for _, key := range keys {
			assert.NotContains(t, m, key)
		}
	})

	t.Run("Datadog semantics preserve metrics", func(t *testing.T) {
		s := newBasicSpan("op")
		for i, key := range keys {
			s.SetTag(key, i+1)
		}

		m := keyValuesToMap(convertSpanAttributes(s, "", false, nil))
		for i, key := range keys {
			assert.Equal(t, float64(i+1), m[key])
		}
	})
}

func TestConvertSpanAttributesWithMetaStruct(t *testing.T) {
	raw, err := msgp.AppendIntf(nil, map[string]any{"k": "v"})
	require.NoError(t, err)

	for _, otelSemantics := range []bool{false, true} {
		t.Run(fmt.Sprintf("otelSemantics=%t", otelSemantics), func(t *testing.T) {
			s := newBasicSpan("op")
			s.meta.Set("custom", "shadowed-meta")
			s.meta.Set("invalid", "fallback-meta")
			s.meta.Set("nested-typed-nil", "fallback-nested-nil")
			s.metrics = map[string]float64{"raw": 42, "custom": 17}
			s.metaStruct = metaStructMap{
				"custom":                 map[string]any{"nested": []any{"value", true}},
				"raw":                    msgp.Raw(raw),
				"typed-nil":              (*msgp.Raw)(nil),
				"nested-typed-nil":       map[string]any{"x": (*msgp.Raw)(nil)},
				"nested-slice-typed-nil": []any{(*msgp.Raw)(nil)},
				"invalid":                failingMarshaler{},
			}

			rawAttrs := convertSpanAttributes(s, "", otelSemantics, nil)
			seen := make(map[string]int, len(rawAttrs))
			for _, kv := range rawAttrs {
				seen[kv.Key]++
			}
			for key, count := range seen {
				assert.Equal(t, 1, count, "duplicate OTLP attribute key %q", key)
			}

			attrs := keyValuesToMap(rawAttrs)
			assert.Equal(t, "fallback-meta", attrs["invalid"])
			assert.Equal(t, "fallback-nested-nil", attrs["nested-typed-nil"])
			assert.NotContains(t, attrs, "nested-slice-typed-nil")
			assert.Equal(t, raw, attrs["raw"])

			require.IsType(t, []byte(nil), attrs["custom"])
			value, rest, err := msgp.ReadIntfBytes(attrs["custom"].([]byte))
			require.NoError(t, err)
			assert.Empty(t, rest)
			assert.Equal(t, s.metaStruct["custom"], value)

			require.IsType(t, []byte(nil), attrs["typed-nil"])
			nilVal, rest, err := msgp.ReadIntfBytes(attrs["typed-nil"].([]byte))
			require.NoError(t, err)
			assert.Empty(t, rest)
			assert.Nil(t, nilVal)
		})
	}

	for _, otelSemantics := range []bool{false, true} {
		t.Run(fmt.Sprintf("survives max attribute cap/otelSemantics=%t", otelSemantics), func(t *testing.T) {
			s := newBasicSpan("op")
			for i := range maxAttributesCount {
				s.meta.Set(fmt.Sprintf("key-%d", i), "val")
			}
			const (
				appsecReport = `{"triggers":[]}`
				iastReport   = `{"vulnerabilities":[]}`
			)
			s.meta.Set("_dd.appsec.json", appsecReport)
			s.meta.Set("_dd.iast.json", iastReport)
			s.metaStruct = metaStructMap{
				"_dd.stack":         map[string]any{"exploit": []any{}},
				"custom-structured": map[string]any{"k": "v"},
			}

			attrs := convertSpanAttributes(s, "", otelSemantics, nil)
			assert.Len(t, attrs, maxAttributesCount)
			seen := make(map[string]int, len(attrs))
			for _, kv := range attrs {
				seen[kv.Key]++
			}
			for key, count := range seen {
				assert.Equal(t, 1, count, "duplicate OTLP attribute key %q", key)
			}
			m := keyValuesToMap(attrs)
			assert.Contains(t, m, "_dd.stack")
			assert.Equal(t, appsecReport, m["_dd.appsec.json"])
			assert.Equal(t, iastReport, m["_dd.iast.json"])
			assert.NotContains(t, m, "custom-structured")
		})
	}
}

func TestConvertSpanAttributesMaxLimit(t *testing.T) {
	s := newBasicSpan("op")
	for i := range 200 {
		s.meta.Set(fmt.Sprintf("key-%d", i), "val")
	}

	attrs := convertSpanAttributes(s, "other-service", false, nil)
	assert.LessOrEqual(t, len(attrs), maxAttributesCount)
}

// TestConvertSpanAttributesKeepsDatadogKeysOverLimit verifies that the attribute
// limit drops user tags before the keys Datadog ingestion depends on.
func TestConvertSpanAttributesKeepsDatadogKeysOverLimit(t *testing.T) {
	assertUniqueKeys := func(t *testing.T, attrs []*otlpcommon.KeyValue) {
		t.Helper()
		seen := make(map[string]int, len(attrs))
		for _, kv := range attrs {
			seen[kv.Key]++
		}
		for key, count := range seen {
			assert.Equal(t, 1, count, "duplicate OTLP attribute key %q", key)
		}
	}

	t.Run("meta metrics and metaStruct", func(t *testing.T) {
		s := newBasicSpan("op")
		// The user meta keys alone exceed the limit, so meta must keep the Datadog keys too.
		for i := range 200 {
			s.meta.Set(fmt.Sprintf("user-meta-%d", i), "val")
		}
		for i := range 100 {
			s.metrics[fmt.Sprintf("user-metric-%d", i)] = float64(i)
		}
		s.meta.Set("_dd.appsec.json", `{"triggers":[]}`)
		s.meta.Set("_dd.p.dm", "-4")
		s.meta.Set("_dd.both", "shadowed")
		s.meta.Set("_dd.fallback", "plain-fallback")
		s.meta.Set("_dd.resource_dup", "same")
		s.meta.Set("appsec.event", "true")
		s.meta.Set("appsec.blocked", "true")
		s.meta.Set("appsec.events.users.login.success.track", "true")
		s.metrics["_dd.appsec.enabled"] = 1
		s.metrics[keySamplingPriority] = 2
		s.metrics[sampleRateMetricKey] = 0.5
		s.metaStruct = metaStructMap{
			"_dd.stack":         map[string]any{"exploit": []any{}},
			"_dd.custom_struct": map[string]any{"k": "v"},
			"_dd.both":          map[string]any{"structured": true},
			"_dd.fallback":      failingMarshaler{},
			"custom-structured": map[string]any{"drop": true},
		}
		resourceAttrs := map[string]string{"_dd.resource_dup": "same"}

		for _, otelSemantics := range []bool{false, true} {
			t.Run(fmt.Sprintf("otelSemantics=%t", otelSemantics), func(t *testing.T) {
				attrs := convertSpanAttributes(s, "", otelSemantics, resourceAttrs)
				assert.Len(t, attrs, maxAttributesCount)
				assertUniqueKeys(t, attrs)
				m := keyValuesToMap(attrs)
				assert.Equal(t, `{"triggers":[]}`, m["_dd.appsec.json"])
				assert.Equal(t, "-4", m["_dd.p.dm"])
				assert.Equal(t, "true", m["appsec.event"])
				assert.Equal(t, "true", m["appsec.blocked"])
				assert.Equal(t, "true", m["appsec.events.users.login.success.track"])
				assert.Equal(t, 1.0, m["_dd.appsec.enabled"])
				assert.Equal(t, 2.0, m[keySamplingPriority])
				assert.Equal(t, 0.5, m[sampleRateMetricKey])
				assert.Equal(t, "plain-fallback", m["_dd.fallback"])
				assert.NotContains(t, m, "_dd.resource_dup")
				assert.NotContains(t, m, "custom-structured")
				assert.IsType(t, []byte(nil), m["_dd.stack"])
				assert.IsType(t, []byte(nil), m["_dd.custom_struct"])
				require.IsType(t, []byte(nil), m["_dd.both"])
				val, rest, err := msgp.ReadIntfBytes(m["_dd.both"].([]byte))
				require.NoError(t, err)
				assert.Empty(t, rest)
				assert.Equal(t, map[string]any{"structured": true}, val)
			})
		}
	})

	t.Run("more than limit Datadog keys still caps and keeps security and metric priority", func(t *testing.T) {
		s := newBasicSpan("op")
		for i := range 150 {
			s.meta.Set(fmt.Sprintf("_dd.p.k%d", i), "val")
		}
		for i := range 50 {
			s.meta.Set(fmt.Sprintf("user-meta-%d", i), "val")
		}
		s.meta.Set("_dd.appsec.json", `{"triggers":[]}`)
		s.meta.Set("_dd.iast.json", `{"vulnerabilities":[]}`)
		s.metrics[keySamplingPriority] = 2
		s.metrics[sampleRateMetricKey] = 0.25
		s.metrics["_dd.appsec.enabled"] = 1
		s.metaStruct = metaStructMap{
			"_dd.stack": map[string]any{"exploit": []any{}},
		}

		for _, otelSemantics := range []bool{false, true} {
			t.Run(fmt.Sprintf("otelSemantics=%t", otelSemantics), func(t *testing.T) {
				attrs := convertSpanAttributes(s, "", otelSemantics, nil)
				assert.Len(t, attrs, maxAttributesCount)
				assertUniqueKeys(t, attrs)
				m := keyValuesToMap(attrs)
				assert.Equal(t, `{"triggers":[]}`, m["_dd.appsec.json"])
				assert.Equal(t, `{"vulnerabilities":[]}`, m["_dd.iast.json"])
				assert.IsType(t, []byte(nil), m["_dd.stack"])
				assert.Equal(t, 2.0, m[keySamplingPriority])
				assert.Equal(t, 0.25, m[sampleRateMetricKey])
				assert.Equal(t, 1.0, m["_dd.appsec.enabled"])
				for i := range 50 {
					assert.NotContains(t, m, fmt.Sprintf("user-meta-%d", i))
				}
			})
		}
	})

	t.Run("boundary at 128 vs 129 maxAttrs", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			userMeta     int
			wantKeptUser int
		}{
			// 3 fixed + 1 _dd.p.dm + 1 _sampling_priority_v1 + 123 user = 128 (single pass).
			{name: "exact_128", userMeta: 123, wantKeptUser: 123},
			// 3 fixed + 1 _dd.p.dm + 1 _sampling_priority_v1 + 124 user = 129 (two passes).
			{name: "over_129", userMeta: 124, wantKeptUser: 123},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s := newBasicSpan("op")
				for i := range tc.userMeta {
					s.meta.Set(fmt.Sprintf("user-meta-%d", i), "val")
				}
				s.meta.Set("_dd.p.dm", "-4")
				s.metrics[keySamplingPriority] = 2

				attrs := convertSpanAttributes(s, "", false, nil)
				assert.Len(t, attrs, maxAttributesCount)
				assertUniqueKeys(t, attrs)
				m := keyValuesToMap(attrs)
				assert.Equal(t, "-4", m["_dd.p.dm"])
				assert.Equal(t, 2.0, m[keySamplingPriority])
				keptUser := 0
				for i := range tc.userMeta {
					if _, ok := m[fmt.Sprintf("user-meta-%d", i)]; ok {
						keptUser++
					}
				}
				assert.Equal(t, tc.wantKeptUser, keptUser)
			})
		}
	})

	t.Run("pass 2 emits user metrics and metaStruct when room remains", func(t *testing.T) {
		s := newBasicSpan("op")
		s.meta.Set("_dd.p.dm", "-4")
		s.metrics[keySamplingPriority] = 2
		for i := range 40 {
			s.meta.Set(fmt.Sprintf("user-meta-%d", i), "val")
			s.metrics[fmt.Sprintf("user-metric-%d", i)] = float64(i)
		}
		s.metaStruct = make(metaStructMap, 60)
		for i := range 60 {
			s.metaStruct[fmt.Sprintf("user-struct-%d", i)] = map[string]any{"i": i}
		}

		for _, otelSemantics := range []bool{false, true} {
			t.Run(fmt.Sprintf("otelSemantics=%t", otelSemantics), func(t *testing.T) {
				attrs := convertSpanAttributes(s, "", otelSemantics, nil)
				assert.Len(t, attrs, maxAttributesCount)
				assertUniqueKeys(t, attrs)
				m := keyValuesToMap(attrs)
				assert.Equal(t, "-4", m["_dd.p.dm"])
				assert.Equal(t, 2.0, m[keySamplingPriority])
				for i := range 40 {
					assert.Equal(t, "val", m[fmt.Sprintf("user-meta-%d", i)])
					assert.Equal(t, float64(i), m[fmt.Sprintf("user-metric-%d", i)])
				}
				keptStruct := 0
				for i := range 60 {
					if v, ok := m[fmt.Sprintf("user-struct-%d", i)]; ok {
						assert.IsType(t, []byte(nil), v)
						keptStruct++
					}
				}
				fixedAttrs := 3
				if otelSemantics {
					fixedAttrs = 0
				}
				// Remaining slots after fixed attrs, 2 Datadog keys, 40 user meta, 40 user metrics.
				assert.Equal(t, maxAttributesCount-fixedAttrs-2-40-40, keptStruct)
			})
		}
	})
}

func BenchmarkConvertSpanAttributes(b *testing.B) {
	for _, bc := range []struct {
		name  string
		count int
	}{
		{"typical", 20},
		{"large", 200},
	} {
		b.Run(bc.name, func(b *testing.B) {
			s := newBasicSpan("op")
			for i := range bc.count / 2 {
				s.meta.Set(fmt.Sprintf("user-meta-%d", i), "val")
				s.metrics[fmt.Sprintf("user-metric-%d", i)] = float64(i)
			}
			s.meta.Set("_dd.p.dm", "-4")
			s.metrics["_sampling_priority_v1"] = 1
			b.ReportAllocs()
			for b.Loop() {
				convertSpanAttributes(s, "", false, nil)
			}
		})
	}
}

func TestConvertSpanAttributesPriorityOrder(t *testing.T) {
	s := newBasicSpan("op")
	for i := range maxAttributesCount {
		s.meta.Set(fmt.Sprintf("key-%d", i), "val")
	}
	s.metrics = map[string]float64{"should-be-dropped": 1.0}

	attrs := convertSpanAttributes(s, "", false, nil)
	m := keyValuesToMap(attrs)

	assert.Equal(t, "op", m["operation.name"], "operation.name should always be present")
	assert.Contains(t, m, "resource.name", "resource.name should always be present")
	assert.Contains(t, m, "span.type", "span.type should always be present")
	assert.NotContains(t, m, "should-be-dropped", "metrics should be dropped when meta fills the limit")
	assert.Equal(t, maxAttributesCount, len(attrs))
}

func TestConvertSpanAttributesServiceNameOverride(t *testing.T) {
	t.Run("same as default - no attribute", func(t *testing.T) {
		s := newSpan("op", "my-service", "res", 1, 1, 0)
		attrs := convertSpanAttributes(s, "my-service", false, nil)
		m := keyValuesToMap(attrs)
		_, hasServiceName := m["service.name"]
		assert.False(t, hasServiceName, "service.name attribute should be absent when it matches the default")
	})

	t.Run("different from default - attribute added", func(t *testing.T) {
		s := newSpan("op", "other-service", "res", 1, 1, 0)
		attrs := convertSpanAttributes(s, "my-service", false, nil)
		m := keyValuesToMap(attrs)
		assert.Equal(t, "other-service", m["service.name"])
	})
}

func TestConvertMapToOTLPAttributesString(t *testing.T) {
	dd := map[string]string{"k1": "v1", "k2": "v2"}
	otlp := convertMapToOTLPAttributesString(dd)
	require.Len(t, otlp, 2)
	m := keyValuesToMap(otlp)
	assert.Equal(t, "v1", m["k1"])
	assert.Equal(t, "v2", m["k2"])
}

func TestConvertMapToOTLPAttributesString_EmptyNil(t *testing.T) {
	assert.Empty(t, convertMapToOTLPAttributesString(nil))
	assert.Empty(t, convertMapToOTLPAttributesString(map[string]string{}))
}

func TestConvertEvents(t *testing.T) {
	s := newBasicSpan("op")
	s.spanEvents = []spanEvent{
		{
			Name:         "event1",
			TimeUnixNano: 1000,
			Attributes: map[string]*spanEventAttribute{
				"attr1": {Type: spanEventAttributeTypeString, StringValue: "s1"},
			},
		},
		{
			Name:         "event2",
			TimeUnixNano: 2000,
			Attributes:   nil,
		},
	}

	events := convertEvents(s)
	require.Len(t, events, 2)
	assert.Equal(t, "event1", events[0].Name)
	assert.Equal(t, uint64(1000), events[0].TimeUnixNano)
	require.Len(t, events[0].Attributes, 1)
	assert.Equal(t, "attr1", events[0].Attributes[0].Key)
	assert.Equal(t, "s1", events[0].Attributes[0].Value.GetStringValue())

	assert.Equal(t, "event2", events[1].Name)
	assert.Equal(t, uint64(2000), events[1].TimeUnixNano)
	assert.Empty(t, events[1].Attributes)
}

func TestConvertEventAttributes(t *testing.T) {
	dd := map[string]*spanEventAttribute{
		"str":   {Type: spanEventAttributeTypeString, StringValue: "x"},
		"bool":  {Type: spanEventAttributeTypeBool, BoolValue: true},
		"int":   {Type: spanEventAttributeTypeInt, IntValue: -7},
		"float": {Type: spanEventAttributeTypeDouble, DoubleValue: 3.14},
		"arr": {
			Type: spanEventAttributeTypeArray,
			ArrayValue: &spanEventArrayAttribute{
				Values: []*spanEventArrayAttributeValue{
					{Type: spanEventArrayAttributeValueTypeString, StringValue: "elem1"},
					{Type: spanEventArrayAttributeValueTypeInt, IntValue: 99},
				},
			},
		},
	}
	otlp := convertEventAttributes(dd)
	require.Len(t, otlp, 5)

	m := keyValuesToMap(otlp)
	assert.Equal(t, "x", m["str"])
	assert.Equal(t, true, m["bool"])
	assert.Equal(t, int64(-7), m["int"])
	assert.Equal(t, 3.14, m["float"])

	// Array: assert outside keyValuesToMap (it doesn't flatten arrays)
	var arrKV *otlpcommon.KeyValue
	for _, kv := range otlp {
		if kv != nil && kv.Key == "arr" {
			arrKV = kv
			break
		}
	}
	require.NotNil(t, arrKV)
	av := arrKV.Value.GetArrayValue()
	require.NotNil(t, av)
	require.Len(t, av.Values, 2)
	assert.Equal(t, "elem1", av.Values[0].GetStringValue())
	assert.Equal(t, int64(99), av.Values[1].GetIntValue())
}

func TestConvertEventAttributes_NilEmpty(t *testing.T) {
	assert.Empty(t, convertEventAttributes(nil))
	assert.Empty(t, convertEventAttributes(map[string]*spanEventAttribute{}))
}

func TestConvertSpanLinks(t *testing.T) {
	links := []SpanLink{
		{TraceID: 1, SpanID: 10, Attributes: map[string]string{"k": "v"}, Tracestate: "ts", Flags: 1},
		{TraceID: 2, SpanID: 20},
	}
	otlp := convertSpanLinks(links)
	require.Len(t, otlp, 2)
	attrs := keyValuesToMap(otlp[0].Attributes)
	assert.Equal(t, "v", attrs["k"])
	assert.Equal(t, "ts", otlp[0].TraceState)
	assert.Equal(t, uint32(1), otlp[0].Flags)
	assert.Empty(t, otlp[1].Attributes)
}

func TestConvertSpanLinks_EmptyNil(t *testing.T) {
	assert.Empty(t, convertSpanLinks(nil))
	assert.Empty(t, convertSpanLinks([]SpanLink{}))
}

func TestConvertSpanTraceState(t *testing.T) {
	t.Run("regenerated from live span context", func(t *testing.T) {
		s := newSpan("op", "svc", "res", 1, 1, 0)
		s.context.origin = "rum"
		s.context.setSamplingPriority(ext.PriorityUserKeep, samplernames.Manual)
		// The inbound dd= (stale priority/origin) is dropped and rebuilt from
		// the live context; the foreign vendor is preserved.
		setPropagatingTag(s.context, tracestateHeader, "dd=s:1;o:stale,othervendor=abc")

		otlpSpan := convertSpan(s, "svc", false, nil)
		require.NotNil(t, otlpSpan)
		assert.Equal(t, "dd=s:2;o:rum;p:0000000000000001;t.dm:-4,othervendor=abc", otlpSpan.TraceState)
		assert.Equal(t, otlpTraceFlagSampled, otlpSpan.Flags)
	})

	t.Run("regenerated for local root without inbound tracestate", func(t *testing.T) {
		s := newSpan("op", "svc", "res", 1, 1, 0)
		s.context.setSamplingPriority(ext.PriorityAutoKeep, samplernames.Default)

		otlpSpan := convertSpan(s, "svc", false, nil)
		require.NotNil(t, otlpSpan)
		// A locally-started span now carries a regenerated dd= member, matching
		// what wire injection would emit.
		assert.Equal(t, "dd=s:1;p:0000000000000001;t.dm:-0", otlpSpan.TraceState)
	})

	t.Run("empty when trace is nil", func(t *testing.T) {
		s := newSpan("op", "svc", "res", 1, 1, 0)
		s.context.trace = nil

		otlpSpan := convertSpan(s, "svc", false, nil)
		require.NotNil(t, otlpSpan)
		assert.Empty(t, otlpSpan.TraceState)
	})
}

func TestConvertSpanTraceStateOtel(t *testing.T) {
	t.Run("probability decision emits ot=rv;th and sets sampled flag", func(t *testing.T) {
		const tid = uint64(0xfff972474538efff)
		s := newSpan("op", "svc", "res", 1, tid, 0)
		s.context.setSamplingPriority(ext.PriorityAutoKeep, samplernames.AgentRate)
		s.context.trace.setOtelProbability(tid, 0.1)

		otlpSpan := convertSpan(s, "svc", false, nil)
		require.NotNil(t, otlpSpan)
		assert.Contains(t, otlpSpan.TraceState, "ot=rv:ef284ace7a91e1;th:e6666666666668")
		assert.Equal(t, otlpTraceFlagSampled, otlpSpan.Flags)
	})

	t.Run("inherited ot= is forwarded on export", func(t *testing.T) {
		s := newSpan("op", "svc", "res", 1, 1, 0)
		s.context.setSamplingPriority(ext.PriorityAutoKeep, samplernames.Unknown)
		s.context.trace.setOtelUpstream(0xabcdef1234567, true, 0, false, "")

		otlpSpan := convertSpan(s, "svc", false, nil)
		require.NotNil(t, otlpSpan)
		assert.Contains(t, otlpSpan.TraceState, "ot=rv:0abcdef1234567")
	})

	t.Run("malformed inbound ot= is dropped", func(t *testing.T) {
		s := newSpan("op", "svc", "res", 1, 1, 0)
		s.context.setSamplingPriority(ext.PriorityAutoKeep, samplernames.Default)
		// Inbound ot= that was never parsed into managed state must not be
		// re-emitted; only foreign vendors survive.
		setPropagatingTag(s.context, tracestateHeader, "dd=s:1,ot=garbage,othervendor=abc")

		otlpSpan := convertSpan(s, "svc", false, nil)
		require.NotNil(t, otlpSpan)
		assert.NotContains(t, otlpSpan.TraceState, "ot=")
		assert.Contains(t, otlpSpan.TraceState, "othervendor=abc")
	})
}

// keyValuesToMap converts []*otlpcommon.KeyValue into a map for easier assertion.
func keyValuesToMap(kvs []*otlpcommon.KeyValue) map[string]any {
	m := make(map[string]any)
	for _, kv := range kvs {
		if kv == nil || kv.Value == nil {
			continue
		}
		switch v := kv.Value.Value.(type) {
		case *otlpcommon.AnyValue_StringValue:
			m[kv.Key] = v.StringValue
		case *otlpcommon.AnyValue_BytesValue:
			m[kv.Key] = v.BytesValue
		case *otlpcommon.AnyValue_DoubleValue:
			m[kv.Key] = v.DoubleValue
		case *otlpcommon.AnyValue_IntValue:
			m[kv.Key] = v.IntValue
		case *otlpcommon.AnyValue_BoolValue:
			m[kv.Key] = v.BoolValue
		default:
			m[kv.Key] = nil
		}
	}
	return m
}
