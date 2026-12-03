// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package config

import (
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOTLPProfilesHTTPConfig(t *testing.T) {
	for _, tc := range []struct {
		name, agent, signal, generic, want string
	}{
		{name: "explicit", signal: "https://custom.example/exact?option=1", generic: "http://collector:4318", want: "https://custom.example/exact?option=1"},
		{name: "explicit root", signal: "http://collector:4318", want: "http://collector:4318"},
		{name: "generic prefix", generic: "https://collector:4318/prefix/", want: "https://collector:4318/prefix/v1development/profiles"},
		{name: "invalid signal", signal: "http:/no-host", generic: "http://collector:4318", want: "http://collector:4318/v1development/profiles"},
		{name: "agent host", agent: "https://agent.example:8126/custom", generic: "grpc://collector:4317", want: "http://agent.example:4318/v1development/profiles"},
		{name: "IPv6 agent", agent: "http://[::1]:8126", want: "http://[::1]:4318/v1development/profiles"},
		{name: "agent unix socket", agent: "unix:///var/run/datadog/apm.socket", want: "http://localhost:4318/v1development/profiles"},
		{name: "default", want: "http://localhost:4318/v1development/profiles"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OTEL_EXPORTER_OTLP_PROFILES_ENDPOINT", tc.signal)
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", tc.generic)
			agent, err := url.Parse(tc.agent)
			require.NoError(t, err)
			endpoint, _ := OTLPProfilesHTTPConfig(agent)
			require.Equal(t, tc.want, endpoint)
		})
	}
}

func TestOTLPProfilesHeaders(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "Authorization=Bearer%20generic,X-Tenant=example")
	t.Setenv("OTEL_EXPORTER_OTLP_PROFILES_HEADERS", "Authorization=Bearer%20profiles")
	_, headers := OTLPProfilesHTTPConfig(nil)
	require.Equal(t, map[string]string{"Authorization": "Bearer profiles"}, headers)
	t.Setenv("OTEL_EXPORTER_OTLP_PROFILES_HEADERS", "")
	_, headers = OTLPProfilesHTTPConfig(nil)
	require.Equal(t, map[string]string{"Authorization": "Bearer generic", "X-Tenant": "example"}, headers)
}
