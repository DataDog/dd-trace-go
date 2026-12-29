// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

// Package otel holds OpenTelemetry helpers shared by the tracer and the OTel bridges.
package otel

import (
	"fmt"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/DataDog/dd-trace-go/v2/internal"
)

// ParseResourceAttributes returns the OTEL_RESOURCE_ATTRIBUTES members in order,
// with percent-encoded keys and values decoded, or an error naming every bad member.
// Members are separated by commas, or by spaces when the value has no comma.
// Empty members are skipped. A member is malformed when it has no "=" or an empty key,
// and undecodable when its key or value has an invalid percent-encoding (for example "50%")
// or decodes to invalid UTF-8 (for example "caf%E9"), or when the key decodes to whitespace
// only (for example "%20"). Any such member discards the entire value, as OpenTelemetry spec
// v1.63.0 specification/resource/sdk.md requires: "In case of any error ... the entire
// environment variable value SHOULD be discarded".
// Decoded keys and values are not trimmed again, and "+" is kept as is.
func ParseResourceAttributes(ot string) ([][2]string, error) {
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
