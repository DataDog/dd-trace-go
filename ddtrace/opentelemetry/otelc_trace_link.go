// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build ignore

// This file is never compiled as part of this package. The add_file rule in
// otelc.yaml copies it into go.opentelemetry.io/otel/trace during an otelc
// build, where Span exists. otelc rewrites the package clause and drops the
// build constraint on the way in.
package opentelemetry

import (
	"context"
	_ "unsafe" // for go:linkname
)

//revive:disable:var-naming

//go:linkname __dd_otel_bridgeSpanFromContext github.com/DataDog/dd-trace-go/v2/ddtrace/opentelemetry.bridgeSpanFromContext
func __dd_otel_bridgeSpanFromContext(context.Context, any) (Span, bool)

//go:linkname __dd_otel_bridgeActive github.com/DataDog/dd-trace-go/v2/ddtrace/opentelemetry.bridgeActive
func __dd_otel_bridgeActive() bool
