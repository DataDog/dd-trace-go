// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package zap

import (
	"bytes"
	"context"
	"testing"

	"go.uber.org/zap"

	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

// TestCaseFuncLiteral covers log calls in function literals, which take the
// context.Context of the literal: one assigned to a package-level variable,
// and one returned by a function that has no context.Context.
type TestCaseFuncLiteral struct {
	logger *zap.Logger
	logs   *bytes.Buffer
}

func (tc *TestCaseFuncLiteral) Setup(context.Context, *testing.T) {
	tc.logs = new(bytes.Buffer)
	tc.logger = zap.New(newJSONCore(tc.logs))
}

func (tc *TestCaseFuncLiteral) Run(ctx context.Context, t *testing.T) {
	runTestExact(ctx, t, tc.logs, 2, func(ctx context.Context) {
		logFromPackageLiteral(ctx, tc.logger)
		nestedLiteral(tc.logger)(ctx)
	})
}

func (*TestCaseFuncLiteral) ExpectedTraces() trace.Traces { return expectedTraces() }

var logFromPackageLiteral = func(ctx context.Context, logger *zap.Logger) {
	logger.Info("from a package-level function literal")
}

func nestedLiteral(logger *zap.Logger) func(context.Context) {
	return func(ctx context.Context) {
		logger.Info("from a nested function literal")
	}
}
