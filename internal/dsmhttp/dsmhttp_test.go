// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package dsmhttp

import (
	"context"
	"net/http"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAllowed(t *testing.T) {
	defer SetEnabled(false)
	ctx := context.Background()

	assert.False(t, Enabled())
	assert.False(t, Allowed(ctx))

	SetEnabled(true)
	assert.True(t, Enabled())
	assert.True(t, Allowed(ctx))
	assert.False(t, Allowed(Skip(ctx)))
	assert.True(t, Allowed(ctx))
}

func TestPropagation(t *testing.T) {
	defer SetPropagation(true)
	assert.True(t, Propagation())
	SetPropagation(false)
	assert.False(t, Propagation())
	SetPropagation(true)
	assert.True(t, Propagation())
}

func TestSkipRequest(t *testing.T) {
	defer SetEnabled(false)
	SetEnabled(true)

	type key struct{}
	ctx := context.WithValue(context.Background(), key{}, "kept")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost", nil)
	require.NoError(t, err)

	skipped := SkipRequest(req)
	assert.False(t, Allowed(skipped.Context()))
	assert.Equal(t, "kept", skipped.Context().Value(key{}))
	assert.True(t, Allowed(req.Context()))
}

func TestDependencies(t *testing.T) {
	const module = "github.com/DataDog/dd-trace-go/v2/"
	deps := func(pkg string) []string {
		out, err := exec.Command("go", "list", "-deps", module+pkg).Output()
		require.NoError(t, err)
		return strings.Fields(string(out))
	}

	t.Run("dsmhttp uses only the standard library", func(t *testing.T) {
		for _, dep := range deps("internal/dsmhttp") {
			if dep != module+"internal/dsmhttp" {
				assert.NotContains(t, dep, "github.com/")
			}
		}
	})

	for _, pkg := range []string{"profiler", "internal/telemetry", "internal/remoteconfig"} {
		t.Run(pkg+" stays free of the data streams code", func(t *testing.T) {
			for _, dep := range deps(pkg) {
				assert.NotEqual(t, module+"internal/datastreams", dep)
				assert.NotContains(t, dep, "github.com/DataDog/sketches-go")
			}
		})
	}
}
