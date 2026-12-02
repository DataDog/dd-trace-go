// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025 Datadog, Inc.

package openfeature

import (
	"os"
	"os/exec"
	"testing"

	rc "github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/internal/log"
	"github.com/DataDog/dd-trace-go/v2/internal/remoteconfig"
)

type panickingRCLogger struct{}

func (panickingRCLogger) Log(string) { panic("logger failure") }

func acknowledgedStatuses(update remoteconfig.ProductUpdate) map[string]rc.ApplyStatus {
	statuses := make(map[string]rc.ApplyStatus, len(update))
	for path := range update {
		statuses[path] = rc.ApplyStatus{State: rc.ApplyStateAcknowledged}
	}
	return statuses
}

func TestForwardingCallbackBuffersWhenNoCallback(t *testing.T) {
	ResetForTest()
	defer ResetForTest()

	update := remoteconfig.ProductUpdate{"path/1": []byte(`{"format":"SERVER"}`)}
	statuses := forwardingCallback(update)

	assert.Equal(t, rc.ApplyStateAcknowledged, statuses["path/1"].State)

	rcState.Lock()
	require.NotNil(t, rcState.buffered)
	assert.Contains(t, rcState.buffered, "path/1")
	assert.Empty(t, rcState.delivered)
	rcState.Unlock()
}

func TestForwardingCallbackAccumulatesPendingChanges(t *testing.T) {
	ResetForTest()
	defer ResetForTest()

	forwardingCallback(remoteconfig.ProductUpdate{"path/old": []byte(`old`)})
	forwardingCallback(remoteconfig.ProductUpdate{"path/new": []byte(`new`)})

	rcState.Lock()
	require.NotNil(t, rcState.buffered)
	assert.Contains(t, rcState.buffered, "path/old")
	assert.Contains(t, rcState.buffered, "path/new")
	rcState.Unlock()
}

func TestForwardingCallbackForwardsWhenCallbackAttached(t *testing.T) {
	ResetForTest()
	defer ResetForTest()

	var received remoteconfig.ProductUpdate
	cb := func(update remoteconfig.ProductUpdate) map[string]rc.ApplyStatus {
		received = update
		return acknowledgedStatuses(update)
	}

	rcState.Lock()
	rcState.subscribed = true
	rcState.callback = cb
	rcState.Unlock()

	update := remoteconfig.ProductUpdate{"path/live": []byte(`live`)}
	statuses := forwardingCallback(update)

	assert.Equal(t, rc.ApplyStateAcknowledged, statuses["path/live"].State)
	assert.Contains(t, received, "path/live")

	rcState.Lock()
	assert.Nil(t, rcState.buffered)
	assert.Equal(t, []byte(`live`), rcState.delivered["path/live"])
	rcState.Unlock()
}

func TestForwardingCallbackRetainsOnlyAcknowledgedState(t *testing.T) {
	ResetForTest()
	defer ResetForTest()

	rcState.Lock()
	rcState.subscribed = true
	rcState.delivered = remoteconfig.ProductUpdate{
		"path/good":    []byte(`good`),
		"path/removed": []byte(`remove-me`),
	}
	rcState.callback = func(update remoteconfig.ProductUpdate) map[string]rc.ApplyStatus {
		return map[string]rc.ApplyStatus{
			"path/good":    {State: rc.ApplyStateError},
			"path/removed": {State: rc.ApplyStateAcknowledged},
		}
	}
	rcState.Unlock()

	forwardingCallback(remoteconfig.ProductUpdate{
		"path/good":    []byte(`malformed`),
		"path/removed": nil,
	})

	rcState.Lock()
	assert.Equal(t, []byte(`good`), rcState.delivered["path/good"])
	assert.NotContains(t, rcState.delivered, "path/removed")
	rcState.Unlock()
}

func TestAttachCallbackNotSubscribed(t *testing.T) {
	ResetForTest()
	defer ResetForTest()

	_, got := AttachCallback(func(remoteconfig.ProductUpdate) map[string]rc.ApplyStatus { return nil })
	assert.False(t, got)
}

func TestAttachCallbackReplaysBuffer(t *testing.T) {
	ResetForTest()
	defer ResetForTest()

	buffered := remoteconfig.ProductUpdate{"path/buf": []byte(`buffered`)}
	rcState.Lock()
	rcState.subscribed = true
	rcState.buffered = buffered
	rcState.Unlock()

	var received remoteconfig.ProductUpdate
	cb := func(update remoteconfig.ProductUpdate) map[string]rc.ApplyStatus {
		received = update
		return nil
	}

	_, got := AttachCallback(cb)
	assert.True(t, got)
	assert.Contains(t, received, "path/buf")

	rcState.Lock()
	assert.Nil(t, rcState.buffered)
	rcState.Unlock()
}

func TestAttachCallbackNoBuffer(t *testing.T) {
	ResetForTest()
	defer ResetForTest()

	rcState.Lock()
	rcState.subscribed = true
	rcState.Unlock()

	called := false
	_, got := AttachCallback(func(remoteconfig.ProductUpdate) map[string]rc.ApplyStatus {
		called = true
		return nil
	})
	assert.True(t, got)
	assert.False(t, called, "callback should not be called when no buffer")
}

func TestForwardingCallbackDeepCopiesBuffer(t *testing.T) {
	ResetForTest()
	defer ResetForTest()

	// Create original data that we'll modify after buffering.
	original := []byte(`{"format":"SERVER"}`)
	update := remoteconfig.ProductUpdate{"path/1": original}

	forwardingCallback(update)

	// Modify the original byte slice after buffering.
	original[0] = 'X'

	// Verify buffered data is independent of the original.
	rcState.Lock()
	buffered := rcState.buffered["path/1"]
	rcState.Unlock()

	assert.Equal(t, byte('{'), buffered[0], "buffered data should be isolated from original")
	assert.Equal(t, byte('X'), original[0], "original should be modified")
}

func TestSubscribeRCAfterTracerRestart(t *testing.T) {
	ResetForTest()
	defer ResetForTest()
	defer remoteconfig.Reset()

	// Simulate first tracer start + subscription
	require.NoError(t, remoteconfig.Start(remoteconfig.DefaultClientConfig()))
	require.NoError(t, SubscribeRC())

	// First update arrives, gets buffered
	forwardingCallback(remoteconfig.ProductUpdate{"path/1": []byte(`v1`)})
	require.NotNil(t, GetBufferedForTest())

	// Simulate tracer stop + restart (RC client destroyed and recreated)
	remoteconfig.Stop()
	require.NoError(t, remoteconfig.Start(remoteconfig.DefaultClientConfig()))

	// Second SubscribeRC — does it actually re-subscribe on the new client?
	require.NoError(t, SubscribeRC())

	// Verify: FFE_FLAGS should be registered on the new RC client
	has, err := remoteconfig.HasProduct(FFEProductName)
	require.NoError(t, err)
	assert.True(t, has, "FFE_FLAGS should be subscribed on the new RC client after restart")
}

func TestFastPathDetachBuffersForReplacement(t *testing.T) {
	ResetForTest()
	remoteconfig.Reset()
	t.Cleanup(func() {
		ResetForTest()
		remoteconfig.Reset()
	})
	require.NoError(t, remoteconfig.Start(remoteconfig.DefaultClientConfig()))
	require.NoError(t, SubscribeRC())

	var firstUpdates, replacementUpdates []string
	firstToken, attached := AttachCallback(func(update remoteconfig.ProductUpdate) map[string]rc.ApplyStatus {
		for path := range update {
			firstUpdates = append(firstUpdates, path)
		}
		return nil
	})
	require.True(t, attached)
	forwardingCallback(remoteconfig.ProductUpdate{"live/first": []byte("first")})
	require.Equal(t, []string{"live/first"}, firstUpdates)

	require.NoError(t, UnsubscribeProvider(firstToken))
	forwardingCallback(remoteconfig.ProductUpdate{"buffered/replacement": []byte("buffered")})
	require.Equal(t, []string{"live/first"}, firstUpdates, "detached callback must not receive buffered updates")

	replacementToken, attached := AttachCallback(func(update remoteconfig.ProductUpdate) map[string]rc.ApplyStatus {
		for path := range update {
			replacementUpdates = append(replacementUpdates, path)
		}
		return nil
	})
	require.True(t, attached)
	require.Equal(t, []string{"buffered/replacement"}, replacementUpdates, "replacement should replay the buffered update")

	// A stale shutdown must not detach the replacement.
	require.NoError(t, UnsubscribeProvider(firstToken))
	forwardingCallback(remoteconfig.ProductUpdate{"live/replacement": []byte("live")})
	require.Equal(t, []string{"live/first"}, firstUpdates)
	require.Equal(t, []string{"buffered/replacement", "live/replacement"}, replacementUpdates)

	for _, capability := range []remoteconfig.Capability{
		remoteconfig.FFEFlagEvaluation,
		remoteconfig.FFEFlagDependentFlagVariantKeyV1,
	} {
		has, err := remoteconfig.HasCapability(capability)
		require.NoError(t, err)
		assert.True(t, has, "fast-path detach must keep tracer capability %d", capability)
	}
	require.NoError(t, UnsubscribeProvider(replacementToken))
}

func TestAttachReplacementReplaysDeliveredStateWithPanickingDebugLogger(t *testing.T) {
	if os.Getenv("DD_RC_REPLAY_LOGGER_PANIC_SUBPROCESS") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestAttachReplacementReplaysDeliveredStateWithPanickingDebugLogger$", "-test.count=1")
		cmd.Env = append(os.Environ(), "DD_RC_REPLAY_LOGGER_PANIC_SUBPROCESS=1", "DD_LOGGING_RATE=0")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		return
	}

	ResetForTest()
	t.Cleanup(ResetForTest)
	rcState.Lock()
	rcState.subscribed = true
	rcState.Unlock()

	firstToken, attached := AttachCallback(func(update remoteconfig.ProductUpdate) map[string]rc.ApplyStatus {
		return acknowledgedStatuses(update)
	})
	require.True(t, attached)
	forwardingCallback(remoteconfig.ProductUpdate{"delivered/state": []byte("value")})
	require.NoError(t, UnsubscribeProvider(firstToken))

	previousLevel := log.GetLevel()
	log.SetLevel(log.LevelDebug)
	undoLogger := log.UseLogger(panickingRCLogger{})
	t.Cleanup(func() {
		undoLogger()
		log.SetLevel(previousLevel)
	})

	var replacementUpdates []string
	replacementToken, attached := AttachCallback(func(update remoteconfig.ProductUpdate) map[string]rc.ApplyStatus {
		for path := range update {
			replacementUpdates = append(replacementUpdates, path)
		}
		return nil
	})
	require.True(t, attached)
	require.NotZero(t, replacementToken)
	require.Equal(t, []string{"delivered/state"}, replacementUpdates)

	// The detached provider's stale token cannot remove replacement ownership.
	require.NoError(t, UnsubscribeProvider(firstToken))
	forwardingCallback(remoteconfig.ProductUpdate{"live/state": []byte("next")})
	require.Equal(t, []string{"delivered/state", "live/state"}, replacementUpdates)
	require.NoError(t, UnsubscribeProvider(replacementToken))
}

func TestSlowPathReplacementReplaysOnlyAcknowledgedState(t *testing.T) {
	for _, removed := range []bool{false, true} {
		name := "rejected_update_keeps_last_good"
		if removed {
			name = "acknowledged_removal_clears_last_good"
		}
		t.Run(name, func(t *testing.T) {
			ResetForTest()
			remoteconfig.Reset()
			t.Cleanup(func() { ResetForTest(); remoteconfig.Reset() })
			callback := func(update remoteconfig.ProductUpdate) map[string]rc.ApplyStatus {
				statuses := acknowledgedStatuses(update)
				for path, data := range update {
					if string(data) == "malformed" {
						statuses[path] = rc.ApplyStatus{State: rc.ApplyStateError}
					}
				}
				return statuses
			}
			fast, first, err := SubscribeProvider(callback)
			require.NoError(t, err)
			require.False(t, fast)
			subscription := rcState.providerSubscription
			original := []byte("accepted")
			providerUpdate(&subscription, first, callback, remoteconfig.ProductUpdate{"path/ffe": original})
			original[0] = 'X'
			providerUpdate(&subscription, first, callback, remoteconfig.ProductUpdate{"path/ffe": []byte("malformed")})
			if removed {
				providerUpdate(&subscription, first, callback, remoteconfig.ProductUpdate{"path/ffe": nil})
			}
			require.NoError(t, UnsubscribeProvider(first))
			var received []remoteconfig.ProductUpdate
			fast, replacement, err := SubscribeProvider(func(update remoteconfig.ProductUpdate) map[string]rc.ApplyStatus {
				received = append(received, update)
				return acknowledgedStatuses(update)
			})
			require.NoError(t, err)
			require.False(t, fast)
			t.Cleanup(func() { require.NoError(t, UnsubscribeProvider(replacement)) })
			if removed {
				require.Empty(t, received)
			} else {
				require.Len(t, received, 1)
				require.Equal(t, []byte("accepted"), received[0]["path/ffe"])
				received[0]["path/ffe"][0] = 'Y'
				require.Equal(t, []byte("accepted"), rcState.delivered["path/ffe"], "replay must be detached")
			}
			require.Nil(t, providerUpdate(&subscription, first, callback, remoteconfig.ProductUpdate{"path/ffe": []byte("retired")}))
			if !removed {
				require.Equal(t, []byte("accepted"), rcState.delivered["path/ffe"])
			}
		})
	}
}

func TestSlowPathReplayDoesNotCrossClientGenerations(t *testing.T) {
	ResetForTest()
	remoteconfig.Reset()
	t.Cleanup(func() { ResetForTest(); remoteconfig.Reset() })
	callback := remoteconfig.ProductCallback(acknowledgedStatuses)
	_, first, err := SubscribeProvider(callback)
	require.NoError(t, err)
	oldSubscription := rcState.providerSubscription
	providerUpdate(&oldSubscription, first, callback, remoteconfig.ProductUpdate{"path/old": []byte("old")})
	require.NoError(t, UnsubscribeProvider(first))
	remoteconfig.Stop()
	require.NoError(t, remoteconfig.Start(remoteconfig.DefaultClientConfig()))
	var received []remoteconfig.ProductUpdate
	_, replacement, err := SubscribeProvider(func(update remoteconfig.ProductUpdate) map[string]rc.ApplyStatus {
		received = append(received, update)
		return acknowledgedStatuses(update)
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, UnsubscribeProvider(replacement)) })
	require.Empty(t, received, "old-client configuration must not seed a new client")
	require.Nil(t, providerUpdate(&oldSubscription, first, callback, remoteconfig.ProductUpdate{"path/old": []byte("late")}))
	require.Empty(t, rcState.delivered, "draining old callbacks must not repopulate replay state")
}

func TestForwardingReplayRejectsRetiredClientUpdates(t *testing.T) {
	ResetForTest()
	remoteconfig.Reset()
	t.Cleanup(func() { ResetForTest(); remoteconfig.Reset() })
	require.NoError(t, remoteconfig.Start(remoteconfig.DefaultClientConfig()))
	require.NoError(t, SubscribeRC())
	oldSubscription := rcState.replayOwner
	remoteconfig.Stop()
	require.NoError(t, remoteconfig.Start(remoteconfig.DefaultClientConfig()))
	require.NoError(t, SubscribeRC())
	require.Nil(t, forwardingUpdate(&oldSubscription, remoteconfig.ProductUpdate{"path/old": []byte("late")}))
	require.Empty(t, rcState.buffered)
	_, attached := AttachCallback(acknowledgedStatuses)
	require.True(t, attached)
	current := rcState.replayOwner
	require.NotNil(t, forwardingUpdate(&current, remoteconfig.ProductUpdate{"path/new": []byte("current")}))
	require.Equal(t, remoteconfig.ProductUpdate{"path/new": []byte("current")}, rcState.delivered)
}

func TestSlowPathCallbackCanReleaseItsOwnSubscription(t *testing.T) {
	ResetForTest()
	remoteconfig.Reset()
	t.Cleanup(func() { ResetForTest(); remoteconfig.Reset() })
	var token ProviderToken
	callback := func(update remoteconfig.ProductUpdate) map[string]rc.ApplyStatus {
		require.NoError(t, UnsubscribeProvider(token))
		return acknowledgedStatuses(update)
	}
	_, token, err := SubscribeProvider(callback)
	require.NoError(t, err)
	subscription := rcState.providerSubscription
	providerUpdate(&subscription, token, callback, remoteconfig.ProductUpdate{"path/retired": []byte("ignored")})
	require.Empty(t, rcState.delivered, "a callback retired before acknowledgement cannot advance replay")
}
