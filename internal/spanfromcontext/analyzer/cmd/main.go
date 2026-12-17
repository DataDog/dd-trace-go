// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

// spanfromcontext-vet is a standalone go vet tool that flags direct calls to
// tracer.SpanFromContext in non-test Go files.
//
// Usage:
//
//	go run ./internal/spanfromcontext/analyzer/cmd ./...
package main

import (
	"golang.org/x/tools/go/analysis/singlechecker"

	"github.com/DataDog/dd-trace-go/v2/internal/spanfromcontext/analyzer"
)

func main() {
	singlechecker.Main(analyzer.Analyzer)
}
