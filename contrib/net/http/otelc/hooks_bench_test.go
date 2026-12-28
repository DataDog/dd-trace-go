// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package otelc

import (
	"net/http"
	"testing"

	"go.opentelemetry.io/otelc/pkg/hook/hooktest"
)

func BenchmarkRoundTripHooks(b *testing.B) {
	transport := &http.Transport{}
	req, err := http.NewRequest(http.MethodGet, "http://example.com/test", nil)
	if err != nil {
		b.Fatal(err)
	}
	resp := &http.Response{StatusCode: http.StatusOK}
	ctx := hooktest.NewMockHookContext(transport, req)
	ctx.ReturnVals = make([]any, 2)

	b.ReportAllocs()
	for b.Loop() {
		BeforeRoundTrip(ctx, transport, req)
		AfterRoundTrip(ctx, resp, nil)
	}
}
