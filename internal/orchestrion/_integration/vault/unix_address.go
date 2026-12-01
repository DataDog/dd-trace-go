// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package vault

import (
	"context"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/hashicorp/vault/api"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

// TestCaseUnixAddress checks that a client for a unix:// address is traced
// once.
type TestCaseUnixAddress struct {
	base
}

func (tc *TestCaseUnixAddress) Setup(_ context.Context, t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix:// addresses need a Unix socket path")
	}
	// os.MkdirTemp keeps the socket path under the 104 byte limit of macOS.
	dir, err := os.MkdirTemp("", "vault")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "vault.sock")
	l, err := net.Listen("unix", sock)
	require.NoError(t, err)

	tc.server = httptest.NewUnstartedServer(readHandler())
	_ = tc.server.Listener.Close()
	tc.server.Listener = l
	tc.server.Start()
	t.Cleanup(tc.server.Close)

	tc.base.newClient(t, &api.Config{Address: "unix://" + sock})
}

func (tc *TestCaseUnixAddress) Run(ctx context.Context, t *testing.T) {
	tc.base.run(ctx, t)
}

func (*TestCaseUnixAddress) ExpectedSpanCount() int {
	return spansPerRequest
}

func (tc *TestCaseUnixAddress) ExpectedTraces() trace.Traces {
	return tc.base.expectedTraces()
}
