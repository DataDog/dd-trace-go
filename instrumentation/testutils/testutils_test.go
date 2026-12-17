// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024 Datadog, Inc.

package testutils_test

import (
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils"
)

// growStackForWindowsException grows the current goroutine stack before a
// deliberate nil-pointer dereference on Windows. On windows/amd64, Go 1.26.12
// and Go 1.27.5 can crash with "exception dispatched below goroutine stack
// bottom" when a hardware exception fires on a small goroutine stack.
// See https://github.com/golang/go/issues/81238.
//
//go:noinline
func growStackForWindowsException() {
	if runtime.GOOS != "windows" {
		return
	}
	var buf [32 << 10]byte
	touchStackBuf(&buf)
}

//go:noinline
func touchStackBuf(buf *[32 << 10]byte) {
	buf[0] = 1
}

func TestSetPropagatingTag(t *testing.T) {
	t.Run("propagating tag is set", func(t *testing.T) {
		tracer.Start()
		defer tracer.Stop()

		span := tracer.StartSpan("test")
		defer span.Finish()

		ctx := span.Context()
		testutils.SetPropagatingTag(t, ctx, "test", "test")

		dst := map[string]string{}
		carrier := tracer.TextMapCarrier(dst)
		tracer.Inject(ctx, &carrier)

		propagatingTags := strings.Split(dst["x-datadog-tags"], ",")
		require.NotEmpty(t, propagatingTags)
		require.Contains(t, propagatingTags, "test=test")
	})
	t.Run("panics", func(t *testing.T) {
		growStackForWindowsException()
		require.Panics(t, func() {
			ctx := tracer.SpanContext{}
			// No trace attached to the context, it will panic
			testutils.SetPropagatingTag(t, &ctx, "test", "test")
		})
	})
}
