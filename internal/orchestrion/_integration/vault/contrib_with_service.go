// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package vault

import (
	"context"
	"testing"

	"github.com/hashicorp/vault/api"

	vaulttrace "github.com/DataDog/dd-trace-go/contrib/hashicorp/vault/v2"

	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

// TestCaseContribWithService checks that a client already traced by the
// contrib keeps its options and gets one vault span.
type TestCaseContribWithService struct {
	base
}

func (tc *TestCaseContribWithService) Setup(_ context.Context, t *testing.T) {
	tc.base.setup(t)
	tc.base.newClient(t, &api.Config{
		Address:    tc.server.URL,
		HttpClient: vaulttrace.NewHTTPClient(vaulttrace.WithService("my.vault")),
	})
}

func (tc *TestCaseContribWithService) Run(ctx context.Context, t *testing.T) {
	tc.base.run(ctx, t)
}

func (*TestCaseContribWithService) ExpectedSpanCount() int {
	return spansPerRequest
}

func (tc *TestCaseContribWithService) ExpectedTraces() trace.Traces {
	return tc.base.expectedTracesWithService("my.vault")
}
