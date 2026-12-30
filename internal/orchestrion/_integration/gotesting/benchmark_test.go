// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package gotesting

import "testing"

func BenchmarkSub(b *testing.B) {
	b.Run("first", func(b *testing.B) {
		for b.Loop() {
		}
	})
	b.Run("second", func(b *testing.B) {
		for b.Loop() {
		}
	})
}
