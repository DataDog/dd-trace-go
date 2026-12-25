// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025 Datadog, Inc.

package openfeature

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/open-feature/go-sdk/openfeature"
)

// Helper function to create a test configuration
func createTestConfig() *universalFlagsConfiguration {
	return &universalFlagsConfiguration{
		CreatedAt: time.Now(),
		Format:    "SERVER",
		Environment: environment{
			Name: "test",
		},
		Flags: map[string]*flag{
			"bool-flag": {
				Key:           "bool-flag",
				Enabled:       true,
				VariationType: valueTypeBoolean,
				Variations: map[string]*variant{
					"on":  {Key: "on", Value: true},
					"off": {Key: "off", Value: false},
				},
				Allocations: []*allocation{
					{
						DoLog: new(true),
						Key:   "allocation1",
						Rules: []*rule{
							{
								Conditions: []*condition{
									{
										Operator:  operatorOneOf,
										Attribute: "country",
										Value:     []string{"US"},
									},
								},
							},
						},
						Splits: []*split{
							{
								Shards: []*shard{
									{
										Salt: "test",
										Ranges: []*shardRange{
											{Start: 0, End: 8192},
										},
										TotalShards: 8192,
									},
								},
								VariationKey: "on",
							},
						},
					},
				},
			},
			"string-flag": {
				Key:           "string-flag",
				Enabled:       true,
				VariationType: valueTypeString,
				Variations: map[string]*variant{
					"v1": {Key: "v1", Value: "version-1"},
					"v2": {Key: "v2", Value: "version-2"},
				},
				Allocations: []*allocation{
					{
						DoLog: new(true),
						Key:   "allocation1",
						Rules: []*rule{
							{
								Conditions: []*condition{
									{
										Operator:  operatorGTE,
										Attribute: "age",
										Value:     18.0,
									},
								},
							},
						},
						Splits: []*split{
							{
								Shards: []*shard{
									{
										Salt: "test",
										Ranges: []*shardRange{
											{Start: 0, End: 8192},
										},
										TotalShards: 8192,
									},
								},
								VariationKey: "v2",
							},
						},
					},
				},
			},
			"int-flag": {
				Key:           "int-flag",
				Enabled:       true,
				VariationType: valueTypeInteger,
				Variations: map[string]*variant{
					"small": {Key: "small", Value: int64(10)},
					"large": {Key: "large", Value: int64(100)},
				},
				Allocations: []*allocation{
					{
						DoLog: new(true),
						Key:   "allocation1",
						Rules: []*rule{
							{
								Conditions: []*condition{
									{
										Operator:  operatorIsNull,
										Attribute: "premium",
										Value:     false,
									},
								},
							},
						},
						Splits: []*split{
							{
								Shards: []*shard{
									{
										Salt: "test",
										Ranges: []*shardRange{
											{Start: 0, End: 8192},
										},
										TotalShards: 8192,
									},
								},
								VariationKey: "large",
							},
						},
					},
				},
			},
			"float-flag": {
				Key:           "float-flag",
				Enabled:       true,
				VariationType: valueTypeNumeric,
				Variations: map[string]*variant{
					"low":  {Key: "low", Value: 0.5},
					"high": {Key: "high", Value: 1.5},
				},
				Allocations: []*allocation{
					{
						DoLog: new(true),
						Key:   "allocation1",
						Rules: []*rule{
							{
								Conditions: []*condition{
									{
										Operator:  operatorMatches,
										Attribute: "tier",
										Value:     "^premium$",
									},
								},
							},
						},
						Splits: []*split{
							{
								Shards: []*shard{
									{
										Salt: "test",
										Ranges: []*shardRange{
											{Start: 0, End: 8192},
										},
										TotalShards: 8192,
									},
								},
								VariationKey: "high",
							},
						},
					},
				},
			},
			"json-flag": {
				Key:           "json-flag",
				Enabled:       true,
				VariationType: valueTypeJSON,
				Variations: map[string]*variant{
					"config1": {
						Key: "config1",
						Value: map[string]any{
							"timeout": 30,
							"retries": 3,
						},
					},
					"config2": {
						Key: "config2",
						Value: map[string]any{
							"timeout": 60,
							"retries": 5,
						},
					},
				},
				Allocations: []*allocation{
					{
						DoLog: new(true),
						Key:   "allocation1",
						Rules: []*rule{
							{
								Conditions: []*condition{
									{
										Operator:  operatorGT,
										Attribute: "requests",
										Value:     1000.0,
									},
								},
							},
						},
						Splits: []*split{
							{
								Shards: []*shard{
									{
										Salt: "test",
										Ranges: []*shardRange{
											{Start: 0, End: 8192},
										},
										TotalShards: 8192,
									},
								},
								VariationKey: "config2",
							},
						},
					},
				},
			},
			"disabled-flag": {
				Key:           "disabled-flag",
				Enabled:       false,
				VariationType: valueTypeBoolean,
				Variations: map[string]*variant{
					"on": {Key: "on", Value: true},
				},
				Allocations: []*allocation{},
			},
		},
	}
}

// defaultHookCount is the number of hooks a provider registers with default
// settings: exposure + OTel flag eval metrics + EVP flagevaluation (enabled by
// default via DD_FLAGGING_EVALUATION_COUNTS_ENABLED=true) + debug logging.
// Span enrichment is opt-in and not counted. Update it when adding a
// default-on hook.
const defaultHookCount = 4

func TestNewDatadogProvider(t *testing.T) {
	provider := newDatadogProvider(ProviderConfig{})
	cleanupProvider(t, provider)
	if provider == nil {
		t.Fatal("expected provider to be non-nil")
	}

	metadata := provider.Metadata()
	if metadata.Name != "Datadog Provider" {
		t.Errorf("expected provider name to be 'Datadog Provider', got %q", metadata.Name)
	}

	hooks := provider.Hooks()
	if len(hooks) != defaultHookCount {
		t.Errorf("expected %d hooks (exposure + flag eval metrics + EVP flagevaluation + debug logging), got %d", defaultHookCount, len(hooks))
	}
}

// TestEvaluateStampsEvalTimeMetadata verifies the provider stamps evaluation-entry
// time into FlagMetadata on every path so EVP first/last bounds use eval-time.
func TestEvaluateStampsEvalTimeMetadata(t *testing.T) {
	provider := newDatadogProvider(ProviderConfig{})
	cleanupProvider(t, provider)
	provider.updateConfiguration(createTestConfig())
	ctx := context.Background()

	cases := []struct {
		name    string
		flagKey string
		flatCtx openfeature.FlattenedContext
	}{
		{"matched allocation", "bool-flag", openfeature.FlattenedContext{"targetingKey": "user-123", "country": "US"}},
		{"default (no match)", "bool-flag", openfeature.FlattenedContext{"targetingKey": "user-123", "country": "CA"}},
		{"disabled flag", "disabled-flag", openfeature.FlattenedContext{"targetingKey": "user-123"}},
		{"flag not found", "nonexistent-flag", openfeature.FlattenedContext{"targetingKey": "user-123"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := time.Now().UnixMilli()
			result := provider.BooleanEvaluation(ctx, tc.flagKey, false, tc.flatCtx)
			after := time.Now().UnixMilli()

			got, ok := result.FlagMetadata[metadataEvalTimeKey].(int64)
			if !ok {
				t.Fatalf("FlagMetadata[%q] missing or wrong type on %q path; metadata=%v",
					metadataEvalTimeKey, tc.name, result.FlagMetadata)
			}
			if got < before || got > after {
				t.Fatalf("FlagMetadata[%q] = %d, want within [%d,%d] on %q path",
					metadataEvalTimeKey, got, before, after, tc.name)
			}
		})
	}
}

func TestBooleanEvaluation(t *testing.T) {
	provider := newDatadogProvider(ProviderConfig{})
	cleanupProvider(t, provider)
	config := createTestConfig()
	provider.updateConfiguration(config)

	ctx := context.Background()

	t.Run("matching allocation returns true", func(t *testing.T) {
		flatCtx := openfeature.FlattenedContext{
			"targetingKey": "user-123",
			"country":      "US",
		}

		result := provider.BooleanEvaluation(ctx, "bool-flag", false, flatCtx)
		if result.Value != true {
			t.Errorf("expected true, got %v", result.Value)
		}
		if result.Reason != openfeature.TargetingMatchReason {
			t.Errorf("expected TargetingMatchReason, got %s", result.Reason)
		}
		if result.Variant != "on" {
			t.Errorf("expected variant 'on', got %q", result.Variant)
		}
	})

	t.Run("no matching allocation returns default", func(t *testing.T) {
		flatCtx := openfeature.FlattenedContext{
			"targetingKey": "user-123",
			"country":      "CA",
		}

		result := provider.BooleanEvaluation(ctx, "bool-flag", false, flatCtx)
		if result.Value != false {
			t.Errorf("expected false, got %v", result.Value)
		}
		if result.Reason != openfeature.DefaultReason {
			t.Errorf("expected DefaultReason, got %s", result.Reason)
		}
	})

	t.Run("disabled flag returns default", func(t *testing.T) {
		flatCtx := openfeature.FlattenedContext{
			"targetingKey": "user-123",
		}

		result := provider.BooleanEvaluation(ctx, "disabled-flag", false, flatCtx)
		if result.Value != false {
			t.Errorf("expected false, got %v", result.Value)
		}
		if result.Reason != openfeature.DisabledReason {
			t.Errorf("expected DisabledReason, got %s", result.Reason)
		}
	})

	t.Run("flag not found returns error", func(t *testing.T) {
		flatCtx := openfeature.FlattenedContext{
			"targetingKey": "user-123",
		}

		result := provider.BooleanEvaluation(ctx, "nonexistent-flag", false, flatCtx)
		if result.Value != false {
			t.Errorf("expected false, got %v", result.Value)
		}
		if result.Reason != openfeature.ErrorReason {
			t.Errorf("expected ErrorReason, got %s", result.Reason)
		}
		if result.ResolutionError.Error() == "" {
			t.Error("expected error message")
		}
	})
}

func TestStringEvaluation(t *testing.T) {
	provider := newDatadogProvider(ProviderConfig{})
	cleanupProvider(t, provider)
	config := createTestConfig()
	provider.updateConfiguration(config)

	ctx := context.Background()

	t.Run("matching allocation returns correct variant", func(t *testing.T) {
		flatCtx := openfeature.FlattenedContext{
			"targetingKey": "user-123",
			"age":          25,
		}

		result := provider.StringEvaluation(ctx, "string-flag", "default", flatCtx)
		if result.Value != "version-2" {
			t.Errorf("expected 'version-2', got %q", result.Value)
		}
		if result.Reason != openfeature.TargetingMatchReason {
			t.Errorf("expected TargetingMatchReason, got %s", result.Reason)
		}
		if result.Variant != "v2" {
			t.Errorf("expected variant 'v2', got %q", result.Variant)
		}
	})

	t.Run("no matching allocation returns default", func(t *testing.T) {
		flatCtx := openfeature.FlattenedContext{
			"targetingKey": "user-123",
			"age":          15,
		}

		result := provider.StringEvaluation(ctx, "string-flag", "default", flatCtx)
		if result.Value != "default" {
			t.Errorf("expected 'default', got %q", result.Value)
		}
		if result.Reason != openfeature.DefaultReason {
			t.Errorf("expected DefaultReason, got %s", result.Reason)
		}
	})
}

func TestIntEvaluation(t *testing.T) {
	provider := newDatadogProvider(ProviderConfig{})
	cleanupProvider(t, provider)
	config := createTestConfig()
	provider.updateConfiguration(config)

	ctx := context.Background()

	t.Run("matching allocation returns correct value", func(t *testing.T) {
		flatCtx := openfeature.FlattenedContext{
			"targetingKey": "user-123",
			"premium":      "yes",
		}

		result := provider.IntEvaluation(ctx, "int-flag", 5, flatCtx)
		if result.Value != 100 {
			t.Errorf("expected 100, got %d", result.Value)
		}
		if result.Reason != openfeature.TargetingMatchReason {
			t.Errorf("expected TargetingMatchReason, got %s", result.Reason)
		}
	})

	t.Run("no matching allocation returns default", func(t *testing.T) {
		flatCtx := openfeature.FlattenedContext{
			"targetingKey": "user-123",
		}

		result := provider.IntEvaluation(ctx, "int-flag", 5, flatCtx)
		if result.Value != 5 {
			t.Errorf("expected 5, got %d", result.Value)
		}
		if result.Reason != openfeature.DefaultReason {
			t.Errorf("expected DefaultReason, got %s", result.Reason)
		}
	})
}

func TestFloatEvaluation(t *testing.T) {
	provider := newDatadogProvider(ProviderConfig{})
	cleanupProvider(t, provider)
	config := createTestConfig()
	provider.updateConfiguration(config)

	ctx := context.Background()

	t.Run("matching allocation returns correct value", func(t *testing.T) {
		flatCtx := openfeature.FlattenedContext{
			"targetingKey": "user-123",
			"tier":         "premium",
		}

		result := provider.FloatEvaluation(ctx, "float-flag", 0.0, flatCtx)
		if result.Value != 1.5 {
			t.Errorf("expected 1.5, got %f", result.Value)
		}
		if result.Reason != openfeature.TargetingMatchReason {
			t.Errorf("expected TargetingMatchReason, got %s", result.Reason)
		}
	})

	t.Run("no matching allocation returns default", func(t *testing.T) {
		flatCtx := openfeature.FlattenedContext{
			"targetingKey": "user-123",
			"tier":         "basic",
		}

		result := provider.FloatEvaluation(ctx, "float-flag", 0.0, flatCtx)
		if result.Value != 0.0 {
			t.Errorf("expected 0.0, got %f", result.Value)
		}
		if result.Reason != openfeature.DefaultReason {
			t.Errorf("expected DefaultReason, got %s", result.Reason)
		}
	})
}

func TestObjectEvaluation(t *testing.T) {
	provider := newDatadogProvider(ProviderConfig{})
	cleanupProvider(t, provider)
	config := createTestConfig()
	provider.updateConfiguration(config)

	ctx := context.Background()

	t.Run("matching allocation returns correct object", func(t *testing.T) {
		flatCtx := openfeature.FlattenedContext{
			"targetingKey": "user-123",
			"requests":     1500,
		}

		result := provider.ObjectEvaluation(ctx, "json-flag", nil, flatCtx)
		if result.Value == nil {
			t.Fatal("expected non-nil value")
		}

		objValue, ok := result.Value.(map[string]any)
		if !ok {
			t.Fatalf("expected map[string]interface{}, got %T", result.Value)
		}

		if objValue["timeout"] != 60 {
			t.Errorf("expected timeout=60, got %v", objValue["timeout"])
		}
		if objValue["retries"] != 5 {
			t.Errorf("expected retries=5, got %v", objValue["retries"])
		}

		if result.Reason != openfeature.TargetingMatchReason {
			t.Errorf("expected TargetingMatchReason, got %s", result.Reason)
		}
	})

	t.Run("no matching allocation returns default", func(t *testing.T) {
		flatCtx := openfeature.FlattenedContext{
			"targetingKey": "user-123",
			"requests":     500,
		}

		defaultObj := map[string]any{"default": true}
		result := provider.ObjectEvaluation(ctx, "json-flag", defaultObj, flatCtx)

		if result.Reason != openfeature.DefaultReason {
			t.Errorf("expected DefaultReason, got %s", result.Reason)
		}
	})
}

func TestProviderWithoutConfiguration(t *testing.T) {
	provider := newDatadogProvider(ProviderConfig{})
	cleanupProvider(t, provider)
	ctx := context.Background()

	flatCtx := openfeature.FlattenedContext{
		"targetingKey": "user-123",
	}

	t.Run("boolean evaluation without config returns error", func(t *testing.T) {
		result := provider.BooleanEvaluation(ctx, "bool-flag", false, flatCtx)
		if result.Reason != openfeature.ErrorReason {
			t.Errorf("expected ErrorReason, got %s", result.Reason)
		}
	})

	t.Run("string evaluation without config returns error", func(t *testing.T) {
		result := provider.StringEvaluation(ctx, "string-flag", "default", flatCtx)
		if result.Reason != openfeature.ErrorReason {
			t.Errorf("expected ErrorReason, got %s", result.Reason)
		}
	})
}

func TestProviderConfigurationUpdate(t *testing.T) {
	provider := newDatadogProvider(ProviderConfig{})
	cleanupProvider(t, provider)

	// Initially no config
	if provider.getConfiguration() != nil {
		t.Error("expected nil configuration initially")
	}

	// Update config
	config := createTestConfig()
	provider.updateConfiguration(config)

	// Verify config was updated
	if provider.getConfiguration() == nil {
		t.Error("expected configuration to be set")
	}

	if provider.getConfiguration().Environment.Name != "test" {
		t.Errorf("expected environment 'test', got %q", provider.getConfiguration().Environment.Name)
	}
}

func TestConcurrentEvaluations(t *testing.T) {
	provider := newDatadogProvider(ProviderConfig{})
	cleanupProvider(t, provider)
	config := createTestConfig()
	provider.updateConfiguration(config)

	ctx := context.Background()
	flatCtx := openfeature.FlattenedContext{
		"targetingKey": "user-123",
		"country":      "US",
	}

	// Run multiple concurrent evaluations
	done := make(chan bool)
	for range 10 {
		go func() {
			result := provider.BooleanEvaluation(ctx, "bool-flag", false, flatCtx)
			if result.Value != true {
				t.Errorf("expected true, got %v", result.Value)
			}
			done <- true
		}()
	}

	// Wait for all goroutines
	for range 10 {
		<-done
	}
}

func TestSetProviderWithContextAndWaitTimeout(t *testing.T) {
	openfeature.Shutdown()
	t.Cleanup(openfeature.Shutdown)

	// Create a provider that doesn't have configuration loaded
	// This will cause InitWithContext to wait for configuration
	provider := newDatadogProvider(ProviderConfig{})
	cleanupProvider(t, provider)

	// Use a very short timeout context (50ms)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	err := openfeature.SetProviderWithContextAndWait(ctx, provider)
	if err == nil {
		t.Fatal("expected initialization timeout to report the provider as not ready")
	}
	if state := openfeature.NewDefaultClient().State(); state == openfeature.ReadyState {
		t.Error("provider must not be READY before receiving configuration")
	}
}

func TestInitWithContext_DeliveryErrFailsImmediately(t *testing.T) {
	provider := newDatadogProvider(ProviderConfig{})
	cleanupProvider(t, provider)
	provider.mu.Lock()
	provider.deliveryErr = errors.New("no delivery source could be started")
	provider.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	start := time.Now()
	err := provider.InitWithContext(ctx, openfeature.EvaluationContext{})
	elapsed := time.Since(start)

	var initErr *openfeature.ProviderInitError
	if !errors.As(err, &initErr) {
		t.Fatalf("expected *openfeature.ProviderInitError, got: %v", err)
	}
	if initErr.ErrorCode != openfeature.ProviderNotReadyCode {
		t.Errorf("expected ProviderNotReadyCode, got: %v", initErr.ErrorCode)
	}
	if elapsed >= time.Second {
		t.Errorf("a permanent delivery failure must fail immediately, not wait out the timeout; took %v", elapsed)
	}
}

func TestInitWithContext_ShutdownDuringWaitReturnsPromptly(t *testing.T) {
	provider := newDatadogProvider(ProviderConfig{})
	cleanupProvider(t, provider)

	go func() {
		time.Sleep(20 * time.Millisecond)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = provider.ShutdownWithContext(ctx)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	start := time.Now()
	err := provider.InitWithContext(ctx, openfeature.EvaluationContext{})
	elapsed := time.Since(start)

	var initErr *openfeature.ProviderInitError
	if !errors.As(err, &initErr) || initErr.ErrorCode != openfeature.ProviderFatalCode {
		t.Errorf("expected a ProviderInitError with ProviderFatalCode (configuration will never arrive), got: %v", err)
	}
	if elapsed >= time.Second {
		t.Errorf("Init must return promptly once Shutdown runs, not wait out its own timeout; took %v", elapsed)
	}
}

func TestInitWithContext_LateConfigurationStillBecomesReady(t *testing.T) {
	provider := newDatadogProvider(ProviderConfig{})
	cleanupProvider(t, provider)

	// Init gives up on its deadline while delivery is still running. It reports
	// not ready, but the provider must still pick up a later configuration.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	err := provider.InitWithContext(ctx, openfeature.EvaluationContext{})
	var initErr *openfeature.ProviderInitError
	if !errors.As(err, &initErr) || initErr.ErrorCode != openfeature.ProviderNotReadyCode {
		t.Fatalf("expected a ProviderInitError with ProviderNotReadyCode, got: %v", err)
	}
	if provider.getConfiguration() != nil {
		t.Fatal("no configuration should be stored yet")
	}

	// The configuration arrives late, after Init already returned.
	provider.updateConfiguration(createTestConfig())

	if provider.getConfiguration() == nil {
		t.Error("a configuration arriving after Init's deadline must still be stored")
	}

	event := drainEvent(t, provider.EventChannel())
	if event.EventType != openfeature.ProviderReady {
		t.Errorf("expected ProviderReady for the late configuration, got %v", event.EventType)
	}

	provider.mu.RLock()
	ready := provider.ready
	provider.mu.RUnlock()
	if !ready {
		t.Error("the late configuration must promote the provider to ready")
	}

	// The periodic writers must be started by that late configuration too,
	// otherwise they would never flush for the rest of the process.
	provider.mu.RLock()
	writersStarted := provider.writersStarted
	provider.mu.RUnlock()
	if !writersStarted {
		t.Error("the late configuration must also start the periodic writers")
	}

	// Evaluation works, which is the user-visible point of all this.
	result := provider.BooleanEvaluation(context.Background(), "bool-flag", false, openfeature.FlattenedContext{
		"targetingKey": "user-123",
		"country":      "US",
	})
	if result.Value != true {
		t.Errorf("evaluation must succeed once the late configuration is applied, got %v (reason %s)", result.Value, result.Reason)
	}
}

// runWithDeadline runs fn in a goroutine and fails the test if fn does not
// return within timeout, rather than hanging the test process forever. This
// guards the two regression tests below against a reintroduced deadlock in
// waitForConfigurationUpdate: a plain call could hang indefinitely instead of
// failing.
func runWithDeadline(t *testing.T, timeout time.Duration, fn func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- fn() }()
	select {
	case err := <-done:
		return err
	case <-time.After(timeout):
		t.Fatalf("function did not return within %s; likely deadlocked", timeout)
		return nil // unreachable: t.Fatalf stops this goroutine via runtime.Goexit
	}
}

// assertInitCanceledError pins the contract for an explicitly cancelled Init:
// a not-ready init error, so the SDK never reports success for a provider that
// never received configuration.
func assertInitCanceledError(t *testing.T, err error) {
	t.Helper()

	var initErr *openfeature.ProviderInitError
	if !errors.As(err, &initErr) {
		t.Fatalf("expected *openfeature.ProviderInitError, got: %v", err)
	}
	if initErr.ErrorCode != openfeature.ProviderNotReadyCode {
		t.Errorf("expected %s, got: %s", openfeature.ProviderNotReadyCode, initErr.ErrorCode)
	}
}

// TestInitWithContext_AlreadyCancelled pins a regression: InitWithContext
// must return promptly with an init error when ctx is already cancelled
// before the call, rather than deadlocking. The prior waitForConfigurationUpdate
// unlocked p.mu unconditionally on return via defer, including on the
// already-cancelled path where it had never unlocked p.mu at all, so the
// deferred lock call would try to lock a mutex this same goroutine already
// held.
func TestInitWithContext_AlreadyCancelled(t *testing.T) {
	provider := newDatadogProvider(ProviderConfig{})
	cleanupProvider(t, provider)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancelled before InitWithContext ever sees it

	err := runWithDeadline(t, 2*time.Second, func() error {
		return provider.InitWithContext(ctx, openfeature.EvaluationContext{})
	})

	assertInitCanceledError(t, err)
}

// TestInitWithContext_CancelledDuringWait pins the same contract as
// TestInitWithContext_AlreadyCancelled, but for cancellation arriving while
// InitWithContext is already blocked waiting for configuration, rather than
// before the call.
func TestInitWithContext_CancelledDuringWait(t *testing.T) {
	provider := newDatadogProvider(ProviderConfig{})
	cleanupProvider(t, provider)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	errCh := make(chan error, 1)
	go func() {
		errCh <- provider.InitWithContext(ctx, openfeature.EvaluationContext{})
	}()

	time.Sleep(20 * time.Millisecond) // let InitWithContext reach its wait
	cancel()

	select {
	case err := <-errCh:
		assertInitCanceledError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("InitWithContext did not return after cancellation; likely deadlocked")
	}
}

// TestInitWithContext_LateConfigurationAfterCancelStillBecomesReady is the
// cancellation counterpart of TestInitWithContext_LateConfigurationStillBecomesReady.
// Cancelling Init hands the first ready event back to the provider, so a
// configuration arriving afterwards must emit ProviderReady itself rather than
// leaving the SDK stuck in a not-ready state.
func TestInitWithContext_LateConfigurationAfterCancelStillBecomesReady(t *testing.T) {
	provider := newDatadogProvider(ProviderConfig{})
	cleanupProvider(t, provider)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := runWithDeadline(t, 2*time.Second, func() error {
		return provider.InitWithContext(ctx, openfeature.EvaluationContext{})
	})
	assertInitCanceledError(t, err)

	if provider.getConfiguration() != nil {
		t.Fatal("no configuration should be stored yet")
	}

	provider.updateConfiguration(createTestConfig())

	event := drainEvent(t, provider.EventChannel())
	if event.EventType != openfeature.ProviderReady {
		t.Errorf("expected ProviderReady for the configuration arriving after cancellation, got %v", event.EventType)
	}

	provider.mu.RLock()
	ready := provider.ready
	provider.mu.RUnlock()
	if !ready {
		t.Error("a configuration arriving after cancellation must promote the provider to ready")
	}
}

// TestInitWithContext_ConfigurationArrivesDuringWait pins that a real
// configuration update still wakes a blocked InitWithContext, guarding
// against a fix that stops missing cancellation but breaks the success path
// instead (for example, by waiting on a channel nothing ever closes).
func TestInitWithContext_ConfigurationArrivesDuringWait(t *testing.T) {
	provider := newDatadogProvider(ProviderConfig{})
	cleanupProvider(t, provider)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- provider.InitWithContext(ctx, openfeature.EvaluationContext{})
	}()

	time.Sleep(20 * time.Millisecond) // let InitWithContext reach its wait
	provider.updateConfiguration(createTestConfig())

	select {
	case err := <-errCh:
		if err != nil {
			t.Errorf("expected no error, got: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("InitWithContext did not return after configuration update; likely deadlocked")
	}
}

func TestSetProviderWithContextAndWaitSuccess(t *testing.T) {
	// Create a provider and set up its configuration immediately
	provider := newDatadogProvider(ProviderConfig{})
	cleanupProvider(t, provider)
	config := createTestConfig()
	provider.updateConfiguration(config)

	// Use a reasonable timeout context
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Set the provider with context and wait - should succeed quickly
	err := openfeature.SetProviderWithContextAndWait(ctx, provider)

	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}

	// Verify the provider was set by doing a flag evaluation
	client := openfeature.NewClient("test-client")
	evalCtx := openfeature.NewEvaluationContext("user-123", map[string]any{
		"country": "US",
	})
	result, err := client.BooleanValue(context.Background(), "bool-flag", false, evalCtx)

	if err != nil {
		t.Fatalf("flag evaluation failed: %v", err)
	}

	if result != true {
		t.Errorf("expected flag evaluation to return true, got %v", result)
	}

	t.Log("Successfully set provider with context and performed flag evaluation")
}

func TestShutdownWithContextTimeout(t *testing.T) {
	// Create and configure a provider
	provider := newDatadogProvider(ProviderConfig{})
	cleanupProvider(t, provider)
	config := createTestConfig()
	provider.updateConfiguration(config)

	// Use a very short timeout context for shutdown (1ms)
	// This tests the timeout behavior of ShutdownWithContext
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Millisecond)
	defer cancel()

	// Try to shutdown with context - should respect the timeout
	err := provider.ShutdownWithContext(ctx)

	// For test providers without remote config, we expect a specific error
	// The key is that the method respects the context and doesn't hang
	if err != nil {
		t.Logf("Shutdown returned error: %v", err)

		// We expect either a timeout error OR a remote config error (both are valid)
		// The important thing is that the method doesn't hang and respects context
		if errors.Is(err, context.DeadlineExceeded) {
			t.Log("Got expected timeout error")
		} else if err.Error() == "failed to unregister OpenFeature product: remote config client not started" {
			t.Log("Got expected remote config error (test provider has no remote config)")
		} else {
			t.Errorf("unexpected error type: %v", err)
		}
	} else {
		t.Log("Shutdown completed within timeout")
	}
}

func TestShutdownWithContextSuccess(t *testing.T) {
	// Create and configure a provider
	provider := newDatadogProvider(ProviderConfig{})
	cleanupProvider(t, provider)
	config := createTestConfig()
	provider.updateConfiguration(config)

	// Use a reasonable timeout context for shutdown
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Shutdown with adequate timeout
	err := provider.ShutdownWithContext(ctx)

	// For test providers without remote config, we expect a specific error
	// but the shutdown should complete without timing out
	if err != nil {
		if err.Error() == "failed to unregister OpenFeature product: remote config client not started" {
			t.Log("Got expected remote config error (test provider has no remote config client)")
		} else {
			t.Errorf("unexpected error: %v", err)
		}
	} else {
		t.Log("Shutdown completed successfully")
	}
}
