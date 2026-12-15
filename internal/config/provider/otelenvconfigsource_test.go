// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025 Datadog, Inc.

package provider

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/DataDog/dd-trace-go/v2/internal/log"
	"github.com/DataDog/dd-trace-go/v2/internal/telemetry"
	"github.com/DataDog/dd-trace-go/v2/internal/telemetry/telemetrytest"
)

func TestOtelEnvConfigSource(t *testing.T) {
	t.Run("maps OTEL_SERVICE_NAME to service", func(t *testing.T) {
		t.Setenv("OTEL_SERVICE_NAME", "my-service")
		source := &otelEnvConfigSource{}
		v := source.get("service")
		assert.Equal(t, "my-service", v)
	})

	t.Run("maps OTEL_SERVICE_NAME with DD_SERVICE key", func(t *testing.T) {
		t.Setenv("OTEL_SERVICE_NAME", "my-service")
		source := &otelEnvConfigSource{}
		v := source.get("DD_SERVICE")
		assert.Equal(t, "my-service", v)
	})

	t.Run("returns empty when only DD var is set", func(t *testing.T) {
		t.Setenv("DD_SERVICE", "my-service")
		source := &otelEnvConfigSource{}
		v := source.get("service")
		assert.Equal(t, "", v, "otelEnvConfigSource should not read DD vars directly")
	})

	t.Run("maps OTEL_TRACES_SAMPLER to sample rate", func(t *testing.T) {
		t.Setenv("OTEL_TRACES_SAMPLER", "parentbased_always_on")
		source := &otelEnvConfigSource{}
		v := source.get("DD_TRACE_SAMPLE_RATE")
		assert.Equal(t, "1.0", v)
	})

	t.Run("maps OTEL_TRACES_SAMPLER with sampler arg", func(t *testing.T) {
		t.Setenv("OTEL_TRACES_SAMPLER", "parentbased_traceidratio")
		t.Setenv("OTEL_TRACES_SAMPLER_ARG", "0.5")
		source := &otelEnvConfigSource{}
		v := source.get("DD_TRACE_SAMPLE_RATE")
		assert.Equal(t, "0.5", v)
	})

	t.Run("maps OTEL_LOG_LEVEL=debug to DD_TRACE_DEBUG=true", func(t *testing.T) {
		t.Setenv("OTEL_LOG_LEVEL", "debug")
		source := &otelEnvConfigSource{}
		v := source.get("DD_TRACE_DEBUG")
		assert.Equal(t, "true", v)
	})

	t.Run("maps OTEL_LOG_LEVEL above debug to DD_TRACE_DEBUG=false", func(t *testing.T) {
		for _, level := range []string{"info", "warn", "error", "ERROR"} {
			t.Run(level, func(t *testing.T) {
				telemetryClient := new(telemetrytest.RecordClient)
				defer telemetry.MockClient(telemetryClient)()

				t.Setenv("OTEL_LOG_LEVEL", level)
				source := &otelEnvConfigSource{}
				v := source.get("DD_TRACE_DEBUG")

				assert.Equal(t, "false", v)
				assert.Zero(t, telemetryClient.Count(telemetry.NamespaceTracers, "otel.env.invalid", []string{"config_datadog:dd_trace_debug", "config_opentelemetry:otel_log_level"}).Get())
			})
		}
	})

	t.Run("warns with the winning DD key when both are set", func(t *testing.T) {
		rl := new(log.RecordLogger)
		defer log.UseLogger(rl)()
		t.Setenv("OTEL_LOG_LEVEL", "error")
		t.Setenv("DD_TRACE_DEBUG", "true")
		source := &otelEnvConfigSource{}
		source.get("DD_TRACE_DEBUG")

		logs := rl.Logs()
		if assert.Len(t, logs, 1) {
			assert.Contains(t, logs[0], `Both "OTEL_LOG_LEVEL" and "DD_TRACE_DEBUG" are set, using DD_TRACE_DEBUG=true`)
		}
	})

	t.Run("returns empty for invalid OTEL_LOG_LEVEL", func(t *testing.T) {
		telemetryClient := new(telemetrytest.RecordClient)
		defer telemetry.MockClient(telemetryClient)()

		t.Setenv("OTEL_LOG_LEVEL", "invalid")
		source := &otelEnvConfigSource{}
		v := source.get("DD_TRACE_DEBUG")

		assert.Equal(t, "", v)
		assert.NotZero(t, telemetryClient.Count(telemetry.NamespaceTracers, "otel.env.invalid", []string{"config_datadog:dd_trace_debug", "config_opentelemetry:otel_log_level"}).Get())
	})

	t.Run("maps OTEL_TRACES_EXPORTER=none to DD_TRACE_ENABLED=false", func(t *testing.T) {
		t.Setenv("OTEL_TRACES_EXPORTER", "none")
		source := &otelEnvConfigSource{}
		v := source.get("DD_TRACE_ENABLED")
		assert.Equal(t, "false", v)
	})

	t.Run("returns empty for invalid OTEL_TRACES_EXPORTER", func(t *testing.T) {
		telemetryClient := new(telemetrytest.RecordClient)
		defer telemetry.MockClient(telemetryClient)()

		t.Setenv("OTEL_TRACES_EXPORTER", "jaeger")
		source := &otelEnvConfigSource{}
		v := source.get("DD_TRACE_ENABLED")

		assert.Equal(t, "", v)
		assert.NotZero(t, telemetryClient.Count(telemetry.NamespaceTracers, "otel.env.invalid", []string{"config_datadog:dd_trace_enabled", "config_opentelemetry:otel_traces_exporter"}).Get())
	})

	t.Run("maps OTEL_SDK_DISABLED=true to DD_TRACE_ENABLED=false", func(t *testing.T) {
		t.Setenv("OTEL_SDK_DISABLED", "true")
		source := &otelEnvConfigSource{}
		v := source.get("DD_TRACE_ENABLED")
		assert.Equal(t, "false", v)
	})

	t.Run("OTEL_SDK_DISABLED accepts strconv.ParseBool true values", func(t *testing.T) {
		for _, v := range []string{"TRUE", "True", "1", "t"} {
			t.Setenv("OTEL_SDK_DISABLED", v)
			source := &otelEnvConfigSource{}
			assert.Equal(t, "false", source.get("DD_TRACE_ENABLED"), "OTEL_SDK_DISABLED=%s", v)
		}
	})

	t.Run("OTEL_SDK_DISABLED=false does not set DD_TRACE_ENABLED", func(t *testing.T) {
		t.Setenv("OTEL_SDK_DISABLED", "false")
		source := &otelEnvConfigSource{}
		v := source.get("DD_TRACE_ENABLED")
		assert.Equal(t, "", v)
	})

	t.Run("OTEL_SDK_DISABLED=true takes precedence over OTEL_TRACES_EXPORTER", func(t *testing.T) {
		t.Setenv("OTEL_SDK_DISABLED", "true")
		t.Setenv("OTEL_TRACES_EXPORTER", "otlp")
		source := &otelEnvConfigSource{}
		v := source.get("DD_TRACE_ENABLED")
		assert.Equal(t, "false", v)
	})

	t.Run("OTEL_SDK_DISABLED=false falls through to OTEL_TRACES_EXPORTER", func(t *testing.T) {
		t.Setenv("OTEL_SDK_DISABLED", "false")
		t.Setenv("OTEL_TRACES_EXPORTER", "none")
		source := &otelEnvConfigSource{}
		v := source.get("DD_TRACE_ENABLED")
		assert.Equal(t, "false", v)
	})

	t.Run("OTEL_SDK_DISABLED=false with DD_TRACE_ENABLED does not report hiding", func(t *testing.T) {
		telemetryClient := new(telemetrytest.RecordClient)
		defer telemetry.MockClient(telemetryClient)()

		t.Setenv("OTEL_SDK_DISABLED", "false")
		t.Setenv("DD_TRACE_ENABLED", "true")
		source := &otelEnvConfigSource{}
		source.get("DD_TRACE_ENABLED")

		assert.Zero(t, telemetryClient.Count(telemetry.NamespaceTracers, "otel.env.hiding", []string{"config_datadog:dd_trace_enabled", "config_opentelemetry:otel_sdk_disabled"}).Get())
	})

	t.Run("invalid OTEL value with DD value reports hiding and invalid", func(t *testing.T) {
		telemetryClient := new(telemetrytest.RecordClient)
		defer telemetry.MockClient(telemetryClient)()

		t.Setenv("OTEL_SDK_DISABLED", "maybe")
		t.Setenv("DD_TRACE_ENABLED", "true")
		source := &otelEnvConfigSource{}
		source.get("DD_TRACE_ENABLED")

		tags := []string{"config_datadog:dd_trace_enabled", "config_opentelemetry:otel_sdk_disabled"}
		assert.NotZero(t, telemetryClient.Count(telemetry.NamespaceTracers, "otel.env.hiding", tags).Get())
		assert.NotZero(t, telemetryClient.Count(telemetry.NamespaceTracers, "otel.env.invalid", tags).Get())
	})

	t.Run("OTEL_SDK_DISABLED=true with DD_TRACE_ENABLED reports hiding", func(t *testing.T) {
		telemetryClient := new(telemetrytest.RecordClient)
		defer telemetry.MockClient(telemetryClient)()

		t.Setenv("OTEL_SDK_DISABLED", "true")
		t.Setenv("DD_TRACE_ENABLED", "true")
		source := &otelEnvConfigSource{}
		source.get("DD_TRACE_ENABLED")

		assert.NotZero(t, telemetryClient.Count(telemetry.NamespaceTracers, "otel.env.hiding", []string{"config_datadog:dd_trace_enabled", "config_opentelemetry:otel_sdk_disabled"}).Get())
	})

	t.Run("returns empty for invalid OTEL_SDK_DISABLED", func(t *testing.T) {
		telemetryClient := new(telemetrytest.RecordClient)
		defer telemetry.MockClient(telemetryClient)()

		t.Setenv("OTEL_SDK_DISABLED", "maybe")
		source := &otelEnvConfigSource{}
		v := source.get("DD_TRACE_ENABLED")

		assert.Equal(t, "", v)
		assert.NotZero(t, telemetryClient.Count(telemetry.NamespaceTracers, "otel.env.invalid", []string{"config_datadog:dd_trace_enabled", "config_opentelemetry:otel_sdk_disabled"}).Get())
	})

	t.Run("maps OTEL_METRICS_EXPORTER=none to DD_RUNTIME_METRICS_ENABLED=false", func(t *testing.T) {
		t.Setenv("OTEL_METRICS_EXPORTER", "none")
		source := &otelEnvConfigSource{}
		v := source.get("DD_RUNTIME_METRICS_ENABLED")
		assert.Equal(t, "false", v)
	})

	t.Run("OTEL_METRICS_EXPORTER=otlp does not flag DD_RUNTIME_METRICS_ENABLED as unsupported", func(t *testing.T) {
		// otlp is a valid exporter; it must not produce a "not supported" warning/telemetry
		// for the DD_RUNTIME_METRICS_ENABLED mapping, nor set a value.
		telemetryClient := new(telemetrytest.RecordClient)
		defer telemetry.MockClient(telemetryClient)()

		t.Setenv("OTEL_METRICS_EXPORTER", "otlp")
		source := &otelEnvConfigSource{}
		v := source.get("DD_RUNTIME_METRICS_ENABLED")
		assert.Equal(t, "", v)
		assert.Zero(t, telemetryClient.Count(telemetry.NamespaceTracers, "otel.env.invalid", []string{"config_datadog:dd_runtime_metrics_enabled", "config_opentelemetry:otel_metrics_exporter"}).Get())
	})

	t.Run("maps OTEL_METRICS_EXPORTER=none to DD_METRICS_OTEL_ENABLED=false", func(t *testing.T) {
		t.Setenv("OTEL_METRICS_EXPORTER", "none")
		source := &otelEnvConfigSource{}
		v := source.get("DD_METRICS_OTEL_ENABLED")
		assert.Equal(t, "false", v)
	})

	t.Run("OTEL_METRICS_EXPORTER=otlp does not enable DD_METRICS_OTEL_ENABLED (opt-in)", func(t *testing.T) {
		// OTel runtime metrics are opt-in: only DD_METRICS_OTEL_ENABLED=true enables them.
		// The exporter being otlp must not flip enablement on its own.
		t.Setenv("OTEL_METRICS_EXPORTER", "otlp")
		source := &otelEnvConfigSource{}
		v := source.get("DD_METRICS_OTEL_ENABLED")
		assert.Equal(t, "", v)
	})

	t.Run("maps OTEL_PROPAGATORS to DD_TRACE_PROPAGATION_STYLE", func(t *testing.T) {
		t.Setenv("OTEL_PROPAGATORS", "tracecontext,b3")
		source := &otelEnvConfigSource{}
		v := source.get("DD_TRACE_PROPAGATION_STYLE")
		assert.Equal(t, "tracecontext,b3 single header", v)
	})

	t.Run("maps OTEL_RESOURCE_ATTRIBUTES to DD_TAGS", func(t *testing.T) {
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "service.name=my-service,deployment.environment=prod,custom.key=value")
		source := &otelEnvConfigSource{}
		v := source.get("DD_TAGS")

		assert.Contains(t, v, "service:my-service")
		assert.Contains(t, v, "env:prod")
		assert.Contains(t, v, "custom.key:value")
	})

	t.Run("discards OTEL_RESOURCE_ATTRIBUTES with a member missing '='", func(t *testing.T) {
		rl := new(log.RecordLogger)
		defer log.UseLogger(rl)()
		telemetryClient := new(telemetrytest.RecordClient)
		defer telemetry.MockClient(telemetryClient)()

		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "resource.test=discarded,invalid")
		source := &otelEnvConfigSource{}
		v := source.get("DD_TAGS")

		assert.Equal(t, "", v)
		logs := rl.Logs()
		if assert.Len(t, logs, 1) {
			assert.Contains(t, logs[0], "OTEL_RESOURCE_ATTRIBUTES")
			assert.Contains(t, logs[0], `"invalid"`)
		}
		assert.NotZero(t, telemetryClient.Count(telemetry.NamespaceTracers, "otel.env.invalid", []string{"config_datadog:dd_tags", "config_opentelemetry:otel_resource_attributes"}).Get())
	})

	t.Run("discards OTEL_RESOURCE_ATTRIBUTES with an empty key", func(t *testing.T) {
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "=value,resource.test=x")
		source := &otelEnvConfigSource{}
		assert.Equal(t, "", source.get("DD_TAGS"))
	})

	t.Run("discards reserved attributes too", func(t *testing.T) {
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "service.name=svc,invalid")
		source := &otelEnvConfigSource{}
		assert.Equal(t, "", source.get("DD_TAGS"))
	})

	t.Run("keeps empty values and skips empty members", func(t *testing.T) {
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "a=,b=c,")
		source := &otelEnvConfigSource{}
		assert.Equal(t, "a:,b:c", source.get("DD_TAGS"))
	})

	t.Run("keeps space-separated members", func(t *testing.T) {
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "a=b c=d")
		source := &otelEnvConfigSource{}
		assert.Equal(t, "a:b,c:d", source.get("DD_TAGS"))
	})

	t.Run("discards a space inside a value when there is no comma", func(t *testing.T) {
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "service.name=my app")
		source := &otelEnvConfigSource{}
		assert.Equal(t, "", source.get("DD_TAGS"))
	})

	t.Run("decodes percent-encoded separators in a value", func(t *testing.T) {
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "resource.test=comma%2Cequals%3Dvalue")
		source := &otelEnvConfigSource{}

		assert.Equal(t, map[string]string{"resource.test": "comma,equals=value"}, source.tags("DD_TAGS"))
	})

	t.Run("decodes a percent-encoded space", func(t *testing.T) {
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "k=hello%20world")
		source := &otelEnvConfigSource{}

		assert.Equal(t, map[string]string{"k": "hello world"}, source.tags("DD_TAGS"))
	})

	t.Run("decodes a percent-encoded ':' in a key", func(t *testing.T) {
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "a%3Ab=v")
		source := &otelEnvConfigSource{}

		assert.Equal(t, map[string]string{"a:b": "v"}, source.tags("DD_TAGS"))
	})

	t.Run("decodes a percent-encoded '=' in a key", func(t *testing.T) {
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "a%3Db=v")
		source := &otelEnvConfigSource{}

		assert.Equal(t, map[string]string{"a=b": "v"}, source.tags("DD_TAGS"))
	})

	t.Run("decodes UTF-8 sequences", func(t *testing.T) {
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "k=caf%C3%A9")
		source := &otelEnvConfigSource{}

		assert.Equal(t, map[string]string{"k": "café"}, source.tags("DD_TAGS"))
	})

	t.Run("keeps '+' as is", func(t *testing.T) {
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "version=1.0+build")
		source := &otelEnvConfigSource{}

		assert.Equal(t, map[string]string{"version": "1.0+build"}, source.tags("DD_TAGS"))
	})

	t.Run("does not trim after decoding", func(t *testing.T) {
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "k=%20x%20")
		source := &otelEnvConfigSource{}

		assert.Equal(t, map[string]string{"k": " x "}, source.tags("DD_TAGS"))
	})

	t.Run("decodes a reserved key", func(t *testing.T) {
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "service%2Ename=x")
		source := &otelEnvConfigSource{}

		assert.Equal(t, map[string]string{"service": "x"}, source.tags("DD_TAGS"))
	})

	t.Run("splits on spaces when there is no comma, even with an encoded comma", func(t *testing.T) {
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "a=x%2Cy b=z")
		source := &otelEnvConfigSource{}

		assert.Equal(t, map[string]string{"a": "x,y", "b": "z"}, source.tags("DD_TAGS"))
	})

	t.Run("keeps the DD_TAGS string unchanged without percent sequences", func(t *testing.T) {
		v, err := mapDDTags("service.name=svc,deployment.environment=prod,custom.key=value")

		assert.NoError(t, err)
		assert.Equal(t, "env:prod,service:svc,custom.key:value", v)
	})

	t.Run("rejects an invalid percent-encoding", func(t *testing.T) {
		for _, attributes := range []string{"k=%ZZ", "k=%4", "k=50%", "discount=50%", "%ZZ=v", "k=caf%E9", "%FF=v", "%20=v"} {
			_, err := mapDDTags(attributes)

			if assert.Error(t, err, attributes) {
				assert.Contains(t, err.Error(), "OTEL_RESOURCE_ATTRIBUTES", attributes)
				assert.Contains(t, err.Error(), `"`+attributes+`"`, attributes)
			}
		}
	})

	t.Run("reports malformed and undecodable members in one error", func(t *testing.T) {
		_, err := mapDDTags("a=b,first,k=%ZZ")

		if assert.Error(t, err) {
			assert.Contains(t, err.Error(), `"first"`)
			assert.Contains(t, err.Error(), `"k=%ZZ"`)
		}
	})

	t.Run("discards OTEL_RESOURCE_ATTRIBUTES with an unencoded '%'", func(t *testing.T) {
		rl := new(log.RecordLogger)
		defer log.UseLogger(rl)()
		telemetryClient := new(telemetrytest.RecordClient)
		defer telemetry.MockClient(telemetryClient)()

		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "service.name=svc,discount=50%")
		source := &otelEnvConfigSource{}
		v := source.get("DD_TAGS")

		assert.Equal(t, "", v)
		logs := rl.Logs()
		if assert.Len(t, logs, 1) {
			assert.Contains(t, logs[0], "OTEL_RESOURCE_ATTRIBUTES")
			assert.Contains(t, logs[0], `"discount=50%"`)
		}
		invalid := telemetryClient.Count(telemetry.NamespaceTracers, "otel.env.invalid", []string{"config_datadog:dd_tags", "config_opentelemetry:otel_resource_attributes"})
		assert.EqualValues(t, 1, invalid.Get())
	})

	t.Run("tags returns the reserved keys and the other keys", func(t *testing.T) {
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "service.name=s,service.version=1,deployment.environment=e,custom.key=v")
		source := &otelEnvConfigSource{}

		assert.Equal(t, map[string]string{"service": "s", "version": "1", "env": "e", "custom.key": "v"}, source.tags("DD_TAGS"))
	})

	t.Run("tags keeps the last duplicate", func(t *testing.T) {
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "service.name=a,service=b")
		source := &otelEnvConfigSource{}

		assert.Equal(t, map[string]string{"service": "b"}, source.tags("DD_TAGS"))
	})

	t.Run("tags keeps a ':' in a key", func(t *testing.T) {
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "a:b=v")
		source := &otelEnvConfigSource{}

		assert.Equal(t, map[string]string{"a:b": "v"}, source.tags("DD_TAGS"))
	})

	t.Run("tags returns nil for another key", func(t *testing.T) {
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "a=b")
		source := &otelEnvConfigSource{}

		assert.Nil(t, source.tags("DD_SERVICE"))
	})

	t.Run("reports every malformed member in one error", func(t *testing.T) {
		_, err := mapDDTags("a=b,first,=value,second")

		if assert.Error(t, err) {
			assert.Contains(t, err.Error(), `"first"`)
			assert.Contains(t, err.Error(), `"=value"`)
			assert.Contains(t, err.Error(), `"second"`)
		}
	})

	t.Run("trims whitespace around '='", func(t *testing.T) {
		v, err := mapDDTags(" a = b ,c= d")

		assert.NoError(t, err)
		assert.Equal(t, "a:b,c:d", v)
	})

	t.Run("maps deployment environment aliases", func(t *testing.T) {
		for attributes, want := range map[string]string{
			"deployment.environment=legacy":                                      "env:legacy",
			"deployment.environment=legacy,deployment.environment.name=stable":   "env:stable",
			"deployment.environment.name=stable,deployment.environment=legacy":   "env:stable",
			"deployment.environment.name=old,deployment.environment.name=stable": "env:stable",
			"deployment.environment.name=,deployment.environment=legacy":         "env:legacy",
		} {
			v, err := mapDDTags(attributes)
			assert.NoError(t, err)
			assert.Equal(t, want, v, attributes)
		}
	})

	t.Run("returns empty for unsupported key", func(t *testing.T) {
		t.Setenv("OTEL_SERVICE_NAME", "my-service")
		source := &otelEnvConfigSource{}
		v := source.get("UNSUPPORTED_KEY")
		assert.Equal(t, "", v)
	})

	t.Run("returns empty when OTEL var not set", func(t *testing.T) {
		source := &otelEnvConfigSource{}
		v := source.get("DD_SERVICE")
		assert.Equal(t, "", v)
	})

	t.Run("origin returns OriginEnvVar", func(t *testing.T) {
		source := &otelEnvConfigSource{}
		assert.Equal(t, telemetry.OriginEnvVar, source.origin())
	})
}
