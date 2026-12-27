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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
)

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

func TestReusedStatementKeepsParent(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	sqlDB := sql.OpenDB(emptyConnector{})
	defer sqlDB.Close()
	db, err := Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{DisableAutomaticPing: true})
	require.NoError(t, err)

	type product struct{ ID int }
	parent, ctx := tracer.StartSpanFromContext(context.Background(), "parent")
	query := db.WithContext(ctx).Model(&product{}).Where("id > ?", 0)

	var products []product
	require.NoError(t, query.Find(&products).Error)
	require.NoError(t, query.Find(&products).Error)
	parent.Finish()

	spans := mt.FinishedSpans()
	require.Len(t, spans, 3)
	for _, span := range spans[:2] {
		assert.Equal(t, "gorm.query", span.OperationName())
		assert.Equal(t, parent.Context().SpanID(), span.ParentID())
	}
}
