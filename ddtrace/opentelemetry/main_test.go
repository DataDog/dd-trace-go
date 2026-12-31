// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package opentelemetry

import (
	"os"
	"testing"

	"github.com/DataDog/dd-trace-go/v2/internal/testenv"
)

func TestMain(m *testing.M) {
	// Most tests here start a tracer, and a CI job can enable CI Visibility
	// for the whole process. Then the tracer sends to the agentless intake.
	testenv.ClearCI()
	os.Exit(m.Run())
}
