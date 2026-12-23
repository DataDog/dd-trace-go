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
	"reflect"
	"strconv"
	"strings"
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
	if opt.Protocol == clickhouse.HTTP {
		opts = append(opts, OptionFn(func(cfg *config) {
			cfg.skipNativePropagation = true
		}))
	}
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
	if cfg.skipNativePropagation {
		return span, spanCtx
	}
	return span, withClickHouseSpan(spanCtx, span.Context())
}

// queryOptionsSpanFieldIndex caches the field index of clickhouse.QueryOptions.span
// so withSpanIfUnset can detect caller-supplied WithSpan contexts without unsafe.
var queryOptionsSpanFieldIndex = func() []int {
	if field, ok := reflect.TypeFor[clickhouse.QueryOptions]().FieldByName("span"); ok {
		return field.Index
	}
	return nil
}()

// withClickHouseSpan attaches sctx to ctx using clickhouse.WithSpan when
// outbound trace propagation is enabled and the caller did not already supply a
// ClickHouse span context, preserving all other clickhouse.QueryOptions.
func withClickHouseSpan(ctx context.Context, sctx *tracer.SpanContext) context.Context {
	injected := false
	nextCtx := clickhouse.Context(ctx, func(o *clickhouse.QueryOptions) error {
		if hasClickHouseSpan(o) {
			return nil
		}
		otelCtx, ok := injectedSpanContext(sctx)
		if !ok {
			return nil
		}
		injected = true
		return clickhouse.WithSpan(otelCtx)(o)
	})
	if !injected {
		return ctx
	}
	return nextCtx
}

func hasClickHouseSpan(o *clickhouse.QueryOptions) bool {
	if o == nil || len(queryOptionsSpanFieldIndex) == 0 {
		return false
	}
	return !reflect.ValueOf(o).Elem().FieldByIndex(queryOptionsSpanFieldIndex).IsZero()
}

// traceparentCarrier captures outbound headers written by tracer.Inject so
// native ClickHouse propagation honors DD_TRACE_PROPAGATION_STYLE_INJECT and
// custom tracer propagators without allocating a map.
type traceparentCarrier struct {
	traceparent string
	tracestate  string
	hasTrace    bool
}

func (c *traceparentCarrier) Set(key, val string) {
	if val == "" {
		return
	}
	switch strings.ToLower(key) {
	case "traceparent":
		c.traceparent = val
		c.hasTrace = true
	case "tracestate":
		c.tracestate = val
	case "baggage":
		// W3C baggage does not propagate trace context.
	default:
		c.hasTrace = true
	}
}

// injectedSpanContext invokes tracer.Inject so disabled outbound propagation
// (such as DD_TRACE_PROPAGATION_STYLE_INJECT=none) suppresses ClickHouse native
// span propagation, and converts the injected context to an OpenTelemetry SpanContext.
func injectedSpanContext(sctx *tracer.SpanContext) (oteltrace.SpanContext, bool) {
	if sctx == nil {
		return oteltrace.SpanContext{}, false
	}
	var carrier traceparentCarrier
	if err := tracer.Inject(sctx, &carrier); err != nil || !carrier.hasTrace {
		return oteltrace.SpanContext{}, false
	}
	if sc, ok := parseTraceparent(carrier.traceparent, carrier.tracestate); ok {
		return sc, true
	}
	sc := otelSpanContext(sctx)
	return sc, sc.IsValid()
}

func parseTraceparent(traceparent, tracestate string) (oteltrace.SpanContext, bool) {
	parts := strings.Split(strings.TrimSpace(traceparent), "-")
	if len(parts) != 4 || parts[0] != "00" || len(parts[3]) != 2 {
		return oteltrace.SpanContext{}, false
	}
	traceID, err := oteltrace.TraceIDFromHex(parts[1])
	if err != nil {
		return oteltrace.SpanContext{}, false
	}
	spanID, err := oteltrace.SpanIDFromHex(parts[2])
	if err != nil {
		return oteltrace.SpanContext{}, false
	}
	flags, err := strconv.ParseUint(parts[3], 16, 8)
	if err != nil {
		return oteltrace.SpanContext{}, false
	}
	var state oteltrace.TraceState
	if tracestate != "" {
		if parsed, err := oteltrace.ParseTraceState(tracestate); err == nil {
			state = parsed
		}
	}
	sc := oteltrace.NewSpanContext(oteltrace.SpanContextConfig{
		TraceID:    traceID,
		SpanID:     spanID,
		TraceFlags: oteltrace.TraceFlags(flags),
		TraceState: state,
	})
	return sc, sc.IsValid()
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
func (c *tracedConn) Select(ctx context.Context, dest any, query string, args ...any) (err error) {
	span, spanCtx := startQuerySpan(ctx, c.cfg, "Query", query)
	defer func() { finishSpan(span, c.cfg, err) }()
	return c.Conn.Select(spanCtx, dest, query, args...)
}

// Query traces the call that opens rows; later iteration and scans are untraced.
func (c *tracedConn) Query(ctx context.Context, query string, args ...any) (_ driver.Rows, err error) {
	span, spanCtx := startQuerySpan(ctx, c.cfg, "Query", query)
	defer func() { finishSpan(span, c.cfg, err) }()
	return c.Conn.Query(spanCtx, query, args...)
}

// QueryRow reports an error already available from Row.Err when the call returns.
// A later Scan call is outside the span.
func (c *tracedConn) QueryRow(ctx context.Context, query string, args ...any) (row driver.Row) {
	span, spanCtx := startQuerySpan(ctx, c.cfg, "Query", query)
	defer func() {
		var err error
		if row != nil {
			err = row.Err()
		}
		finishSpan(span, c.cfg, err)
	}()
	return c.Conn.QueryRow(spanCtx, query, args...)
}

// PrepareBatch traces preparation and returns a batch whose Send, Flush, and
// Abort calls are traced separately. The batch uses ctx for those later spans.
func (c *tracedConn) PrepareBatch(ctx context.Context, query string, opts ...driver.PrepareBatchOption) (_ driver.Batch, err error) {
	span, spanCtx := startQuerySpan(ctx, c.cfg, "Prepare", query)
	defer func() { finishSpan(span, c.cfg, err) }()
	batch, err := c.Conn.PrepareBatch(spanCtx, query, opts...)
	if err != nil {
		return nil, err
	}
	return &tracedBatch{Batch: batch, cfg: c.cfg, query: query, ctx: ctx}, nil
}

// Exec traces the driver call and returns its error unchanged.
func (c *tracedConn) Exec(ctx context.Context, query string, args ...any) (err error) {
	span, spanCtx := startQuerySpan(ctx, c.cfg, "Exec", query)
	defer func() { finishSpan(span, c.cfg, err) }()
	return c.Conn.Exec(spanCtx, query, args...)
}

// AsyncInsert traces the driver call as an Exec operation. The wait argument is
// passed through unchanged; with wait false, the span does not await insertion.
func (c *tracedConn) AsyncInsert(ctx context.Context, query string, wait bool, args ...any) (err error) {
	span, spanCtx := startQuerySpan(ctx, c.cfg, "Exec", query)
	defer func() { finishSpan(span, c.cfg, err) }()
	return c.Conn.AsyncInsert(spanCtx, query, wait, args...)
}

// QueryFormat traces the call that opens the reader; later reads are untraced.
func (c *tracedConn) QueryFormat(ctx context.Context, format, query string, args ...any) (_ io.ReadCloser, err error) {
	span, spanCtx := startSpan(ctx, c.cfg, "Query", query)
	defer func() { finishSpan(span, c.cfg, err) }()
	return c.Conn.QueryFormat(spanCtx, format, query, args...)
}

// InsertFormat traces the driver call, including its reads from data.
func (c *tracedConn) InsertFormat(ctx context.Context, format, query string, data io.Reader) (err error) {
	span, spanCtx := startSpan(ctx, c.cfg, "Exec", query)
	defer func() { finishSpan(span, c.cfg, err) }()
	return c.Conn.InsertFormat(spanCtx, format, query, data)
}

// Ping traces a connectivity check with "Ping" as its default resource.
func (c *tracedConn) Ping(ctx context.Context) (err error) {
	span, spanCtx := startSpan(ctx, c.cfg, "Ping", "")
	defer func() { finishSpan(span, c.cfg, err) }()
	return c.Conn.Ping(spanCtx)
}
