// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package main

import "testing"

// The otelc rules for testing link it to CI Visibility, so a binary that
// imports testing outside go test must still link.
func init() {
	registerLibrary("testing", func() {
		_ = testing.Testing()
	})
}
