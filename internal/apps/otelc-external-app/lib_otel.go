// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package main

import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"
)

func init() {
	registerLibrary("otel", func() {
		ctx, span := otel.Tracer("otelc-external-app").Start(context.Background(), "check")
		trace.SpanFromContext(ctx).End()
		span.End()
	})
}
