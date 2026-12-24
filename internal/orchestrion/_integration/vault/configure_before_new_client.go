// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package vault

import (
	"context"
	"testing"

	"github.com/hashicorp/vault/api"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

// TestCaseConfigureBeforeNewClient checks that ConfigureTLS and
// ReadEnvironment work on a config before api.NewClient, and that the client
// is traced once.
type TestCaseConfigureBeforeNewClient struct {
	base
}

func (tc *TestCaseConfigureBeforeNewClient) Setup(_ context.Context, t *testing.T) {
	tc.base.setup(t)
	cfg := &api.Config{}
	require.NoError(t, cfg.ConfigureTLS(&api.TLSConfig{}))
	require.NoError(t, cfg.ReadEnvironment())
	// Set after ReadEnvironment, which reads VAULT_ADDR.
	cfg.Address = tc.server.URL
	tc.base.newClient(t, cfg)
}

func (tc *TestCaseConfigureBeforeNewClient) Run(ctx context.Context, t *testing.T) {
	tc.base.run(ctx, t)
}

func (*TestCaseConfigureBeforeNewClient) ExpectedSpanCount() int {
	return spansPerRequest
}

func (tc *TestCaseConfigureBeforeNewClient) ExpectedTraces() trace.Traces {
	return tc.base.expectedTraces()
}
