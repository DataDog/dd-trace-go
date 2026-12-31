// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package gorm

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
)

type product struct{ ID int }

// emptyConnector is a database/sql driver that answers every query with no rows.
type emptyConnector struct{}

func (emptyConnector) Connect(context.Context) (driver.Conn, error) { return emptyConn{}, nil }
func (emptyConnector) Driver() driver.Driver                        { return nil }

type emptyConn struct{}

func (emptyConn) Prepare(string) (driver.Stmt, error) { return nil, driver.ErrSkip }
func (emptyConn) Close() error                        { return nil }
func (emptyConn) Begin() (driver.Tx, error)           { return nil, driver.ErrSkip }
func (emptyConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return emptyRows{}, nil
}

type emptyRows struct{}

func (emptyRows) Columns() []string         { return []string{"id"} }
func (emptyRows) Close() error              { return nil }
func (emptyRows) Next([]driver.Value) error { return io.EOF }

func openEmpty(t *testing.T, cfg *gorm.Config, opts ...Option) *gorm.DB {
	sqlDB := sql.OpenDB(emptyConnector{})
	t.Cleanup(func() { sqlDB.Close() })
	cfg.DisableAutomaticPing = true
	db, err := Open(postgres.New(postgres.Config{Conn: sqlDB}), cfg, opts...)
	require.NoError(t, err)
	return db
}

// assertQueriesUnder checks that n gorm spans were all started under parent.
func assertQueriesUnder(t *testing.T, mt mocktracer.Tracer, parent *tracer.Span, n int) {
	var queries int
	for _, span := range mt.FinishedSpans() {
		if span.OperationName() == "gorm.query" {
			queries++
			assert.Equal(t, parent.Context().SpanID(), span.ParentID())
		}
	}
	assert.Equal(t, n, queries)
}

func TestReusedStatementKeepsParent(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	db := openEmpty(t, &gorm.Config{})
	parent, ctx := tracer.StartSpanFromContext(context.Background(), "parent")
	query := db.WithContext(ctx).Model(&product{}).Where("id > ?", 0)

	var products []product
	require.NoError(t, query.Find(&products).Error)
	require.NoError(t, query.Find(&products).Error)
	require.NoError(t, query.Find(&products).Error)
	parent.Finish()

	assertQueriesUnder(t, mt, parent, 3)
}

func TestReusedStatementAfterScopeSession(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	db := openEmpty(t, &gorm.Config{})
	parent, ctx := tracer.StartSpanFromContext(context.Background(), "parent")
	scope := func(tx *gorm.DB) *gorm.DB { return tx.Session(&gorm.Session{Logger: tx.Logger}) }

	var products []product
	result := db.WithContext(ctx).Scopes(scope).Find(&products)
	require.NoError(t, result.Error)
	require.NoError(t, result.Find(&products).Error)
	parent.Finish()

	assertQueriesUnder(t, mt, parent, 2)
}

type spanLogger struct {
	logger.Interface
	spanIDs *[]uint64
}

func (l spanLogger) Trace(ctx context.Context, _ time.Time, _ func() (string, int64), _ error) {
	if span, ok := tracer.SpanFromContext(ctx); ok {
		*l.spanIDs = append(*l.spanIDs, span.Context().SpanID())
	}
}

func TestLoggerSeesQuerySpan(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	var logged []uint64
	db := openEmpty(t, &gorm.Config{Logger: spanLogger{logger.Discard, &logged}})
	parent, ctx := tracer.StartSpanFromContext(context.Background(), "parent")

	var products []product
	require.NoError(t, db.WithContext(ctx).Find(&products).Error)
	parent.Finish()

	spans := mt.FinishedSpans()
	require.Len(t, spans, 2)
	assert.Equal(t, []uint64{spans[0].SpanID()}, logged)
}

func TestNestedQueryOnSameStatement(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	var nested bool
	db := openEmpty(t, &gorm.Config{}, WithCustomTag("nested", func(db *gorm.DB) any {
		if !nested {
			nested = true
			var products []product
			db.Find(&products)
		}
		return nil
	}))
	parent, ctx := tracer.StartSpanFromContext(context.Background(), "parent")
	query := db.WithContext(ctx).Model(&product{}).Where("id > ?", 0)

	var products []product
	require.NoError(t, query.Find(&products).Error)
	require.NoError(t, query.Find(&products).Error)
	parent.Finish()

	spans := mt.FinishedSpans()
	require.Len(t, spans, 4) // parent, two queries and the nested one
	last := spans[len(spans)-2]
	assert.Equal(t, parent.Context().SpanID(), last.ParentID())
}

func TestReusedStatementWithDerivedContext(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	type key struct{}
	db := openEmpty(t, &gorm.Config{})
	parent, ctx := tracer.StartSpanFromContext(context.Background(), "parent")

	var products []product
	result := db.WithContext(ctx).Find(&products)
	require.NoError(t, result.Error)

	derived, cancel := context.WithTimeout(context.WithValue(result.Statement.Context, key{}, "v"), time.Minute)
	defer cancel()
	result.Statement.Context = derived
	require.NoError(t, result.Find(&products).Error)
	require.NoError(t, result.Find(&products).Error)
	parent.Finish()

	assertQueriesUnder(t, mt, parent, 3)
	assert.Equal(t, "v", result.Statement.Context.Value(key{}))
	_, ok := result.Statement.Context.Deadline()
	assert.True(t, ok)
}

func TestNoHooksWithoutSpan(t *testing.T) {
	var calls int
	db := openEmpty(t, &gorm.Config{}, WithCustomTag("tag", func(*gorm.DB) any {
		calls++
		return nil
	}))

	var products []product
	result := db.Find(&products)
	require.NoError(t, result.Error)
	assert.Zero(t, calls)
	// The record must still be closed, or reusing the statement stacks contexts.
	assert.True(t, querySpanFrom(result.Statement.Context).finished.Load())
}

// Run with -race.
func TestQueryContextSharedAcrossGoroutines(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	done := make(chan error)
	var started bool
	var db *gorm.DB
	db = openEmpty(t, &gorm.Config{}, WithCustomTag("async", func(tx *gorm.DB) any {
		if !started {
			started = true
			ctx := tx.Statement.Context
			go func() {
				var products []product
				done <- db.WithContext(ctx).Find(&products).Error
			}()
		}
		return nil
	}))

	var products []product
	require.NoError(t, db.Find(&products).Error)
	require.NoError(t, <-done)
}
