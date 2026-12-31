// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package main

import "github.com/ClickHouse/clickhouse-go/v2"

func init() {
	registerLibrary("clickhouse_v2", func() {
		// Open does not dial ClickHouse until the first query or Ping.
		conn, err := clickhouse.Open(&clickhouse.Options{Addr: []string{"127.0.0.1:9000"}})
		if err != nil {
			panic(err)
		}
		_ = conn.Close()
	})
}
