// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package clickhouse

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	oteltrace "go.opentelemetry.io/otel/trace"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils"
)

type mockConn struct {
	clickhouse.Conn
	err    error
	batch  driver.Batch
	called string
	ctx    context.Context
	query  string
}

func (m *mockConn) call(ctx context.Context, method, query string) error {
	m.called, m.ctx, m.query = method, ctx, query
	return m.err
}

func (m *mockConn) Select(ctx context.Context, _ any, query string, _ ...any) error {
	return m.call(ctx, "Select", query)
}

func (m *mockConn) Query(ctx context.Context, query string, _ ...any) (driver.Rows, error) {
	return nil, m.call(ctx, "Query", query)
}

func (m *mockConn) QueryRow(ctx context.Context, query string, _ ...any) driver.Row {
	return &mockRow{err: m.call(ctx, "QueryRow", query)}
}

func (m *mockConn) Exec(ctx context.Context, query string, _ ...any) error {
	return m.call(ctx, "Exec", query)
}

func (m *mockConn) AsyncInsert(ctx context.Context, query string, _ bool, _ ...any) error {
	return m.call(ctx, "AsyncInsert", query)
}

func (m *mockConn) PrepareBatch(ctx context.Context, query string, _ ...driver.PrepareBatchOption) (driver.Batch, error) {
	return m.batch, m.call(ctx, "PrepareBatch", query)
}

func (m *mockConn) QueryFormat(ctx context.Context, _ string, query string, _ ...any) (io.ReadCloser, error) {
	return nil, m.call(ctx, "QueryFormat", query)
}

func (m *mockConn) InsertFormat(ctx context.Context, _ string, query string, _ io.Reader) error {
	return m.call(ctx, "InsertFormat", query)
}

func (m *mockConn) Ping(ctx context.Context) error { return m.call(ctx, "Ping", "") }
func (m *mockConn) Close() error {
	m.called = "Close"
	return m.err
}

type mockRow struct {
	driver.Row
	err error
}

func (r *mockRow) Err() error { return r.err }

type mockBatch struct {
	driver.Batch
	err    error
	called string
}

func (b *mockBatch) Send() error {
	b.called = "Send"
	return b.err
}

func (b *mockBatch) Flush() error {
	b.called = "Flush"
	return b.err
}

func (b *mockBatch) Abort() error {
	b.called = "Abort"
	return b.err
}

func TestSpanMetadata(t *testing.T) {
	testutils.SetGlobalServiceName(t, "global-service")
	tests := []struct {
		name          string
		opts          []Option
		service       string
		serviceSource any
		tags          map[string]any
	}{
		{
			name:    "defaults",
			service: "global-service",
			// The tracer omits the source when the service is the global one.
			serviceSource: nil,
			tags:          map[string]any{ext.PeerService: nil, ext.TargetHost: nil, ext.DBName: nil, ext.DBUser: nil},
		},
		{
			name:    "empty service",
			opts:    []Option{WithService("")},
			service: "global-service",
		},
		{
			name: "options",
			opts: []Option{
				WithService("custom-service"), WithPeerService("analytics-prod"),
				WithHost("ch.example.com"), WithPort("9440"), WithDatabase("analytics"), WithUser("reader"),
			},
			service:       "custom-service",
			serviceSource: instrumentation.ServiceSourceWithServiceOption,
			tags: map[string]any{
				ext.PeerService:           "analytics-prod",
				"_dd.peer.service.source": ext.PeerService,
				ext.TargetHost:            "ch.example.com",
				ext.TargetPort:            "9440",
				ext.DBName:                "analytics",
				ext.DBUser:                "reader",
			},
		},
		{
			name: "custom tags",
			opts: []Option{
				WithDatabase("analytics"), WithCustomTag("custom.tag", "custom-value"),
				WithCustomTag(ext.DBName, "override"),
			},
			service: "global-service",
			tags:    map[string]any{"custom.tag": "custom-value", ext.DBName: "override"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()
			parent, ctx := tracer.StartSpanFromContext(t.Context(), "request", tracer.ServiceName("parent-service"))
			defer parent.Finish()
			require.NoError(t, Wrap(&mockConn{}, tt.opts...).Select(ctx, nil, "SELECT 1"))

			spans := mt.FinishedSpans()
			require.Equal(t, 1, len(spans))
			s := spans[0]
			assert.Equal(t, parent.Context().SpanID(), s.ParentID())
			assert.Equal(t, "clickhouse.query", s.OperationName())
			assert.Equal(t, tt.service, s.Tag(ext.ServiceName))
			assert.Equal(t, tt.serviceSource, s.Tag(ext.KeyServiceSource))
			for key, value := range map[string]string{
				ext.SpanType:  ext.SpanTypeSQL,
				ext.SpanKind:  ext.SpanKindClient,
				ext.Component: "ClickHouse/clickhouse-go.v2",
				ext.DBSystem:  "clickhouse",
			} {
				assert.Equal(t, value, s.Tag(key))
			}
			for key, value := range tt.tags {
				assert.Equal(t, value, s.Tag(key), key)
			}
			assert.Equal(t, string(instrumentation.PackageClickHouseV2), s.Integration())
			assert.Nil(t, s.Tag(ext.DBStatement))
			assert.Nil(t, s.Tag(ext.DBType))
		})
	}
}

func TestOpen(t *testing.T) {
	tests := []struct {
		name string
		opt  *clickhouse.Options
		opts []Option
		tags map[string]any
	}{
		{
			name: "nil options",
			tags: map[string]any{ext.TargetHost: nil, ext.TargetPort: nil, ext.DBName: nil, ext.DBUser: nil},
		},
		{
			name: "single address",
			opt: &clickhouse.Options{
				Addr: []string{"ch.example.com:9440"},
				Auth: clickhouse.Auth{Database: "analytics", Username: "reader"},
			},
			tags: map[string]any{
				ext.TargetHost: "ch.example.com", ext.TargetPort: "9440",
				ext.DBName: "analytics", ext.DBUser: "reader",
			},
		},
		{
			name: "address without port",
			opt:  &clickhouse.Options{Addr: []string{"ch.example.com"}},
			tags: map[string]any{ext.TargetHost: "ch.example.com", ext.TargetPort: nil},
		},
		{
			name: "several addresses",
			opt:  &clickhouse.Options{Addr: []string{"ch1.example.com:9000", "ch2.example.com:9000"}},
			tags: map[string]any{ext.TargetHost: nil, ext.TargetPort: nil},
		},
		{
			name: "options take precedence",
			opt: &clickhouse.Options{
				Addr: []string{"ch.example.com:9440"},
				Auth: clickhouse.Auth{Database: "analytics", Username: "reader"},
			},
			opts: []Option{WithHost("proxy"), WithPort("9000"), WithDatabase("other"), WithUser("writer")},
			tags: map[string]any{
				ext.TargetHost: "proxy", ext.TargetPort: "9000",
				ext.DBName: "other", ext.DBUser: "writer",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn, err := Open(tt.opt, tt.opts...)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, conn.Close()) })
			traced, ok := conn.(*tracedConn)
			require.True(t, ok)
			for key, value := range tt.tags {
				if value == nil {
					assert.NotContains(t, traced.cfg.spanConfig.Tags, key)
				} else {
					assert.Equal(t, value, traced.cfg.spanConfig.Tags[key], key)
				}
			}
		})
	}
}

func TestConnOperations(t *testing.T) {
	const query = "SELECT 1"
	operations := []struct {
		name, queryType string
		call            func(context.Context, clickhouse.Conn) error
	}{
		{"Select", "Query", func(ctx context.Context, c clickhouse.Conn) error { return c.Select(ctx, nil, query) }},
		{"Query", "Query", func(ctx context.Context, c clickhouse.Conn) error {
			_, err := c.Query(ctx, query)
			return err
		}},
		{"QueryRow", "Query", func(ctx context.Context, c clickhouse.Conn) error { return c.QueryRow(ctx, query).Err() }},
		{"Exec", "Exec", func(ctx context.Context, c clickhouse.Conn) error { return c.Exec(ctx, query) }},
		{"AsyncInsert", "Exec", func(ctx context.Context, c clickhouse.Conn) error { return c.AsyncInsert(ctx, query, true) }},
		{"PrepareBatch", "Prepare", func(ctx context.Context, c clickhouse.Conn) error {
			_, err := c.PrepareBatch(ctx, query)
			return err
		}},
		{"QueryFormat", "Query", func(ctx context.Context, c clickhouse.Conn) error {
			_, err := c.QueryFormat(ctx, "CSV", query)
			return err
		}},
		{"InsertFormat", "Exec", func(ctx context.Context, c clickhouse.Conn) error { return c.InsertFormat(ctx, "CSV", query, nil) }},
		{"Ping", "Ping", func(ctx context.Context, c clickhouse.Conn) error { return c.Ping(ctx) }},
	}
	for _, op := range operations {
		for _, driverErr := range []error{nil, errors.New("driver failure")} {
			t.Run(fmt.Sprintf("%s/error=%v", op.name, driverErr), func(t *testing.T) {
				mt := mocktracer.Start()
				defer mt.Stop()
				mock := &mockConn{err: driverErr, batch: &mockBatch{}}
				type ctxKey struct{}
				ctx := context.WithValue(t.Context(), ctxKey{}, "preserved")
				assertDriverError(t, driverErr, op.call(ctx, Wrap(mock)))
				assert.Equal(t, op.name, mock.called)
				require.NotNil(t, mock.ctx)
				assert.Equal(t, "preserved", mock.ctx.Value(ctxKey{}))
				resource := query
				if op.name == "Ping" {
					resource = "Ping"
					assert.Equal(t, "", mock.query)
				} else {
					assert.Equal(t, query, mock.query)
				}
				// Query and QueryFormat finish without reading or closing results.
				spans := mt.FinishedSpans()
				require.Equal(t, 1, len(spans))
				gotSpan, ok := tracer.SpanFromContext(mock.ctx)
				require.True(t, ok)
				assert.Equal(t, spans[0].SpanID(), gotSpan.Context().SpanID())
				assert.Equal(t, "clickhouse.query", spans[0].OperationName())
				assert.Equal(t, op.queryType, spans[0].Tag("sql.query_type"))
				assert.Equal(t, resource, spans[0].Tag(ext.ResourceName))
				assertSpanError(t, spans[0], driverErr)
			})
		}
	}
}

func TestErrorCheckAndResourceOverride(t *testing.T) {
	for _, driverErr := range []error{nil, errors.New("driver failure")} {
		for _, report := range []bool{false, true} {
			t.Run(fmt.Sprintf("error=%v/report=%t", driverErr, report), func(t *testing.T) {
				mt := mocktracer.Start()
				defer mt.Stop()
				checked := false
				conn := Wrap(&mockConn{err: driverErr}, WithResourceName("fixed"), WithErrorCheck(func(err error) bool {
					assertDriverError(t, driverErr, err)
					checked = true
					return report
				}))
				assertDriverError(t, driverErr, conn.Exec(t.Context(), "SELECT 1"))
				assert.Equal(t, driverErr != nil, checked)
				spans := mt.FinishedSpans()
				require.Equal(t, 1, len(spans))
				assert.Equal(t, "fixed", spans[0].Tag(ext.ResourceName))
				if report {
					assertSpanError(t, spans[0], driverErr)
				} else {
					assertSpanError(t, spans[0], nil)
				}
			})
		}
	}
}

func TestBatchOperations(t *testing.T) {
	for _, method := range []string{"Send", "Flush", "Abort"} {
		for _, driverErr := range []error{nil, errors.New("driver failure"), clickhouse.ErrBatchAlreadySent} {
			t.Run(fmt.Sprintf("%s/error=%v", method, driverErr), func(t *testing.T) {
				mt := mocktracer.Start()
				defer mt.Stop()
				parent, ctx := tracer.StartSpanFromContext(t.Context(), "request")
				defer parent.Finish()
				mock := &mockBatch{err: driverErr}
				conn := Wrap(&mockConn{batch: mock}, WithPeerService("analytics-prod"))
				batch, err := conn.PrepareBatch(ctx, "INSERT INTO logs")
				require.NoError(t, err)
				call := map[string]func() error{"Send": batch.Send, "Flush": batch.Flush, "Abort": batch.Abort}[method]
				assertDriverError(t, driverErr, call())
				assert.Equal(t, method, mock.called)
				spans := mt.FinishedSpans()
				if method == "Abort" && errors.Is(driverErr, clickhouse.ErrBatchAlreadySent) {
					require.Equal(t, 1, len(spans))
					return
				}
				require.Equal(t, 2, len(spans))
				assert.Equal(t, "clickhouse.query", spans[1].OperationName())
				assert.Equal(t, "Batch"+method, spans[1].Tag("sql.query_type"))
				assert.Equal(t, "INSERT INTO logs", spans[1].Tag(ext.ResourceName))
				assert.Equal(t, "analytics-prod", spans[1].Tag(ext.PeerService))
				assert.Equal(t, parent.Context().SpanID(), spans[1].ParentID())
				assertSpanError(t, spans[1], driverErr)
			})
		}
	}
}

func TestUntracedOperations(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()
	assert.Nil(t, Wrap(nil))
	mock := &mockConn{err: errors.New("close failure")}
	assertDriverError(t, mock.err, Wrap(mock).Close())
	assert.Equal(t, "Close", mock.called)
	assert.Equal(t, 0, len(mt.FinishedSpans()))
}

func TestWrapIdempotent(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()
	conn := Wrap(Wrap(&mockConn{}, WithService("inner")), WithService("outer"))
	require.NoError(t, conn.Exec(t.Context(), "SELECT 1"))
	spans := mt.FinishedSpans()
	require.Len(t, spans, 1)
	assert.Equal(t, "outer", spans[0].Tag(ext.ServiceName))
}

func assertDriverError(t *testing.T, want, got error) {
	t.Helper()
	if want == nil {
		require.NoError(t, got)
	} else {
		require.ErrorIs(t, got, want)
	}
}

func assertSpanError(t *testing.T, span *mocktracer.Span, err error) {
	t.Helper()
	if err == nil {
		assert.Nil(t, span.Tag(ext.Error))
	} else {
		assert.Equal(t, err.Error(), span.Tag(ext.ErrorMsg))
	}
}

// Cached connection tags must remain immutable across concurrent operations.
func TestConcurrentSpanMetadata(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()
	conn := Wrap(&mockConn{}, WithService("analytics"), WithHost("localhost")).(*tracedConn)
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Go(func() {
			span, _ := startQuerySpan(t.Context(), conn.cfg, "Exec", fmt.Sprintf("SELECT %d", i))
			finishSpan(span, conn.cfg, nil)
		})
	}
	wg.Wait()
	spans := mt.FinishedSpans()
	require.Len(t, spans, 32)
	resources := make(map[any]bool)
	for _, span := range spans {
		assert.Equal(t, "analytics", span.Tag(ext.ServiceName))
		assert.Equal(t, "localhost", span.Tag(ext.TargetHost))
		resources[span.Tag(ext.ResourceName)] = true
	}
	assert.Len(t, resources, 32)
	assert.NotContains(t, conn.cfg.spanConfig.Tags, ext.ResourceName)
	assert.NotContains(t, conn.cfg.spanConfig.Tags, "sql.query_type")
}

func TestErrorCheckExcludedFromDuration(t *testing.T) {
	const callbackDelay = 20 * time.Millisecond
	driverErr := errors.New("driver failure")

	t.Run("exec", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		conn := Wrap(&mockConn{err: driverErr}, WithErrorCheck(func(error) bool {
			time.Sleep(callbackDelay)
			return false
		}))
		assertDriverError(t, driverErr, conn.Exec(t.Context(), "SELECT 1"))

		spans := mt.FinishedSpans()
		require.Len(t, spans, 1)
		assert.Less(t, spans[0].FinishTime().Sub(spans[0].StartTime()), callbackDelay)
	})

	t.Run("batch_abort", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		conn := Wrap(&mockConn{batch: &mockBatch{err: driverErr}}, WithErrorCheck(func(error) bool {
			time.Sleep(callbackDelay)
			return true
		}))
		batch, err := conn.PrepareBatch(t.Context(), "INSERT INTO logs")
		require.NoError(t, err)
		assertDriverError(t, driverErr, batch.Abort())

		spans := mt.FinishedSpans()
		require.Len(t, spans, 2)
		assert.Less(t, spans[1].FinishTime().Sub(spans[1].StartTime()), callbackDelay)
	})
}

func TestNativeSpanPropagation(t *testing.T) {
	t.Run("noop tracer", func(t *testing.T) {
		span, ctx := tracer.StartSpanFromContext(t.Context(), "noop")
		defer span.Finish()
		assert.Equal(t, ctx, withClickHouseSpan(ctx, span.Context()))
	})

	styleTests := []struct {
		name       string
		injectEnv  string
		priority   string
		wantInject bool
		wantFlags  oteltrace.TraceFlags
	}{
		{name: "default sampled", priority: "1", wantInject: true, wantFlags: oteltrace.FlagsSampled},
		{name: "default unsampled", priority: "0", wantInject: true, wantFlags: 0},
		{name: "datadog sampled", injectEnv: "datadog", priority: "1", wantInject: true, wantFlags: oteltrace.FlagsSampled},
		{name: "datadog unsampled", injectEnv: "datadog", priority: "0", wantInject: true, wantFlags: 0},
		{name: "b3 multi sampled", injectEnv: "b3multi", priority: "1", wantInject: true, wantFlags: oteltrace.FlagsSampled},
		{name: "b3 single sampled", injectEnv: "b3 single header", priority: "1", wantInject: true, wantFlags: oteltrace.FlagsSampled},
		{name: "disabled none", injectEnv: "none", priority: "1", wantInject: false},
		{name: "baggage only", injectEnv: "baggage", priority: "1", wantInject: false},
	}
	for _, tt := range styleTests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("DD_TRACE_PROPAGATION_STYLE_INJECT", tt.injectEnv)
			mt := mocktracer.Start()
			defer mt.Stop()

			parent, err := tracer.Extract(tracer.TextMapCarrier{
				"x-datadog-trace-id":          "1",
				"x-datadog-parent-id":         "2",
				"x-datadog-sampling-priority": tt.priority,
			})
			require.NoError(t, err)
			span := tracer.StartSpan("clickhouse.query", tracer.ChildOf(parent))
			defer span.Finish()

			sc, ok := injectedSpanContext(span.Context())
			assert.Equal(t, tt.wantInject, ok)
			if !tt.wantInject {
				ctx := t.Context()
				assert.Equal(t, ctx, withClickHouseSpan(ctx, span.Context()))
				return
			}
			require.True(t, sc.IsValid())
			assert.Equal(t, oteltrace.TraceID(span.Context().TraceIDBytes()), sc.TraceID())
			var wantSpanID oteltrace.SpanID
			binary.BigEndian.PutUint64(wantSpanID[:], span.Context().SpanID())
			assert.Equal(t, wantSpanID, sc.SpanID())
			assert.Equal(t, tt.wantFlags, sc.TraceFlags())
		})
	}

	t.Run("custom datadog trace header", func(t *testing.T) {
		prop := tracer.NewPropagator(&tracer.PropagatorConfig{
			TraceHeader:    "x-custom-trace-id",
			ParentHeader:   "x-custom-parent-id",
			PriorityHeader: "x-custom-priority",
			InjectStyle:    "datadog",
		})
		require.NoError(t, tracer.Start(
			tracer.WithPropagator(prop),
			tracer.WithLogStartup(false),
			tracer.WithLogger(testutils.DiscardLogger()),
		))
		defer tracer.Stop()

		span := tracer.StartSpan("clickhouse.query")
		defer span.Finish()

		sc, ok := injectedSpanContext(span.Context())
		require.True(t, ok)
		assert.Equal(t, oteltrace.TraceID(span.Context().TraceIDBytes()), sc.TraceID())
		var wantSpanID oteltrace.SpanID
		binary.BigEndian.PutUint64(wantSpanID[:], span.Context().SpanID())
		assert.Equal(t, wantSpanID, sc.SpanID())
	})

	t.Run("rejects non-trace and incomplete custom propagators", func(t *testing.T) {
		cases := []struct {
			name   string
			inject func(ctx *tracer.SpanContext, w tracer.TextMapWriter)
		}{
			{
				name: "metadata only",
				inject: func(_ *tracer.SpanContext, w tracer.TextMapWriter) {
					w.Set("x-request-id", "req-123")
				},
			},
			{
				name: "single coinciding trace id header",
				inject: func(ctx *tracer.SpanContext, w tracer.TextMapWriter) {
					w.Set("x-request-id", strconv.FormatUint(ctx.SpanID(), 10))
				},
			},
			{
				name: "malformed traceparent only",
				inject: func(_ *tracer.SpanContext, w tracer.TextMapWriter) {
					w.Set("traceparent", "not-a-traceparent")
				},
			},
			{
				name: "b3 sampling only",
				inject: func(_ *tracer.SpanContext, w tracer.TextMapWriter) {
					w.Set("b3", "1")
				},
			},
			{
				name: "b3 trace id without span id",
				inject: func(ctx *tracer.SpanContext, w tracer.TextMapWriter) {
					w.Set("x-b3-traceid", ctx.TraceID())
				},
			},
			{
				name: "cleared traceparent mixed case",
				inject: func(ctx *tracer.SpanContext, w tracer.TextMapWriter) {
					_ = tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "tracecontext"}).Inject(ctx, w)
					w.Set("Traceparent", "   ")
				},
			},
			{
				name: "cleared datadog headers",
				inject: func(ctx *tracer.SpanContext, w tracer.TextMapWriter) {
					_ = tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog"}).Inject(ctx, w)
					w.Set("X-Datadog-Trace-Id", "")
				},
			},
			{
				name: "overwritten datadog header",
				inject: func(ctx *tracer.SpanContext, w tracer.TextMapWriter) {
					_ = tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog"}).Inject(ctx, w)
					w.Set("x-datadog-parent-id", "not-a-span-id")
				},
			},
			{
				name: "cleared datadog trace id with matching legacy baggage",
				inject: func(ctx *tracer.SpanContext, w tracer.TextMapWriter) {
					_ = tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog"}).Inject(ctx, w)
					w.Set("x-datadog-trace-id", "")
					traceBytes := ctx.TraceIDBytes()
					w.Set(tracer.DefaultBaggageHeaderPrefix+"id", strconv.FormatUint(binary.BigEndian.Uint64(traceBytes[8:]), 10))
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				require.NoError(t, tracer.Start(
					tracer.WithPropagator(funcPropagator(tc.inject)),
					tracer.WithLogStartup(false),
					tracer.WithLogger(testutils.DiscardLogger()),
				))
				defer tracer.Stop()

				span := tracer.StartSpan("clickhouse.query")
				defer span.Finish()

				_, ok := injectedSpanContext(span.Context())
				assert.False(t, ok)
			})
		}
	})

	t.Run("surviving format after another format is cleared", func(t *testing.T) {
		prop := funcPropagator(func(ctx *tracer.SpanContext, w tracer.TextMapWriter) {
			_ = tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog,tracecontext"}).Inject(ctx, w)
			w.Set("Traceparent", "")
		})
		require.NoError(t, tracer.Start(
			tracer.WithPropagator(prop),
			tracer.WithLogStartup(false),
			tracer.WithLogger(testutils.DiscardLogger()),
		))
		defer tracer.Stop()

		span := tracer.StartSpan("clickhouse.query")
		defer span.Finish()

		sc, ok := injectedSpanContext(span.Context())
		require.True(t, ok)
		assert.Equal(t, oteltrace.TraceID(span.Context().TraceIDBytes()), sc.TraceID())
	})

	t.Run("skips injection when unused", func(t *testing.T) {
		prop := &countingPropagator{Propagator: tracer.NewPropagator(nil)}
		require.NoError(t, tracer.Start(
			tracer.WithPropagator(prop),
			tracer.WithLogStartup(false),
			tracer.WithLogger(testutils.DiscardLogger()),
		))
		defer tracer.Stop()

		canceledCtx, cancel := context.WithCancel(t.Context())
		cancel()

		// HTTP via Open, raw Wrap, and re-wrapped tracedConn must all skip tracer.Inject.
		httpOpen, err := Open(&clickhouse.Options{Protocol: clickhouse.HTTP})
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, httpOpen.Close()) })
		_ = httpOpen.Exec(canceledCtx, "SELECT 1")
		_ = Wrap(httpOpen, WithService("rewrapped")).Exec(canceledCtx, "SELECT 1")

		rawHTTP, err := clickhouse.Open(&clickhouse.Options{Protocol: clickhouse.HTTP})
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, rawHTTP.Close()) })
		_ = Wrap(rawHTTP).Exec(canceledCtx, "SELECT 1")

		// Custom DialStrategy can override transport to HTTP, so Open, raw Wrap, and re-wrap skip injection.
		customDialOpts := &clickhouse.Options{
			Protocol:     clickhouse.Native,
			DialStrategy: clickhouse.DefaultDialStrategy,
		}
		dialOpen, err := Open(customDialOpts)
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, dialOpen.Close()) })
		_ = dialOpen.Exec(canceledCtx, "SELECT 1")
		_ = Wrap(dialOpen, WithService("rewrapped")).Exec(canceledCtx, "SELECT 1")

		rawDial, err := clickhouse.Open(customDialOpts)
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, rawDial.Close()) })
		_ = Wrap(rawDial).Exec(canceledCtx, "SELECT 1")

		// Opaque/decorated connections skip injection because their transport is unknown.
		require.NoError(t, Wrap(&mockConn{}).Exec(t.Context(), "SELECT 1"))

		// Format methods are HTTP-only and skip injection even on native connections.
		nativeOpen, err := Open(&clickhouse.Options{Protocol: clickhouse.Native})
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, nativeOpen.Close()) })
		_, _ = nativeOpen.QueryFormat(canceledCtx, "CSV", "SELECT 1")
		_ = nativeOpen.InsertFormat(canceledCtx, "CSV", "INSERT INTO t", nil)
		assert.Zero(t, prop.injects)

		// Caller-supplied clickhouse.WithSpan skips injection and is preserved unchanged.
		callerSpan := oteltrace.NewSpanContext(oteltrace.SpanContextConfig{
			TraceID:    oteltrace.TraceID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
			SpanID:     oteltrace.SpanID{1, 2, 3, 4, 5, 6, 7, 8},
			TraceFlags: oteltrace.FlagsSampled,
		})
		callerCtx := clickhouse.Context(t.Context(), clickhouse.WithSpan(callerSpan))
		callerMock := &mockConn{}
		require.NoError(t, wrap(callerMock, true).Exec(callerCtx, "SELECT 1"))
		assert.Zero(t, prop.injects)
		var gotOpts, wantOpts clickhouse.QueryOptions
		clickhouse.Context(callerMock.ctx, func(o *clickhouse.QueryOptions) error {
			gotOpts = *o
			return nil
		})
		clickhouse.Context(callerCtx, func(o *clickhouse.QueryOptions) error {
			wantOpts = *o
			return nil
		})
		assert.Equal(t, wantOpts, gotOpts)

		// Native via Open, raw Wrap, and re-wrapped tracedConn each invoke tracer.Inject once.
		_ = nativeOpen.Exec(canceledCtx, "SELECT 1")
		assert.Equal(t, 1, prop.injects)

		_ = Wrap(nativeOpen, WithService("rewrapped")).Exec(canceledCtx, "SELECT 1")
		assert.Equal(t, 2, prop.injects)

		rawNative, err := clickhouse.Open(&clickhouse.Options{Protocol: clickhouse.Native})
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, rawNative.Close()) })
		_ = Wrap(rawNative).Exec(canceledCtx, "SELECT 1")
		assert.Equal(t, 3, prop.injects)
	})
}

type countingPropagator struct {
	tracer.Propagator
	injects int
}

func (p *countingPropagator) Inject(ctx *tracer.SpanContext, carrier any) error {
	p.injects++
	return p.Propagator.Inject(ctx, carrier)
}

type funcPropagator func(ctx *tracer.SpanContext, w tracer.TextMapWriter)

func (f funcPropagator) Inject(ctx *tracer.SpanContext, carrier any) error {
	if w, ok := carrier.(tracer.TextMapWriter); ok {
		f(ctx, w)
	}
	return nil
}

func (funcPropagator) Extract(any) (*tracer.SpanContext, error) {
	return nil, tracer.ErrSpanContextNotFound
}

type panickingConn struct {
	clickhouse.Conn
	batch driver.Batch
}

func (*panickingConn) Exec(context.Context, string, ...any) error          { panic("exec boom") }
func (*panickingConn) QueryRow(context.Context, string, ...any) driver.Row { panic("queryrow boom") }

func (p *panickingConn) PrepareBatch(context.Context, string, ...driver.PrepareBatchOption) (driver.Batch, error) {
	return p.batch, nil
}

type panickingBatch struct{ driver.Batch }

func (*panickingBatch) Abort() error { panic("abort boom") }

func TestPanicFinishesSpan(t *testing.T) {
	tests := []struct {
		name      string
		wantPanic string
		wantOp    string
		wantCount int
		run       func(t *testing.T, conn clickhouse.Conn)
	}{
		{
			name: "Exec", wantPanic: "exec boom", wantOp: "Exec", wantCount: 1,
			run: func(t *testing.T, conn clickhouse.Conn) { _ = conn.Exec(t.Context(), "SELECT 1") },
		},
		{
			name: "QueryRow", wantPanic: "queryrow boom", wantOp: "Query", wantCount: 1,
			run: func(t *testing.T, conn clickhouse.Conn) { _ = conn.QueryRow(t.Context(), "SELECT 1") },
		},
		{
			name: "Batch.Abort", wantPanic: "abort boom", wantOp: "BatchAbort", wantCount: 2,
			run: func(t *testing.T, conn clickhouse.Conn) {
				b, err := conn.PrepareBatch(t.Context(), "INSERT INTO t")
				require.NoError(t, err)
				_ = b.Abort()
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()

			conn := Wrap(&panickingConn{batch: &panickingBatch{}})
			assert.PanicsWithValue(t, tt.wantPanic, func() { tt.run(t, conn) })
			assert.Empty(t, mt.OpenSpans())
			spans := mt.FinishedSpans()
			require.Len(t, spans, tt.wantCount)
			assert.Equal(t, tt.wantOp, spans[len(spans)-1].Tag("sql.query_type"))
		})
	}
}
