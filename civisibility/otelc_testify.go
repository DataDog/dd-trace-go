// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build ignore

// The gotesting_testify_suite_links rule in otelc.yaml copies this file into
// github.com/stretchr/testify/suite. It uses interface{} because add_file code
// compiles with testify's go directive.
package civisibility

import (
	"testing"
	_ "unsafe" // for go:linkname
)

//revive:disable:var-naming

//go:linkname __dd_civisibility_instrumentTestifySuiteRun github.com/DataDog/dd-trace-go/v2/internal/civisibility/integrations/gotesting.instrumentTestifySuiteRun
func __dd_civisibility_instrumentTestifySuiteRun(*testing.T, interface{})

//revive:enable:var-naming
