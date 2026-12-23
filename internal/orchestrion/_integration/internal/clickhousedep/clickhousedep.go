// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

// Package clickhousedep opens ClickHouse connections inside a dependency module.
package clickhousedep

import "github.com/ClickHouse/clickhouse-go/v2"

// Open opens a connection with clickhouse.Open.
func Open(opt *clickhouse.Options) (clickhouse.Conn, error) {
	return clickhouse.Open(opt)
}
