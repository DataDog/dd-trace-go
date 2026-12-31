// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

// Package gorm provides helper functions for tracing the gorm.io/gorm package (https://github.com/go-gorm/gorm).
package gorm

import (
	"context"
	"math"
	"sync/atomic"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"

	"gorm.io/gorm"
)

var instr *instrumentation.Instrumentation

func init() {
	instr = instrumentation.Load(instrumentation.PackageGormIOGormV1)
}

type key string

const (
	gormSpanStartTimeKey = key("dd-trace-go:span")
)

// querySpan records, in a statement's context, the span started for a query.
type querySpan struct {
	span *tracer.Span
	// spanCtx identifies the span. The *Span itself can be recycled.
	spanCtx *tracer.SpanContext
	// ctx is the context given to the statement for the query, and base the one
	// ctx was built on. parent is the context the query span was started from.
	// The last two differ when the caller derived base from a finished query.
	ctx, base, parent context.Context
	// finished is atomic because a callback can hand ctx to another goroutine.
	finished atomic.Bool
}

// isActive reports whether the query span is still the active span of ctx.
func (q *querySpan) isActive(ctx context.Context) bool {
	span, _ := tracer.SpanFromContext(ctx)
	return span.Context() == q.spanCtx
}

type querySpanKey struct{}

func querySpanFrom(ctx context.Context) *querySpan {
	q, _ := ctx.Value(querySpanKey{}).(*querySpan)
	return q
}

type tracePlugin struct {
	options []Option
}

// NewTracePlugin returns a new gorm.Plugin that enhances the underlying *gorm.DB with tracing.
func NewTracePlugin(opts ...Option) gorm.Plugin {
	return tracePlugin{
		options: opts,
	}
}

func (tracePlugin) Name() string {
	return "DDTracePlugin"
}

func (g tracePlugin) Initialize(db *gorm.DB) error {
	_, err := withCallbacks(db, g.options...)
	return err
}

// Open opens a new (traced) database connection. The used driver must be formerly registered
// using (github.com/DataDog/dd-trace-go/contrib/database/sql/v2).Register.
func Open(dialector gorm.Dialector, cfg *gorm.Config, opts ...Option) (*gorm.DB, error) {
	var db *gorm.DB
	var err error
	if cfg != nil {
		db, err = gorm.Open(dialector, cfg)
	} else {
		db, err = gorm.Open(dialector)
	}
	if err != nil {
		return db, err
	}
	return withCallbacks(db, opts...)
}

func withCallbacks(db *gorm.DB, opts ...Option) (*gorm.DB, error) {
	cfg := newConfigWithDefaults()
	for _, fn := range opts {
		fn.apply(cfg)
	}
	instr.Logger().Debug("Registering Callbacks: %#v", cfg)

	afterFunc := func() func(*gorm.DB) {
		return func(db *gorm.DB) {
			after(db, cfg)
		}
	}

	beforeFunc := func(operationName string) func(*gorm.DB) {
		return func(db *gorm.DB) {
			before(db, operationName, cfg)
		}
	}

	cb := db.Callback()
	err := cb.Create().Before("gorm:create").Register("dd-trace-go:before_create", beforeFunc("gorm.create"))
	if err != nil {
		return db, err
	}
	err = cb.Create().After("gorm:create").Register("dd-trace-go:after_create", afterFunc())
	if err != nil {
		return db, err
	}
	err = cb.Update().Before("gorm:update").Register("dd-trace-go:before_update", beforeFunc("gorm.update"))
	if err != nil {
		return db, err
	}
	err = cb.Update().After("gorm:update").Register("dd-trace-go:after_update", afterFunc())
	if err != nil {
		return db, err
	}
	err = cb.Delete().Before("gorm:delete").Register("dd-trace-go:before_delete", beforeFunc("gorm.delete"))
	if err != nil {
		return db, err
	}
	err = cb.Delete().After("gorm:delete").Register("dd-trace-go:after_delete", afterFunc())
	if err != nil {
		return db, err
	}
	err = cb.Query().Before("gorm:query").Register("dd-trace-go:before_query", beforeFunc("gorm.query"))
	if err != nil {
		return db, err
	}
	err = cb.Query().After("gorm:query").Register("dd-trace-go:after_query", afterFunc())
	if err != nil {
		return db, err
	}
	err = cb.Row().Before("gorm:row").Register("dd-trace-go:before_row_query", beforeFunc("gorm.row_query"))
	if err != nil {
		return db, err
	}
	err = cb.Row().After("gorm:row").Register("dd-trace-go:after_row_query", afterFunc())
	if err != nil {
		return db, err
	}
	err = cb.Raw().Before("gorm:raw").Register("dd-trace-go:before_raw_query", beforeFunc("gorm.raw_query"))
	if err != nil {
		return db, err
	}
	err = cb.Raw().After("gorm:raw").Register("dd-trace-go:after_raw_query", afterFunc())
	if err != nil {
		return db, err
	}
	return db, nil
}

func before(db *gorm.DB, operationName string, cfg *config) {
	if db.Statement == nil || db.Statement.Context == nil {
		return
	}
	if db.Config == nil || db.Config.DryRun {
		return
	}
	opts := []tracer.StartSpanOption{
		instrumentation.ServiceNameWithSource(cfg.serviceName, cfg.serviceSource),
		tracer.SpanType(ext.SpanTypeSQL),
		tracer.Tag(ext.Component, instrumentation.PackageGormIOGormV1),
	}
	if !math.IsNaN(cfg.analyticsRate) {
		opts = append(opts, tracer.Tag(ext.EventSampleRate, cfg.analyticsRate))
	}
	// A statement keeps the context of its last query, so that the GORM logger
	// can see the query span. A finished query span must not parent the next one,
	// whether the statement still has that context or the caller derived one from
	// it. A derived context is kept for its deadline and values.
	base, parent := db.Statement.Context, db.Statement.Context
	for q := querySpanFrom(parent); q != nil && q.finished.Load() && q.isActive(parent); q = querySpanFrom(parent) {
		if base == q.ctx {
			base = q.base
		}
		parent = q.parent
	}
	span, ctx := tracer.StartSpanFromContext(parent, operationName, opts...)
	if base != parent {
		ctx = tracer.ContextWithSpan(base, span)
	}
	q := &querySpan{span: span, spanCtx: span.Context(), base: base, parent: parent}
	q.ctx = context.WithValue(ctx, querySpanKey{}, q)
	db.Statement.Context = q.ctx
}

func after(db *gorm.DB, cfg *config) {
	if db.Statement == nil || db.Statement.Context == nil {
		return
	}
	if db.Config == nil || db.Config.DryRun {
		return
	}
	q := querySpanFrom(db.Statement.Context)
	// A query run on the same statement from a callback leaves its own context
	// behind, so look past it for the query that is ending.
	for q != nil && q.finished.Load() {
		q = querySpanFrom(q.parent)
	}
	if q != nil {
		// The span is nil when the tracer is not running. Do not call the hooks then.
		if q.span == nil {
			q.finished.Store(true)
			return
		}
		var dbErr error
		if cfg.errCheck(db.Error) {
			dbErr = db.Error
		}
		q.span.SetTag(ext.ResourceName, db.Statement.SQL.String())

		// process tagFns after setting the resource name to allow the resource
		// name to be overridden
		for key, tagFn := range cfg.tagFns {
			if tagFn != nil {
				q.span.SetTag(key, tagFn(db))
			}
		}

		q.span.Finish(tracer.WithError(dbErr))
		q.finished.Store(true)
	}
}
