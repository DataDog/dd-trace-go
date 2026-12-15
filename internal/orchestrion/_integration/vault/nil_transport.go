// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package vault

import (
	"context"
	"crypto/tls"
	"net/http"
	"testing"
	"time"

	"github.com/hashicorp/vault/api"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

// TestCaseNilTransport checks that an HttpClient without a Transport is
// traced once and keeps the transport that Vault sets.
type TestCaseNilTransport struct {
	base
}

func (tc *TestCaseNilTransport) Setup(_ context.Context, t *testing.T) {
	tc.base.setup(t)
	cfg := &api.Config{
		Address:    tc.server.URL,
		HttpClient: &http.Client{Timeout: 30 * time.Second},
	}
	tc.base.newClient(t, cfg)

	rt := cfg.HttpClient.Transport
	for {
		u, ok := rt.(interface{ Unwrap() http.RoundTripper })
		if !ok {
			break
		}
		rt = u.Unwrap()
	}
	tr, ok := rt.(*http.Transport)
	require.Truef(t, ok, "unexpected transport %T", rt)
	require.NotSame(t, http.DefaultTransport, tr)
	require.NotNil(t, tr.TLSClientConfig)
	require.Equal(t, uint16(tls.VersionTLS12), tr.TLSClientConfig.MinVersion)
}

func (tc *TestCaseNilTransport) Run(ctx context.Context, t *testing.T) {
	tc.base.run(ctx, t)
}

func (*TestCaseNilTransport) ExpectedSpanCount() int {
	return spansPerRequest
}

func (tc *TestCaseNilTransport) ExpectedTraces() trace.Traces {
	return tc.base.expectedTraces()
}
