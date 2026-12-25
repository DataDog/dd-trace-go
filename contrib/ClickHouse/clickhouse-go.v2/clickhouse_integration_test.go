// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

//go:build linux || !githubci

package clickhouse

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	oteltrace "go.opentelemetry.io/otel/trace"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"

	"github.com/DataDog/dd-trace-go/instrumentation/testutils/containers/v2"
)

func TestIntegration(t *testing.T) {
	containers.SkipIfProviderIsNotHealthy(t)
	container, nativeAddr, httpAddr := containers.StartClickHouseTestContainer(t)
	for _, protocol := range []clickhouse.Protocol{clickhouse.Native, clickhouse.HTTP} {
		t.Run(protocol.String(), func(t *testing.T) {
			addr := nativeAddr
			if protocol == clickhouse.HTTP {
				addr = httpAddr
			}
			conn, err := Open(&clickhouse.Options{
				Addr:     []string{addr},
				Protocol: protocol,
				Auth:     clickhouse.Auth{Database: container.DbName, Username: container.User, Password: container.Password},
			})
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, conn.Close()) })
			host, port, err := net.SplitHostPort(addr)
			require.NoError(t, err)
			mt := mocktracer.Start()
			defer mt.Stop()
			parent, ctx := tracer.StartSpanFromContext(t.Context(), "request")
			defer parent.Finish()
			require.NoError(t, conn.Ping(ctx))
			var value uint8
			require.NoError(t, conn.QueryRow(ctx, "SELECT toUInt8(?)", 42).Scan(&value))
			assert.Equal(t, uint8(42), value)
			rows, err := conn.Query(ctx, "SELECT toUInt8(7)")
			require.NoError(t, err)
			require.True(t, rows.Next())
			require.NoError(t, rows.Scan(&value))
			assert.Equal(t, uint8(7), value)
			require.NoError(t, rows.Close())
			var values []struct {
				Value uint8 `ch:"value"`
			}
			require.NoError(t, conn.Select(ctx, &values, "SELECT toUInt8(9) AS value"))
			require.Len(t, values, 1)
			assert.Equal(t, uint8(9), values[0].Value)
			require.NoError(t, conn.Exec(ctx, "SELECT 1"))
			require.Error(t, conn.Exec(ctx, "SELECT unknown_column"))
			spans := mt.FinishedSpans()
			require.Len(t, spans, 6)
			for _, span := range spans {
				assert.Equal(t, parent.Context().SpanID(), span.ParentID())
				assert.Equal(t, "clickhouse.query", span.OperationName())
				assert.Equal(t, "clickhouse", span.Tag(ext.DBSystem))
				assert.Equal(t, host, span.Tag(ext.TargetHost))
				assert.Equal(t, port, span.Tag(ext.TargetPort))
				assert.Equal(t, container.DbName, span.Tag(ext.DBName))
				assert.Equal(t, container.User, span.Tag(ext.DBUser))
			}
			assert.NotNil(t, spans[5].Tag(ext.ErrorMsg))
			if protocol == clickhouse.Native {
				sampledParent, sampledCtx := tracer.StartSpanFromContext(t.Context(), "sampled", tracer.Tag(ext.ManualKeep, true))
				defer sampledParent.Finish()

				// 1. Default propagation preserves QueryOptions and links ClickHouse server spans to clickhouse.query.
				ts := time.Now().UnixNano()
				wantQueryID := fmt.Sprintf("dd-trace-query-id-%d", ts)
				var gotQueryID string
				require.NoError(t, conn.QueryRow(clickhouse.Context(sampledCtx, clickhouse.WithQueryID(wantQueryID)), "SELECT queryID()").Scan(&gotQueryID))
				assert.Equal(t, wantQueryID, gotQueryID)

				allSpans := mt.FinishedSpans()
				require.Len(t, allSpans, 7)
				querySpan := allSpans[6]
				traceIDBytes := querySpan.Context().TraceIDBytes()

				// 2. Caller-supplied clickhouse.WithSpan is preserved while Datadog still records its client span.
				callerTraceID := oteltrace.TraceID{0x10, 0x20, 0x30, 0x40, 0x50, 0x60, 0x70, 0x80, 0x90, 0xa0, 0xb0, 0xc0, 0xd0, 0xe0, 0xf0, 0x01}
				callerSpanID := oteltrace.SpanID{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08}
				callerSpan := oteltrace.NewSpanContext(oteltrace.SpanContextConfig{
					TraceID:    callerTraceID,
					SpanID:     callerSpanID,
					TraceFlags: oteltrace.FlagsSampled,
				})
				callerQueryID := fmt.Sprintf("dd-trace-caller-span-%d", ts)
				require.NoError(t, conn.QueryRow(clickhouse.Context(sampledCtx, clickhouse.WithQueryID(callerQueryID), clickhouse.WithSpan(callerSpan)), "SELECT queryID()").Scan(&gotQueryID))
				assert.Equal(t, callerQueryID, gotQueryID)

				// 3. DD_TRACE_PROPAGATION_STYLE_INJECT=none suppresses native ClickHouse span propagation.
				t.Setenv("DD_TRACE_PROPAGATION_STYLE_INJECT", "none")
				noPropQueryID := fmt.Sprintf("dd-trace-no-prop-%d", ts)
				require.NoError(t, conn.QueryRow(clickhouse.Context(sampledCtx, clickhouse.WithQueryID(noPropQueryID)), "SELECT queryID()").Scan(&gotQueryID))
				assert.Equal(t, noPropQueryID, gotQueryID)

				require.NoError(t, conn.Exec(t.Context(), "SYSTEM FLUSH LOGS"))

				serverTraceID, serverParentSpanID := queryServerParentSpan(t, conn, wantQueryID)
				assert.Equal(t, hex.EncodeToString(traceIDBytes[:]), serverTraceID)
				assert.Equal(t, querySpan.SpanID(), serverParentSpanID)

				serverTraceID, serverParentSpanID = queryServerParentSpan(t, conn, callerQueryID)
				assert.Equal(t, callerTraceID.String(), serverTraceID)
				assert.Equal(t, binary.BigEndian.Uint64(callerSpanID[:]), serverParentSpanID)

				var serverSpanCount uint64
				require.NoError(t, conn.QueryRow(
					t.Context(),
					"SELECT count() FROM system.opentelemetry_span_log WHERE attribute['clickhouse.query_id'] = ?",
					noPropQueryID,
				).Scan(&serverSpanCount))
				assert.Equal(t, uint64(0), serverSpanCount)
			}
			if protocol == clickhouse.HTTP {
				reader, err := conn.QueryFormat(ctx, "CSV", "SELECT toUInt8(11)")
				require.NoError(t, err)
				data, err := io.ReadAll(reader)
				require.NoError(t, err)
				require.NoError(t, reader.Close())
				assert.Equal(t, "11\n", string(data))
				require.Len(t, mt.FinishedSpans(), 7)
			}
		})
	}
}

func queryServerParentSpan(t *testing.T, conn clickhouse.Conn, queryID string) (traceID string, parentSpanID uint64) {
	t.Helper()
	err := conn.QueryRow(
		t.Context(),
		"SELECT lower(replaceAll(toString(h.trace_id), '-', '')), h.parent_span_id "+
			"FROM system.opentelemetry_span_log AS q "+
			"JOIN system.opentelemetry_span_log AS h ON q.trace_id = h.trace_id AND q.parent_span_id = h.span_id "+
			"WHERE q.attribute['clickhouse.query_id'] = ? LIMIT 1",
		queryID,
	).Scan(&traceID, &parentSpanID)
	require.NoError(t, err)
	return traceID, parentSpanID
}
