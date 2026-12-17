// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestConfigInputDeclarations(t *testing.T) {
	cfg := &supportedConfiguration{SupportedConfigurations: map[string][]configurationImplementation{
		"OTEL_EXPORTER_OTLP_ENDPOINT": {{Type: "string", InternalInputName: "otlpEndpoint", InternalInputType: "key"}},
		"OTEL_EXPORTER_OTLP_PROTOCOL": {{Type: "string", InternalInputName: "genericOTLPProtocol", InternalInputType: "key-and-default"}},
		"OTEL_EXPORTER_OTLP_TIMEOUT":  {{Type: "int", InternalInputName: "genericOTLPTimeoutMillis", InternalInputType: "key-and-default"}},
		"DD_LOGS_OTEL_ENABLED":        {{Type: "boolean", InternalInputName: "logsOTelEnabled", InternalInputType: "key-and-default"}},
		"DD_TRACE_PROPAGATION_STYLE_INJECT": {{
			Type: "array", InternalInputName: "propagationStyleInject", InternalInputType: "key-and-default",
			ConfigurationNames: []string{"tracePropagationStyle.inject"},
		}},
	}}
	var settings map[string]compiledSetting
	if err := json.Unmarshal([]byte(`{
		"OTEL_EXPORTER_OTLP_ENDPOINT":{"name":"OTEL_EXPORTER_OTLP_ENDPOINT","resolved":{"value":{"value":"http://localhost:4318"}}},
		"OTEL_EXPORTER_OTLP_PROTOCOL":{"name":"OTEL_EXPORTER_OTLP_PROTOCOL","resolved":{"value":{"value":"http/protobuf"}}},
		"OTEL_EXPORTER_OTLP_TIMEOUT":{"name":"OTEL_EXPORTER_OTLP_TIMEOUT","resolved":{"value":{"value":15000}}},
		"DD_LOGS_OTEL_ENABLED":{"name":"DD_LOGS_OTEL_ENABLED","resolved":{"value":{"value":false}}},
		"DD_TRACE_PROPAGATION_STYLE_INJECT":{"name":"DD_TRACE_PROPAGATION_STYLE_INJECT","resolved":{"value":{"value":[
			{"kind":"string","value":"tracecontext"},{"kind":"string","value":"baggage"}
		]}}}
	}`), &settings); err != nil {
		t.Fatal(err)
	}
	keys := []string{"DD_LOGS_OTEL_ENABLED", "DD_TRACE_PROPAGATION_STYLE_INJECT", "OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_PROTOCOL", "OTEL_EXPORTER_OTLP_TIMEOUT"}

	generated, err := configInitializers(cfg, settings, keys)
	if err != nil {
		t.Fatal(err)
	}
	var source bytes.Buffer
	if err := generated.Render(&source); err != nil {
		t.Fatal(err)
	}
	for _, declaration := range []string{
		`const otlpEndpointKey = "OTEL_EXPORTER_OTLP_ENDPOINT"`,
		`const defaultGenericOTLPProtocol = "http/protobuf"`,
		"const defaultGenericOTLPTimeoutMillis = int64(15000)",
		"const defaultLogsOTelEnabled = false",
		`const propagationStyleInjectKey = "DD_TRACE_PROPAGATION_STYLE_INJECT"`,
		`var defaultPropagationStyleInject = []string{"tracecontext", "baggage"}`,
	} {
		if !strings.Contains(source.String(), declaration) {
			t.Errorf("missing %q from generated source:\n%s", declaration, source.String())
		}
	}
	if strings.Contains(source.String(), "http://localhost:4318") {
		t.Fatalf("key-only binding emitted its catalog default:\n%s", source.String())
	}

	t.Run("duplicate default", func(t *testing.T) {
		const genericKey = "OTEL_EXPORTER_OTLP_TIMEOUT"
		const readerKey = "OTEL_BLRP_EXPORT_TIMEOUT"
		reader := settings[genericKey]
		reader.Name = readerKey
		settings[readerKey] = reader
		cfg.SupportedConfigurations[readerKey] = []configurationImplementation{
			{Type: "int", InternalInputName: "genericOTLPTimeoutMillis"},
		}

		for _, order := range [][]string{{genericKey, readerKey}, {readerKey, genericKey}} {
			_, err := configInitializers(cfg, settings, order)
			want := fmt.Sprintf("Config binding defaultGenericOTLPTimeoutMillis is bound to both %q and %q", order[0], order[1])
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("expected %q, got %v", want, err)
			}
		}
	})

	settings["OTEL_EXPORTER_OTLP_TIMEOUT"] = compiledSetting{Name: "OTEL_EXPORTER_OTLP_TIMEOUT"}
	_, err = configInitializers(cfg, settings, keys)
	if err == nil || !strings.Contains(err.Error(), "missing compiled default") {
		t.Fatalf("expected missing default validation error, got %v", err)
	}
}

func TestConfigMapInputs(t *testing.T) {
	cfg := &supportedConfiguration{SupportedConfigurations: map[string][]configurationImplementation{
		"DD_SERVICE_MAPPING": {{
			Type: "map", InternalInputName: "serviceMappings", InternalInputType: "dd-map",
			ConfigurationNames: []string{"serviceMapping"},
		}},
		"DD_TRACE_PEER_SERVICE_MAPPING": {{
			Type: "map", InternalInputName: "peerServiceMappings", InternalInputType: "dd-map",
			ConfigurationNames: []string{"peerServiceMapping"},
		}},
	}}
	var settings map[string]compiledSetting
	if err := json.Unmarshal([]byte(`{
		"DD_SERVICE_MAPPING":{"name":"DD_SERVICE_MAPPING"},
		"DD_TRACE_PEER_SERVICE_MAPPING":{"name":"DD_TRACE_PEER_SERVICE_MAPPING","resolved":{"value":{"value":{"service":"backend"}}}}
	}`), &settings); err != nil {
		t.Fatal(err)
	}
	keys := []string{"DD_SERVICE_MAPPING", "DD_TRACE_PEER_SERVICE_MAPPING"}
	generated, err := configInitializers(cfg, settings, keys)
	if err != nil {
		t.Fatal(err)
	}
	var source bytes.Buffer
	if err := generated.Render(&source); err != nil {
		t.Fatal(err)
	}
	for _, declaration := range []string{
		`const serviceMappingKey = "DD_SERVICE_MAPPING"`,
		`const peerServiceMappingKey = "DD_TRACE_PEER_SERVICE_MAPPING"`,
		`return p.GetMap(serviceMappingKey, nil, provider.ParseDDMap)`,
		`return p.GetMap(peerServiceMappingKey, map[string]string{"service": "backend"}, provider.ParseDDMap)`,
	} {
		if !strings.Contains(source.String(), declaration) {
			t.Errorf("missing %q from generated source:\n%s", declaration, source.String())
		}
	}
}

func TestSamplingRuleBindings(t *testing.T) {
	cfg := &supportedConfiguration{SupportedConfigurations: map[string][]configurationImplementation{
		"DD_TRACE_SAMPLING_RULES": {{
			Type: "json", InternalInputType: "key-and-default",
			ConfigurationNames: []string{"samplingRules"},
		}},
		"DD_SPAN_SAMPLING_RULES": {{
			Type: "json", InternalInputType: "key-and-default",
			ConfigurationNames: []string{"spanSamplingRules"},
		}},
		"DD_TRACE_SAMPLING_RULES_FILE": {{Type: "string", InternalInputType: "key", InternalInputName: "samplingRulesFile"}},
	}}
	var settings map[string]compiledSetting
	if err := json.Unmarshal([]byte(`{
		"DD_TRACE_SAMPLING_RULES":{"name":"DD_TRACE_SAMPLING_RULES","property":"samplingRules","resolved":{"value":{"value":"[{\"sample_rate\":0.3}]"}}},
		"DD_SPAN_SAMPLING_RULES":{"name":"DD_SPAN_SAMPLING_RULES","property":"spanSamplingRules"},
		"DD_TRACE_SAMPLING_RULES_FILE":{"name":"DD_TRACE_SAMPLING_RULES_FILE"}
	}`), &settings); err != nil {
		t.Fatal(err)
	}
	keys := []string{"DD_SPAN_SAMPLING_RULES", "DD_TRACE_SAMPLING_RULES", "DD_TRACE_SAMPLING_RULES_FILE"}
	generated, err := configInitializers(cfg, settings, keys)
	if err != nil {
		t.Fatal(err)
	}
	var source bytes.Buffer
	if err := generated.Render(&source); err != nil {
		t.Fatal(err)
	}
	for _, declaration := range []string{
		`const samplingRulesKey = "DD_TRACE_SAMPLING_RULES"`,
		`const spanSamplingRulesKey = "DD_SPAN_SAMPLING_RULES"`,
		`const samplingRulesFileKey = "DD_TRACE_SAMPLING_RULES_FILE"`,
		`const defaultSamplingRules = "[{\"sample_rate\":0.3}]"`,
		`const defaultSpanSamplingRules = ""`,
	} {
		if !strings.Contains(source.String(), declaration) {
			t.Errorf("missing %q from generated source:\n%s", declaration, source.String())
		}
	}
}

func TestConfigSetters(t *testing.T) {
	var cfg supportedConfiguration
	if err := json.Unmarshal([]byte(`{"supportedConfigurations":{
		"DD_ENV":[{"type":"string","configurationNames":["env"],"internalPropertyName":"env","internalSetterName":"SetEnv"}],
		"DD_SERVICE_MAPPING":[{"type":"map","configurationNames":["serviceMapping"],"internalInputName":"serviceMappings","internalInputType":"dd-map","internalSetterName":"SetServiceMapping"}],
		"DD_TRACE_STARTUP_LOGS":[{"type":"boolean","configurationNames":["startupLogs"],"internalPropertyName":"logStartup","internalSetterName":"SetLogStartup"}]
	}}`), &cfg); err != nil {
		t.Fatal(err)
	}
	settings := map[string]compiledSetting{
		"DD_ENV":                {Name: "DD_ENV", Property: "env"},
		"DD_SERVICE_MAPPING":    {Name: "DD_SERVICE_MAPPING", Property: "serviceMapping"},
		"DD_TRACE_STARTUP_LOGS": {Name: "DD_TRACE_STARTUP_LOGS", Property: "logStartup"},
	}
	generated, err := configInitializers(&cfg, settings, []string{"DD_ENV", "DD_SERVICE_MAPPING", "DD_TRACE_STARTUP_LOGS"})
	if err != nil {
		t.Fatal(err)
	}
	var source bytes.Buffer
	if err := generated.Render(&source); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		"func (c *Config) SetEnv(value string, origin telemetry.Origin, product ...Product)",
		"func (c *Config) SetLogStartup(value bool, origin telemetry.Origin, product ...Product)",
		"func (c *Config) SetServiceMapping(from, to string, origin telemetry.Origin, _ ...Product)",
		"c.setServiceMapping(&c.serviceMappings, serviceMappingKey, from, to, origin)",
		"p.GetMap(serviceMappingKey, nil, provider.ParseDDMap)",
		`const serviceMappingKey = "DD_SERVICE_MAPPING"`,
		`c.checkProductConflict("DD_ENV", origin, value, product...)`,
		"c.env = value",
		`configtelemetry.Report("DD_TRACE_STARTUP_LOGS", value, origin)`,
	} {
		if !strings.Contains(source.String(), statement) {
			t.Errorf("missing %q from generated source", statement)
		}
	}
}

func TestInvalidConfigSetterDeclarations(t *testing.T) {
	valid := configurationImplementation{
		Type: "string", InternalPropertyName: "env",
		InternalSetterName: "SetEnv", ConfigurationNames: []string{"env"},
	}
	for _, test := range []struct {
		name   string
		mutate func(*configurationImplementation)
		want   string
	}{
		{"invalid identifier", func(i *configurationImplementation) { i.InternalSetterName = "Set.Env" }, "invalid setter name"},
		{"missing field", func(i *configurationImplementation) { i.InternalPropertyName = "" }, "requires a Config field"},
		{"missing code name", func(i *configurationImplementation) { i.ConfigurationNames = nil }, "requires a Config field"},
		{"allowed regexp", func(i *configurationImplementation) { i.Allowed = ".+" }, "without an allowed pattern"},
		{"transform", func(i *configurationImplementation) { i.Transform = "toLowerCase" }, "untransformed field"},
		{"unsupported type", func(i *configurationImplementation) { i.Type = "decimal" }, "unsupported setter type"},
	} {
		t.Run(test.name, func(t *testing.T) {
			implementation := valid
			test.mutate(&implementation)
			cfg := &supportedConfiguration{SupportedConfigurations: map[string][]configurationImplementation{
				"DD_ENV": {implementation},
			}}
			settings := map[string]compiledSetting{"DD_ENV": {Name: "DD_ENV", Property: "env"}}
			_, err := configInitializers(cfg, settings, []string{"DD_ENV"})
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("expected error containing %q, got %v", test.want, err)
			}
		})
	}
	t.Run("duplicate setter", func(t *testing.T) {
		duplicate := valid
		duplicate.InternalPropertyName = "version"
		duplicate.ConfigurationNames = []string{"version"}
		cfg := &supportedConfiguration{SupportedConfigurations: map[string][]configurationImplementation{
			"DD_ENV":     {valid},
			"DD_VERSION": {duplicate},
		}}
		settings := map[string]compiledSetting{
			"DD_ENV":     {Name: "DD_ENV", Property: "env"},
			"DD_VERSION": {Name: "DD_VERSION", Property: "version"},
		}
		_, err := configInitializers(cfg, settings, []string{"DD_ENV", "DD_VERSION"})
		if err == nil || !strings.Contains(err.Error(), `Config binding SetEnv is bound to both "DD_ENV" and "DD_VERSION"`) {
			t.Fatalf("expected a duplicate setter error, got %v", err)
		}
	})
}
