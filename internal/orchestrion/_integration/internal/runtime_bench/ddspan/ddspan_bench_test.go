// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build runtimebench

package ddspan

import (
	"context"
	"testing"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils"
)

//dd:span arg:renamed
func spanWithRenamedContext(c context.Context) {}

func BenchmarkDDSpanDirective(b *testing.B) {
	if err := tracer.Start(
		tracer.WithTestDefaults(nil),
		tracer.WithLogger(testutils.DiscardLogger()),
		tracer.WithLogStartup(false),
		tracer.WithAppSecEnabled(false),
	); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(tracer.Stop)
	s, ctx := tracer.StartSpanFromContext(context.Background(), "root")
	defer s.Finish()
	b.ReportAllocs()
	for b.Loop() {
		spanWithRenamedContext(ctx)
	}
}
