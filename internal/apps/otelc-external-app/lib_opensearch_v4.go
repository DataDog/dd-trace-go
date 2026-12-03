// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package main

import "github.com/opensearch-project/opensearch-go/v4"

func init() {
	registerLibrary("opensearch_v4", func() {
		if _, err := opensearch.NewClient(opensearch.Config{}); err != nil {
			panic(err)
		}
	})
}
