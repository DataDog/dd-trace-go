// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025 Datadog, Inc.

package provider

import (
	"cmp"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/DataDog/dd-trace-go/v2/internal"
	"github.com/DataDog/dd-trace-go/v2/internal/env"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
	"github.com/DataDog/dd-trace-go/v2/internal/telemetry"
)

const (
	ddPrefix   = "config_datadog:"
	otelPrefix = "config_opentelemetry:"

	deploymentEnvironmentKey     = "deployment.environment"
	deploymentEnvironmentNameKey = "deployment.environment.name"
)

type otelEnvConfigSource struct{}

func (o *otelEnvConfigSource) get(key string) string {
	ddKey := normalizeKey(key)
	for _, entry := range otelConfigs[ddKey] {
		if val := entry.resolve(ddKey); val != "" {
			return val
		}
	}
	return ""
}

func (entry *otelDDEnv) resolve(ddKey string) string {
	otVal := env.Get(entry.ot)
	if otVal == "" {
		return ""
	}
	val, err := entry.remapper(otVal)
	// A valid value that maps to nothing (e.g. OTEL_SDK_DISABLED=false) doesn't hide the DD value.
	if ddVal := env.Get(ddKey); ddVal != "" && (err != nil || val != "") {
		log.Warn("Both %q and %q are set, using %s=%s", entry.ot, ddKey, ddKey, ddVal) //errtrack:ignore conflicting user configuration
		telemetryTags := []string{ddPrefix + strings.ToLower(ddKey), otelPrefix + strings.ToLower(entry.ot)}
		telemetry.Count(telemetry.NamespaceTracers, "otel.env.hiding", telemetryTags).Submit(1)
	}
	if err != nil {
		log.Warn("%s", err.Error()) //errtrack:ignore invalid user configuration
		telemetryTags := []string{ddPrefix + strings.ToLower(ddKey), otelPrefix + strings.ToLower(entry.ot)}
		telemetry.Count(telemetry.NamespaceTracers, "otel.env.invalid", telemetryTags).Submit(1)
		return ""
	}
	return val
}

func (o *otelEnvConfigSource) origin() telemetry.Origin {
	return telemetry.OriginEnvVar
}

type otelDDEnv struct {
	ot       string
	remapper func(string) (string, error)
}

// otelConfigs maps each DD key to the OTEL env vars that can set it. When several
// OTEL vars map to the same key, they are evaluated in order and the first
// non-empty mapped value wins.
var otelConfigs = map[string][]*otelDDEnv{
	"DD_SERVICE": {{
		ot:       "OTEL_SERVICE_NAME",
		remapper: mapService,
	}},
	"DD_RUNTIME_METRICS_ENABLED": {{
		ot:       "OTEL_METRICS_EXPORTER",
		remapper: mapMetrics,
	}},
	"DD_METRICS_OTEL_ENABLED": {{
		ot:       "OTEL_METRICS_EXPORTER",
		remapper: mapOtelMetrics,
	}},
	"DD_TRACE_DEBUG": {{
		ot:       "OTEL_LOG_LEVEL",
		remapper: mapLogLevel,
	}},
	"DD_TRACE_ENABLED": {{
		ot:       "OTEL_SDK_DISABLED",
		remapper: mapSDKDisabled,
	}, {
		ot:       "OTEL_TRACES_EXPORTER",
		remapper: mapEnabled,
	}},
	"DD_TRACE_SAMPLE_RATE": {{
		ot:       "OTEL_TRACES_SAMPLER",
		remapper: mapSampleRate,
	}},
	"DD_TRACE_PROPAGATION_STYLE": {{
		ot:       "OTEL_PROPAGATORS",
		remapper: mapPropagationStyle,
	}},
	"DD_TAGS": {{
		ot:       "OTEL_RESOURCE_ATTRIBUTES",
		remapper: mapDDTags,
	}},
}

var ddTagsMapping = map[string]string{
	"service.name":    "service",
	"service.version": "version",
}

var unsupportedSamplerMapping = map[string]string{
	"always_on":    "parentbased_always_on",
	"always_off":   "parentbased_always_off",
	"traceidratio": "parentbased_traceidratio",
}

var propagationMapping = map[string]string{
	"tracecontext": "tracecontext",
	"b3":           "b3 single header",
	"b3multi":      "b3multi",
	"datadog":      "datadog",
	"none":         "none",
}

// mapService maps OTEL_SERVICE_NAME to DD_SERVICE
func mapService(ot string) (string, error) {
	return ot, nil
}

// mapMetrics maps OTEL_METRICS_EXPORTER to DD_RUNTIME_METRICS_ENABLED.
func mapMetrics(ot string) (string, error) {
	ot = strings.TrimSpace(strings.ToLower(ot))
	if ot == "none" {
		return "false", nil
	}
	if ot == "otlp" || strings.Contains(ot, "otlp") {
		return "", nil
	}
	return "", fmt.Errorf("the following configuration is not supported: OTEL_METRICS_EXPORTER=%v", ot)
}

// mapOtelMetrics maps OTEL_METRICS_EXPORTER to DD_METRICS_OTEL_ENABLED.
func mapOtelMetrics(ot string) (string, error) {
	if strings.TrimSpace(strings.ToLower(ot)) == "none" {
		return "false", nil
	}
	return "", nil
}

// mapLogLevel maps OTEL_LOG_LEVEL to DD_TRACE_DEBUG. Levels above debug disable
// debug mode; the threshold they select is resolved separately by the config.
func mapLogLevel(ot string) (string, error) {
	lvl, ok := log.ParseLevel(ot)
	if !ok {
		return "", fmt.Errorf("the following configuration is not supported: OTEL_LOG_LEVEL=%v", ot)
	}
	return strconv.FormatBool(lvl == log.LevelDebug), nil
}

// mapEnabled maps OTEL_TRACES_EXPORTER to DD_TRACE_ENABLED
func mapEnabled(ot string) (string, error) {
	switch strings.TrimSpace(strings.ToLower(ot)) {
	case "none":
		return "false", nil
	case "otlp":
		return "true", nil // Handled separately by otlpExportMode
	default:
		return "", fmt.Errorf("the following configuration is not supported: OTEL_TRACES_EXPORTER=%v", ot)
	}
}

// mapSDKDisabled maps OTEL_SDK_DISABLED to DD_TRACE_ENABLED. OTEL_SDK_DISABLED=false
// yields no value so that other OTEL mappings for DD_TRACE_ENABLED still apply.
func mapSDKDisabled(ot string) (string, error) {
	disabled, err := strconv.ParseBool(strings.TrimSpace(ot))
	if err != nil {
		return "", fmt.Errorf("the following configuration is not supported: OTEL_SDK_DISABLED=%v", ot)
	}
	if disabled {
		return "false", nil
	}
	return "", nil
}

// otelTraceIDRatio returns the value of OTEL_TRACES_SAMPLER_ARG if set, otherwise "1.0"
func otelTraceIDRatio() string {
	if v := env.Get("OTEL_TRACES_SAMPLER_ARG"); v != "" {
		return v
	}
	return "1.0"
}

// mapSampleRate maps OTEL_TRACES_SAMPLER to DD_TRACE_SAMPLE_RATE
func mapSampleRate(ot string) (string, error) {
	ot = strings.TrimSpace(strings.ToLower(ot))
	if v, ok := unsupportedSamplerMapping[ot]; ok {
		log.Warn("The following configuration is not supported: OTEL_TRACES_SAMPLER=%s. %s will be used", ot, v) //errtrack:ignore unsupported user configuration
		ot = v
	}

	var samplerMapping = map[string]string{
		"parentbased_always_on":    "1.0",
		"parentbased_always_off":   "0.0",
		"parentbased_traceidratio": otelTraceIDRatio(),
	}
	if v, ok := samplerMapping[ot]; ok {
		return v, nil
	}
	return "", fmt.Errorf("unknown sampling configuration %v", ot)
}

// mapPropagationStyle maps OTEL_PROPAGATORS to DD_TRACE_PROPAGATION_STYLE
func mapPropagationStyle(ot string) (string, error) {
	ot = strings.TrimSpace(strings.ToLower(ot))
	supportedStyles := make([]string, 0)
	for otStyle := range strings.SplitSeq(ot, ",") {
		otStyle = strings.TrimSpace(otStyle)
		if _, ok := propagationMapping[otStyle]; ok {
			supportedStyles = append(supportedStyles, propagationMapping[otStyle])
		} else {
			log.Warn("Invalid configuration: %q is not supported. This propagation style will be ignored.", otStyle) //errtrack:ignore invalid user configuration
		}
	}
	return strings.Join(supportedStyles, ","), nil
}

// parseResourceAttributes returns the OTEL_RESOURCE_ATTRIBUTES members in order,
// with percent-encoded keys and values decoded, or an error naming every bad member.
// Members are separated by commas, or by spaces when the value has no comma.
// Empty members are skipped. A member is malformed when it has no "=" or an empty key,
// and undecodable when its key or value has an invalid percent-encoding (for example "50%")
// or decodes to invalid UTF-8 (for example "caf%E9"), or when the key decodes to whitespace
// only (for example "%20"). Any such member discards the entire value, as OpenTelemetry spec
// v1.63.0 specification/resource/sdk.md requires: "In case of any error ... the entire
// environment variable value SHOULD be discarded".
// Decoded keys and values are not trimmed again, and "+" is kept as is.
func parseResourceAttributes(ot string) ([][2]string, error) {
	sep := " "
	if strings.Contains(ot, ",") {
		sep = ","
	}
	var attrs [][2]string
	var malformed, undecodable []string
	for member := range strings.SplitSeq(ot, sep) {
		member = strings.TrimSpace(member)
		if member == "" {
			continue
		}
		key, val, found := strings.Cut(member, internal.OtelTagsDelimeter)
		key = strings.TrimSpace(key)
		if !found || key == "" {
			malformed = append(malformed, member)
			continue
		}
		decodedKey, keyErr := url.PathUnescape(key)
		decodedVal, valErr := url.PathUnescape(strings.TrimSpace(val))
		if keyErr != nil || valErr != nil || !utf8.ValidString(decodedKey) || !utf8.ValidString(decodedVal) || strings.TrimSpace(decodedKey) == "" {
			undecodable = append(undecodable, member)
			continue
		}
		attrs = append(attrs, [2]string{decodedKey, decodedVal})
	}
	if len(malformed) == 0 && len(undecodable) == 0 {
		return attrs, nil
	}
	var problems []string
	if len(malformed) > 0 {
		problems = append(problems, fmt.Sprintf("malformed member(s) %q, expected key=value", malformed))
	}
	if len(undecodable) > 0 {
		problems = append(problems, fmt.Sprintf("member(s) %q that cannot be decoded (invalid percent-encoding, invalid UTF-8, or empty key)", undecodable))
	}
	return nil, fmt.Errorf("invalid OTEL_RESOURCE_ATTRIBUTES, the entire value is discarded: %s", strings.Join(problems, "; "))
}

// mapResourceAttributesToDDTags returns the OTEL_RESOURCE_ATTRIBUTES members as ordered
// global tag pairs (env first, then service and version, then other keys in input order).
// Keys and values are percent-decoded, and the entire value is discarded when any member is
// malformed or cannot be decoded, as the OpenTelemetry spec requires.
func mapResourceAttributesToDDTags(ot string) ([][2]string, error) {
	attrs, err := parseResourceAttributes(ot)
	if err != nil {
		return nil, err
	}
	ddTags := make([][2]string, 0, len(attrs))
	var stableEnv, legacyEnv string
	for _, attr := range attrs {
		key, val := attr[0], attr[1]
		switch key {
		case deploymentEnvironmentNameKey:
			stableEnv = val
			continue
		case deploymentEnvironmentKey:
			legacyEnv = val
			continue
		}
		// normalize tag names
		if ddkey, ok := ddTagsMapping[key]; ok {
			ddTags = slices.Insert(ddTags, 0, [2]string{ddkey, val})
		} else {
			ddTags = append(ddTags, [2]string{key, val})
		}
	}
	if env := cmp.Or(stableEnv, legacyEnv); env != "" {
		ddTags = slices.Insert(ddTags, 0, [2]string{"env", env})
	}
	return ddTags, nil
}

// mapDDTags maps OTEL_RESOURCE_ATTRIBUTES to DD_TAGS.
// Keys and values are percent-decoded, and the entire value is discarded when any member is
// malformed or cannot be decoded, as the OpenTelemetry spec requires.
func mapDDTags(ot string) (string, error) {
	pairs, err := mapResourceAttributesToDDTags(ot)
	if err != nil {
		return "", err
	}
	ddTags := make([]string, 0, len(pairs))
	for _, pair := range pairs {
		// replace otel delimiter with dd delimiter
		ddTags = append(ddTags, pair[0]+internal.DDTagsDelimiter+pair[1])
	}
	// ForEachStringTag splits on spaces when DD_TAGS has no comma, which would break
	// a lone tag whose value contains a space. A trailing comma forces comma splitting.
	if len(ddTags) == 1 && strings.Contains(ddTags[0], " ") {
		return ddTags[0] + ",", nil
	}
	return strings.Join(ddTags, ","), nil
}

// tags returns the global tags behind get("DD_TAGS"), as pairs rather than as a
// "k:v,k:v" string, so that ',' in a value and ':' in a key survive. Any other key returns nil.
func (o *otelEnvConfigSource) tags(key string) map[string]string {
	if normalizeKey(key) != "DD_TAGS" {
		return nil
	}
	pairs, err := mapResourceAttributesToDDTags(env.Get("OTEL_RESOURCE_ATTRIBUTES"))
	if err != nil {
		return nil
	}
	tags := make(map[string]string, len(pairs))
	for _, pair := range pairs {
		// The last duplicate wins, as in internal.ParseTagString.
		tags[pair[0]] = pair[1]
	}
	return tags
}
