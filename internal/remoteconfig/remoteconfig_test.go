// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2022 Datadog, Inc.

package remoteconfig

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"math/rand"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/internal/processtags"

	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
)

// The RC client relies on Repository (in the datadog-agent) which performs config signature validation
// using some signing keys which we don't want to expose in this repository, making testing delicate.
// Testing is performed in the datadog agent for the components being used here, see https://github.com/DataDog/datadog-agent/tree/main/pkg/remoteconfig/state.
// Signature verification will be changed and made optional in the future, at which point integration testing will become possible
// as we will be able to setup a Repository and test applying updates, creating a client, etc... all of which require a valid
// Repository object at the moment

func TestRCClient(t *testing.T) {
	cfg := DefaultClientConfig()
	cfg.ServiceName = "test"
	client, err := newClient(cfg)
	require.NoError(t, err)
	clientSingleton.Store(client)

	t.Run("registerCallback", func(t *testing.T) {
		client.callbacks = []Callback{}
		nilCallback := func(map[string]ProductUpdate) map[string]state.ApplyStatus { return nil }
		defer func() { client.callbacks = []Callback{} }()
		require.Equal(t, 0, len(client.callbacks))
		err = RegisterCallback(nilCallback)
		require.NoError(t, err)
		require.Equal(t, 1, len(client.callbacks))
		require.Equal(t, 1, len(client.callbacks))
		err = RegisterCallback(nilCallback)
		require.NoError(t, err)
		require.Equal(t, 2, len(client.callbacks))
	})

	t.Run("apply-update", func(t *testing.T) {
		client.callbacks = []Callback{}
		cfgPath := "datadog/2/ASM_FEATURES/asm_features_activation/config"
		err = RegisterProduct(state.ProductASMFeatures)
		require.NoError(t, err)
		err = RegisterCallback(func(updates map[string]ProductUpdate) map[string]state.ApplyStatus {
			statuses := map[string]state.ApplyStatus{}
			for p, u := range updates {
				if p == state.ProductASMFeatures {
					require.NotNil(t, u)
					require.NotNil(t, u[cfgPath])
					require.Equal(t, string(u[cfgPath]), "test")
					statuses[cfgPath] = state.ApplyStatus{State: state.ApplyStateAcknowledged}
				}
			}
			return statuses
		})
		require.NoError(t, err)

		resp := genUpdateResponse([]byte("test"), cfgPath)
		err := client.applyUpdate(resp)
		require.NoError(t, err)
	})

	t.Run("subscribe", func(t *testing.T) {
		client, err = newClient(cfg)
		require.NoError(t, err)
		clientSingleton.Store(client)

		cfgPath := "datadog/2/APM_TRACING/foo/bar"
		updates := new(int)
		tok, err := Subscribe(state.ProductAPMTracing, func(u ProductUpdate) map[string]state.ApplyStatus {
			*updates++
			statuses := map[string]state.ApplyStatus{}
			require.NotNil(t, u)
			require.Len(t, u, 1)
			require.NotNil(t, u[cfgPath])
			require.Equal(t, string(u[cfgPath]), "test")
			statuses[cfgPath] = state.ApplyStatus{State: state.ApplyStateAcknowledged}
			return statuses
		})
		require.NoError(t, err)

		resp := genUpdateResponse([]byte("test"), cfgPath)
		err = client.applyUpdate(resp)
		require.NoError(t, err)
		require.Equal(t, 1, *updates)
		*updates = 0

		// Check that the callback is not called again after Unsubscribe.
		err = Unsubscribe(tok)
		cfgPath2 := "datadog/2/APM_TRACING/foo/baz"
		resp = genUpdateResponse([]byte("test"), cfgPath2)
		err = client.applyUpdate(resp)
		require.NoError(t, err)
		require.Equal(t, 0, *updates)
	})
}

func TestPayloads(t *testing.T) {
	t.Run("getConfigResponse", func(t *testing.T) {

		for _, tc := range []struct {
			name    string
			payload string
			cfg     clientGetConfigsResponse
		}{
			{
				name:    "empty",
				payload: "{}",
				cfg:     clientGetConfigsResponse{},
			},
			{
				name: "1-product",
				payload: `{
				"roots": ["dGVzdA=="],
				"targets": "dGVzdA==",
				"target_files":
				[
					{
						"path": "/path/to/ASM_FEATURES/config",
						"raw": "dGVzdA=="
					}
				],
				"client_configs":
				[
					"ASM_FEATURES"
				]
			}`,
				cfg: clientGetConfigsResponse{
					Roots:   [][]byte{[]byte("test")},
					Targets: []byte("test"),
					TargetFiles: []*file{
						{
							Path: "/path/to/ASM_FEATURES/config",
							Raw:  []byte("test"),
						},
					},
					ClientConfigs: []string{"ASM_FEATURES"},
				},
			},
			{
				name: "2-products",
				payload: `{
				"roots": ["dGVzdA==", "dGVzdA==", "dGVzdA=="],
				"targets": "dGVzdA==",
				"target_files":
				[
					{
						"path": "/path/to/ASM_FEATURES/config",
						"raw": "dGVzdA=="
					},
					{
						"path": "/path/to/ASM_DATA/config",
						"raw": "dGVzdA=="
					}
				],
				"client_configs":
				[
					"ASM_FEATURES",
					"ASM_DATA"
				]
			}`,
				cfg: clientGetConfigsResponse{
					Roots:   [][]byte{[]byte("test"), []byte("test"), []byte("test")},
					Targets: []byte("test"),
					TargetFiles: []*file{
						{
							Path: "/path/to/ASM_FEATURES/config",
							Raw:  []byte("test"),
						},
						{
							Path: "/path/to/ASM_DATA/config",
							Raw:  []byte("test"),
						},
					},
					ClientConfigs: []string{"ASM_FEATURES", "ASM_DATA"},
				},
			},
		} {
			cfg := tc.cfg
			payloadStr := tc.payload
			for _, str := range []string{"\t", "\n", " "} {
				payloadStr = strings.ReplaceAll(payloadStr, str, "")
			}
			payload := []byte(payloadStr)

			t.Run("marshall-"+tc.name, func(t *testing.T) {
				out, err := json.Marshal(cfg)
				require.NoError(t, err)
				require.Equal(t, payload, out)
			})

			t.Run("unmarshall-"+tc.name, func(t *testing.T) {
				var out clientGetConfigsResponse
				err := json.Unmarshal([]byte(payload), &out)
				require.NoError(t, err)
				require.Equal(t, cfg, out)

			})
		}
	})
}

func genUpdateResponse(payload []byte, cfgPath string) *clientGetConfigsResponse {
	var targets string
	targetsFmt := `{"signed":{"_type":"targets","custom":{"agent_refresh_interval":0,"opaque_backend_state":"test"},"expires":"2023-01-12T08:46:28Z","spec_version":"1.0.0","targets":{"%s":{"custom":{"c":["HX4ZhCZRs74V1_XaalnCY"],"tracer-predicates":{"tracer_predicates_v1":[{"clientID":"HX4ZhCZRs74V1_XaalnCY"}]},"v":87},"hashes":{"sha256":"%x"},"length":%d}},"version":33431626}}`
	sum := sha256.Sum256(payload)
	targets = fmt.Sprintf(targetsFmt, cfgPath, sum, len(payload))

	return &clientGetConfigsResponse{
		Targets:       []byte(targets),
		TargetFiles:   []*file{{Path: cfgPath, Raw: payload}},
		ClientConfigs: []string{cfgPath},
	}
}

func TestConfig(t *testing.T) {
	t.Run("poll-interval", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			env      string
			expected time.Duration
		}{
			{
				name:     "default",
				expected: 5 * time.Second,
			},
			{
				name:     "1s",
				env:      "1",
				expected: 1 * time.Second,
			},
			{
				name:     "1min",
				env:      "60",
				expected: 60 * time.Second,
			},
			{
				name:     "-1s",
				env:      "-1",
				expected: 5 * time.Second,
			},
			{
				name:     "invalid-1",
				env:      "10s",
				expected: 5 * time.Second,
			},
			{
				name:     "invalid-2",
				env:      "1b2",
				expected: 5 * time.Second,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv(envPollIntervalSec, tc.env)
				duration := pollIntervalFromEnv()
				require.Equal(t, tc.expected, duration)

			})
		}
	})
}

func dummyCallback1(map[string]ProductUpdate) map[string]state.ApplyStatus {
	return nil
}
func dummyCallback2(map[string]ProductUpdate) map[string]state.ApplyStatus {
	return map[string]state.ApplyStatus{}
}

func dummyCallback3(map[string]ProductUpdate) map[string]state.ApplyStatus {
	return map[string]state.ApplyStatus{}
}

func dummyCallback4(map[string]ProductUpdate) map[string]state.ApplyStatus {
	return map[string]state.ApplyStatus{}
}

func TestRegistration(t *testing.T) {
	t.Run("callbacks", func(t *testing.T) {
		client, err := newClient(DefaultClientConfig())
		require.NoError(t, err)
		clientSingleton.Store(client)

		err = RegisterCallback(dummyCallback1)
		require.NoError(t, err)
		require.Len(t, client.callbacks, 1)
		err = UnregisterCallback(dummyCallback1)
		require.NoError(t, err)
		require.Empty(t, client.callbacks)

		err = RegisterCallback(dummyCallback2)
		require.NoError(t, err)
		err = RegisterCallback(dummyCallback3)
		require.NoError(t, err)
		err = RegisterCallback(dummyCallback1)
		require.NoError(t, err)
		err = RegisterCallback(dummyCallback4)
		require.NoError(t, err)
		require.Len(t, client.callbacks, 4)

		err = UnregisterCallback(dummyCallback1)
		require.NoError(t, err)
		require.Len(t, client.callbacks, 3)
		for _, c := range client.callbacks {
			require.NotEqual(t, reflect.ValueOf(dummyCallback1), reflect.ValueOf(c))
		}

		err = UnregisterCallback(dummyCallback3)
		require.NoError(t, err)
		require.Len(t, client.callbacks, 2)
		for _, c := range client.callbacks {
			require.NotEqual(t, reflect.ValueOf(dummyCallback3), reflect.ValueOf(c))
		}
	})
}

func TestSubscribe(t *testing.T) {
	client, err := newClient(DefaultClientConfig())
	require.NoError(t, err)
	clientSingleton.Store(client)

	var callback Callback = func(_ map[string]ProductUpdate) map[string]state.ApplyStatus { return nil }
	var pCallback ProductCallback = func(_ ProductUpdate) map[string]state.ApplyStatus { return nil }

	tok1, err := Subscribe("my-product", pCallback)
	require.NoError(t, err)
	require.Len(t, client.callbacks, 0)
	require.Len(t, client.subscriptionsMu.subs, 1)
	require.Equal(t, reflect.ValueOf(pCallback), reflect.ValueOf(client.subscriptionsMu.subs[0].callback))

	err = RegisterProduct("my-product")
	require.Error(t, err)
	require.Len(t, client.subscriptionsMu.subs, 1)

	err = RegisterProduct("my-second-product")
	require.NoError(t, err)
	require.Len(t, client.subscriptionsMu.subs, 1)

	_, err = Subscribe("my-second-product", pCallback)
	require.Error(t, err)
	require.Len(t, client.subscriptionsMu.subs, 1)

	err = RegisterCallback(callback)
	require.NoError(t, err)
	require.Len(t, client.callbacks, 1)
	require.Len(t, client.subscriptionsMu.subs, 1)
	require.Equal(t, reflect.ValueOf(callback), reflect.ValueOf(client.callbacks[0]))

	err = Unsubscribe(tok1)
	require.NoError(t, err)
	require.Len(t, client.subscriptionsMu.subs, 0)
	require.Len(t, client.callbacks, 1)
}

func TestSubscriptionTokenCannotUnsubscribeReplacementClient(t *testing.T) {
	Reset()
	t.Cleanup(Reset)

	oldClient, err := newClient(DefaultClientConfig())
	require.NoError(t, err)
	clientSingleton.Store(oldClient)
	oldToken, err := Subscribe("FFE_FLAGS", func(ProductUpdate) map[string]state.ApplyStatus { return nil })
	require.NoError(t, err)
	require.Equal(t, 1, oldToken.id)

	replacementClient, err := newClient(DefaultClientConfig())
	require.NoError(t, err)
	clientSingleton.Store(replacementClient)
	replacementToken, err := Subscribe("APM_TRACING", func(ProductUpdate) map[string]state.ApplyStatus { return nil })
	require.NoError(t, err)
	require.Equal(t, oldToken.id, replacementToken.id, "subscription IDs restart with each client")

	require.NoError(t, Unsubscribe(oldToken))
	has, err := HasProduct("APM_TRACING")
	require.NoError(t, err)
	assert.True(t, has, "an old token must not affect a replacement client")
}

func TestSubscriptionCapabilitiesFollowSubscriptionLifetime(t *testing.T) {
	Reset()
	t.Cleanup(Reset)

	client, err := newClient(DefaultClientConfig())
	require.NoError(t, err)
	clientSingleton.Store(client)
	callback := func(ProductUpdate) map[string]state.ApplyStatus { return nil }
	first, err := Subscribe("FIRST", callback, FFEFlagEvaluation)
	require.NoError(t, err)
	second, err := Subscribe("SECOND", callback, FFEFlagEvaluation)
	require.NoError(t, err)

	has, err := HasCapability(FFEFlagEvaluation)
	require.NoError(t, err)
	require.True(t, has)
	require.NoError(t, Unsubscribe(first))
	has, err = HasCapability(FFEFlagEvaluation)
	require.NoError(t, err)
	require.True(t, has, "the remaining subscription still owns the capability")

	require.NoError(t, Unsubscribe(second))
	has, err = HasCapability(FFEFlagEvaluation)
	require.NoError(t, err)
	assert.False(t, has, "the capability ends with its final subscription")
}

func TestSubscriptionTokenSafeDuringClientReplacement(t *testing.T) {
	Reset()
	t.Cleanup(Reset)

	for i := range 1000 {
		oldClient, err := newClient(DefaultClientConfig())
		require.NoError(t, err)
		clientSingleton.Store(oldClient)
		oldToken, err := Subscribe("FFE_FLAGS", func(ProductUpdate) map[string]state.ApplyStatus { return nil })
		require.NoError(t, err)

		replacementClient, err := newClient(DefaultClientConfig())
		require.NoError(t, err)
		clientSingleton.Store(replacementClient)
		_, err = Subscribe("APM_TRACING", func(ProductUpdate) map[string]state.ApplyStatus { return nil })
		require.NoError(t, err)
		clientSingleton.Store(oldClient)

		start := make(chan struct{})
		unsubscribeErr := make(chan error, 1)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			unsubscribeErr <- Unsubscribe(oldToken)
		}()
		go func() {
			defer wg.Done()
			<-start
			clientSingleton.Store(replacementClient)
		}()
		close(start)
		wg.Wait()
		require.NoError(t, <-unsubscribeErr)

		clientSingleton.Store(replacementClient)
		has, err := HasProduct("APM_TRACING")
		require.NoError(t, err)
		require.True(t, has, "iteration %d: replacement subscription removed", i)
	}
}

func TestNewUpdateRequest(t *testing.T) {
	cfg := DefaultClientConfig()
	cfg.ServiceName = "test-svc"
	cfg.Env = "test-env"
	cfg.TracerVersion = "tracer-version"
	cfg.AppVersion = "app-version"
	client, err := newClient(cfg)
	require.NoError(t, err)
	clientSingleton.Store(client)

	err = RegisterProduct("my-product")
	require.NoError(t, err)
	err = RegisterCapability(ASMActivation)
	require.NoError(t, err)
	_, err = Subscribe("my-second-product", func(_ ProductUpdate) map[string]state.ApplyStatus { return nil }, APMTracingSampleRate)
	require.NoError(t, err)

	b, err := client.newUpdateRequest()
	require.NoError(t, err)

	var req clientGetConfigsRequest
	err = json.Unmarshal(b.Bytes(), &req)
	require.NoError(t, err)

	require.ElementsMatch(t, []string{"my-product", "my-second-product"}, req.Client.Products)
	require.Equal(t, []uint8([]byte{0x10, 0x2}), req.Client.Capabilities)
	require.Equal(t, "go", req.Client.ClientTracer.Language)
	require.Equal(t, "test-svc", req.Client.ClientTracer.Service)
	require.Equal(t, "test-env", req.Client.ClientTracer.Env)
	require.Equal(t, "tracer-version", req.Client.ClientTracer.TracerVersion)
	require.Equal(t, "app-version", req.Client.ClientTracer.AppVersion)
	require.True(t, req.Client.IsTracer)
}

func TestProcessTags(t *testing.T) {
	cfg := DefaultClientConfig()
	cfg.ServiceName = "test-svc"
	cfg.Env = "test-env"
	cfg.TracerVersion = "tracer-version"
	cfg.AppVersion = "app-version"
	client, err := newClient(cfg)
	require.NoError(t, err)
	clientSingleton.Store(client)

	err = RegisterProduct("my-product")
	require.NoError(t, err)
	err = RegisterCapability(ASMActivation)
	require.NoError(t, err)
	_, err = Subscribe("my-second-product", func(_ ProductUpdate) map[string]state.ApplyStatus { return nil }, APMTracingSampleRate)
	require.NoError(t, err)

	t.Run("enabled", func(t *testing.T) {
		t.Setenv("DD_EXPERIMENTAL_PROPAGATE_PROCESS_TAGS_ENABLED", "true")
		processtags.Reload()

		b, err := client.newUpdateRequest()
		require.NoError(t, err)
		var req clientGetConfigsRequest
		err = json.Unmarshal(b.Bytes(), &req)
		require.NoError(t, err)

		assert.NotEmpty(t, req.Client.ClientTracer.ProcessTags)
	})

	t.Run("disabled", func(t *testing.T) {
		// Run a cleanup after the env var is restored to re-enable process tags for later tests.
		t.Cleanup(processtags.Reload)
		t.Setenv("DD_EXPERIMENTAL_PROPAGATE_PROCESS_TAGS_ENABLED", "false")
		processtags.Reload()

		b, err := client.newUpdateRequest()
		require.NoError(t, err)
		var req clientGetConfigsRequest
		err = json.Unmarshal(b.Bytes(), &req)
		require.NoError(t, err)

		assert.Empty(t, req.Client.ClientTracer.ProcessTags)
	})
}

// TestConcurrentStartStopCapabilities exercises singleton publication and removal
// while product goroutines continue using the capability API.
func TestConcurrentStartStopCapabilities(t *testing.T) {
	t.Setenv("DD_REMOTE_CONFIGURATION_ENABLED", "true")
	Reset()
	t.Cleanup(Stop)
	cfg := DefaultClientConfig()
	cfg.PollInterval = time.Hour // No polling is needed to exercise the singleton.

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		<-start
		for range 500 {
			if err := Start(cfg); err != nil {
				t.Errorf("Start: %v", err)
				return
			}
			Stop()
		}
	})
	operations := []func() error{
		func() error { return RegisterCapability(FFEFlagEvaluation) },
		func() error { return UnregisterCapability(FFEFlagEvaluation) },
		func() error {
			_, err := HasCapability(FFEFlagEvaluation)
			return err
		},
	}
	for _, operation := range operations {
		wg.Go(func() {
			<-start
			for range 2000 {
				// Each call can see either a running client or the gap between
				// Stop and Start; no other error is valid.
				if err := operation(); err != nil && err != ErrClientNotStarted {
					t.Errorf("capability operation: %v", err)
					return
				}
			}
		})
	}
	close(start)
	wg.Wait()
}

// TestAsync starts many goroutines that use the exported client API to make sure no deadlocks occur
func TestAsync(t *testing.T) {
	// The client is a package-level singleton. An earlier test can leave a
	// client in it. Reset removes that client, so this test starts from a
	// clean state (issue #5133).
	Reset()
	require.NoError(t, Start(DefaultClientConfig()))
	defer Stop()
	const iterations = 10000
	var (
		startSync   sync.WaitGroup // Guarantees all goroutines are created before any can actually start
		cleanupSync sync.WaitGroup // Used to wait for business to be done before cleaning back up to a blank slate
		wg          sync.WaitGroup // Used to wait for all goroutines to have finished
	)
	startSync.Add(1)

	for range iterations {
		// Subscriptions
		product := strconv.Itoa(rand.Int() % 10)
		capability := Capability(rand.Uint32() % 10)
		startSync.Add(1)
		wg.Go(func() {
			startSync.Done()
			startSync.Wait()
			callback := func(_ ProductUpdate) map[string]state.ApplyStatus { return nil }
			Subscribe(product, callback, capability)
		})

		// Products
		startSync.Add(1)
		wg.Add(1)
		go func() {
			startSync.Done()
			startSync.Wait()
			defer wg.Done()
			RegisterProduct(strconv.Itoa(rand.Int() % 10))
		}()
		startSync.Add(1)
		wg.Add(1)
		go func() {
			startSync.Done()
			startSync.Wait()
			defer wg.Done()
			UnregisterProduct(strconv.Itoa(rand.Int() % 10))
		}()

		// Capabilities
		startSync.Add(1)
		wg.Add(1)
		go func() {
			startSync.Done()
			startSync.Wait()
			defer wg.Done()
			RegisterCapability(Capability(rand.Uint32() % 10))
		}()
		startSync.Add(1)
		wg.Add(1)
		go func() {
			startSync.Done()
			startSync.Wait()
			defer wg.Done()
			UnregisterCapability(Capability(rand.Uint32() % 10))
		}()

		// Callbacks
		callback := func(_ map[string]ProductUpdate) map[string]state.ApplyStatus { return nil }
		startSync.Add(1)
		wg.Add(1)
		cleanupSync.Add(1)
		go func() {
			defer wg.Done()
			defer cleanupSync.Done()
			startSync.Done()
			startSync.Wait()
			RegisterCallback(callback)
		}()
		startSync.Add(1)
		wg.Add(1)
		cleanupSync.Add(1)
		go func() {
			defer wg.Done()
			defer cleanupSync.Done()
			startSync.Done()
			startSync.Wait()
			UnregisterCallback(callback)
		}()
		wg.Go(func() {
			// Make sure the callback is removed before we exit the test...
			cleanupSync.Wait()
			UnregisterCallback(callback)
		})
	}

	// Unblock the goroutines start
	startSync.Done()
	// Wait for all those goroutines to have finished...
	wg.Wait()

	// Verify we have 0 callbacks left after we're done.
	client := clientSingleton.Load()
	client._callbacksMu.RLock()
	defer client._callbacksMu.RUnlock()
	require.Empty(t, client.callbacks)
}

// Ensure request registration snapshots do not deadlock with subscriptions.
func TestRequestRegistrationsNoDeadlockWithSubscribe(t *testing.T) {
	Reset()
	cfg := DefaultClientConfig()
	c, err := newClient(cfg)
	require.NoError(t, err)

	clientSingleton.Store(c)
	started = true
	defer Reset()

	const iterations = 200

	var wg sync.WaitGroup
	wg.Add(2)

	// Churn subscriptions and their capabilities.
	go func() {
		defer wg.Done()
		var cb ProductCallback
		for i := range iterations {
			token, err := Subscribe(fmt.Sprintf("product-%d", i), cb, APMTracingMulticonfig)
			if err != nil {
				t.Errorf("subscribe failed: %v", err)
				return
			}
			if err := Unsubscribe(token); err != nil {
				t.Errorf("unsubscribe failed: %v", err)
				return
			}
		}
	}()

	// Read request registrations concurrently.
	go func() {
		defer wg.Done()
		for range iterations {
			c.requestRegistrations()
		}
	}()

	done := make(chan struct{})
	go func() {
		defer close(done)
		wg.Wait()
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("requestRegistrations deadlocked with concurrent subscribe")
	}
}

func TestNewUpdateRequestSnapshotsSubscriptionRegistrationAtomically(t *testing.T) {
	Reset()
	t.Cleanup(Reset)

	client, err := newClient(DefaultClientConfig())
	require.NoError(t, err)
	clientSingleton.Store(client)

	snapshotEntered := make(chan struct{})
	releaseSnapshot := make(chan struct{})
	client.registrationSnapshotHook = func() {
		close(snapshotEntered)
		<-releaseSnapshot
	}

	type requestResult struct {
		body bytes.Buffer
		err  error
	}
	requestDone := make(chan requestResult, 1)
	go func() {
		body, err := client.newUpdateRequest()
		requestDone <- requestResult{body: body, err: err}
	}()
	<-snapshotEntered

	subscribeStarted := make(chan struct{})
	subscribeDone := make(chan error, 1)
	go func() {
		close(subscribeStarted)
		_, err := Subscribe("ATOMIC_PRODUCT", func(ProductUpdate) map[string]state.ApplyStatus { return nil }, FFEFlagEvaluation)
		subscribeDone <- err
	}()
	<-subscribeStarted
	select {
	case err := <-subscribeDone:
		t.Fatalf("Subscribe completed while the request held its registration snapshot: %v", err)
	default:
	}

	close(releaseSnapshot)
	first := <-requestDone
	require.NoError(t, first.err)
	require.NoError(t, <-subscribeDone)
	client.registrationSnapshotHook = nil

	var before clientGetConfigsRequest
	require.NoError(t, json.Unmarshal(first.body.Bytes(), &before))
	assert.NotContains(t, before.Client.Products, "ATOMIC_PRODUCT")
	assert.Equal(t, uint(0), new(big.Int).SetBytes(before.Client.Capabilities).Bit(int(FFEFlagEvaluation)))

	afterBody, err := client.newUpdateRequest()
	require.NoError(t, err)
	var after clientGetConfigsRequest
	require.NoError(t, json.Unmarshal(afterBody.Bytes(), &after))
	assert.Contains(t, after.Client.Products, "ATOMIC_PRODUCT")
	assert.Equal(t, uint(1), new(big.Int).SetBytes(after.Client.Capabilities).Bit(int(FFEFlagEvaluation)))
}

// roundTripFunc adapts a function to an http.RoundTripper.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// recordingClientConfig returns an RC client config whose HTTP client records
// each request (non-blocking) and returns an empty body. PollInterval is 1h, so
// a request seen within the test window can only be a Subscribe-driven poll.
// AgentURL is set so updateState builds an absolute request URL (as in prod),
// which the RoundTripper asserts.
func recordingClientConfig(t *testing.T, requests chan<- struct{}) ClientConfig {
	cfg := DefaultClientConfig()
	cfg.ServiceName = "test"
	cfg.AgentURL = "http://agent.test" // non-routable; the transport is faked anyway
	cfg.PollInterval = time.Hour
	cfg.HTTP = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if !r.URL.IsAbs() {
				t.Errorf("RC request URL is not absolute: %q", r.URL)
			}
			// http.RoundTripper is responsible for closing the request body.
			if r.Body != nil {
				r.Body.Close()
			}
			select {
			case requests <- struct{}{}:
			default:
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader("{}")),
			}, nil
		}),
	}
	return cfg
}

// TestPollOnSubscribe verifies Subscribe triggers an out-of-cycle poll instead
// of waiting a full PollInterval.
func TestPollOnSubscribe(t *testing.T) {
	t.Setenv("DD_REMOTE_CONFIGURATION_ENABLED", "true")
	Reset()
	defer Stop()

	requests := make(chan struct{}, 1)
	require.NoError(t, Start(recordingClientConfig(t, requests)))
	_, err := Subscribe("TEST_PRODUCT", func(ProductUpdate) map[string]state.ApplyStatus { return nil }, FFEFlagEvaluation)
	require.NoError(t, err)

	select {
	case <-requests:
		// Out-of-cycle poll fired right after Subscribe.
	case <-time.After(2 * time.Second):
		t.Fatal("Subscribe did not trigger a poll within 2s (PollInterval is 1h, so the ticker can't be the cause)")
	}
}

// TestNoImmediatePollOnRegisterProductOrCapability verifies RegisterProduct and
// RegisterCapability do NOT poll immediately — they're used before a callback
// exists (e.g. AppSec), so they wait for the next tick.
func TestNoImmediatePollOnRegisterProductOrCapability(t *testing.T) {
	t.Setenv("DD_REMOTE_CONFIGURATION_ENABLED", "true")

	register := map[string]func() error{
		"RegisterProduct":    func() error { return RegisterProduct("TEST_PRODUCT") },
		"RegisterCapability": func() error { return RegisterCapability(FFEFlagEvaluation) },
	}
	for name, reg := range register {
		t.Run(name, func(t *testing.T) {
			Reset()
			defer Stop()

			requests := make(chan struct{}, 1)
			require.NoError(t, Start(recordingClientConfig(t, requests)))
			require.NoError(t, reg())

			select {
			case <-requests:
				t.Fatalf("%s should not trigger an immediate poll", name)
			case <-time.After(200 * time.Millisecond):
				// Expected: picked up on the next tick, not eagerly.
			}
		})
	}
}

// TestNoPollWithoutRegistration verifies that Start alone does not fire a poll;
// out-of-cycle polling only happens after a Subscribe.
func TestNoPollWithoutRegistration(t *testing.T) {
	t.Setenv("DD_REMOTE_CONFIGURATION_ENABLED", "true")
	Reset()
	defer Stop()

	requests := make(chan struct{}, 1)
	require.NoError(t, Start(recordingClientConfig(t, requests)))

	select {
	case <-requests:
		t.Fatal("unexpected poll: Start fired a request with nothing registered")
	case <-time.After(200 * time.Millisecond):
		// No poll without a registration.
	}
}

// TestActiveEnv verifies ActiveEnv reports the running client's env, and that
// both Stop and Reset clear it.
func TestActiveEnv(t *testing.T) {
	t.Setenv("DD_REMOTE_CONFIGURATION_ENABLED", "true")
	Reset()
	defer Reset()
	assert.Empty(t, ActiveEnv())

	cfg := recordingClientConfig(t, make(chan struct{}, 1))
	cfg.Env = "test-env"
	require.NoError(t, Start(cfg))
	assert.Equal(t, "test-env", ActiveEnv())
	Stop()
	assert.Empty(t, ActiveEnv(), "Stop must clear the env")

	require.NoError(t, Start(cfg))
	assert.Equal(t, "test-env", ActiveEnv())
	Reset()
	assert.Empty(t, ActiveEnv(), "Reset must clear the env")
}

// TestPollOnEachSubscribe verifies a second Subscribe polls again after the
// first drains (pollNow coalesces while queued, then fires for later Subscribes).
func TestPollOnEachSubscribe(t *testing.T) {
	t.Setenv("DD_REMOTE_CONFIGURATION_ENABLED", "true")
	Reset()
	defer Stop()

	requests := make(chan struct{}, 1)
	require.NoError(t, Start(recordingClientConfig(t, requests)))
	cb := func(ProductUpdate) map[string]state.ApplyStatus { return nil }

	_, err := Subscribe("product-a", cb, FFEFlagEvaluation)
	require.NoError(t, err)
	select {
	case <-requests:
	case <-time.After(2 * time.Second):
		t.Fatal("no poll within 2s after the first Subscribe")
	}

	// The channel is drained; a later Subscribe must trigger its own poll.
	_, err = Subscribe("product-b", cb)
	require.NoError(t, err)
	select {
	case <-requests:
		// Second Subscribe triggered another poll.
	case <-time.After(2 * time.Second):
		t.Fatal("no poll within 2s after the second Subscribe")
	}
}

// TestClientGlobalNoRace pins that package-level accessors reading the client
// singleton do not race with Start, which writes the global. Run under -race:
// before accessors used synchronized snapshots of the global, a concurrent
// UnregisterCapability during Start triggered the race detector (seen in CI as
// the openfeature provider shutdown racing a new remote config Start).
func TestClientGlobalNoRace(t *testing.T) {
	Reset()
	t.Setenv("DD_REMOTE_CONFIGURATION_ENABLED", "true")
	defer Reset()

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if err := RegisterCapability(Capability(i)); err == nil {
				_ = UnregisterCapability(Capability(i))
			}
		}()
		go func() {
			defer wg.Done()
			// Early return when already started and a fresh start both exercise
			// the guarded global write.
			_ = Start(DefaultClientConfig())
		}()
	}
	wg.Wait()
	Stop()
}

// TestStopCallbackAccessorNoStall pins that Stop does not hold clientMux while
// draining the poll goroutine. RC callbacks can call exported accessors:
// AppSec's ASM_FEATURES callback stops AppSec, whose shutdown unregisters
// capabilities (appsec.disableRCBlocking). A callback blocked on clientMux
// while Stop waits for the poll goroutine to exit can only be released by
// Stop's bounded wait timing out, stalling the whole RC API for that long.
func TestStopCallbackAccessorNoStall(t *testing.T) {
	t.Setenv("DD_REMOTE_CONFIGURATION_ENABLED", "true")
	Reset()
	defer Reset()

	entered := make(chan struct{}, 1) // the product callback is running on the poll goroutine
	release := make(chan struct{})    // closed once Stop should be mid-drain
	accessorDone := make(chan error, 1)

	cfg := DefaultClientConfig()
	cfg.ServiceName = "test"
	cfg.PollInterval = time.Hour // only the Subscribe-triggered poll runs
	// If Stop held clientMux across the drain, it would wait Timeout+1s = 5s.
	cfg.HTTP = &http.Client{Timeout: 4 * time.Second, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Body != nil {
			r.Body.Close()
		}
		// Round-trips through the response struct so the poll loop sees a valid
		// (unverified-repository) update for the subscribed product.
		body, err := json.Marshal(genUpdateResponse([]byte(`{"asm":{"enabled":false}}`), "datadog/2/ASM_FEATURES/asm_features_activation/config"))
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body))}, nil
	})}
	require.NoError(t, Start(cfg))
	client := clientSingleton.Load()

	_, err := Subscribe(state.ProductASMFeatures, func(ProductUpdate) map[string]state.ApplyStatus {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release // park the poll goroutine until Stop is draining
		// This is what AppSec's ASM_FEATURES callback does via stop() -> disableRCBlocking().
		accessorDone <- RegisterCapability(ASMActivation)
		return nil
	}, ASMActivation)
	require.NoError(t, err)

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("no poll within 2s after Subscribe")
	}

	stopDone := make(chan struct{})
	start := time.Now()
	go func() {
		defer close(stopDone)
		Stop()
	}()
	// Wait for Stop to signal shutdown while the poll goroutine is parked
	// inside the callback.
	<-client.stop
	close(release)

	// The accessor called from the callback must not stall on clientMux.
	select {
	case err := <-accessorDone:
		if err != nil && !errors.Is(err, ErrClientNotStarted) {
			t.Fatalf("unexpected accessor error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("accessor called from an RC callback blocked > 2s: Stop holds clientMux while draining")
	}

	select {
	case <-stopDone:
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("Stop took %s: it waited on a poll goroutine blocked on clientMux", elapsed)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Stop did not return within 10s")
	}
}

// TestPollCallbackRegisterDuringStopWait holds clientMux and checks that
// RegisterProduct returns within 2 seconds. Start, Stop, and Reset take
// clientMux. The package-level helpers read the client singleton atomically.
// They never wait on clientMux. So a product callback that runs on the poll
// goroutine and re-enters the package API cannot block behind Start, Stop,
// or Reset.
func TestPollCallbackRegisterDuringStopWait(t *testing.T) {
	t.Setenv("DD_REMOTE_CONFIGURATION_ENABLED", "true")
	Reset()
	defer Stop()

	requests := make(chan struct{}, 1)
	require.NoError(t, Start(recordingClientConfig(t, requests)))

	// Hold clientMux while RegisterProduct runs.
	clientMux.Lock()
	defer clientMux.Unlock()

	errCh := make(chan error, 1)
	go func() {
		// The poll callback re-enters the package API.
		errCh <- RegisterProduct("TEST_PRODUCT")
	}()
	select {
	case err := <-errCh:
		// RegisterProduct read the client singleton without waiting for
		// clientMux.
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("RegisterProduct blocked on clientMux")
	}
}

func TestSubscriptionTokenClientIdentity(t *testing.T) {
	Reset()
	t.Cleanup(Reset)
	var empty SubscriptionToken
	require.False(t, empty.IsCurrentClient())
	client, err := newClient(DefaultClientConfig())
	require.NoError(t, err)
	clientSingleton.Store(client)
	token, err := Subscribe("FFE_FLAGS", func(ProductUpdate) map[string]state.ApplyStatus { return nil })
	require.NoError(t, err)
	require.True(t, token.IsCurrentClient())
	require.NoError(t, Unsubscribe(token))
	require.True(t, token.IsCurrentClient(), "replay can outlive the subscription on the same client")
	replacement, err := newClient(DefaultClientConfig())
	require.NoError(t, err)
	clientSingleton.Store(replacement)
	require.False(t, token.IsCurrentClient())
}
