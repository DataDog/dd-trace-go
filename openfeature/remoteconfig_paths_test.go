// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package openfeature

import (
	"context"
	"fmt"
	"strings"
	"testing"

	rc "github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
	of "github.com/open-feature/go-sdk/openfeature"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/internal/remoteconfig"
)

// pathConfig is a complete configuration holding one STRING flag per key=value pair.
func pathConfig(pairs ...string) []byte {
	flags := make([]string, 0, len(pairs))
	for _, pair := range pairs {
		key, value, _ := strings.Cut(pair, "=")
		flags = append(flags, fmt.Sprintf(`%q:{"key":%q,"enabled":true,"variationType":"STRING","variations":{"v":{"key":"v","value":%q}},"allocations":[{"key":"a","rules":[],"splits":[{"variationKey":"v","shards":[]}],"doLog":false}]}`, key, key, value))
	}
	return []byte(`{"createdAt":"2026-01-01T00:00:00Z","format":"SERVER","environment":{"name":"test"},"flags":{` + strings.Join(flags, ",") + `}}`)
}

// flagValues evaluates each key and returns "key=value" or "key=<error code>".
func flagValues(p *DatadogProvider, keys ...string) string {
	out := make([]string, 0, len(keys))
	for _, key := range keys {
		d := p.StringEvaluation(context.Background(), key, "DEFAULT", of.FlattenedContext{of.TargetingKey: "alice"})
		if code := d.ResolutionDetail().ErrorCode; code != "" {
			out = append(out, key+"="+string(code))
		} else {
			out = append(out, key+"="+d.Value)
		}
	}
	return strings.Join(out, " ")
}

func TestRemoteConfigPathRemovalKeepsConfigurationInUse(t *testing.T) {
	p := newDatadogProvider(ProviderConfig{})
	cleanupProvider(t, p)

	p.rcCallback(remoteconfig.ProductUpdate{"A": pathConfig("fa=v1")})
	require.Equal(t, "fa=v1 fb=FLAG_NOT_FOUND", flagValues(p, "fa", "fb"))

	// B delivers a complete configuration and replaces A's.
	p.rcCallback(remoteconfig.ProductUpdate{"B": pathConfig("fb=v2")})
	require.Equal(t, "fa=FLAG_NOT_FOUND fb=v2", flagValues(p, "fa", "fb"))

	// Removing paths that are not in use changes nothing.
	st := p.rcCallback(remoteconfig.ProductUpdate{"A": nil, "never-delivered": nil})
	require.Equal(t, rc.ApplyStateAcknowledged, st["A"].State)
	require.Equal(t, rc.ApplyStateAcknowledged, st["never-delivered"].State)
	require.Equal(t, "fa=FLAG_NOT_FOUND fb=v2", flagValues(p, "fa", "fb"))

	// Removing the path in use leaves no configuration.
	p.rcCallback(remoteconfig.ProductUpdate{"B": nil})
	require.Nil(t, p.getConfiguration())
	require.Equal(t, "fa=PROVIDER_NOT_READY fb=PROVIDER_NOT_READY", flagValues(p, "fa", "fb"))
}

func TestRemoteConfigMultiPathUpdateIsDeterministic(t *testing.T) {
	// Map iteration order varies between runs; the outcome must not.
	for range 200 {
		p := newDatadogProvider(ProviderConfig{})
		p.rcCallback(remoteconfig.ProductUpdate{"A": pathConfig("fa=v1")})

		// A flag moves from path A to path B in one update.
		p.rcCallback(remoteconfig.ProductUpdate{"B": pathConfig("fa=v2"), "A": nil})
		require.Equal(t, "fa=v2", flagValues(p, "fa"))

		// Two paths delivered together: the last in sorted order is used.
		p.rcCallback(remoteconfig.ProductUpdate{"D": pathConfig("fa=from-d"), "C": pathConfig("fa=from-c")})
		require.Equal(t, "fa=from-d", flagValues(p, "fa"))

		// A rejected delivery does not displace a valid one in the same update.
		st := p.rcCallback(remoteconfig.ProductUpdate{"E": pathConfig("fa=from-e"), "F": []byte(`{"format":"CLIENT"}`)})
		require.Equal(t, rc.ApplyStateAcknowledged, st["E"].State)
		require.Equal(t, rc.ApplyStateError, st["F"].State)
		require.Equal(t, "fa=from-e", flagValues(p, "fa"))
		p.Shutdown()
	}
}

func TestRemoteConfigMultiPathUpdateIsAtomic(t *testing.T) {
	for range 300 {
		p := newDatadogProvider(ProviderConfig{})
		p.rcCallback(remoteconfig.ProductUpdate{"A": pathConfig("fa=v1")})
		initial := p.getConfiguration()

		done := make(chan struct{})
		go func() {
			defer close(done)
			p.rcCallback(remoteconfig.ProductUpdate{"A": nil, "B": pathConfig("fa=v2", "fb=v2"), "C": nil})
		}()
		for running := true; running; {
			select {
			case <-done:
				running = false
			default:
			}
			// Each evaluation and each snapshot sees the configuration before
			// the update or the one after it, never a step in between.
			if got := flagValues(p, "fa"); got != "fa=v1" && got != "fa=v2" {
				t.Fatalf("evaluation saw an intermediate configuration: %s", got)
			}
			if cfg := p.getConfiguration(); cfg != initial && (cfg == nil || len(cfg.Flags) != 2) {
				t.Fatalf("configuration snapshot is an intermediate state: %v", cfg)
			}
		}
		require.Equal(t, "fa=v2 fb=v2", flagValues(p, "fa", "fb"))
		p.Shutdown()
	}
}

func TestRemoteConfigRepeatedPathSwapsKeepFlags(t *testing.T) {
	p := newDatadogProvider(ProviderConfig{})
	cleanupProvider(t, p)

	current, next := "A", "B"
	p.rcCallback(remoteconfig.ProductUpdate{current: pathConfig("fa=from-" + current)})
	for range 200 {
		st := p.rcCallback(remoteconfig.ProductUpdate{current: nil, next: pathConfig("fa=from-" + next)})
		require.Equal(t, map[string]rc.ApplyStatus{
			current: {State: rc.ApplyStateAcknowledged},
			next:    {State: rc.ApplyStateAcknowledged},
		}, st)
		require.Equal(t, "fa=from-"+next, flagValues(p, "fa"))
		current, next = next, current
	}
}

func TestRemoteConfigRejectedReplacementKeepsLastValidConfiguration(t *testing.T) {
	invalid := []byte(`{"format":"CLIENT"}`)

	// replaced returns a provider whose path A was removed while its
	// replacement B was rejected.
	replaced := func(t *testing.T) *DatadogProvider {
		p := newDatadogProvider(ProviderConfig{})
		cleanupProvider(t, p)
		p.rcCallback(remoteconfig.ProductUpdate{"A": pathConfig("fa=v1")})
		st := p.rcCallback(remoteconfig.ProductUpdate{"A": nil, "B": invalid})
		require.Equal(t, rc.ApplyStateAcknowledged, st["A"].State)
		require.Equal(t, rc.ApplyStateError, st["B"].State)
		require.NotEmpty(t, st["B"].Error)
		require.Equal(t, "fa=v1", flagValues(p, "fa"))
		return p
	}

	t.Run("removing the rejected path clears", func(t *testing.T) {
		p := replaced(t)
		st := p.rcCallback(remoteconfig.ProductUpdate{"B": nil})
		require.Equal(t, rc.ApplyStateAcknowledged, st["B"].State)
		require.Equal(t, "fa=PROVIDER_NOT_READY", flagValues(p, "fa"))
	})

	t.Run("a second rejected replacement keeps, then removal clears", func(t *testing.T) {
		p := replaced(t)
		p.rcCallback(remoteconfig.ProductUpdate{"B": nil, "C": invalid})
		require.Equal(t, "fa=v1", flagValues(p, "fa"))
		p.rcCallback(remoteconfig.ProductUpdate{"C": nil})
		require.Equal(t, "fa=PROVIDER_NOT_READY", flagValues(p, "fa"))
	})

	t.Run("correcting the rejected path applies it", func(t *testing.T) {
		p := replaced(t)
		p.rcCallback(remoteconfig.ProductUpdate{"B": pathConfig("fa=v2")})
		require.Equal(t, "fa=v2", flagValues(p, "fa"))
		p.rcCallback(remoteconfig.ProductUpdate{"B": nil})
		require.Equal(t, "fa=PROVIDER_NOT_READY", flagValues(p, "fa"))
	})

	t.Run("rejection delivered before the removal", func(t *testing.T) {
		p := newDatadogProvider(ProviderConfig{})
		cleanupProvider(t, p)
		p.rcCallback(remoteconfig.ProductUpdate{"A": pathConfig("fa=v1")})
		p.rcCallback(remoteconfig.ProductUpdate{"B": invalid})
		p.rcCallback(remoteconfig.ProductUpdate{"A": nil})
		require.Equal(t, "fa=v1", flagValues(p, "fa"))
		p.rcCallback(remoteconfig.ProductUpdate{"B": nil})
		require.Equal(t, "fa=PROVIDER_NOT_READY", flagValues(p, "fa"))
	})

	t.Run("rejected update of the path in use, then its removal", func(t *testing.T) {
		p := newDatadogProvider(ProviderConfig{})
		cleanupProvider(t, p)
		p.rcCallback(remoteconfig.ProductUpdate{"A": pathConfig("fa=v1")})
		p.rcCallback(remoteconfig.ProductUpdate{"A": invalid})
		require.Equal(t, "fa=v1", flagValues(p, "fa"))
		p.rcCallback(remoteconfig.ProductUpdate{"A": nil})
		require.Equal(t, "fa=PROVIDER_NOT_READY", flagValues(p, "fa"))
	})
}
