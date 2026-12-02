// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package vault

import (
	"context"
	"testing"

	"example.com/vaultdep/vaultconfig"
	"github.com/hashicorp/vault/api"
	"github.com/stretchr/testify/require"

	vaulttrace "github.com/DataDog/dd-trace-go/contrib/hashicorp/vault/v2"

	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

// newDefaultClient builds a traced client from api.DefaultConfig. Without the
// rules for the transport settings, Vault's methods panic on it.
func (b *base) newDefaultClient(t *testing.T) {
	cfg := api.DefaultConfig()
	cfg.Address = b.server.URL
	b.newClient(t, cfg)
}

// TestCaseSetMaxIdleConnections checks that SetMaxIdleConnections works on a
// traced client.
type TestCaseSetMaxIdleConnections struct {
	base
}

func (tc *TestCaseSetMaxIdleConnections) Setup(_ context.Context, t *testing.T) {
	tc.base.setup(t)
	tc.base.newDefaultClient(t)
	tc.client.SetMaxIdleConnections(7)
	require.Equal(t, 7, tc.client.MaxIdleConnections())
	require.Equal(t, 7, vaulttrace.MaxIdleConnections(tc.client))
}

func (tc *TestCaseSetMaxIdleConnections) Run(ctx context.Context, t *testing.T) {
	tc.base.run(ctx, t)
}

func (*TestCaseSetMaxIdleConnections) ExpectedSpanCount() int {
	return spansPerRequest
}

func (tc *TestCaseSetMaxIdleConnections) ExpectedTraces() trace.Traces {
	return tc.base.expectedTraces()
}

// TestCaseMaxIdleConnections checks that MaxIdleConnections works on a traced
// client.
type TestCaseMaxIdleConnections struct {
	base
}

func (tc *TestCaseMaxIdleConnections) Setup(_ context.Context, t *testing.T) {
	tc.base.setup(t)
	tc.base.newDefaultClient(t)
	require.Equal(t, vaulttrace.MaxIdleConnections(tc.client), tc.client.MaxIdleConnections())
}

func (tc *TestCaseMaxIdleConnections) Run(ctx context.Context, t *testing.T) {
	tc.base.run(ctx, t)
}

func (*TestCaseMaxIdleConnections) ExpectedSpanCount() int {
	return spansPerRequest
}

func (tc *TestCaseMaxIdleConnections) ExpectedTraces() trace.Traces {
	return tc.base.expectedTraces()
}

// TestCaseSetDisableKeepAlives checks that SetDisableKeepAlives works on a
// traced client.
type TestCaseSetDisableKeepAlives struct {
	base
}

func (tc *TestCaseSetDisableKeepAlives) Setup(_ context.Context, t *testing.T) {
	tc.base.setup(t)
	tc.base.newDefaultClient(t)
	tc.client.SetDisableKeepAlives(true)
	require.True(t, tc.client.DisableKeepAlives())
	require.True(t, vaulttrace.DisableKeepAlives(tc.client))
}

func (tc *TestCaseSetDisableKeepAlives) Run(ctx context.Context, t *testing.T) {
	tc.base.run(ctx, t)
}

func (*TestCaseSetDisableKeepAlives) ExpectedSpanCount() int {
	return spansPerRequest
}

func (tc *TestCaseSetDisableKeepAlives) ExpectedTraces() trace.Traces {
	return tc.base.expectedTraces()
}

// TestCaseDisableKeepAlives checks that DisableKeepAlives works on a traced
// client.
type TestCaseDisableKeepAlives struct {
	base
}

func (tc *TestCaseDisableKeepAlives) Setup(_ context.Context, t *testing.T) {
	tc.base.setup(t)
	tc.base.newDefaultClient(t)
	require.False(t, tc.client.DisableKeepAlives())
}

func (tc *TestCaseDisableKeepAlives) Run(ctx context.Context, t *testing.T) {
	tc.base.run(ctx, t)
}

func (*TestCaseDisableKeepAlives) ExpectedSpanCount() int {
	return spansPerRequest
}

func (tc *TestCaseDisableKeepAlives) ExpectedTraces() trace.Traces {
	return tc.base.expectedTraces()
}

// TestCaseDependencyTransportSettings checks that the transport settings work
// on a traced client when a dependency module calls them.
type TestCaseDependencyTransportSettings struct {
	base
}

func (tc *TestCaseDependencyTransportSettings) Setup(_ context.Context, t *testing.T) {
	tc.base.setup(t)
	tc.base.newDefaultClient(t)
	idle, disabled := vaultconfig.Tune(tc.client, 5)
	require.Equal(t, 5, idle)
	require.True(t, disabled)
	require.Equal(t, 5, vaulttrace.MaxIdleConnections(tc.client))
	require.True(t, vaulttrace.DisableKeepAlives(tc.client))
}

func (tc *TestCaseDependencyTransportSettings) Run(ctx context.Context, t *testing.T) {
	tc.base.run(ctx, t)
}

func (*TestCaseDependencyTransportSettings) ExpectedSpanCount() int {
	return spansPerRequest
}

func (tc *TestCaseDependencyTransportSettings) ExpectedTraces() trace.Traces {
	return tc.base.expectedTraces()
}
