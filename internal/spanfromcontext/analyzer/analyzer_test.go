// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package analyzer_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/DataDog/dd-trace-go/v2/internal/spanfromcontext/analyzer"
)

func TestAnalyzer(t *testing.T) {
	a := analyzer.New("faketracer", "faketracer", "skippedpkg")
	testdata := analysistest.TestData()
	analysistest.Run(t, testdata, a, "badcalls", "skippedpkg")
}
