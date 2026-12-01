// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package config

import (
	"net/url"

	"github.com/DataDog/dd-trace-go/v2/internal/config/provider"
	"github.com/DataDog/dd-trace-go/v2/internal/env"
)

const otlpProfilesPath = "/v1development/profiles"

// OTLPProfilesEnabled reports whether the profiler should use its experimental
// OTLP exporter instead of the Datadog exporter.
func OTLPProfilesEnabled() bool {
	return env.Get("OTEL_PROFILES_EXPORTER") == "otlp"
}

// OTLPProfilesHTTPConfig resolves the endpoint and headers at profiler startup,
// using the agent address after applying profiler options.
func OTLPProfilesHTTPConfig(agentURL *url.URL) (endpoint string, headers map[string]string) {
	p := provider.NewEnvironment()
	valid := func(value string) bool {
		u, err := url.Parse(value)
		return err == nil && u.Hostname() != "" && (u.Scheme == URLSchemeHTTP || u.Scheme == URLSchemeHTTPS)
	}
	signal, generic := resolveOTLPSetting(p, "OTEL_EXPORTER_OTLP_PROFILES_ENDPOINT", "OTEL_EXPORTER_OTLP_ENDPOINT",
		[]string{env.Get("OTEL_EXPORTER_OTLP_ENDPOINT")}, valid, true)
	headers = resolveOTLPHeaders(
		p.GetMap("OTEL_EXPORTER_OTLP_HEADERS", nil, parseOTLPHeaders),
		p.GetMap("OTEL_EXPORTER_OTLP_PROFILES_HEADERS", nil, parseOTLPHeaders),
	)
	return resolveOTLPSignalURL(signal, resolveOTLPEndpoint(agentURL, generic), otlpProfilesPath, false), headers
}
