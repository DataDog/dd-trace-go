// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package traceprof

import (
	"errors"
	"testing"

	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
	"github.com/stretchr/testify/assert"

	"github.com/DataDog/dd-trace-go/v2/internal/remoteconfig"
)

func TestSubscribeRCWithoutStarter(t *testing.T) {
	old := remoteStarter.Swap(nil)
	t.Cleanup(func() { remoteStarter.Store(old) })

	// Remote Config is not started, so subscribing would fail.
	assert.NoError(t, SubscribeRC())
}

func TestOnRCUpdate(t *testing.T) {
	old := remoteStarter.Load()
	t.Cleanup(func() { remoteStarter.Store(old) })

	var calls int
	var startErr error
	SetRemoteStarter(func() error {
		calls++
		return startErr
	})

	t.Run("config", func(t *testing.T) {
		calls = 0
		statuses := onRCUpdate(remoteconfig.ProductUpdate{"a": []byte(`{}`)})
		assert.Equal(t, 1, calls)
		assert.Equal(t, map[string]state.ApplyStatus{"a": {State: state.ApplyStateAcknowledged}}, statuses)
	})

	t.Run("deletion", func(t *testing.T) {
		calls = 0
		statuses := onRCUpdate(remoteconfig.ProductUpdate{"a": nil})
		assert.Equal(t, 0, calls)
		assert.Equal(t, map[string]state.ApplyStatus{"a": {State: state.ApplyStateAcknowledged}}, statuses)
	})

	t.Run("error", func(t *testing.T) {
		calls = 0
		startErr = errors.New("boom")
		t.Cleanup(func() { startErr = nil })
		statuses := onRCUpdate(remoteconfig.ProductUpdate{"a": []byte(`{}`), "b": nil})
		assert.Equal(t, 1, calls)
		assert.Equal(t, map[string]state.ApplyStatus{
			"a": {State: state.ApplyStateError, Error: "boom"},
			"b": {State: state.ApplyStateAcknowledged},
		}, statuses)
	})
}
