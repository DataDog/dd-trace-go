// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package otelc holds the otelc rules for aws/datadog-lambda-go. See otelc.yaml.
package otelc

import (
	_ "github.com/DataDog/dd-trace-go/contrib/aws/datadog-lambda-go/v2" // linked from lambda_handler.go
)
