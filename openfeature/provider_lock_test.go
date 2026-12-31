// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package openfeature

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	of "github.com/open-feature/go-sdk/openfeature"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/internal/log"
	internalffe "github.com/DataDog/dd-trace-go/v2/internal/openfeature"
)

// flagEvaluatingLogger is an application logger that evaluates a flag through
// the provider for every message once armed. If the provider lock is held
// while logging, the evaluation cannot finish; the logger gives up after
// evalLimit and records the message instead of deadlocking the test.
// Messages logged while it waits, such as the evaluation's own debug logs,
// do not start another evaluation.
type flagEvaluatingLogger struct {
	p     *DatadogProvider
	armed atomic.Bool
	busy  atomic.Bool

	mu      sync.Mutex
	blocked []string
}

const evalLimit = time.Second

func (l *flagEvaluatingLogger) Log(msg string) {
	if !l.armed.Load() || !l.busy.CompareAndSwap(false, true) {
		return
	}
	defer l.busy.Store(false)
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.p.BooleanEvaluation(context.Background(), "any-flag", false, of.FlattenedContext{of.TargetingKey: "user"})
	}()
	select {
	case <-done:
	case <-time.After(evalLimit):
		l.mu.Lock()
		l.blocked = append(l.blocked, msg)
		l.mu.Unlock()
	}
}

func (l *flagEvaluatingLogger) assertNoBlockedEvaluation(t *testing.T) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	assert.Empty(t, l.blocked, "an evaluation from the logger could not take the provider lock while these were logged")
}

func useFlagEvaluatingLogger(t *testing.T, lvl log.Level, p *DatadogProvider) *flagEvaluatingLogger {
	t.Helper()
	l := &flagEvaluatingLogger{p: p}
	prev := log.GetLevel()
	log.SetLevel(lvl)
	undo := log.UseLogger(l)
	t.Cleanup(func() {
		undo()
		log.SetLevel(prev)
	})
	return l
}

// heldEVPEndpoint is an Agent EVP endpoint that holds every request until
// released, so a test can act while a send is in flight.
type heldEVPEndpoint struct {
	requests chan string
	release  chan struct{}
	once     sync.Once
}

func newHeldEVPEndpoint(t *testing.T) *heldEVPEndpoint {
	t.Helper()
	h := &heldEVPEndpoint{requests: make(chan string, 64), release: make(chan struct{})}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.requests <- r.URL.Path
		<-h.release
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(func() {
		h.unblock()
		srv.Close()
	})
	t.Setenv("DD_TRACE_AGENT_URL", srv.URL)
	return h
}

func (h *heldEVPEndpoint) unblock() { h.once.Do(func() { close(h.release) }) }

func (h *heldEVPEndpoint) waitRequest(t *testing.T) string {
	t.Helper()
	select {
	case path := <-h.requests:
		return path
	case <-time.After(5 * time.Second):
		t.Fatal("no EVP request arrived")
		return ""
	}
}

func newTestExposureEvent(flagKey string) exposureEvent {
	return exposureEvent{
		Timestamp:  1,
		Allocation: exposureAllocation{Key: "allocation"},
		Flag:       exposureFlag{Key: flagKey},
		Variant:    exposureVariant{Key: "variant"},
		Subject:    exposureSubject{ID: "user"},
	}
}

// start runs f in a goroutine and returns a channel that receives its result.
func start[T any](f func() T) <-chan T {
	ch := make(chan T, 1)
	go func() { ch <- f() }()
	return ch
}

// receiveWithin returns the value ch receives within d. Otherwise it fails
// the test, and returns the value once release has run and ch received it,
// so the test still joins the goroutine.
func receiveWithin[T any](t *testing.T, ch <-chan T, d time.Duration, release func(), failure string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(d):
		t.Error(failure)
		release()
		return <-ch
	}
}

func initErrorCode(t *testing.T, err error) of.ErrorCode {
	t.Helper()
	var initErr *of.ProviderInitError
	require.True(t, errors.As(err, &initErr), "want a ProviderInitError, got %v", err)
	return initErr.ErrorCode
}

func TestInit_TimeoutWarningReleasesProviderLock(t *testing.T) {
	requireNoStrayProviderGoroutines(t)
	p := newDatadogProvider(ProviderConfig{})
	cleanupProvider(t, p)
	logger := useFlagEvaluatingLogger(t, log.LevelWarn, p)
	logger.armed.Store(true)

	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	err := p.InitWithContext(ctx, of.EvaluationContext{})

	assert.Equal(t, of.ProviderNotReadyCode, initErrorCode(t, err))
	logger.assertNoBlockedEvaluation(t)
}

func TestShutdown_TeardownLogsReleaseProviderLock(t *testing.T) {
	requireNoStrayProviderGoroutines(t)
	newHeldEVPEndpoint(t).unblock()
	p := newDatadogProviderWithSourceAndEVP(ProviderConfig{}, internalffe.SourceRemoteConfig, newEVPClient())
	cleanupProvider(t, p)
	// Starts the exposure and flag evaluation writers.
	p.updateConfiguration(createTestConfig())
	require.True(t, p.exposureWriter.append(newTestExposureEvent("flag")))
	logger := useFlagEvaluatingLogger(t, log.LevelDebug, p)
	logger.armed.Store(true)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, p.ShutdownWithContext(ctx))

	logger.assertNoBlockedEvaluation(t)
}

func TestShutdown_FinalSendDoesNotBlockProvider(t *testing.T) {
	requireNoStrayProviderGoroutines(t)
	evp := newHeldEVPEndpoint(t)
	p := newDatadogProviderWithSourceAndEVP(ProviderConfig{}, internalffe.SourceRemoteConfig, newEVPClient())
	cleanupProvider(t, p)
	require.True(t, p.exposureWriter.append(newTestExposureEvent("flag")))

	firstShutdown := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		firstShutdown <- p.ShutdownWithContext(ctx)
	}()
	assert.True(t, strings.HasSuffix(evp.waitRequest(t), exposureEndpoint), "the teardown's final send is in flight")

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	initErr := receiveWithin(t, start(func() error { return p.InitWithContext(canceled, of.EvaluationContext{}) }),
		time.Second, evp.unblock, "Init blocked behind the final send")
	assert.Equal(t, of.ProviderFatalCode, initErrorCode(t, initErr))

	shortCtx, shortCancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer shortCancel()
	receiveWithin(t, start(func() error { return p.ShutdownWithContext(shortCtx) }),
		time.Second, evp.unblock, "a second Shutdown blocked past its context behind the final send")

	detail := receiveWithin(t, start(func() of.BoolResolutionDetail {
		return p.BooleanEvaluation(context.Background(), "flag", false, of.FlattenedContext{of.TargetingKey: "user"})
	}), time.Second, evp.unblock, "an evaluation blocked behind the final send")
	assert.Equal(t, of.ProviderNotReadyCode, detail.ResolutionDetail().ErrorCode)

	evp.unblock()
	require.NoError(t, <-firstShutdown)
}
