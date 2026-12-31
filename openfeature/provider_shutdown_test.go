// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package openfeature

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	of "github.com/open-feature/go-sdk/openfeature"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/internal/log"
)

// holdingLogger blocks the first message that contains substr until release
// is closed, holding up the goroutine that logs it.
type holdingLogger struct {
	substr  string
	reached chan struct{}
	release chan struct{}
	once    sync.Once
}

func (l *holdingLogger) Log(msg string) {
	if !strings.Contains(msg, l.substr) {
		return
	}
	l.once.Do(func() {
		close(l.reached)
		<-l.release
	})
}

func TestShutdown_SecondCallWaitsForTeardown(t *testing.T) {
	requireNoStrayProviderGoroutines(t)
	p := newDatadogProvider(ProviderConfig{})
	cleanupProvider(t, p)
	// The first call logs this after it claimed shutdown and before it starts
	// the teardown, so holding it keeps the teardown from finishing.
	logger := &holdingLogger{substr: "provider shutting down", reached: make(chan struct{}), release: make(chan struct{})}
	prev := log.GetLevel()
	log.SetLevel(log.LevelDebug)
	undo := log.UseLogger(logger)
	t.Cleanup(func() {
		undo()
		log.SetLevel(prev)
	})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(logger.release) }) }
	t.Cleanup(release)

	first := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		first <- p.ShutdownWithContext(ctx)
	}()
	<-logger.reached

	short, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	assert.ErrorIs(t, p.ShutdownWithContext(short), context.DeadlineExceeded,
		"a second Shutdown reported completion before the first call's teardown finished")

	release()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, p.ShutdownWithContext(ctx))
	p.mu.RLock()
	teardownDone := p.teardownDone
	p.mu.RUnlock()
	select {
	case <-teardownDone:
	default:
		t.Error("a second Shutdown returned nil before the teardown finished")
	}
	require.NoError(t, <-first)
}

func TestInit_AfterShutdownIsFatalWhenNoDeliverySourceStarted(t *testing.T) {
	requireNoStrayProviderGoroutines(t)
	p := newDatadogProvider(ProviderConfig{})
	cleanupProvider(t, p)
	// As startWithAgentless records it when the agentless source cannot start.
	p.mu.Lock()
	p.deliveryErr = errors.New("no API key")
	p.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, p.ShutdownWithContext(ctx))

	err := p.InitWithContext(context.Background(), of.EvaluationContext{})

	var initErr *of.ProviderInitError
	require.ErrorAs(t, err, &initErr)
	assert.Equal(t, of.ProviderFatalCode, initErr.ErrorCode)
}
