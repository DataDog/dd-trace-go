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

type base struct {
	addr     string
	host     string
	port     string
	database string
	user     string
	password string
	conn     clickhouse.Conn
}

// PreBootstrap starts ClickHouse before the tracer, so Docker API calls from
// testcontainers stay out of the span count.
func (b *base) PreBootstrap(_ context.Context, t *testing.T) {
	containers.SkipIfProviderIsNotHealthy(t)
	container, addr, _ := containers.StartClickHouseTestContainer(t)

	var err error
	b.addr = addr
	b.host, b.port, err = net.SplitHostPort(addr)
	require.NoError(t, err)
	b.database, b.user, b.password = container.DbName, container.User, container.Password
}

func (b *base) options() *clickhouse.Options {
	return &clickhouse.Options{
		Addr: []string{b.addr},
		Auth: clickhouse.Auth{Database: b.database, Username: b.user, Password: b.password},
	}
}

func (b *base) Run(ctx context.Context, t *testing.T) {
	span, ctx := tracer.StartSpanFromContext(ctx, "test.root")
	defer span.Finish()

	var value uint8
	require.NoError(t, b.conn.QueryRow(ctx, "SELECT toUInt8(1)").Scan(&value))
	require.Equal(t, uint8(1), value)
	require.NoError(t, b.conn.Exec(ctx, "SELECT 2"))
}

func (b *base) ExpectedTraces() trace.Traces {
	meta := map[string]string{
		"component": "ClickHouse/clickhouse-go.v2",
		"span.kind": "client",
		"db.system": "clickhouse",
		"db.name":   b.database,
		"db.user":   b.user,
		"out.host":  b.host,
		"out.port":  b.port,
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

// ExpectedSpanCount is the root span plus the QueryRow and Exec spans.
func (*base) ExpectedSpanCount() int {
	return 3
}

func withQueryType(meta map[string]string, queryType string) map[string]string {
	out := maps.Clone(meta)
	out["sql.query_type"] = queryType
	return out
}

// TestCase checks that a connection opened with clickhouse.Open is traced once.
type TestCase struct {
	base
}

func (tc *TestCase) Setup(_ context.Context, t *testing.T) {
	var err error
	tc.conn, err = clickhouse.Open(tc.options())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, tc.conn.Close()) })
}
