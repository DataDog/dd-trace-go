// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package vault

import (
	"context"
	"testing"

	"github.com/hashicorp/vault/api"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

// TestCaseMethodExpression checks that the transport settings called as
// method expressions still build and keep Vault's behavior. The rules leave
// method expressions unchanged, and they panic on a traced client, so the
// client here is built through a function value, which the rules do not
// rewrite either.
type TestCaseMethodExpression struct {
	base
}

func (tc *TestCaseMethodExpression) Setup(_ context.Context, t *testing.T) {
	tc.base.setup(t)
	newClient := api.NewClient
	c, err := newClient(&api.Config{Address: tc.server.URL})
	require.NoError(t, err)
	tc.client = c

	(*api.Client).SetMaxIdleConnections(c, 7)
	require.Equal(t, 7, (*api.Client).MaxIdleConnections(c))
	(*api.Client).SetDisableKeepAlives(c, true)
	require.True(t, (*api.Client).DisableKeepAlives(c))
}

func (tc *TestCaseMethodExpression) Run(ctx context.Context, t *testing.T) {
	tc.base.run(ctx, t)
}

// ExpectedSpanCount is the root span and the net/http client and server
// spans, with no vault span since the client is not traced.
func (*TestCaseMethodExpression) ExpectedSpanCount() int {
	return spansPerRequest - 1
}

func (*TestCaseMethodExpression) ExpectedTraces() trace.Traces {
	return trace.Traces{
		{
			Tags: map[string]any{
				"name": "test.root",
			},
			Children: trace.Traces{
				{
					Tags: map[string]any{
						"name": "http.request",
						"type": "http",
					},
					Meta: map[string]string{
						"component": "net/http",
						"span.kind": "client",
					},
					Children: trace.Traces{
						{
							Tags: map[string]any{
								"name":     "http.request",
								"resource": "GET /v1/secret/key",
								"type":     "web",
							},
							Meta: map[string]string{
								"component": "net/http",
								"span.kind": "server",
							},
						},
					},
				},
			},
		},
	}
}
