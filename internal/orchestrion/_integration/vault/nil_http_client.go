// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package vault

import (
	"context"
	"net/http"
	"testing"

	"github.com/hashicorp/vault/api"

	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

// TestCaseNilHTTPClient checks that a config whose HttpClient is a nil
// variable is traced once.
type TestCaseNilHTTPClient struct {
	base
}

func (tc *TestCaseNilHTTPClient) Setup(_ context.Context, t *testing.T) {
	tc.base.setup(t)
	var hc *http.Client
	tc.base.newClient(t, &api.Config{Address: tc.server.URL, HttpClient: hc})
}

func (tc *TestCaseNilHTTPClient) Run(ctx context.Context, t *testing.T) {
	tc.base.run(ctx, t)
}

func (*TestCaseNilHTTPClient) ExpectedSpanCount() int {
	return spansPerRequest
}

func (tc *TestCaseNilHTTPClient) ExpectedTraces() trace.Traces {
	return tc.base.expectedTraces()
}
