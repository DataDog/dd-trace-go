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
	"math/rand"
	"net/http"
	"reflect"
	"slices"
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

	b, _, err := client.newUpdateRequest()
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

		b, _, err := client.newUpdateRequest()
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

		b, _, err := client.newUpdateRequest()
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

// Ensure the lock ordering between capabilities and subscriptions does not deadlock.
func TestAllCapabilitiesNoDeadlockWithSubscribe(t *testing.T) {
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

	// Read allCapabilities concurrently.
	go func() {
		defer wg.Done()
		for range iterations {
			c.allCapabilities()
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
		t.Fatal("allCapabilities deadlocked with concurrent subscribe")
	}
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

// fakeAgent answers remote config polls like the agent: it sends nothing
// when the client's targets_version is the latest one, and otherwise sends
// the targets and the configs of the requested products. If answer is set,
// it sends that body instead.
type fakeAgent struct {
	targetsVersion    uint64
	files             map[string][]byte
	answer            []byte
	requestedVersions []uint64
}

func (a *fakeAgent) RoundTrip(r *http.Request) (*http.Response, error) {
	var req clientGetConfigsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return nil, err
	}
	r.Body.Close()
	a.requestedVersions = append(a.requestedVersions, req.Client.State.TargetsVersion)
	body := []byte("{}")
	switch {
	case a.answer != nil:
		body = a.answer
	case req.Client.State.TargetsVersion != a.targetsVersion:
		var targets strings.Builder
		for path, raw := range a.files {
			if targets.Len() > 0 {
				targets.WriteString(",")
			}
			fmt.Fprintf(&targets, `%q:{"custom":{"v":1},"hashes":{"sha256":"%x"},"length":%d}`, path, sha256.Sum256(raw), len(raw))
		}
		signedTargets := fmt.Sprintf(`{"signed":{"_type":"targets","custom":{"opaque_backend_state":"test"},"expires":"2099-01-01T00:00:00Z","spec_version":"1.0.0","targets":{%s},"version":%d}}`, targets.String(), a.targetsVersion)
		cached := map[string]bool{}
		for _, f := range req.CachedTargetFiles {
			cached[f.Path] = true
		}
		resp := clientGetConfigsResponse{Targets: []byte(signedTargets)}
		for path, raw := range a.files {
			p, _ := ParsePath(path)
			if !slices.Contains(req.Client.Products, p.Product) {
				continue
			}
			resp.ClientConfigs = append(resp.ClientConfigs, path)
			if !cached[path] {
				resp.TargetFiles = append(resp.TargetFiles, &file{Path: path, Raw: raw})
			}
		}
		var err error
		if body, err = json.Marshal(resp); err != nil {
			return nil, err
		}
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body))}, nil
}

// newFakeAgentClient sets up a client that polls a fakeAgent with configs for
// APM_TRACING and FFE_FLAGS at targets version 7. It returns the agent and a
// function that polls once.
func newFakeAgentClient(t *testing.T) (*fakeAgent, func()) {
	agent := &fakeAgent{
		targetsVersion: 7,
		files: map[string][]byte{
			"datadog/2/APM_TRACING/apm/config": []byte(`apm`),
			"datadog/2/FFE_FLAGS/flags/config": []byte(`flags`),
		},
	}
	cfg := DefaultClientConfig()
	cfg.ServiceName = "test"
	cfg.AgentURL = "http://agent.test"
	cfg.HTTP = &http.Client{Transport: agent}
	client, err := newClient(cfg)
	require.NoError(t, err)
	clientSingleton.Store(client)
	t.Cleanup(func() { clientSingleton.Store(nil) })
	poll := func() {
		client.Lock()
		defer client.Unlock()
		client.updateState()
		require.NoError(t, client.lastError)
	}
	return agent, poll
}

// subscribeCounting subscribes to product and returns the number of configs
// the callback has received so far.
func subscribeCounting(t *testing.T, product string) *int {
	updates := new(int)
	_, err := Subscribe(product, func(u ProductUpdate) map[string]state.ApplyStatus {
		statuses := map[string]state.ApplyStatus{}
		for path := range u {
			*updates++
			statuses[path] = state.ApplyStatus{State: state.ApplyStateAcknowledged}
		}
		return statuses
	})
	require.NoError(t, err)
	return updates
}

// TestSubscribeAfterAnsweredPoll checks that a product subscribed after the
// agent answered a poll still gets its configs when the targets don't change.
func TestSubscribeAfterAnsweredPoll(t *testing.T) {
	agent, poll := newFakeAgentClient(t)

	apmUpdates := subscribeCounting(t, state.ProductAPMTracing)
	poll()
	require.Equal(t, 1, *apmUpdates)

	ffeUpdates := subscribeCounting(t, "FFE_FLAGS")
	poll()
	require.Equal(t, 1, *ffeUpdates, "FFE_FLAGS config not received after a later Subscribe")
	require.Equal(t, 1, *apmUpdates)

	// Once every product has been listed in an answered poll, the client
	// reports its targets version again.
	poll()
	require.Equal(t, []uint64{0, 0, agent.targetsVersion}, agent.requestedVersions)
}

// TestRegisterProductAfterAnsweredPoll is TestSubscribeAfterAnsweredPoll for
// products added with RegisterProduct, as AppSec does at runtime. That path
// does not trigger an immediate poll.
func TestRegisterProductAfterAnsweredPoll(t *testing.T) {
	agent, poll := newFakeAgentClient(t)

	updates := map[string]int{}
	callback := func(u map[string]ProductUpdate) map[string]state.ApplyStatus {
		statuses := map[string]state.ApplyStatus{}
		for product, pu := range u {
			for path := range pu {
				updates[product]++
				statuses[path] = state.ApplyStatus{State: state.ApplyStateAcknowledged}
			}
		}
		return statuses
	}
	require.NoError(t, RegisterCallback(callback))
	require.NoError(t, RegisterProduct(state.ProductAPMTracing))
	poll()
	require.Equal(t, 1, updates[state.ProductAPMTracing])

	require.NoError(t, RegisterProduct("FFE_FLAGS"))
	poll()
	require.Equal(t, 1, updates["FFE_FLAGS"], "FFE_FLAGS config not received after a later RegisterProduct")
	require.Equal(t, 1, updates[state.ProductAPMTracing])

	poll()
	require.Equal(t, []uint64{0, 0, agent.targetsVersion}, agent.requestedVersions)
}

// TestEmptyAnswerAfterNewProduct checks that an answer without targets to a
// request at targets_version 0 counts as answered: the client must not keep
// asking for all the targets on every poll.
func TestEmptyAnswerAfterNewProduct(t *testing.T) {
	for _, answer := range []string{`{}`, `{"client_configs":[]}`} {
		t.Run(answer, func(t *testing.T) {
			agent, poll := newFakeAgentClient(t)
			subscribeCounting(t, state.ProductAPMTracing)
			poll()

			subscribeCounting(t, "FFE_FLAGS")
			agent.answer = []byte(answer)
			poll()
			poll()
			require.Equal(t, []uint64{0, 0, agent.targetsVersion}, agent.requestedVersions)
		})
	}
}

// TestFailedUpdateAfterNewProduct checks that a request listing a new product
// does not count as answered when the client fails to apply the answer: the
// next request must ask for all the targets again.
func TestFailedUpdateAfterNewProduct(t *testing.T) {
	agent, poll := newFakeAgentClient(t)
	subscribeCounting(t, state.ProductAPMTracing)
	poll()

	ffeUpdates := subscribeCounting(t, "FFE_FLAGS")
	agent.answer = []byte(`{"targets":"bm90IGpzb24="}`) // targets: "not json"
	client := clientSingleton.Load()
	client.Lock()
	client.updateState()
	err := client.lastError
	client.Unlock()
	require.Error(t, err)

	agent.answer = nil
	client.Lock()
	client.updateState()
	client.Unlock()
	require.Equal(t, []uint64{0, 0, 0}, agent.requestedVersions, "targets_version not reset after a failed update")
	require.Equal(t, 1, *ffeUpdates, "FFE_FLAGS config not received after a failed update")

	poll()
	require.Equal(t, []uint64{0, 0, 0, agent.targetsVersion}, agent.requestedVersions)
}
