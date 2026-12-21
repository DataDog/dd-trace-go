// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package openfeature

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	internalffe "github.com/DataDog/dd-trace-go/v2/internal/openfeature"
)

func TestShutdown_WaitsForPeriodicExposureSend(t *testing.T) {
	requireNoStrayProviderGoroutines(t)
	evp := newHeldEVPEndpoint(t)
	p := newDatadogProviderWithSourceAndEVP(ProviderConfig{ExposureFlushInterval: 20 * time.Millisecond},
		internalffe.SourceRemoteConfig, newEVPClient())
	cleanupProvider(t, p)
	// Starts the exposure writer's periodic flush.
	p.updateConfiguration(createTestConfig())
	require.True(t, p.exposureWriter.append(newTestExposureEvent("flag")))
	assert.True(t, strings.HasSuffix(evp.waitRequest(t), exposureEndpoint), "the periodic send is in flight")

	shutdown := start(func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return p.ShutdownWithContext(ctx)
	})
	select {
	case err := <-shutdown:
		t.Fatalf("Shutdown returned %v while the periodic exposure send was in flight", err)
	case <-time.After(300 * time.Millisecond):
	}

	evp.unblock()
	require.NoError(t, receiveWithin(t, shutdown, 5*time.Second, evp.unblock, "Shutdown did not return once the send ended"))
}

func TestShutdown_SendsExposureAcceptedDuringFinalSend(t *testing.T) {
	requireNoStrayProviderGoroutines(t)
	evp := newHeldEVPEndpoint(t)
	p := newDatadogProviderWithSourceAndEVP(ProviderConfig{}, internalffe.SourceRemoteConfig, newEVPClient())
	cleanupProvider(t, p)
	require.True(t, p.exposureWriter.append(newTestExposureEvent("first")))

	shutdown := start(func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return p.ShutdownWithContext(ctx)
	})
	assert.True(t, strings.HasSuffix(evp.waitRequest(t), exposureEndpoint), "the final send is in flight")
	// An evaluation that resolved before Shutdown records its exposure late.
	accepted := p.exposureWriter.append(newTestExposureEvent("late"))
	evp.unblock()
	require.NoError(t, receiveWithin(t, shutdown, 5*time.Second, evp.unblock, "Shutdown did not return"))

	require.True(t, accepted, "the writer stops accepting only after the first final send")
	assert.True(t, strings.HasSuffix(evp.waitRequest(t), exposureEndpoint),
		"an exposure accepted during the final send must be sent")
	p.exposureWriter.mu.Lock()
	left := len(p.exposureWriter.buffer)
	p.exposureWriter.mu.Unlock()
	assert.Zero(t, left, "accepted exposures were left in the stopped writer")
}
