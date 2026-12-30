// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package grpc

import (
	"context"
	"testing"

	"github.com/DataDog/orchestrion/runtime/built"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils/dsmtest"
	"github.com/DataDog/dd-trace-go/v2/internal/otelc"
)

func TestDataStreams(t *testing.T) {
	require.True(t, built.WithOrchestrion || otelc.Enabled(),
		"this test must be run with either orchestrion or otelc enabled")
	mt := dsmtest.Start(t)
	var tc TestCase
	tc.Setup(context.Background(), t)
	tc.Run(context.Background(), t)

	assert.Equal(t, map[string]int{dsmtest.GRPCIn: 1, dsmtest.GRPCOut: 1}, mt.Counts())
	out := mt.Only(dsmtest.GRPCOut)
	assert.Zero(t, out.Parent)
	assert.Equal(t, out.Hash, mt.Only(dsmtest.GRPCIn).Parent)
}
