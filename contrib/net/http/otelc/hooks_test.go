// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package otelc

import (
	"errors"
	"net/http"
	"testing"

	"go.opentelemetry.io/otelc/pkg/hook/hooktest"
)

func TestAfterRoundTrip(t *testing.T) {
	t.Run("blocked", func(t *testing.T) {
		blocked := errors.New("blocked")
		ctx := hooktest.NewMockHookContext()
		ctx.SetData(blocked)
		AfterRoundTrip(ctx, &http.Response{}, nil)
		if ctx.GetReturnVal(0) != nil || ctx.GetReturnVal(1) != blocked {
			t.Fatalf("unexpected blocked results: %v", ctx.ReturnVals)
		}
	})
	t.Run("finisher", func(t *testing.T) {
		original := &http.Response{StatusCode: http.StatusOK}
		replacement := &http.Response{StatusCode: http.StatusBadGateway}
		originalErr := errors.New("original")
		replacementErr := errors.New("replacement")
		called := false
		ctx := hooktest.NewMockHookContext()
		ctx.SetData(afterRoundTrip(func(resp *http.Response, err error) (*http.Response, error) {
			called = true
			if resp != original || err != originalErr {
				t.Fatal("finisher did not receive original results")
			}
			return replacement, replacementErr
		}))
		AfterRoundTrip(ctx, original, originalErr)
		if !called || ctx.GetReturnVal(0) != replacement || ctx.GetReturnVal(1) != replacementErr {
			t.Fatalf("unexpected finisher results: %v", ctx.ReturnVals)
		}
	})
	t.Run("no data", func(t *testing.T) {
		ctx := hooktest.NewMockHookContext()
		AfterRoundTrip(ctx, nil, nil)
		if ctx.GetReturnValCount() != 0 {
			t.Fatalf("unexpected results without data: %v", ctx.ReturnVals)
		}
	})
}
