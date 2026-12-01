// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package openfeature

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	of "github.com/open-feature/go-sdk/openfeature"
)

// scaleSuiteDir returns the ffe-system-test-data scale suite. FFE_SCALE_SUITE_DIR
// selects a checkout other than the pinned submodule.
func scaleSuiteDir(b *testing.B) string {
	dir := os.Getenv("FFE_SCALE_SUITE_DIR")
	if dir == "" {
		dir = filepath.Join("ffe-system-test-data", "evaluation-suites", "scale")
	}
	if _, err := os.Stat(filepath.Join(dir, "ufc-config.json")); err != nil {
		b.Skipf("scale suite not found in %s; set FFE_SCALE_SUITE_DIR", dir)
	}
	return dir
}

func loadScaleSuiteConfig(b *testing.B, data []byte) *universalFlagsConfiguration {
	var config universalFlagsConfiguration
	if err := json.Unmarshal(data, &config); err != nil {
		b.Fatal(err)
	}
	if err := validateConfiguration(&config); err != nil {
		b.Fatal(err)
	}
	return &config
}

type scaleSuiteCase struct {
	flag         string
	defaultValue any
	context      map[string]any
	want         fixtureEvaluationResult
}

// BenchmarkScaleSuite evaluates each case file of the scale suite. One op is one
// case, taken in turn, so ns/op is the mean over the cases of the file.
func BenchmarkScaleSuite(b *testing.B) {
	dir := scaleSuiteDir(b)
	data, err := os.ReadFile(filepath.Join(dir, "ufc-config.json"))
	if err != nil {
		b.Fatal(err)
	}
	config := loadScaleSuiteConfig(b, data)
	files, err := filepath.Glob(filepath.Join(dir, "cases", "*.json"))
	if err != nil {
		b.Fatal(err)
	}
	for _, file := range files {
		name := strings.TrimSuffix(filepath.Base(file), ".json")
		b.Run(name, func(b *testing.B) {
			raw, err := os.ReadFile(file)
			if err != nil {
				b.Fatal(err)
			}
			var fixtures []fixtureEvaluationCase
			if err := json.Unmarshal(raw, &fixtures); err != nil {
				b.Fatal(err)
			}
			cases := make([]scaleSuiteCase, len(fixtures))
			now := time.Now()
			for i, tc := range fixtures {
				ctx := make(map[string]any, len(tc.Attributes)+1)
				maps.Copy(ctx, tc.Attributes)
				if tc.TargetingKey != nil {
					ctx[of.TargetingKey] = *tc.TargetingKey
				}
				cases[i] = scaleSuiteCase{flag: tc.Flag, defaultValue: tc.DefaultValue, context: ctx, want: tc.Result}
				// Check each result before measuring it.
				result := evaluateConfiguredFlag(config, tc.Flag, tc.DefaultValue, ctx, now, experimentationExclusion{})
				if fmt.Sprintf("%v", result.Value) != fmt.Sprintf("%v", tc.Result.Value) {
					b.Fatalf("case %d (%s): value %v, want %v", i, tc.Flag, result.Value, tc.Result.Value)
				}
				if tc.Result.Reason != "" && result.Reason != of.Reason(tc.Result.Reason) {
					b.Fatalf("case %d (%s): reason %q, want %q", i, tc.Flag, result.Reason, tc.Result.Reason)
				}
			}
			b.ReportAllocs()
			b.ResetTimer()
			i := 0
			for b.Loop() {
				tc := &cases[i]
				evaluateConfiguredFlag(config, tc.flag, tc.defaultValue, tc.context, now, experimentationExclusion{})
				if i++; i == len(cases) {
					i = 0
				}
			}
		})
	}
}

// BenchmarkScaleSuiteLoad measures the parse of the scale suite configuration and
// reports the heap the parsed configuration retains.
func BenchmarkScaleSuiteLoad(b *testing.B) {
	dir := scaleSuiteDir(b)
	data, err := os.ReadFile(filepath.Join(dir, "ufc-config.json"))
	if err != nil {
		b.Fatal(err)
	}

	// A first parse fills the process-wide regex cache, which is not part of a
	// configuration.
	loadScaleSuiteConfig(b, data)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	retained := loadScaleSuiteConfig(b, data)
	runtime.GC()
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(retained)
	retainedBytes := float64(after.HeapAlloc) - float64(before.HeapAlloc)
	retainedObjects := float64(after.HeapObjects) - float64(before.HeapObjects)
	retained = nil

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		loadScaleSuiteConfig(b, data)
	}
	b.ReportMetric(retainedBytes, "retained-B")
	b.ReportMetric(retainedObjects, "retained-objects")
}
