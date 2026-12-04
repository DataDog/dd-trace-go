// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package otelc holds the otelc rules for opensearch-project/opensearch-go.v4
// and the function they call. See otelc.yaml.
package otelc

import (
	opensearchtrace "github.com/DataDog/dd-trace-go/contrib/opensearch-project/opensearch-go.v4/v2"
	"github.com/opensearch-project/opensearch-go/v4"
)

// TraceCopy returns a copy of c that traces its requests, or nil when c is
// nil. It does not change c, because node discovery started by the client's
// constructor can read c.Transport in another goroutine.
//
// The otelc rules call it. Applications should use the contrib's NewClient or
// TraceClient instead.
func TraceCopy(c *opensearch.Client) *opensearch.Client {
	if c == nil {
		return nil
	}
	traced := *c
	opensearchtrace.TraceClient(&traced)
	return &traced
}
