// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux || !githubci

package valkey

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/valkey-io/valkey-go"

	valkeytrace "github.com/DataDog/dd-trace-go/contrib/valkey-io/valkey-go/v2"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

// TestCaseCreateClientFunc checks that a contrib client whose
// WithCreateClientFunc factory ignores its valkey.NewClient call, as the
// option's documentation says, is traced once, with the outer options.
type TestCaseCreateClientFunc struct {
	valkeyServer
	client valkey.Client
}

func (tc *TestCaseCreateClientFunc) Setup(_ context.Context, t *testing.T) {
	var err error
	tc.client, err = valkeytrace.NewClient(
		valkey.ClientOption{InitAddress: []string{tc.addr}},
		valkeytrace.WithService("create.client.func"),
		valkeytrace.WithCreateClientFunc(func(clientOption valkey.ClientOption) (valkey.Client, error) {
			//orchestrion:ignore
			//otelc:ignore
			cl, err := valkey.NewClient(clientOption)
			return cl, err
		}),
	)
	require.NoError(t, err)
	t.Cleanup(tc.client.Close)
}

func (tc *TestCaseCreateClientFunc) Run(ctx context.Context, t *testing.T) {
	span, ctx := tracer.StartSpanFromContext(ctx, "test.root")
	defer span.Finish()

	require.NoError(t, tc.client.Do(ctx, tc.client.B().Set().Key("factory").Value("value").Build()).Error())
}

func (*TestCaseCreateClientFunc) ExpectedSpanCount() int {
	return 2
}

func (*TestCaseCreateClientFunc) ExpectedTraces() trace.Traces {
	return trace.Traces{
		{
			Tags:     map[string]any{"name": "test.root"},
			Children: trace.Traces{commandSpan("create.client.func", "SET")},
		},
	}
}
