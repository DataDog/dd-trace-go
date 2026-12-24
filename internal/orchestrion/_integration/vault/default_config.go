// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package vault

import (
	"context"
	"testing"

	"github.com/hashicorp/vault/api"

	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

// TestCaseDefaultConfig checks that a client built from api.DefaultConfig,
// with no api.Config literal in user code, is traced once.
type TestCaseDefaultConfig struct {
	base
}

func (tc *TestCaseDefaultConfig) Setup(_ context.Context, t *testing.T) {
	tc.base.setup(t)
	cfg := api.DefaultConfig()
	cfg.Address = tc.server.URL
	tc.base.newClient(t, cfg)
}

func (tc *TestCaseDefaultConfig) Run(ctx context.Context, t *testing.T) {
	tc.base.run(ctx, t)
}

func (*TestCaseDefaultConfig) ExpectedSpanCount() int {
	return spansPerRequest
}

func (tc *TestCaseDefaultConfig) ExpectedTraces() trace.Traces {
	return tc.base.expectedTraces()
}
