// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package faketracer

import "context"

type Span struct{}

func SpanFromContext(ctx context.Context) (*Span, bool) {
	return nil, false
}

func StartSpanFromContext(ctx context.Context, name string) (*Span, context.Context) {
	return nil, ctx
}
