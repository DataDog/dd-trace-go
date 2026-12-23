// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

//go:build linux || !githubci

package clickhouse

import (
	"context"
	"testing"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCaseAliasedImport checks that a connection is traced when clickhouse-go
// is imported under another name and local names shadow the woven package names.
type TestCaseAliasedImport struct {
	base
}

func (tc *TestCaseAliasedImport) Setup(_ context.Context, t *testing.T) {
	clickhouse, clickhousetrace := "clickhouse", "clickhousetrace"
	_, _ = clickhouse, clickhousetrace

	var err error
	tc.conn, err = ch.Open(tc.options())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, tc.conn.Close()) })
}
