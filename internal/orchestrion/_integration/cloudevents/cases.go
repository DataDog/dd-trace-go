// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package cloudevents

import (
	"context"
	"testing"

	"example.com/cloudeventsdep"
	cloudeventssdk "github.com/cloudevents/sdk-go/v2"
	"github.com/cloudevents/sdk-go/v2/client"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
	"github.com/DataDog/dd-trace-go/v2/internal/otelc"
)

// sendCase sends one event under a root span with the client newClient
// returns, and expects exactly the root span and one send span.
type sendCase struct {
	newClient func() (client.Client, error)
}

func (*sendCase) Setup(context.Context, *testing.T) {}

func (tc *sendCase) Run(ctx context.Context, t *testing.T) {
	span, ctx := tracer.StartSpanFromContext(ctx, "test.root")
	defer span.Finish()

	c, err := tc.newClient()
	require.NoError(t, err)

	event := cloudeventssdk.NewEvent()
	event.SetID("event-id")
	event.SetType("com.example.created")
	event.SetSource("https://example.test/source")
	require.NoError(t, c.Send(ctx, event))
}

func (*sendCase) ExpectedSpanCount() int {
	return 2
}

func (*sendCase) ExpectedTraces() trace.Traces {
	return trace.Traces{
		{
			Tags: map[string]any{"name": "test.root"},
			Children: trace.Traces{
				{
					Tags: map[string]any{
						"name":     "cloudevents.send",
						"resource": "com.example.created",
						"type":     "queue",
					},
					Meta: map[string]string{
						"component": "cloudevents/sdk-go.v2",
						"span.kind": "producer",
					},
				},
			},
		},
	}
}

// TestCaseAliasedImport checks a client built by a file that imports the
// client package under another name and uses it only for that call.
type TestCaseAliasedImport struct{ sendCase }

func (tc *TestCaseAliasedImport) Setup(context.Context, *testing.T) {
	tc.newClient = newAliasedClient
}

// TestCaseDependency checks a client built in a dependency module, not in the
// module being built.
type TestCaseDependency struct{ sendCase }

func (tc *TestCaseDependency) Setup(context.Context, *testing.T) {
	tc.newClient = cloudeventsdep.NewClient
}

// TestCasePackageVar checks a client built in a package-level var of a
// dependency module that does not import the contrib. The rules must make the
// contrib initialize before that var.
type TestCasePackageVar struct{ sendCase }

func (tc *TestCasePackageVar) Setup(_ context.Context, t *testing.T) {
	if !otelc.Enabled() {
		t.Skip("orchestrion does not trace a client built in a package-level var")
	}
	tc.newClient = func() (client.Client, error) { return cloudeventsdep.Client, cloudeventsdep.ClientErr }
}
