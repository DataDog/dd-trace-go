// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build ignore

// This file is never compiled as part of this package. The add_file rule in
// otelc.yaml copies it into go.opentelemetry.io/otel/internal/global during an
// otelc build. otelc rewrites the package clause and drops the build constraint
// on the way in.
package opentelemetry

import (
	_ "unsafe" // for go:linkname

	"go.opentelemetry.io/otel/trace"
)

//revive:disable:var-naming

//go:linkname __dd_otel_bridgeTracer github.com/DataDog/dd-trace-go/v2/ddtrace/opentelemetry.bridgeTracer
func __dd_otel_bridgeTracer() trace.Tracer
