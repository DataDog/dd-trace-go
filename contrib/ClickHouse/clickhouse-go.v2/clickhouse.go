// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package clickhouse

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	oteltrace "go.opentelemetry.io/otel/trace"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"
)

var instr *instrumentation.Instrumentation

func init() {
	instr = instrumentation.Load(instrumentation.PackageClickHouseV2)
}

// Open is equivalent to [clickhouse.Open], returning a connection augmented
// with tracing. It sets the db.name and db.user tags from opt, and the
// out.host and out.port tags when opt has exactly one address. Options passed
// to Open take precedence over those values.
func Open(opt *clickhouse.Options, opts ...Option) (clickhouse.Conn, error) {
	conn, err := clickhouse.Open(opt)
	if err != nil {
		return nil, err
	}
	return Wrap(conn, append(optionsFrom(opt), opts...)...), nil
}

// optionsFrom returns options for the connection tags available in opt.
func optionsFrom(opt *clickhouse.Options) []Option {
	if opt == nil {
		return nil
	}
	opts := []Option{WithDatabase(opt.Auth.Database), WithUser(opt.Auth.Username)}
	// With several addresses, the driver chooses one per connection.
	if len(opt.Addr) == 1 {
		host, port, err := net.SplitHostPort(opt.Addr[0])
		if err != nil {
			host, port = opt.Addr[0], ""
		}
		opts = append(opts, WithHost(host), WithPort(port))
	}
	return opts
}

// Wrap traces calls on a ClickHouse connection:
//
//	conn = clickhousetrace.Wrap(conn, clickhousetrace.WithPeerService("analytics"))
//	err := conn.Ping(ctx)
//
// Use the wrapped connection in place of conn, and pass request contexts to
// its methods to attach spans to a parent. Options set span metadata without
// changing the underlying connection. Prefer [Open] when you construct the
// connection, since it also sets connection tags. Wrap(nil) returns nil.
func Wrap(conn clickhouse.Conn, opts ...Option) clickhouse.Conn {
	if conn == nil {
		return nil
	}
	if tc, ok := conn.(*tracedConn); ok {
		conn = tc.Conn
	}
	cfg := newConfig(opts...)
	spanOpts := []tracer.StartSpanOption{
		tracer.SpanType(ext.SpanTypeSQL),
		tracer.Tag(ext.Component, string(instrumentation.PackageClickHouseV2)),
		tracer.Tag(ext.SpanKind, ext.SpanKindClient),
		tracer.Tag(ext.DBSystem, "clickhouse"),
		instrumentation.ServiceNameWithSource(cfg.serviceName, cfg.serviceSource),
	}
	for key, value := range map[string]string{
		ext.PeerService: cfg.peerService,
		ext.TargetHost:  cfg.host,
		ext.TargetPort:  cfg.port,
		ext.DBName:      cfg.database,
		ext.DBUser:      cfg.user,
	} {
		if value != "" {
			spanOpts = append(spanOpts, tracer.Tag(key, value))
		}
	}
	// Custom tags come last so they win over connection tags with the same key.
	for key, value := range cfg.customTags {
		spanOpts = append(spanOpts, tracer.Tag(key, value))
	}
	cfg.spanConfig = tracer.NewStartSpanConfig(spanOpts...)
	return &tracedConn{Conn: conn, cfg: cfg}
}

// tracedConn delegates to a ClickHouse connection and traces selected calls.
type tracedConn struct {
	clickhouse.Conn
	cfg *config
}

// startSpan begins a clickhouse.query span with the supplied context and metadata.
func startSpan(ctx context.Context, cfg *config, queryType, query string, extraOpts ...tracer.StartSpanOption) (*tracer.Span, context.Context) {
	resource := query
	if cfg.resourceName != "" {
		resource = cfg.resourceName
	} else if resource == "" {
		resource = queryType
	}

	opts := []tracer.StartSpanOption{
		tracer.WithTags(map[string]any{
			ext.ResourceName: resource,
			"sql.query_type": queryType,
		}),
		tracer.WithStartSpanConfig(cfg.spanConfig),
	}
	if len(extraOpts) > 0 {
		opts = append(opts, extraOpts...)
	}
	return tracer.StartSpanFromContext(ctx, "clickhouse.query", opts...)
}

// startQuerySpan begins a clickhouse.query span and attaches its span context
// via clickhouse.WithSpan so native ClickHouse server spans link to it while
// preserving any existing clickhouse.QueryOptions on ctx.
func startQuerySpan(ctx context.Context, cfg *config, queryType, query string) (*tracer.Span, context.Context) {
	span, spanCtx := startSpan(ctx, cfg, queryType, query)
	return span, withClickHouseSpan(spanCtx, span.Context())
}

// withClickHouseSpan attaches sctx to ctx using clickhouse.WithSpan when sctx
// represents a valid trace and span ID, preserving existing QueryOptions.
func withClickHouseSpan(ctx context.Context, sctx *tracer.SpanContext) context.Context {
	if otelCtx := otelSpanContext(sctx); otelCtx.IsValid() {
		return clickhouse.Context(ctx, clickhouse.WithSpan(otelCtx))
	}
	return ctx
}

// otelSpanContext converts a Datadog SpanContext to an OpenTelemetry
// SpanContext for ClickHouse native protocol propagation.
func otelSpanContext(sctx *tracer.SpanContext) oteltrace.SpanContext {
	if sctx == nil {
		return oteltrace.SpanContext{}
	}
	var spanID oteltrace.SpanID
	binary.BigEndian.PutUint64(spanID[:], sctx.SpanID())

	var flags oteltrace.TraceFlags
	if priority, ok := sctx.SamplingPriority(); ok && priority >= ext.PriorityAutoKeep {
		flags = oteltrace.FlagsSampled
	}

	return oteltrace.NewSpanContext(oteltrace.SpanContextConfig{
		TraceID:    oteltrace.TraceID(sctx.TraceIDBytes()),
		SpanID:     spanID,
		TraceFlags: flags,
	})
}

// finishSpan finishes span at the current time before running cfg.errCheck.
func finishSpan(span *tracer.Span, cfg *config, err error) {
	finishSpanAt(span, cfg, err, time.Now())
}

// finishSpanAt finishes span at finishTime, applying cfg.errCheck without
// including callback latency in the reported span duration.
func finishSpanAt(span *tracer.Span, cfg *config, err error, finishTime time.Time) {
	if err != nil && cfg.errCheck != nil && !cfg.errCheck(err) {
		err = nil
	}
	span.Finish(tracer.WithError(err), tracer.FinishTime(finishTime))
}

// Select traces the full Select call, including its decoding into dest.
func (c *tracedConn) Select(ctx context.Context, dest any, query string, args ...any) error {
	span, spanCtx := startQuerySpan(ctx, c.cfg, "Query", query)
	err := c.Conn.Select(spanCtx, dest, query, args...)
	finishSpan(span, c.cfg, err)
	return err
}

// Query traces the call that opens rows; later iteration and scans are untraced.
func (c *tracedConn) Query(ctx context.Context, query string, args ...any) (driver.Rows, error) {
	span, spanCtx := startQuerySpan(ctx, c.cfg, "Query", query)
	rows, err := c.Conn.Query(spanCtx, query, args...)
	finishSpan(span, c.cfg, err)
	return rows, err
}

// QueryRow reports an error already available from Row.Err when the call returns.
// A later Scan call is outside the span.
func (c *tracedConn) QueryRow(ctx context.Context, query string, args ...any) driver.Row {
	span, spanCtx := startQuerySpan(ctx, c.cfg, "Query", query)
	row := c.Conn.QueryRow(spanCtx, query, args...)
	finishSpan(span, c.cfg, row.Err())
	return row
}

// PrepareBatch traces preparation and returns a batch whose Send, Flush, and
// Abort calls are traced separately. The batch uses ctx for those later spans.
func (c *tracedConn) PrepareBatch(ctx context.Context, query string, opts ...driver.PrepareBatchOption) (driver.Batch, error) {
	span, spanCtx := startQuerySpan(ctx, c.cfg, "Prepare", query)
	batch, err := c.Conn.PrepareBatch(spanCtx, query, opts...)
	finishSpan(span, c.cfg, err)
	if err != nil {
		return nil, err
	}
	return &tracedBatch{Batch: batch, cfg: c.cfg, query: query, ctx: ctx}, nil
}

// Exec traces the driver call and returns its error unchanged.
func (c *tracedConn) Exec(ctx context.Context, query string, args ...any) error {
	span, spanCtx := startQuerySpan(ctx, c.cfg, "Exec", query)
	err := c.Conn.Exec(spanCtx, query, args...)
	finishSpan(span, c.cfg, err)
	return err
}

// AsyncInsert traces the driver call as an Exec operation. The wait argument is
// passed through unchanged; with wait false, the span does not await insertion.
func (c *tracedConn) AsyncInsert(ctx context.Context, query string, wait bool, args ...any) error {
	span, spanCtx := startQuerySpan(ctx, c.cfg, "Exec", query)
	err := c.Conn.AsyncInsert(spanCtx, query, wait, args...)
	finishSpan(span, c.cfg, err)
	return err
}

// QueryFormat traces the call that opens the reader; later reads are untraced.
func (c *tracedConn) QueryFormat(ctx context.Context, format, query string, args ...any) (io.ReadCloser, error) {
	span, spanCtx := startQuerySpan(ctx, c.cfg, "Query", query)
	rc, err := c.Conn.QueryFormat(spanCtx, format, query, args...)
	finishSpan(span, c.cfg, err)
	return rc, err
}

// InsertFormat traces the driver call, including its reads from data.
func (c *tracedConn) InsertFormat(ctx context.Context, format, query string, data io.Reader) error {
	span, spanCtx := startQuerySpan(ctx, c.cfg, "Exec", query)
	err := c.Conn.InsertFormat(spanCtx, format, query, data)
	finishSpan(span, c.cfg, err)
	return err
}

// Ping traces a connectivity check with "Ping" as its default resource.
func (c *tracedConn) Ping(ctx context.Context) error {
	span, spanCtx := startSpan(ctx, c.cfg, "Ping", "")
	err := c.Conn.Ping(spanCtx)
	finishSpan(span, c.cfg, err)
	return err
}
