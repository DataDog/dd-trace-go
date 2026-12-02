// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025 Datadog, Inc.

// Package openfeature provides a lightweight bridge between the tracer's early
// Remote Config subscription and the late-created OpenFeature DatadogProvider.
//
// This package intentionally has minimal dependencies (only internal/remoteconfig)
// so the tracer can import it without pulling in the OpenFeature SDK or OTel.
package openfeature

import (
	"bytes"
	"errors"
	"fmt"
	"sync"

	rc "github.com/DataDog/datadog-agent/pkg/remoteconfig/state"

	"github.com/DataDog/dd-trace-go/v2/internal/log"
	"github.com/DataDog/dd-trace-go/v2/internal/remoteconfig"
)

const (
	// FFEProductName is the RC product name for feature flag evaluation.
	FFEProductName = "FFE_FLAGS"
)

// Callback is a function that processes an RC product update and returns
// apply statuses. This matches the signature of DatadogProvider.rcCallback.
type Callback func(update remoteconfig.ProductUpdate) map[string]rc.ApplyStatus

// ProviderToken identifies one provider's ownership of either a tracer-owned
// callback attachment or a provider-owned slow-path subscription.
type ProviderToken uint64

// rcState bridges the tracer's early RC subscription (during tracer.Start)
// with the late-created DatadogProvider (during NewDatadogProvider).
var rcState struct {
	sync.Mutex
	subscribed           bool
	replayOwner          remoteconfig.SubscriptionToken
	callback             Callback
	callbackToken        ProviderToken
	buffered             remoteconfig.ProductUpdate // pending changes received while no provider is attached
	delivered            remoteconfig.ProductUpdate // last acknowledged state, retained for replacement providers
	providerSubscription remoteconfig.SubscriptionToken
	providerToken        ProviderToken
	nextProviderToken    ProviderToken
}

// resetStaleReplayLocked discards callbacks and configuration from a retired client.
// The caller holds rcState. Draining callbacks also check their issuing token.
func resetStaleReplayLocked() {
	if rcState.replayOwner.IsZero() || rcState.replayOwner.IsCurrentClient() {
		return
	}
	rcState.subscribed = false
	rcState.callback = nil
	rcState.callbackToken = 0
	rcState.buffered = nil
	rcState.delivered = nil
	rcState.providerSubscription = remoteconfig.SubscriptionToken{}
	rcState.providerToken = 0
	rcState.replayOwner = remoteconfig.SubscriptionToken{}
}

func acknowledgedSnapshotLocked() remoteconfig.ProductUpdate {
	snapshot := make(remoteconfig.ProductUpdate, len(rcState.delivered))
	for path, data := range rcState.delivered {
		snapshot[path] = bytes.Clone(data)
	}
	return snapshot
}

// SubscribeRC subscribes to the FFE_FLAGS RC product using a forwarding
// callback. It is called by the tracer during startRemoteConfig() so that
// FFE_FLAGS is included in the first RC poll.
func SubscribeRC() error {
	rcState.Lock()
	defer rcState.Unlock()
	resetStaleReplayLocked()

	if rcState.subscribed {
		// Verify the subscription is still live (it won't be after a tracer restart
		// because remoteconfig.Stop() destroys all subscriptions).
		if has, _ := remoteconfig.HasProduct(FFEProductName); has {
			return nil
		}
		log.Debug("openfeature: RC subscription for %s was lost (tracer restart?), re-subscribing", FFEProductName)
		rcState.subscribed = false
		rcState.callback = nil
		rcState.callbackToken = 0
		rcState.buffered = nil
		rcState.delivered = nil
	}

	if has, _ := remoteconfig.HasProduct(FFEProductName); has {
		log.Debug("openfeature: RC product %s already subscribed via provider, skipping tracer subscription", FFEProductName)
		return nil
	}

	var subscription remoteconfig.SubscriptionToken
	var err error
	subscription, err = remoteconfig.Subscribe(FFEProductName, func(update remoteconfig.ProductUpdate) map[string]rc.ApplyStatus {
		return forwardingUpdate(&subscription, update)
	}, remoteConfigCapabilities(EvaluatorCapabilities())...)
	if err != nil {
		return err
	}
	rcState.replayOwner = subscription
	rcState.subscribed = true
	log.Debug("openfeature: subscribed to RC product %s via tracer", FFEProductName)
	return nil
}

// forwardingUpdate rejects late polls from retired forwarding subscriptions.
func forwardingUpdate(subscription *remoteconfig.SubscriptionToken, update remoteconfig.ProductUpdate) map[string]rc.ApplyStatus {
	rcState.Lock()
	defer rcState.Unlock()
	if !subscription.IsCurrentClient() || rcState.replayOwner != *subscription || !rcState.subscribed {
		return nil
	}
	return forwardUpdateLocked(update)
}

// forwardingCallback is the test delivery seam. Registered subscriptions use
// forwardingUpdate to check client ownership before forwarding or buffering.
func forwardingCallback(update remoteconfig.ProductUpdate) map[string]rc.ApplyStatus {
	rcState.Lock()
	defer rcState.Unlock()
	return forwardUpdateLocked(update)
}

func forwardUpdateLocked(update remoteconfig.ProductUpdate) map[string]rc.ApplyStatus {
	if rcState.callback != nil {
		statuses := rcState.callback(update)
		applyAcknowledgedUpdateLocked(update, statuses)
		return statuses
	}

	if rcState.buffered == nil {
		rcState.buffered = make(remoteconfig.ProductUpdate, len(update))
	}
	for path, data := range update {
		rcState.buffered[path] = bytes.Clone(data)
	}

	// Acknowledge all paths so RC doesn't consider them errored.
	statuses := make(map[string]rc.ApplyStatus, len(update))
	for path := range update {
		statuses[path] = rc.ApplyStatus{State: rc.ApplyStateAcknowledged}
	}
	return statuses
}

// applyAcknowledgedUpdateLocked advances the replayable state only for paths
// which the provider accepted. The caller holds rcState.
func applyAcknowledgedUpdateLocked(update remoteconfig.ProductUpdate, statuses map[string]rc.ApplyStatus) {
	for path, data := range update {
		if statuses[path].State != rc.ApplyStateAcknowledged {
			continue
		}
		if data == nil {
			delete(rcState.delivered, path)
			continue
		}
		if rcState.delivered == nil {
			rcState.delivered = make(remoteconfig.ProductUpdate)
		}
		rcState.delivered[path] = bytes.Clone(data)
	}
}

// AttachCallback wires the given callback to the global RC subscription.
// If SubscribeRC() was called (i.e. the tracer subscribed), it replays any
// buffered config and returns an ownership token with true. Otherwise it
// returns a zero token with false, meaning the caller should fall back to its
// own RC subscription.
func AttachCallback(cb Callback) (ProviderToken, bool) {
	rcState.Lock()
	defer rcState.Unlock()
	resetStaleReplayLocked()

	if !rcState.subscribed {
		return 0, false
	}

	if rcState.callback != nil {
		log.Warn("openfeature: callback already attached, multiple providers are not supported") //errtrack:ignore caller initialized multiple providers
		return 0, false
	}

	token := nextProviderTokenLocked()
	rcState.callback = cb
	rcState.callbackToken = token

	if len(rcState.delivered) > 0 {
		cb(acknowledgedSnapshotLocked())
		containLoggerPanic(func() {
			log.Debug("openfeature: replayed last acknowledged RC config to replacement provider")
		})
	}
	if rcState.buffered != nil {
		// The RC client already received ApplyStateAcknowledged when this update was
		// buffered. The replay statuses only determine which paths are safe to retain.
		statuses := cb(rcState.buffered)
		applyAcknowledgedUpdateLocked(rcState.buffered, statuses)
		rcState.buffered = nil
		containLoggerPanic(func() {
			log.Debug("openfeature: replayed buffered RC config to provider")
		})
	}

	return token, true
}

// containLoggerPanic keeps an application logger from interrupting ownership
// transitions after the callback state has already changed.
func containLoggerPanic(logf func()) {
	defer func() { _ = recover() }()
	logf()
}

// SubscribeProvider attempts to subscribe a provider callback to RC. A
// provider-owned slow-path subscription returns its ownership token; the
// tracer-owned fast path returns a zero token until AttachCallback succeeds.
// Registration is serialized with SubscribeRC. Replay runs outside the shared
// mutex and completes before polls can deliver updates to the new callback.
func SubscribeProvider(cb remoteconfig.ProductCallback) (tracerOwnsSubscription bool, token ProviderToken, err error) {
	rcState.Lock()
	locked := true
	defer func() {
		if locked {
			rcState.Unlock()
		}
	}()
	resetStaleReplayLocked()
	if rcState.subscribed {
		return true, 0, nil
	}
	if err := remoteconfig.Start(remoteconfig.DefaultClientConfig()); err != nil {
		return false, 0, fmt.Errorf("failed to start Remote Config: %w", err)
	}
	if has, _ := remoteconfig.HasProduct(FFEProductName); has {
		return false, 0, fmt.Errorf("RC product %s already subscribed", FFEProductName)
	}

	// A newly requested poll must wait until replay completes. Application callbacks
	// run without rcState held, so re-entrant shutdown can release provider ownership.
	var deliveryMu sync.Mutex
	deliveryMu.Lock()
	defer deliveryMu.Unlock()
	capabilities := remoteConfigCapabilities(EvaluatorCapabilities())
	providerToken := nextProviderTokenLocked()
	var subscription remoteconfig.SubscriptionToken
	subscription, err = remoteconfig.Subscribe(FFEProductName, func(update remoteconfig.ProductUpdate) map[string]rc.ApplyStatus {
		deliveryMu.Lock()
		defer deliveryMu.Unlock()
		return providerUpdate(&subscription, providerToken, cb, update)
	}, capabilities...)
	if err != nil {
		return false, 0, err
	}
	rcState.providerSubscription = subscription
	rcState.providerToken = providerToken
	rcState.replayOwner = subscription
	snapshot := acknowledgedSnapshotLocked()
	rcState.Unlock()
	locked = false
	if len(snapshot) > 0 {
		cb(snapshot)
	}
	log.Debug("openfeature: provider subscribed to RC product %s", FFEProductName)
	return false, providerToken, nil
}

// providerUpdate ignores callbacks still draining after a provider or client retires.
// Callers serialize replay and subsequent updates for the same subscription.
func providerUpdate(subscription *remoteconfig.SubscriptionToken, token ProviderToken, cb remoteconfig.ProductCallback, update remoteconfig.ProductUpdate) map[string]rc.ApplyStatus {
	rcState.Lock()
	current := subscription.IsCurrentClient() && rcState.providerToken == token
	rcState.Unlock()
	if !current {
		return nil
	}
	statuses := cb(update)
	rcState.Lock()
	defer rcState.Unlock()
	if subscription.IsCurrentClient() && rcState.providerToken == token {
		applyAcknowledgedUpdateLocked(update, statuses)
	}
	return statuses
}

// nextProviderTokenLocked returns a non-zero token. The caller holds rcState.
func nextProviderTokenLocked() ProviderToken {
	rcState.nextProviderToken++
	if rcState.nextProviderToken == 0 {
		rcState.nextProviderToken++
	}
	return rcState.nextProviderToken
}

// UnsubscribeProvider releases only the provider ownership represented by
// token. Fast-path ownership detaches the matching callback while retaining
// the tracer subscription; slow-path ownership removes its subscription and
// exact capability set. Stale tokens are harmless.
func UnsubscribeProvider(token ProviderToken) error {
	rcState.Lock()
	defer rcState.Unlock()

	if token == 0 {
		return nil
	}
	if rcState.callbackToken == token {
		rcState.callback = nil
		rcState.callbackToken = 0
		return nil
	}
	if rcState.providerToken != token {
		return nil
	}
	subscription := rcState.providerSubscription
	rcState.providerSubscription = remoteconfig.SubscriptionToken{}
	rcState.providerToken = 0
	if err := remoteconfig.Unsubscribe(subscription); err != nil {
		if errors.Is(err, remoteconfig.ErrClientNotStarted) {
			return nil
		}
		return err
	}
	return nil
}
