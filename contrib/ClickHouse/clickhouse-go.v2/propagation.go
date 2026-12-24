// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package clickhouse

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"reflect"
	"strconv"
	"strings"

	"github.com/ClickHouse/clickhouse-go/v2"
	oteltrace "go.opentelemetry.io/otel/trace"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
)

// Native protocol trace propagation attaches the Datadog client span context
// to ClickHouse native TCP queries via clickhouse.WithSpan so ClickHouse
// server spans in system.opentelemetry_span_log link to clickhouse.query.
//
// This file is self-contained: it isolates the reflection over unexported
// clickhouse-go fields (transport detection and caller WithSpan preservation)
// and the tracer.Inject header check used to honor outbound propagation config.

var (
	clickhouseOptionsType = reflect.TypeFor[*clickhouse.Options]()
	clickhousePkgPath     = reflect.TypeFor[clickhouse.Options]().PkgPath()

	// queryOptionsSpanFieldIndex caches the field index of clickhouse.QueryOptions.span
	// so withClickHouseSpan can detect caller-supplied WithSpan contexts without unsafe.
	queryOptionsSpanFieldIndex = func() []int {
		if field, ok := reflect.TypeFor[clickhouse.QueryOptions]().FieldByName("span"); ok {
			return field.Index
		}
		return nil
	}()
)

func isNativeOptions(opt *clickhouse.Options) bool {
	return opt == nil || (opt.Protocol == clickhouse.Native && opt.DialStrategy == nil)
}

// isNativeClickHouseConn reports whether conn is a *clickhouse connection from
// clickhouse-go/v2 configured for the native TCP protocol. Unknown or decorated
// connections return false so Wrap never locks trace sampling for HTTP queries.
func isNativeClickHouseConn(conn clickhouse.Conn) bool {
	v := reflect.ValueOf(conn)
	if !v.IsValid() || v.Kind() != reflect.Pointer || v.IsNil() {
		return false
	}
	elem := v.Elem()
	t := elem.Type()
	if t.Kind() != reflect.Struct || t.PkgPath() != clickhousePkgPath || t.Name() != "clickhouse" {
		return false
	}
	optField := elem.FieldByName("opt")
	if !optField.IsValid() || optField.Type() != clickhouseOptionsType || optField.IsNil() {
		return false
	}
	optElem := optField.Elem()
	dialStrategyField := optElem.FieldByName("DialStrategy")
	if !dialStrategyField.IsValid() || dialStrategyField.Kind() != reflect.Func || !dialStrategyField.IsNil() {
		return false
	}
	protocolField := optElem.FieldByName("Protocol")
	if !protocolField.IsValid() || !protocolField.CanInt() {
		return false
	}
	return clickhouse.Protocol(protocolField.Int()) == clickhouse.Native
}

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

// traceHeaderCarrier records the final lowercased header values written by
// tracer.Inject so native ClickHouse propagation honors
// DD_TRACE_PROPAGATION_STYLE_INJECT and custom tracer propagators.
type traceHeaderCarrier map[string]string

func (c *traceHeaderCarrier) Set(key, val string) {
	lowerKey := strings.ToLower(key)
	val = strings.TrimSpace(val)
	if val == "" {
		delete(*c, lowerKey)
		return
	}
	if *c == nil {
		*c = make(traceHeaderCarrier, 4)
	}
	(*c)[lowerKey] = val
}

func (c traceHeaderCarrier) hasCompleteTrace(sctx *tracer.SpanContext) bool {
	if len(c) == 0 {
		return false
	}
	traceBytes := sctx.TraceIDBytes()
	lowerTrace := binary.BigEndian.Uint64(traceBytes[8:])
	var spanBytes [8]byte
	binary.BigEndian.PutUint64(spanBytes[:], sctx.SpanID())
	hexTrace128 := hex.EncodeToString(traceBytes[:])
	hexTrace64 := hexTrace128[16:]
	hexSpan := hex.EncodeToString(spanBytes[:])

	if b3, ok := c["b3"]; ok && matchesB3Single(b3, hexTrace128, hexTrace64, hexSpan) {
		return true
	}
	if matchesHexTraceID(c["x-b3-traceid"], hexTrace128, hexTrace64) && strings.EqualFold(c["x-b3-spanid"], hexSpan) {
		return true
	}

	// Datadog propagators always emit both decimal lower-64 trace ID and
	// decimal span ID under distinct keys, even with custom header names.
	ddTrace := strconv.FormatUint(lowerTrace, 10)
	ddSpan := strconv.FormatUint(sctx.SpanID(), 10)
	var traceOnly, spanOnly, both int
	for k, v := range c {
		if strings.HasPrefix(k, tracer.DefaultBaggageHeaderPrefix) {
			continue
		}
		switch k {
		case "traceparent", "tracestate", "baggage",
			"x-b3-traceid", "x-b3-spanid", "b3",
			"x-datadog-sampling-priority", "x-b3-sampled",
			"x-datadog-origin", "x-datadog-tags":
			continue
		}
		matchTrace := v == ddTrace
		matchSpan := v == ddSpan
		switch {
		case matchTrace && matchSpan:
			both++
		case matchTrace:
			traceOnly++
		case matchSpan:
			spanOnly++
		}
	}
	return (traceOnly > 0 && spanOnly > 0) ||
		(both > 0 && (traceOnly > 0 || spanOnly > 0)) ||
		both >= 2
}

func matchesHexTraceID(val, hexTrace128, hexTrace64 string) bool {
	return strings.EqualFold(val, hexTrace128) || strings.EqualFold(val, hexTrace64)
}

func matchesB3Single(val, hexTrace128, hexTrace64, hexSpan string) bool {
	parts := strings.Split(val, "-")
	if len(parts) < 2 || len(parts) > 4 {
		return false
	}
	if !matchesHexTraceID(parts[0], hexTrace128, hexTrace64) || !strings.EqualFold(parts[1], hexSpan) {
		return false
	}
	if len(parts) >= 3 && parts[2] != "0" && parts[2] != "1" && parts[2] != "d" {
		return false
	}
	return true
}

// injectedSpanContext invokes tracer.Inject so disabled outbound propagation
// (such as DD_TRACE_PROPAGATION_STYLE_INJECT=none) suppresses ClickHouse native
// span propagation, and converts the injected context to an OpenTelemetry SpanContext.
func injectedSpanContext(sctx *tracer.SpanContext) (oteltrace.SpanContext, bool) {
	if sctx == nil {
		return oteltrace.SpanContext{}, false
	}
	var carrier traceHeaderCarrier
	if err := tracer.Inject(sctx, &carrier); err != nil {
		return oteltrace.SpanContext{}, false
	}
	if tp := carrier["traceparent"]; tp != "" {
		if sc, ok := parseTraceparent(tp, carrier["tracestate"]); ok {
			return sc, true
		}
	}
	if !carrier.hasCompleteTrace(sctx) {
		return oteltrace.SpanContext{}, false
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
