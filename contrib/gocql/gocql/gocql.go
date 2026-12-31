// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

// Package gocql provides functions to trace the gocql/gocql package (https://github.com/gocql/gocql).
package gocql // import "github.com/DataDog/dd-trace-go/contrib/gocql/gocql/v2"

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"

	"github.com/gocql/gocql"
)

var instr *instrumentation.Instrumentation

func init() {
	instr = instrumentation.Load(instrumentation.PackageGoCQL)
}

// ClusterConfig embeds gocql.ClusterConfig and keeps information relevant to tracing.
//
// Deprecated: use the Observer based method CreateTracedSession instead, which allows to use
// native gocql types instead of wrapped types.
type ClusterConfig struct {
	*gocql.ClusterConfig
	hosts []string
	opts  []WrapOption
}

// NewCluster calls gocql.NewCluster and returns a wrapped instrumented version of it.
//
// Deprecated: use the Observer based method CreateTracedSession instead, which allows to use
// native gocql types instead of wrapped types.
func NewCluster(hosts []string, opts ...WrapOption) *ClusterConfig {
	return &ClusterConfig{
		ClusterConfig: gocql.NewCluster(hosts...),
		hosts:         hosts,
		opts:          opts,
	}
}

// Session embeds gocql.Session and keeps information relevant to tracing.
//
// Deprecated: use the Observer based method CreateTracedSession instead, which allows to use
// native gocql types instead of wrapped types.
type Session struct {
	*gocql.Session
	hosts []string
	opts  []WrapOption
}

// CreateSession calls the underlying gocql.ClusterConfig's CreateSession method and returns a new Session augmented with tracing.
func (c *ClusterConfig) CreateSession() (*Session, error) {
	// In an otelc build, a hook on gocql's CreateSession adds observers. This
	// wrapper already traces queries, so it calls NewSession, which
	// CreateSession only forwards to, to avoid duplicate spans.
	s, err := gocql.NewSession(*c.ClusterConfig)
	if err != nil {
		return nil, err
	}
	return &Session{
		Session: s,
		hosts:   c.hosts,
		opts:    c.opts,
	}, nil
}

// Query inherits from gocql.Query, it keeps the tracer and the context.
//
// Deprecated: use the Observer based method CreateTracedSession instead, which allows to use
// native gocql types instead of wrapped types.
type Query struct {
	*gocql.Query
	params params
	ctx    context.Context
}

// Query calls the underlying gocql.Session's Query method and returns a new Query augmented with tracing.
func (s *Session) Query(stmt string, values ...interface{}) *Query {
	q := s.Session.Query(stmt, values...)
	return wrapQuery(q, s.hosts, s.opts...)
}

// Batch inherits from gocql.Batch, it keeps the tracer and the context.
//
// Deprecated: use the Observer based method CreateTracedSession instead, which allows to use
// native gocql types instead of wrapped types.
type Batch struct {
	*gocql.Batch
	params params
	ctx    context.Context
}

// NewBatch calls the underlying gocql.Session's NewBatch method and returns a new Batch augmented with tracing.
//
// Deprecated: use the Observer based method CreateTracedSession instead, which allows to use
// native gocql types instead of wrapped types.
func (s *Session) NewBatch(typ gocql.BatchType) *Batch {
	b := s.Session.NewBatch(typ)
	return wrapBatch(b, s.hosts, s.opts...)
}

// params contains fields and metadata useful for command tracing
type params struct {
	config               *config
	keyspace             string
	paginated            bool
	skipPaginated        bool
	clusterContactPoints string
	consistency          string
	hostInfo             *gocql.HostInfo
	startTime            time.Time
	finishTime           time.Time
}

// WrapQuery wraps a gocql.Query into a traced Query under the given service name.
// Note that the returned Query structure embeds the original gocql.Query structure.
// This means that any method returning the query for chaining that is not part
// of this package's Query structure should be called before WrapQuery, otherwise
// the tracing context could be lost.
//
// To be more specific: it is ok (and recommended) to use and chain the return value
// of `WithContext` and `PageState` but not that of `Consistency`, `Trace`,
// `Observer`, etc.
//
// Deprecated: use the Observer based method CreateTracedSession instead, which allows to use
// native gocql types instead of wrapped types.
func WrapQuery(q *gocql.Query, opts ...WrapOption) *Query {
	return wrapQuery(q, nil, opts...)
}

func wrapQuery(q *gocql.Query, hosts []string, opts ...WrapOption) *Query {
	cfg := defaultConfig()
	for _, fn := range opts {
		fn.apply(cfg)
	}
	if cfg.resourceName == "" {
		if parts := strings.SplitN(q.String(), "\"", 3); len(parts) == 3 {
			cfg.resourceName = parts[1]
		}
	}
	p := params{config: cfg}
	if len(hosts) > 0 {
		p.clusterContactPoints = strings.Join(hosts, ",")
	}
	instr.Logger().Debug("contrib/gocql/gocql: Wrapping Query: %#v", cfg)
	tq := &Query{Query: q, params: p, ctx: q.Context()}
	return tq
}

// WithContext adds the specified context to the traced Query structure.
func (tq *Query) WithContext(ctx context.Context) *Query {
	tq.ctx = ctx
	tq.Query = tq.Query.WithContext(ctx)
	return tq
}

// WithWrapOptions applies the given set of options to the query.
func (tq *Query) WithWrapOptions(opts ...WrapOption) *Query {
	if len(opts) == 0 {
		return tq
	}
	// Iters that are still open keep the config they started with.
	cfg := *tq.params.config
	for _, fn := range opts {
		fn.apply(&cfg)
	}
	tq.params.config = &cfg
	return tq
}

// PageState rewrites the original function so that spans are aware of the change.
func (tq *Query) PageState(state []byte) *Query {
	tq.params.paginated = true
	tq.Query = tq.Query.PageState(state)
	return tq
}

// Exec is rewritten so that it passes by our custom Iter
func (tq *Query) Exec() error {
	return tq.Iter().Close()
}

// MapScan wraps in a span query.MapScan call.
func (tq *Query) MapScan(m map[string]interface{}) error {
	span := startQuerySpan(tq.ctx, tq.params)
	err := tq.Query.MapScan(m)
	finishSpan(span, err, tq.params)
	return err
}

// MapScanCAS wraps in a span query.MapScanCAS call.
func (tq *Query) MapScanCAS(m map[string]interface{}) (applied bool, err error) {
	span := startQuerySpan(tq.ctx, tq.params)
	applied, err = tq.Query.MapScanCAS(m)
	finishSpan(span, err, tq.params)
	return applied, err
}

// Scan wraps in a span query.Scan call.
func (tq *Query) Scan(dest ...interface{}) error {
	span := startQuerySpan(tq.ctx, tq.params)
	err := tq.Query.Scan(dest...)
	finishSpan(span, err, tq.params)
	return err
}

// ScanCAS wraps in a span query.ScanCAS call.
func (tq *Query) ScanCAS(dest ...interface{}) (applied bool, err error) {
	span := startQuerySpan(tq.ctx, tq.params)
	applied, err = tq.Query.ScanCAS(dest...)
	finishSpan(span, err, tq.params)
	return applied, err
}

// Iter inherits from gocql.Iter and contains a span.
//
// Deprecated: use the Observer based method CreateTracedSession instead, which allows to use
// native gocql types instead of wrapped types.
type Iter struct {
	*gocql.Iter
	span   *tracer.Span
	params params
	closed int32
}

// Iter starts a new span at query.Iter call.
func (tq *Query) Iter() *Iter {
	span := startQuerySpan(tq.ctx, tq.params)
	iter := tq.Query.Iter()
	span.SetTag(ext.CassandraRowCount, strconv.Itoa(iter.NumRows()))
	span.SetTag(ext.CassandraConsistencyLevel, tq.GetConsistency().String())

	columns := iter.Columns()
	if len(columns) > 0 {
		span.SetTag(ext.CassandraKeyspace, columns[0].Keyspace)
	}
	tIter := &Iter{Iter: iter, span: span, params: tq.params}
	if tIter.Host() != nil {
		tIter.span.SetTag(ext.TargetHost, tIter.Iter.Host().HostID())
		tIter.span.SetTag(ext.TargetPort, strconv.Itoa(tIter.Iter.Host().Port()))

		cluster := tIter.Iter.Host().ClusterName()
		dc := tIter.Iter.Host().DataCenter()
		if tq.params.config.clusterTagLegacyMode {
			tIter.span.SetTag(ext.CassandraCluster, dc)
		} else {
			tIter.span.SetTag(ext.CassandraCluster, cluster)
		}
		tIter.span.SetTag(ext.CassandraDatacenter, dc)
	}
	return tIter
}

// Close closes the Iter and finish the span created on Iter call.
func (tIter *Iter) Close() error {
	err := tIter.Iter.Close()
	// Close can be called more than once, the error check must run once per request.
	if atomic.CompareAndSwapInt32(&tIter.closed, 0, 1) {
		finishSpan(tIter.span, err, tIter.params)
	}
	return err
}

// Scanner inherits from a gocql.Scanner derived from an Iter.
//
// Deprecated: use the Observer based method CreateTracedSession instead, which allows to use
// native gocql types instead of wrapped types.
type Scanner struct {
	gocql.Scanner
	span   *tracer.Span
	params params
}

// Scanner returns a row Scanner which provides an interface to scan rows in a
// manner which is similar to database/sql. The Iter should NOT be used again after
// calling this method.
func (tIter *Iter) Scanner() gocql.Scanner {
	return &Scanner{
		Scanner: tIter.Iter.Scanner(),
		span:    tIter.span,
		params:  tIter.params,
	}
}

// Err calls the wrapped Scanner.Err, releasing the Scanner resources and closing the span.
func (s *Scanner) Err() error {
	err := s.Scanner.Err()
	finishSpan(s.span, err, s.params)
	return err
}

// WrapBatch wraps a gocql.Batch into a traced Batch under the given service name.
// Note that the returned Batch structure embeds the original gocql.Batch structure.
// This means that any method returning the batch for chaining that is not part
// of this package's Batch structure should be called before WrapBatch, otherwise
// the tracing context could be lost.
//
// To be more specific: it is ok (and recommended) to use and chain the return value
// of `WithContext` and `WithTimestamp` but not that of `SerialConsistency`, `Trace`,
// `Observer`, etc.
//
// Deprecated: use the Observer based method CreateTracedSession instead, which allows to use
// native gocql types instead of wrapped types.
func WrapBatch(b *gocql.Batch, opts ...WrapOption) *Batch {
	return wrapBatch(b, nil, opts...)
}

func wrapBatch(b *gocql.Batch, hosts []string, opts ...WrapOption) *Batch {
	cfg := defaultConfig()
	for _, fn := range opts {
		fn.apply(cfg)
	}
	p := params{config: cfg}
	if len(hosts) > 0 {
		p.clusterContactPoints = strings.Join(hosts, ",")
	}
	instr.Logger().Debug("contrib/gocql/gocql: Wrapping Batch: %#v", cfg)
	tb := &Batch{Batch: b, params: p, ctx: b.Context()}
	return tb
}

// WithContext adds the specified context to the traced Batch structure.
func (tb *Batch) WithContext(ctx context.Context) *Batch {
	tb.ctx = ctx
	tb.Batch = tb.Batch.WithContext(ctx)
	return tb
}

// WithWrapOptions applies the given set of options to the batch.
func (tb *Batch) WithWrapOptions(opts ...WrapOption) *Batch {
	for _, fn := range opts {
		fn.apply(tb.params.config)
	}
	return tb
}

// WithTimestamp will enable the with default timestamp flag on the query like
// DefaultTimestamp does. But also allows to define value for timestamp. It works the
// same way as USING TIMESTAMP in the query itself, but should not break prepared
// query optimization.
func (tb *Batch) WithTimestamp(timestamp int64) *Batch {
	tb.Batch = tb.Batch.WithTimestamp(timestamp)
	return tb
}

// ExecuteBatch calls session.ExecuteBatch on the Batch, tracing the execution.
func (tb *Batch) ExecuteBatch(session *gocql.Session) error {
	p := params{
		config:               tb.params.config,
		keyspace:             tb.Batch.Keyspace(),
		paginated:            tb.params.paginated,
		clusterContactPoints: tb.params.clusterContactPoints,
		consistency:          tb.Batch.GetConsistency().String(),
	}
	span := startBatchSpan(tb.ctx, p)
	err := session.ExecuteBatch(tb.Batch)
	finishSpan(span, err, tb.params)
	return err
}

func startQuerySpan(ctx context.Context, p params) *tracer.Span {
	opts := commonStartSpanOptions(p)
	if p.keyspace != "" {
		opts = append(opts, tracer.Tag(ext.CassandraKeyspace, p.keyspace))
	}
	if !p.skipPaginated {
		opts = append(opts, tracer.Tag(ext.CassandraPaginated, fmt.Sprintf("%t", p.paginated)))
	}
	for k, v := range p.config.customTags {
		opts = append(opts, tracer.Tag(k, v))
	}
	span, _ := tracer.StartSpanFromContext(ctx, p.config.querySpanName, opts...)
	return span
}

// newChildSpan creates a new span from the params and the context.
func startBatchSpan(ctx context.Context, p params) *tracer.Span {
	cfg := p.config
	opts := commonStartSpanOptions(p)
	if p.keyspace != "" {
		opts = append(opts, tracer.Tag(ext.CassandraKeyspace, p.keyspace))
	}
	if p.consistency != "" {
		opts = append(opts, tracer.Tag(ext.CassandraConsistencyLevel, p.consistency))
	}
	for k, v := range cfg.customTags {
		opts = append(opts, tracer.Tag(k, v))
	}
	span, _ := tracer.StartSpanFromContext(ctx, cfg.batchSpanName, opts...)
	return span
}

func commonStartSpanOptions(p params) []tracer.StartSpanOption {
	cfg := p.config
	opts := []tracer.StartSpanOption{
		tracer.SpanType(ext.SpanTypeCassandra),
		instrumentation.ServiceNameWithSource(cfg.serviceName, cfg.serviceSource),
		tracer.Tag(ext.Component, instrumentation.PackageGoCQL),
		tracer.Tag(ext.SpanKind, ext.SpanKindClient),
		tracer.Tag(ext.DBSystem, ext.DBSystemCassandra),
	}
	if p.config.resourceName != "" {
		opts = append(opts, tracer.ResourceName(p.config.resourceName))
	}
	if !p.startTime.IsZero() {
		opts = append(opts, tracer.StartTime(p.startTime))
	}
	if !math.IsNaN(cfg.analyticsRate) {
		opts = append(opts, tracer.Tag(ext.EventSampleRate, cfg.analyticsRate))
	}
	if p.clusterContactPoints != "" {
		opts = append(opts, tracer.Tag(ext.CassandraContactPoints, p.clusterContactPoints))
	}
	if p.hostInfo != nil {
		opts = append(opts,
			tracer.Tag(ext.TargetHost, p.hostInfo.ConnectAddress().String()),
			tracer.Tag(ext.TargetPort, strconv.Itoa(p.hostInfo.Port())),
		)
		if p.hostInfo.HostID() != "" {
			opts = append(opts, tracer.Tag(ext.CassandraHostID, p.hostInfo.HostID()))
		}
		if p.hostInfo.ClusterName() != "" {
			opts = append(opts, tracer.Tag(ext.CassandraCluster, p.hostInfo.ClusterName()))
		}
		if p.hostInfo.DataCenter() != "" {
			opts = append(opts, tracer.Tag(ext.CassandraDatacenter, p.hostInfo.DataCenter()))
		}
	}
	return opts
}

func finishSpan(span *tracer.Span, err error, p params) {
	if err != nil && p.config.shouldIgnoreError(err) {
		err = nil
	}
	opts := []tracer.FinishOption{
		tracer.WithError(err),
	}
	if !p.finishTime.IsZero() {
		opts = append(opts, tracer.FinishTime(p.finishTime))
	}
	// Iter and Scanner values built outside this package have no config.
	if p.config != nil && p.config.noDebugStack {
		opts = append(opts, tracer.NoDebugStack())
	}
	span.Finish(opts...)
}
