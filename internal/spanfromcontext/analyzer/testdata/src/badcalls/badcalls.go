// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package badcalls

import (
	"context"

	t "faketracer"
)

func directCall(ctx context.Context) {
	_, _ = t.SpanFromContext(ctx) // want "direct call to tracer.SpanFromContext"
}

func startSpanIsAllowed(ctx context.Context) {
	_, _ = t.StartSpanFromContext(ctx, "op")
}

func ignoredInline(ctx context.Context) {
	_, _ = t.SpanFromContext(ctx) //spanfromcontext:ignore mutates active span
}

func ignoredPrecedingLine(ctx context.Context) {
	//spanfromcontext:ignore finishes active span
	_, _ = t.SpanFromContext(ctx)
}

func nolintAllowed(ctx context.Context) {
	_, _ = t.SpanFromContext(ctx) //nolint:spanfromcontext
}
