// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

//go:build linux || !githubci

package clickhouse

import (
	"context"
	"maps"
	"net"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/DataDog/dd-trace-go/instrumentation/testutils/containers/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

type TestCase struct {
	conn     clickhouse.Conn
	host     string
	port     string
	database string
	user     string
}

func (tc *TestCase) Setup(_ context.Context, t *testing.T) {
	containers.SkipIfProviderIsNotHealthy(t)
	container, addr, _ := containers.StartClickHouseTestContainer(t)

	var err error
	tc.host, tc.port, err = net.SplitHostPort(addr)
	require.NoError(t, err)
	tc.database, tc.user = container.DbName, container.User

	tc.conn, err = clickhouse.Open(&clickhouse.Options{
		Addr: []string{addr},
		Auth: clickhouse.Auth{Database: container.DbName, Username: container.User, Password: container.Password},
	})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, tc.conn.Close()) })
}

func (tc *TestCase) Run(ctx context.Context, t *testing.T) {
	span, ctx := tracer.StartSpanFromContext(ctx, "test.root")
	defer span.Finish()

	var value uint8
	require.NoError(t, tc.conn.QueryRow(ctx, "SELECT toUInt8(1)").Scan(&value))
	require.Equal(t, uint8(1), value)
	require.NoError(t, tc.conn.Exec(ctx, "SELECT 2"))
}

func (tc *TestCase) ExpectedTraces() trace.Traces {
	meta := map[string]string{
		"component": "ClickHouse/clickhouse-go.v2",
		"span.kind": "client",
		"db.system": "clickhouse",
		"db.name":   tc.database,
		"db.user":   tc.user,
		"out.host":  tc.host,
		"out.port":  tc.port,
	}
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
						"resource": "SELECT toUInt8(1)",
						"type":     "sql",
					},
					Meta: withQueryType(meta, "Query"),
				},
				{
					Tags: map[string]any{
						"name":     "clickhouse.query",
						"service":  "clickhouse-go.v2.test",
						"resource": "SELECT 2",
						"type":     "sql",
					},
					Meta: withQueryType(meta, "Exec"),
				},
			},
		},
	}
}

func withQueryType(meta map[string]string, queryType string) map[string]string {
	out := maps.Clone(meta)
	out["sql.query_type"] = queryType
	return out
}
