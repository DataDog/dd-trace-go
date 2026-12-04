// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025 Datadog, Inc.

package metric

import (
	"context"
	"os"

	"github.com/DataDog/dd-trace-go/v2/internal"
	"github.com/DataDog/dd-trace-go/v2/internal/env"
	"github.com/DataDog/dd-trace-go/v2/internal/log"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.34.0"
)

const (
	// DD environment variable names
	envDDService             = "DD_SERVICE"
	envDDEnv                 = "DD_ENV"
	envDDVersion             = "DD_VERSION"
	envDDTags                = "DD_TAGS"
	envDDHostname            = "DD_HOSTNAME"
	envDDTraceReportHostname = "DD_TRACE_REPORT_HOSTNAME"
	envDDTraceSourceHostname = "DD_TRACE_SOURCE_HOSTNAME"

	// OTel environment variable names
	envOtelServiceName        = "OTEL_SERVICE_NAME"
	envOtelResourceAttributes = "OTEL_RESOURCE_ATTRIBUTES"

	// OTel resource attribute keys
	deploymentEnvironmentKey     = "deployment.environment"
	deploymentEnvironmentNameKey = string(semconv.DeploymentEnvironmentNameKey)
)

// buildDatadogResource creates an OpenTelemetry resource with Datadog-specific attributes.
// It augments the standard OTel resource with service, environment, version, hostname, and tags
// from DD environment variables, falling back to OTel environment variables when available.
//
// Priority order for each attribute:
//   - service.name: DD_SERVICE → DD_TAGS[service] → OTEL_SERVICE_NAME → OTEL_RESOURCE_ATTRIBUTES[service.name]
//   - deployment.environment.name: DD_ENV → DD_TAGS[env] → OTEL_RESOURCE_ATTRIBUTES[deployment.environment.name]
//     → OTEL_RESOURCE_ATTRIBUTES[deployment.environment]
//   - service.version: DD_VERSION → DD_TAGS[version] → OTEL_RESOURCE_ATTRIBUTES[service.version]
//   - host.name: OTEL_RESOURCE_ATTRIBUTES[host.name] (highest priority, always used if present)
//     → If DD_TRACE_REPORT_HOSTNAME="true": DD_HOSTNAME → detected hostname (os.Hostname())
//     → Otherwise: hostname is NOT added to resource
func buildDatadogResource(ctx context.Context, opts ...resource.Option) (*resource.Resource, error) {
	attrs := []attribute.KeyValue{}

	ddTags := make(map[string]string)
	if ddTagsStr := env.Get(envDDTags); ddTagsStr != "" {
		ddTags = internal.ParseTagString(ddTagsStr)
	}

	otelAttrs := make(map[string]string)
	if otelAttrStr := env.Get(envOtelResourceAttributes); otelAttrStr != "" {
		otelAttrs = parseOtelResourceAttributes(otelAttrStr)
	}

	serviceName := serviceName(ddTags, otelAttrs)
	if serviceName != "" {
		attrs = append(attrs, semconv.ServiceName(serviceName))
	}

	envName := environmentName(ddTags, otelAttrs)
	if envName != "" {
		attrs = append(attrs, semconv.DeploymentEnvironmentNameKey.String(envName))
	}

	version := version(ddTags, otelAttrs)
	if version != "" {
		attrs = append(attrs, semconv.ServiceVersion(version))
	}

	hostname, shouldAddHostname := hostname(otelAttrs)
	if shouldAddHostname && hostname != "" {
		attrs = append(attrs, semconv.HostName(hostname))
	}

	ddCustomKeys := make(map[string]bool)
	for key, val := range ddTags {
		if key == "service" || key == "env" || key == "version" {
			continue
		}
		attrs = append(attrs, attribute.String(key, val))
		ddCustomKeys[key] = true
	}

	if _, ok := otelAttrs[deploymentEnvironmentKey]; ok {
		attrs = append(attrs, attribute.String(deploymentEnvironmentKey, envName))
	}

	excludeKeys := map[string]bool{
		"service.name":               true,
		deploymentEnvironmentKey:     true,
		deploymentEnvironmentNameKey: true,
		"service.version":            true,
		"host.name":                  true,
	}
	for key, val := range otelAttrs {
		if excludeKeys[key] {
			continue
		}
		if ddCustomKeys[key] {
			continue
		}
		attrs = append(attrs, attribute.String(key, val))
	}

	opts = append(opts, resource.WithAttributes(attrs...))

	opts = append(opts, resource.WithTelemetrySDK())

	return resource.New(ctx, opts...)
}

// serviceName returns the service name from environment variables with priority order
func serviceName(ddTags, otelAttrs map[string]string) string {
	if v := env.Get(envDDService); v != "" {
		return v
	}
	if v, ok := ddTags["service"]; ok && v != "" {
		return v
	}
	if v := env.Get(envOtelServiceName); v != "" {
		return v
	}
	if v, ok := otelAttrs["service.name"]; ok && v != "" {
		return v
	}
	return ""
}

// environmentName returns the environment name from environment variables with priority order
func environmentName(ddTags, otelAttrs map[string]string) string {
	if v := env.Get(envDDEnv); v != "" {
		return v
	}
	if v, ok := ddTags["env"]; ok && v != "" {
		return v
	}
	if v, ok := otelAttrs[deploymentEnvironmentNameKey]; ok && v != "" {
		return v
	}
	if v, ok := otelAttrs[deploymentEnvironmentKey]; ok && v != "" {
		return v
	}
	return ""
}

// version returns the version from environment variables with priority order
func version(ddTags, otelAttrs map[string]string) string {
	if v := env.Get(envDDVersion); v != "" {
		return v
	}
	if v, ok := ddTags["version"]; ok && v != "" {
		return v
	}
	if v, ok := otelAttrs["service.version"]; ok && v != "" {
		return v
	}
	return ""
}

// hostname returns the hostname and whether it should be added to resource attributes.
// Returns (hostname, shouldAdd) where:
//   - hostname: the resolved hostname value
//   - shouldAdd: true if hostname should be added to resource, false otherwise
//
// Precedence (per OTel spec):
// 1. OTEL_RESOURCE_ATTRIBUTES[host.name] - ALWAYS wins, even if DD_TRACE_REPORT_HOSTNAME=false
// 2. If DD_TRACE_REPORT_HOSTNAME="true":
//   - Use DD_HOSTNAME if set
//   - Else use detected hostname (os.Hostname)
//
// 3. Otherwise, do NOT add hostname at all
func hostname(otelAttrs map[string]string) (string, bool) {
	if v, ok := otelAttrs["host.name"]; ok && v != "" {
		return v, true
	}

	reportHostname := env.Get(envDDTraceReportHostname)
	if reportHostname != "true" {
		return "", false
	}

	if v := env.Get(envDDHostname); v != "" {
		return v, true
	}

	if hostname, err := os.Hostname(); err == nil && hostname != "" {
		return hostname, true
	} else if err != nil {
		log.Warn("unable to look up hostname: %s", err.Error()) //errtrack:ignore host environment failure
	}

	return "", false
}

// parseOtelResourceAttributes parses OTEL_RESOURCE_ATTRIBUTES string into a map.
// Format: key1=value1,key2=value2
func parseOtelResourceAttributes(str string) map[string]string {
	res := make(map[string]string)
	internal.ForEachStringTag(str, internal.OtelTagsDelimeter, func(key, val string) {
		res[key] = val
	})
	return res
}
