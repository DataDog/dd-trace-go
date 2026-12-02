// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025 Datadog, Inc.

package openfeature

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-feature/go-sdk/openfeature"
)

// TestSetProviderAndWait_EmitsProviderReadyExactlyOnce drives the real SDK,
// which is the only place the duplicate can appear: the SDK emits its own
// ProviderReady for Init's nil return and only then starts reading
// EventChannel, so a self-queued ProviderReady would fire handlers twice.
func TestSetProviderAndWait_EmitsProviderReadyExactlyOnce(t *testing.T) {
	openfeature.Shutdown()
	t.Cleanup(openfeature.Shutdown)

	p := newDatadogProvider(ProviderConfig{})
	cleanupProvider(t, p)
	p.updateConfiguration(createTestConfig())

	var ready atomic.Int32
	callback := func(openfeature.EventDetails) { ready.Add(1) }
	openfeature.AddHandler(openfeature.ProviderReady, &callback)

	if err := openfeature.SetProviderAndWait(p); err != nil {
		t.Fatalf("failed to set provider: %v", err)
	}

	time.Sleep(200 * time.Millisecond)
	if got := ready.Load(); got != 1 {
		t.Errorf("expected exactly one ProviderReady, got %d", got)
	}
}

func drainEvent(t *testing.T, ch <-chan openfeature.Event) openfeature.Event {
	t.Helper()
	select {
	case e := <-ch:
		return e
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for event")
		return openfeature.Event{}
	}
}

func TestEventChannel_ReturnsSameChannelEveryCall(t *testing.T) {
	p := newDatadogProvider(ProviderConfig{})
	cleanupProvider(t, p)
	first := p.EventChannel()
	second := p.EventChannel()
	if first != second {
		t.Fatal("EventChannel must return the same channel on every call")
	}
}

// TestUpdateConfiguration_FirstReadyIsLeftToInit pins that the first ready
// transition emits nothing on the channel. The SDK synthesises its own
// ProviderReady when InitWithContext returns, so emitting here too would fire
// every registered handler twice.
func TestUpdateConfiguration_FirstReadyIsLeftToInit(t *testing.T) {
	p := newDatadogProvider(ProviderConfig{})
	cleanupProvider(t, p)
	config := createTestConfig()

	p.updateConfiguration(config)
	select {
	case event := <-p.EventChannel():
		t.Errorf("the first ready transition must emit nothing, got %v", event.EventType)
	default:
	}

	p.updateConfiguration(config)
	event := drainEvent(t, p.EventChannel())
	if event.EventType != openfeature.ProviderConfigChange {
		t.Errorf("expected ProviderConfigChange on the second update, got %v", event.EventType)
	}
}

func TestUpdateConfiguration_NilEmitsProviderStale(t *testing.T) {
	p := newDatadogProvider(ProviderConfig{})
	cleanupProvider(t, p)
	p.updateConfiguration(createTestConfig())

	p.updateConfiguration(nil)
	event := drainEvent(t, p.EventChannel())
	if event.EventType != openfeature.ProviderStale {
		t.Errorf("expected ProviderStale on a nil configuration, got %v", event.EventType)
	}

	p.updateConfiguration(createTestConfig())
	event = drainEvent(t, p.EventChannel())
	if event.EventType != openfeature.ProviderReady {
		t.Errorf("expected ProviderReady after recovering from a nil configuration, got %v", event.EventType)
	}

	p.updateConfiguration(createTestConfig())
	event = drainEvent(t, p.EventChannel())
	if event.EventType != openfeature.ProviderConfigChange {
		t.Errorf("expected ProviderConfigChange on a later update while ready, got %v", event.EventType)
	}
}

func TestUpdateConfiguration_ProviderReadySurvivesFullBuffer(t *testing.T) {
	p := newDatadogProvider(ProviderConfig{})
	cleanupProvider(t, p)
	config := createTestConfig()

	p.updateConfiguration(config)
	p.updateConfiguration(nil)
	drainEvent(t, p.EventChannel())
	p.updateConfiguration(config)

	for range eventChannelBufferSize {
		p.updateConfiguration(config)
	}

	foundReady := false
	drained := 0
	for {
		select {
		case e := <-p.EventChannel():
			drained++
			if e.EventType == openfeature.ProviderReady {
				foundReady = true
			}
		default:
			goto done
		}
	}
done:
	if !foundReady {
		t.Errorf("ProviderReady must not be dropped even under a full buffer (drained %d events)", drained)
	}
}

func TestUpdateConfiguration_ProviderStaleSurvivesFullBuffer(t *testing.T) {
	p := newDatadogProvider(ProviderConfig{})
	cleanupProvider(t, p)
	config := createTestConfig()

	p.updateConfiguration(config)

	p.updateConfiguration(nil)

	for range eventChannelBufferSize {
		p.updateConfiguration(config)
	}

	foundStale := false
	drained := 0
	for {
		select {
		case e := <-p.EventChannel():
			drained++
			if e.EventType == openfeature.ProviderStale {
				foundStale = true
			}
		default:
			goto done
		}
	}
done:
	if !foundStale {
		t.Errorf("ProviderStale must not be dropped even under a full buffer (drained %d events)", drained)
	}
}

func TestUpdateConfiguration_NeverEmitsUntypedEvent(t *testing.T) {
	p := newDatadogProvider(ProviderConfig{})
	cleanupProvider(t, p)
	p.updateConfiguration(createTestConfig())
	p.updateConfiguration(createTestConfig())
	event := drainEvent(t, p.EventChannel())
	if event.EventType == "" {
		t.Error("must never emit an event with an untyped (empty) EventType")
	}
}
