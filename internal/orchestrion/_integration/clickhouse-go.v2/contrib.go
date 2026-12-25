// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

//go:build linux || !githubci

package clickhouse

import (
	"context"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	clickhousetrace "github.com/DataDog/dd-trace-go/contrib/ClickHouse/clickhouse-go.v2/v2"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

// TestCaseContrib checks that connections opened or wrapped with the contrib
// directly are traced once, not doubled by auto-instrumentation.
type TestCaseContrib struct {
	base
	wrapped clickhouse.Conn
}

func (tc *TestCaseContrib) Setup(_ context.Context, t *testing.T) {
	var err error
	tc.conn, err = clickhousetrace.Open(tc.options())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, tc.conn.Close()) })

	raw, err := clickhouse.Open(tc.options())
	require.NoError(t, err)
	tc.wrapped = clickhousetrace.Wrap(raw, clickhousetrace.WithPeerService("analytics-ch"))
	t.Cleanup(func() { assert.NoError(t, tc.wrapped.Close()) })
}

func (tc *TestCaseContrib) Run(ctx context.Context, t *testing.T) {
	span, ctx := tracer.StartSpanFromContext(ctx, "test.root")
	defer span.Finish()

	require.NoError(t, tc.conn.Exec(ctx, "SELECT 1"))
	require.NoError(t, tc.wrapped.Exec(ctx, "SELECT 2"))
}

func (tc *TestCaseContrib) ExpectedTraces() trace.Traces {
	return trace.Traces{
		{
			Tags: map[string]any{
				"name": "test.root",
			},
			Children: trace.Traces{
				{
					Tags: map[string]any{
						"name":     "clickhouse.query",
						"service":  "clickhouse-go.v2.test",
						"resource": "SELECT 1",
						"type":     "sql",
					},
					Meta: map[string]string{
						"component":      "ClickHouse/clickhouse-go.v2",
						"span.kind":      "client",
						"db.system":      "clickhouse",
						"db.name":        tc.database,
						"db.user":        tc.user,
						"out.host":       tc.host,
						"out.port":       tc.port,
						"sql.query_type": "Exec",
					},
				},
				{
					Tags: map[string]any{
						"name":     "clickhouse.query",
						"service":  "clickhouse-go.v2.test",
						"resource": "SELECT 2",
						"type":     "sql",
					},
					Meta: map[string]string{
						"component":      "ClickHouse/clickhouse-go.v2",
						"span.kind":      "client",
						"db.system":      "clickhouse",
						"peer.service":   "analytics-ch",
						"sql.query_type": "Exec",
					},
				},
			},
		},
	}
}

// ExpectedSpanCount is the root span plus one span per connection.
func (*TestCaseContrib) ExpectedSpanCount() int {
	return 3
}
