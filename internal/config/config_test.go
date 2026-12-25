// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025 Datadog, Inc.

package config

import (
	"cmp"
	"net/url"
	"os"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/internal/civisibility/constants"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
	"github.com/DataDog/dd-trace-go/v2/internal/samplingrules"
	"github.com/DataDog/dd-trace-go/v2/internal/telemetry"
	"github.com/DataDog/dd-trace-go/v2/internal/telemetry/telemetrytest"
)

func TestGet(t *testing.T) {
	t.Run("returns non-nil config", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		cfg := Get()
		assert.NotNil(t, cfg, "Get() should never return nil")
	})

	t.Run("singleton behavior - returns same instance", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		cfg1 := Get()
		cfg2 := Get()
		cfg3 := Get()

		// All calls should return the same instance
		assert.Same(t, cfg1, cfg2, "First and second Get() calls should return the same instance")
		assert.Same(t, cfg1, cfg3, "First and third Get() calls should return the same instance")
	})

	t.Run("fresh config flag forces new instance", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		// Get the first instance
		cfg1 := Get()
		require.NotNil(t, cfg1)

		// Enable fresh config to allow us to create new instances
		SetUseFreshConfig(true)

		// Get should now return a new instance
		cfg2 := Get()
		require.NotNil(t, cfg2)
		assert.NotSame(t, cfg1, cfg2, "With useFreshConfig=true, Get() should return a new instance")

		// Another call with useFreshConfig still true should return another new instance
		cfg3 := Get()
		require.NotNil(t, cfg3)
		assert.NotSame(t, cfg2, cfg3, "With useFreshConfig=true, each Get() call should return a new instance")

		// Disable fresh config to allow us to cache the same instance
		SetUseFreshConfig(false)

		// Now it should cache the same instance
		cfg4 := Get()
		cfg5 := Get()
		assert.Same(t, cfg4, cfg5, "With useFreshConfig=false, Get() should cache the same instance")
	})

	t.Run("GetNew forces new instance", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		// Get the first instance
		cfg1 := Get()
		require.NotNil(t, cfg1)

		// Get should return the same instance
		cfg2 := Get()
		require.NotNil(t, cfg2)
		assert.Same(t, cfg1, cfg2, "Get() should return the same instance")

		// CreateNew should return a new instance
		cfg3 := CreateNew()
		require.NotNil(t, cfg3)
		assert.NotSame(t, cfg2, cfg3, "CreateNew() should return a new instance")

		// Now it should cache the same instance
		cfg4 := Get()
		assert.Same(t, cfg3, cfg4, "Get() should return the same instance")
		assert.NotSame(t, cfg1, cfg4, "Get() should not return the same instance as the first one")
	})

	t.Run("concurrent access is safe", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		const numGoroutines = 100
		var wg sync.WaitGroup
		wg.Add(numGoroutines)

		// All goroutines should get a non-nil config
		configs := make([]*Config, numGoroutines)

		for i := range numGoroutines {
			go func(j int) {
				defer wg.Done()
				configs[j] = Get()
			}(i)
		}

		wg.Wait()

		// All configs should be non-nil
		for i, cfg := range configs {
			assert.NotNil(t, cfg, "Config at index %d should not be nil", i)
		}

		// All configs should be the same instance (singleton)
		firstConfig := configs[0]
		for i, cfg := range configs[1:] {
			assert.Same(t, firstConfig, cfg, "Config at index %d should be the same instance", i+1)
		}
	})

	t.Run("concurrent access with fresh config", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		// Enable fresh config to allow us to create new instances
		SetUseFreshConfig(true)

		const numGoroutines = 50
		var wg sync.WaitGroup
		wg.Add(numGoroutines)

		// Track if we get different instances (which is expected with useFreshConfig=true)
		var uniqueInstances sync.Map
		var configCount atomic.Int32

		for range numGoroutines {
			go func() {
				defer wg.Done()
				cfg := Get()
				require.NotNil(t, cfg, "Get() should not return nil even under concurrent access")

				// Track unique instances
				if _, loaded := uniqueInstances.LoadOrStore(cfg, true); !loaded {
					configCount.Add(1)
				}
			}()
		}

		wg.Wait()

		// With useFreshConfig=true, we should get multiple different instances
		count := configCount.Load()
		assert.Greater(t, count, int32(1), "With useFreshConfig=true, should get multiple different instances")
	})

	t.Run("config is properly initialized with values", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		// Set an environment variable to ensure it's loaded
		t.Setenv("DD_TRACE_DEBUG", "true")

		cfg := Get()
		require.NotNil(t, cfg)

		// Verify that config values are accessible (using the Debug() method)
		debug := cfg.Debug()
		assert.True(t, debug, "Config should have loaded DD_TRACE_DEBUG=true")
	})

	t.Run("Setter methods update config and maintain thread-safety", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		cfg := Get()
		require.NotNil(t, cfg)

		initialDebug := cfg.Debug()
		cfg.SetDebug(!initialDebug, "test")
		assert.Equal(t, !initialDebug, cfg.Debug(), "Debug setting should have changed")

		// Verify concurrent reads don't panic
		const numReaders = 100
		var wg sync.WaitGroup
		wg.Add(numReaders)

		for range numReaders {
			go func() {
				defer wg.Done()
				_ = cfg.Debug()
			}()
		}

		wg.Wait()
	})

	t.Run("SetDebug concurrent with reads is safe", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		cfg := Get()
		require.NotNil(t, cfg)

		var wg sync.WaitGroup
		const numOperations = 100

		// Start readers
		wg.Add(numOperations)
		for range numOperations {
			go func() {
				defer wg.Done()
				_ = cfg.Debug()
			}()
		}

		// Start writers
		wg.Add(numOperations)
		for i := range numOperations {
			go func(val bool) {
				defer wg.Done()
				cfg.SetDebug(val, "test")
			}(i%2 == 0)
		}

		wg.Wait()

		// Should not panic and should have a valid boolean value
		finalDebug := cfg.Debug()
		assert.IsType(t, true, finalDebug)
	})
}

// settersWithoutTelemetry lists Set methods that don't report telemetry.
// Add your setter here with a reason if telemetry reporting is not needed.
var settersWithoutTelemetry = map[string]string{
	"SetLogToStdout":      "not user-configurable",
	"SetIsLambdaFunction": "not user-configurable",
}

// specialCaseSetters handles setters with non-standard signatures.
// Add here if signature is not: SetX(value T, origin telemetry.Origin)
var specialCaseSetters = map[string]func(*Config, telemetry.Origin){
	"SetServiceMapping": func(c *Config, origin telemetry.Origin) {
		c.SetServiceMapping("from-service", "to-service", origin)
	},
	"SetPeerServiceMappings": func(c *Config, origin telemetry.Origin) {
		c.SetPeerServiceMappings(map[string]string{"old": "new"}, origin)
	},
	"SetPeerServiceMapping": func(c *Config, origin telemetry.Origin) {
		c.SetPeerServiceMapping("old-peer", "new-peer", origin)
	},
	"SetTraceSamplingRules": func(c *Config, origin telemetry.Origin) {
		c.SetTraceSamplingRules([]samplingrules.SamplingRule{}, origin)
	},
	"SetSpanSamplingRules": func(c *Config, origin telemetry.Origin) {
		c.SetSpanSamplingRules([]samplingrules.SamplingRule{}, origin)
	},
	"SetGlobalTag": func(c *Config, origin telemetry.Origin) {
		c.SetGlobalTag("tag-key", "tag-value", origin)
	},
}

// TestAllSettersReportTelemetry verifies Set* methods report telemetry with seqID > defaultSeqID.
// If this fails: call reportTelemetry() in your setter, OR add to settersWithoutTelemetry, OR add to specialCaseSetters.
func TestAllSettersReportTelemetry(t *testing.T) {
	// Get all methods on *Config
	configType := reflect.TypeFor[*Config]()

	for method := range configType.Methods() {
		// Capture method
		methodName := method.Name

		// Skip if not a Set method
		if len(methodName) < 3 || methodName[:3] != "Set" {
			continue
		}

		// Skip if in exclusion list
		if reason, excluded := settersWithoutTelemetry[methodName]; excluded {
			t.Logf("Skipping %s: %s", methodName, reason)
			continue
		}

		t.Run(methodName, func(t *testing.T) {
			resetGlobalState()
			defer resetGlobalState()

			// Mock telemetry client
			telemetryClient := new(telemetrytest.MockClient)
			telemetryClient.On("RegisterAppConfigs", mock.Anything).Return().Maybe()
			defer telemetry.MockClient(telemetryClient)()

			cfg := Get()
			testOrigin := telemetry.OriginCode

			// Check if this is a special case
			if callFunc, isSpecial := specialCaseSetters[methodName]; isSpecial {
				callFunc(cfg, testOrigin)
			} else {
				// Try to call the method generically
				callSetter(t, cfg, method, testOrigin)
			}

			// Verify telemetry was reported with seqID > defaultSeqID
			foundTelemetry := false
			for _, call := range telemetryClient.Calls {
				if call.Method == "RegisterAppConfigs" {
					if len(call.Arguments) > 0 {
						if configs, ok := call.Arguments[0].([]telemetry.Configuration); ok && len(configs) > 0 {
							config := configs[0]
							if config.Origin == testOrigin {
								foundTelemetry = true
								break
							}
						}
					}
				}
			}

			assert.True(t, foundTelemetry,
				"%s: no telemetry with origin=%v. Fix: call configtelemetry.Report() OR add to settersWithoutTelemetry/specialCaseSetters",
				methodName, testOrigin)
		})
	}
}

// callSetter attempts to call a setter method with appropriate test values.
// It finds the telemetry.Origin parameter by type and fills all other parameters
// with test values via getTestValueForType.
func callSetter(t *testing.T, cfg *Config, method reflect.Method, origin telemetry.Origin) {
	methodType := method.Type

	if methodType.NumIn() < 3 {
		t.Fatalf("%s: expected ≥3 params (receiver, value, origin), got %d. Add to specialCaseSetters if non-standard.",
			method.Name, methodType.NumIn())
	}

	originType := reflect.TypeFor[telemetry.Origin]()
	originIdx := -1
	for i := 1; i < methodType.NumIn(); i++ {
		if methodType.In(i) == originType {
			originIdx = i
			break
		}
	}
	if originIdx == -1 {
		t.Fatalf("%s: no telemetry.Origin param found. Add to specialCaseSetters if non-standard.", method.Name)
	}

	numParams := methodType.NumIn()
	if methodType.IsVariadic() {
		numParams--
	}

	args := []reflect.Value{reflect.ValueOf(cfg)}
	for i := 1; i < numParams; i++ {
		if i == originIdx {
			args = append(args, reflect.ValueOf(origin))
		} else {
			paramType := methodType.In(i)
			testValue := getTestValueForType(paramType)
			args = append(args, reflect.ValueOf(testValue).Convert(paramType))
		}
	}

	method.Func.Call(args)
}

// getTestValueForType generates appropriate test values based on parameter type.
// Add support for new types here as setters with new parameter types are added.
func getTestValueForType(t reflect.Type) any {
	// Check for specific named types first (before kind checks)
	if t == reflect.TypeFor[time.Duration]() {
		return 10 * time.Second
	}
	if t == reflect.TypeFor[*url.URL]() {
		return &url.URL{Scheme: "http", Host: "test-agent:8126"}
	}
	// Optional tri-state bools (e.g. SetLLMObsAgentlessEnabled).
	if t.Kind() == reflect.Pointer && t.Elem().Kind() == reflect.Bool {
		b := true
		return &b
	}

	// Then check by kind
	switch t.Kind() {
	case reflect.Bool:
		return true
	case reflect.String:
		return "test-value"
	case reflect.Int:
		return 42
	case reflect.Float64:
		return 0.75
	case reflect.Slice:
		if t.Elem().Kind() == reflect.String {
			return []string{"feature1", "feature2"}
		}
	}

	panic("getTestValueForType: unsupported parameter type: " + t.String() +
		". Add support for this type in getTestValueForType() or add your setter to specialCaseSetters.")
}

// initialLogLevel is restored by resetGlobalState, since loading the config
// applies its log threshold globally.
var initialLogLevel = log.GetLevel()

// resetGlobalState resets all global singleton state for testing
func resetGlobalState() {
	mu = sync.Mutex{}
	instance = nil
	useFreshConfig = false
	log.SetLevel(initialLogLevel)
}

func TestStatsAdditionalTagsExperimentalGate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		gate    string
		want    []string
		wantOn  bool
		wantNil bool
	}{
		{name: "unset", wantNil: true},
		{name: "false", gate: "false", wantNil: true},
		{name: "true", gate: "true", want: []string{"region", "tenant_id"}, wantOn: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetGlobalState()
			defer resetGlobalState()

			t.Setenv("DD_TRACE_STATS_ADDITIONAL_TAGS", "region,tenant_id")
			if tc.gate != "" {
				t.Setenv("DD_TRACE_EXPERIMENTAL_FEATURES_ENABLED", tc.gate)
			}

			cfg := Get()
			require.NotNil(t, cfg)
			assert.Equal(t, tc.wantOn, cfg.ExperimentalFeaturesEnabled())
			if tc.wantNil {
				assert.Nil(t, cfg.StatsAdditionalTags())
				return
			}
			assert.Equal(t, tc.want, cfg.StatsAdditionalTags())
		})
	}
}

func TestStatsAdditionalTagsKeyCap(t *testing.T) {
	// 9 inputs, 1 duplicate (alpha) → 8 unique by input order.
	// First 6 kept: zeta, alpha, beta, eta, delta, gamma. Dropped: theta, epsilon.
	// Kept keys are then sorted for stable emission.
	input := []string{"zeta", "alpha", "beta", "alpha", "eta", "delta", "gamma", "theta", "epsilon"}
	want := []string{"alpha", "beta", "delta", "eta", "gamma", "zeta"}
	wantDropped := "dropping configured tag keys: theta,epsilon"

	t.Run("env", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("DD_TRACE_EXPERIMENTAL_FEATURES_ENABLED", "true")
		t.Setenv("DD_TRACE_STATS_ADDITIONAL_TAGS", strings.Join(input, ","))
		tp := new(log.RecordLogger)
		defer log.UseLogger(tp)()

		cfg := Get()
		require.NotNil(t, cfg)
		assert.Equal(t, want, cfg.StatsAdditionalTags())
		assert.Contains(t, strings.Join(tp.Logs(), "\n"), wantDropped)
	})

	t.Run("setter", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("DD_TRACE_EXPERIMENTAL_FEATURES_ENABLED", "true")
		tp := new(log.RecordLogger)
		defer log.UseLogger(tp)()

		cfg := Get()
		require.NotNil(t, cfg)
		cfg.SetStatsAdditionalTags(input, telemetry.OriginCode)
		assert.Equal(t, want, cfg.StatsAdditionalTags())
		assert.Contains(t, strings.Join(tp.Logs(), "\n"), wantDropped)
	})
}

func TestStatsAdditionalTagsCardinalityLimit(t *testing.T) {
	for _, tc := range []struct {
		name     string
		envValue string
		want     int
		wantWarn bool
	}{
		{name: "default", want: defaultStatsAdditionalTagsCardinalityLimit},
		{name: "valid", envValue: "42", want: 42},
		{name: "zero", envValue: "0", want: defaultStatsAdditionalTagsCardinalityLimit, wantWarn: true},
		{name: "negative", envValue: "-1", want: defaultStatsAdditionalTagsCardinalityLimit, wantWarn: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetGlobalState()
			defer resetGlobalState()

			if tc.envValue != "" {
				t.Setenv("DD_TRACE_STATS_ADDITIONAL_TAGS_CARDINALITY_LIMIT", tc.envValue)
			}
			tp := new(log.RecordLogger)
			defer log.UseLogger(tp)()

			cfg := Get()
			require.NotNil(t, cfg)
			assert.Equal(t, tc.want, cfg.StatsAdditionalTagsCardinalityLimit())
			logs := strings.Join(tp.Logs(), "\n")
			if tc.wantWarn {
				assert.Contains(t, logs, "ignoring DD_TRACE_STATS_ADDITIONAL_TAGS_CARDINALITY_LIMIT: non-positive value")
				return
			}
			assert.Empty(t, logs)
		})
	}
}

func TestDataStreamsIntakeBufferSize(t *testing.T) {
	for _, tc := range []struct {
		name     string
		envValue string
		want     int
		wantWarn bool
	}{
		{name: "default", want: defaultDataStreamsIntakeBufferSize},
		{name: "valid", envValue: "42", want: 42},
		{name: "zero", envValue: "0", want: defaultDataStreamsIntakeBufferSize, wantWarn: true},
		{name: "negative", envValue: "-1", want: defaultDataStreamsIntakeBufferSize, wantWarn: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetGlobalState()
			defer resetGlobalState()

			if tc.envValue != "" {
				t.Setenv("DD_DATA_STREAMS_INTAKE_BUFFER_SIZE", tc.envValue)
			}
			tp := new(log.RecordLogger)
			defer log.UseLogger(tp)()

			cfg := Get()
			require.NotNil(t, cfg)
			assert.Equal(t, tc.want, cfg.DataStreamsIntakeBufferSize())
			logs := strings.Join(tp.Logs(), "\n")
			if tc.wantWarn {
				assert.Contains(t, logs, "datastreams: ignoring non-positive intake buffer size")
				return
			}
			assert.Empty(t, logs)
		})
	}
}

func TestSetDataStreamsIntakeBufferSize(t *testing.T) {
	resetGlobalState()
	defer resetGlobalState()

	tp := new(log.RecordLogger)
	defer log.UseLogger(tp)()

	cfg := Get()
	require.NotNil(t, cfg)
	cfg.SetDataStreamsIntakeBufferSize(500, telemetry.OriginCode)
	assert.Equal(t, 500, cfg.DataStreamsIntakeBufferSize())

	cfg.SetDataStreamsIntakeBufferSize(0, telemetry.OriginCode)
	assert.Equal(t, 500, cfg.DataStreamsIntakeBufferSize())
	assert.Contains(t, strings.Join(tp.Logs(), "\n"), "datastreams: ignoring non-positive intake buffer size")
}

func TestSetFeatureFlagsIgnoresBlankFlags(t *testing.T) {
	rec := new(telemetrytest.RecordClient)
	defer telemetry.MockClient(rec)()

	cfg := &Config{}
	cfg.SetFeatureFlags([]string{"", " ", "\t\n", "\u2003"}, telemetry.OriginCode)
	assert.Empty(t, cfg.FeatureFlags())
	assert.False(t, cfg.HasFeature(""))
	telemetrytest.CheckConfig(t, rec.Configuration, "DD_TRACE_FEATURES", "")
}

func TestSetFeatureFlagsReportsFullList(t *testing.T) {
	resetGlobalState()
	defer resetGlobalState()

	rec := new(telemetrytest.RecordClient)
	defer telemetry.MockClient(rec)()

	cfg := Get()
	require.NotNil(t, cfg)

	cfg.SetFeatureFlags([]string{" b ", "a", "", " \t\n"}, telemetry.OriginCode)
	cfg.SetFeatureFlags([]string{"c", "a", ""}, telemetry.OriginCode)
	assert.Equal(t, map[string]struct{}{"a": {}, "b": {}, "c": {}}, cfg.FeatureFlags())

	var (
		found bool
		got   telemetry.Configuration
	)
	for _, c := range slices.Backward(rec.Configuration) {
		if c.Name == "DD_TRACE_FEATURES" && c.Origin == telemetry.OriginCode {
			found = true
			got = c
			break
		}
	}
	require.True(t, found, "expected telemetry to include DD_TRACE_FEATURES with OriginCode")
	require.IsType(t, "", got.Value)
	parts := strings.Split(got.Value.(string), ",")
	sort.Strings(parts)
	assert.Equal(t, []string{"a", "b", "c"}, parts)
}

func TestSetServiceMappingReportsFullList(t *testing.T) {
	resetGlobalState()
	defer resetGlobalState()

	rec := new(telemetrytest.RecordClient)
	defer telemetry.MockClient(rec)()

	cfg := Get()
	require.NotNil(t, cfg)

	cfg.SetServiceMapping("b", "2", telemetry.OriginCode)
	cfg.SetServiceMapping("a", "1", telemetry.OriginCode)
	cfg.SetServiceMapping("a", "3", telemetry.OriginCode) // update existing

	var (
		found bool
		got   telemetry.Configuration
	)
	for _, c := range slices.Backward(rec.Configuration) {
		if c.Name == "DD_SERVICE_MAPPING" && c.Origin == telemetry.OriginCode {
			found = true
			got = c
			break
		}
	}
	require.True(t, found, "expected telemetry to include DD_SERVICE_MAPPING with OriginCode")
	require.IsType(t, "", got.Value)
	parts := strings.Split(got.Value.(string), ",")
	sort.Strings(parts)
	assert.Equal(t, []string{"a:3", "b:2"}, parts)
}

func TestOTLPTraceURLResolution(t *testing.T) {
	t.Run("default OTLP port from agent host", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		cfg := Get()
		require.NotNil(t, cfg)

		assert.Contains(t, cfg.OTLPTraceURL(), ":4318/v1/traces")
	})

	t.Run("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT overrides", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "http://collector:4318/v1/traces")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.Equal(t, "http://collector:4318/v1/traces", cfg.OTLPTraceURL())
	})

	t.Run("uses agent host when no OTLP endpoint configured", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("DD_AGENT_HOST", "custom-agent")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.Equal(t, "http://custom-agent:4318/v1/traces", cfg.OTLPTraceURL())
	})

	for _, invalid := range []string{"grpc://collector:4317", "collector:4318/v1/traces"} {
		t.Run("invalid endpoints fall back to the agent host/"+invalid, func(t *testing.T) {
			resetGlobalState()
			defer resetGlobalState()

			t.Setenv("DD_AGENT_HOST", "custom-agent")
			t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", invalid)
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", invalid)

			cfg := Get()
			require.NotNil(t, cfg)

			assert.Equal(t, "http://custom-agent:4318/v1/traces", cfg.OTLPTraceURL())
		})
	}

	t.Run("OTEL_EXPORTER_OTLP_ENDPOINT used when traces-specific one is unset", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://collector:4318")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.Equal(t, "http://collector:4318/v1/traces", cfg.OTLPTraceURL())
	})

	t.Run("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT takes priority over OTEL_EXPORTER_OTLP_ENDPOINT", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "http://traces-collector:4318/v1/traces")
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://general-collector:4318")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.Equal(t, "http://traces-collector:4318/v1/traces", cfg.OTLPTraceURL())
	})

	t.Run("traces endpoint wins when the generic endpoint is invalid", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "http://traces-collector:4318/v1/traces")
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "grpc://general-collector:4317")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.Equal(t, "http://traces-collector:4318/v1/traces", cfg.OTLPTraceURL())
	})

	t.Run("independent OTLP export does not follow programmatic agent URL", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()
		t.Setenv("OTEL_TRACES_EXPORTER", "otlp")

		cfg := Get()
		original := cfg.OTLPTraceURL()
		cfg.SetAgentURL(&url.URL{Scheme: "http", Host: "custom-agent:8126"}, OriginCode)

		assert.Equal(t, original, cfg.OTLPTraceURL())
	})

	t.Run("semantic OTLP export follows resolved agent URL", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()
		t.Setenv("DD_TRACE_OTEL_SEMANTICS_ENABLED", "true")

		cfg := Get()
		original := cfg.OTLPTraceURL()
		cfg.SetAgentURL(&url.URL{Scheme: "http", Host: "custom-agent:8126"}, OriginCode)
		assert.Equal(t, original, cfg.OTLPTraceURL())

		cfg.ResolveOTelSemanticsConfig()
		assert.Equal(t, "http://custom-agent:4318/v1/traces", cfg.OTLPTraceURL())
	})

	t.Run("semantic OTLP export keeps a user-provided generic endpoint", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()
		t.Setenv("DD_TRACE_OTEL_SEMANTICS_ENABLED", "true")
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://collector:4318")

		cfg := Get()
		cfg.SetAgentURL(&url.URL{Scheme: "http", Host: "custom-agent:8126"}, OriginCode)
		cfg.ResolveOTelSemanticsConfig()

		assert.Equal(t, "http://collector:4318/v1/traces", cfg.OTLPTraceURL())
	})
}

func TestOTLPTraceHeaders(t *testing.T) {
	t.Run("always populated with at least Content-Type", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		cfg := Get()
		require.NotNil(t, cfg)

		headers := cfg.OTLPTraceHeaders()
		require.NotNil(t, headers)
		assert.Equal(t, OTLPContentTypeHeader, headers["Content-Type"])
		assert.Len(t, headers, 1)
	})

	t.Run("OTEL_EXPORTER_OTLP_TRACES_HEADERS parsed into map", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_HEADERS", "api-key=secret,x-custom=value")

		cfg := Get()
		require.NotNil(t, cfg)

		headers := cfg.OTLPTraceHeaders()
		assert.Equal(t, "secret", headers["api-key"])
		assert.Equal(t, "value", headers["x-custom"])
		assert.Equal(t, OTLPContentTypeHeader, headers["Content-Type"])
	})

	t.Run("generic OTEL_EXPORTER_OTLP_HEADERS used as fallback", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "api-key=generic-key,x-tenant=acme")

		cfg := Get()
		require.NotNil(t, cfg)

		headers := cfg.OTLPTraceHeaders()
		assert.Equal(t, "generic-key", headers["api-key"])
		assert.Equal(t, "acme", headers["x-tenant"])
		assert.Equal(t, OTLPContentTypeHeader, headers["Content-Type"])
	})

	t.Run("OTEL_EXPORTER_OTLP_TRACES_HEADERS replace generic headers", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "x-generic=old,authorization=generic")
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_HEADERS", "authorization=signal")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.Equal(t, map[string]string{
			"authorization": "signal",
			"Content-Type":  OTLPContentTypeHeader,
		}, cfg.OTLPTraceHeaders())
	})

	t.Run("generic headers used when OTEL_EXPORTER_OTLP_TRACES_HEADERS has no usable entry", func(t *testing.T) {
		for _, tracesHeaders := range []string{"", "invalid=bad%"} {
			t.Run(tracesHeaders, func(t *testing.T) {
				resetGlobalState()
				defer resetGlobalState()

				t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "x-generic=old,authorization=generic")
				t.Setenv("OTEL_EXPORTER_OTLP_TRACES_HEADERS", tracesHeaders)

				cfg := Get()
				require.NotNil(t, cfg)

				assert.Equal(t, map[string]string{
					"x-generic":     "old",
					"authorization": "generic",
					"Content-Type":  OTLPContentTypeHeader,
				}, cfg.OTLPTraceHeaders())
			})
		}
	})

	t.Run("OTEL_EXPORTER_OTLP_TRACES_HEADERS not reported in configuration telemetry", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		rec := new(telemetrytest.RecordClient)
		defer telemetry.MockClient(rec)()

		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_HEADERS", "api-key=SENTINEL_OTLP_TRACES,x-custom=value")

		cfg := Get()
		require.NotNil(t, cfg)

		// The value is still resolved and parsed for export use.
		headers := cfg.OTLPTraceHeaders()
		assert.Equal(t, "SENTINEL_OTLP_TRACES", headers["api-key"])

		// But it must not be reported in configuration telemetry, and no reported
		// configuration value may contain the sentinel.
		for _, c := range rec.Configuration {
			assert.NotEqual(t, "OTEL_EXPORTER_OTLP_TRACES_HEADERS", c.Name,
				"OTEL_EXPORTER_OTLP_TRACES_HEADERS should not be reported in configuration telemetry")
			if s, ok := c.Value.(string); ok {
				assert.NotContains(t, s, "SENTINEL_OTLP_TRACES",
					"configuration value for %s must not contain the OTLP traces headers sentinel", c.Name)
			}
		}
	})

}

func TestOTLPHeadersPercentEncodedValues(t *testing.T) {
	for _, tt := range []struct {
		name    string
		key     string
		headers func(*Config) map[string]string
		traces  bool
	}{
		{"generic traces", "OTEL_EXPORTER_OTLP_HEADERS", (*Config).OTLPTraceHeaders, true},
		{"traces", "OTEL_EXPORTER_OTLP_TRACES_HEADERS", (*Config).OTLPTraceHeaders, true},
		{"generic metrics", "OTEL_EXPORTER_OTLP_HEADERS", (*Config).OTLPMetricsHeaders, false},
		{"metrics", "OTEL_EXPORTER_OTLP_METRICS_HEADERS", (*Config).OTLPMetricsHeaders, false},
		{"generic logs", "OTEL_EXPORTER_OTLP_HEADERS", (*Config).OTLPLogsHeaders, false},
		{"logs", "OTEL_EXPORTER_OTLP_LOGS_HEADERS", (*Config).OTLPLogsHeaders, false},
		{"generic runtime metrics", "OTEL_EXPORTER_OTLP_HEADERS", (*Config).RuntimeMetricsHeaders, false},
		{"runtime metrics", "OTEL_EXPORTER_OTLP_METRICS_HEADERS", (*Config).RuntimeMetricsHeaders, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resetGlobalState()
			t.Cleanup(resetGlobalState)
			t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "")
			t.Setenv("OTEL_EXPORTER_OTLP_TRACES_HEADERS", "")
			t.Setenv("OTEL_EXPORTER_OTLP_METRICS_HEADERS", "")
			t.Setenv("OTEL_EXPORTER_OTLP_LOGS_HEADERS", "")
			t.Setenv(tt.key, "api-key=hello%20world%2Cvalue%3D1,percent=%25,lowercase=%2c%3d,plus=a+b%2Bc,once=%2520,empty=,plain=unchanged,x%2Dkey=value,short=bad%2,invalid=bad%GG,trailing=bad%,surrounding= \t%0A%20secret%20%0A\t ")

			want := map[string]string{
				"api-key":     "hello world,value=1",
				"percent":     "%",
				"lowercase":   ",=",
				"plus":        "a+b+c",
				"once":        "%20",
				"empty":       "",
				"plain":       "unchanged",
				"x%2Dkey":     "value",
				"surrounding": "\n secret \n",
			}
			if tt.traces {
				want["Content-Type"] = OTLPContentTypeHeader
			}
			assert.Equal(t, want, tt.headers(Get()))
		})
	}

	t.Run("signal replaces generic", func(t *testing.T) {
		resetGlobalState()
		t.Cleanup(resetGlobalState)
		t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "api-key=generic%20value,generic-only=dropped%20value")
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_HEADERS", "api-key=trace%20value")
		t.Setenv("OTEL_EXPORTER_OTLP_METRICS_HEADERS", "api-key=metric%20value")
		cfg := Get()
		assert.Equal(t, map[string]string{
			"api-key":      "trace value",
			"Content-Type": OTLPContentTypeHeader,
		}, cfg.OTLPTraceHeaders())
		assert.Equal(t, map[string]string{
			"api-key": "metric value",
		}, cfg.OTLPMetricsHeaders())
	})
}

func TestOTelSDKDisabled(t *testing.T) {
	t.Run("disables tracing", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("OTEL_SDK_DISABLED", "true")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.False(t, cfg.TracingEnabled())
	})

	t.Run("explicit DD_TRACE_ENABLED takes precedence", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("OTEL_SDK_DISABLED", "true")
		t.Setenv("DD_TRACE_ENABLED", "true")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.True(t, cfg.TracingEnabled())
	})

	t.Run("overrides DD_LOGS_OTEL_ENABLED and DD_METRICS_OTEL_ENABLED", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("OTEL_SDK_DISABLED", "true")
		t.Setenv("DD_LOGS_OTEL_ENABLED", "true")
		t.Setenv("DD_METRICS_OTEL_ENABLED", "true")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.False(t, cfg.LogsOTelEnabled())
		assert.False(t, cfg.RuntimeMetricsOtelEnabled())
	})

	t.Run("uppercase TRUE overrides OTel logs and metrics", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("OTEL_SDK_DISABLED", "TRUE")
		t.Setenv("DD_LOGS_OTEL_ENABLED", "true")
		t.Setenv("DD_METRICS_OTEL_ENABLED", "true")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.True(t, cfg.OTelSDKDisabled())
		assert.False(t, cfg.TracingEnabled())
		assert.False(t, cfg.LogsOTelEnabled())
		assert.False(t, cfg.RuntimeMetricsOtelEnabled())
	})

	t.Run("false leaves OTel logs and metrics enabled", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("OTEL_SDK_DISABLED", "false")
		t.Setenv("DD_LOGS_OTEL_ENABLED", "true")
		t.Setenv("DD_METRICS_OTEL_ENABLED", "true")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.False(t, cfg.OTelSDKDisabled())
		assert.True(t, cfg.TracingEnabled())
		assert.True(t, cfg.LogsOTelEnabled())
		assert.True(t, cfg.RuntimeMetricsOtelEnabled())
	})

	t.Run("invalid value falls back to false", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("OTEL_SDK_DISABLED", "maybe")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.False(t, cfg.OTelSDKDisabled())
		assert.True(t, cfg.TracingEnabled())
	})
}

func TestOTLPHeadersParsedTheSameForEverySignal(t *testing.T) {
	signals := map[string]func(*Config) map[string]string{
		"TRACES": func(c *Config) map[string]string {
			h := c.OTLPTraceHeaders()
			delete(h, "Content-Type")
			return h
		},
		"METRICS": (*Config).OTLPMetricsHeaders,
		"LOGS":    (*Config).OTLPLogsHeaders,
	}
	for name, tc := range map[string]struct {
		raw  string
		want map[string]string
	}{
		"keeps spaces inside a single value":                {"Authorization=Bearer abc", map[string]string{"Authorization": "Bearer abc"}},
		"drops entries without '=' or with an invalid name": {"key=value,invalid,bad key=v", map[string]string{"key": "value"}},
		"invalid duplicate does not erase a valid value":    {"api-key=valid,api-key=bad%GG", map[string]string{"api-key": "valid"}},
	} {
		for signal, headers := range signals {
			t.Run(name+"/"+signal, func(t *testing.T) {
				t.Setenv("OTEL_EXPORTER_OTLP_"+signal+"_HEADERS", tc.raw)
				assert.Equal(t, tc.want, headers(loadConfig()))
			})
		}
	}
}

func TestOTLPGenericHeadersNotSharedBetweenSignals(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "api-key=generic")

	cfg := loadConfig()

	assert.Equal(t, map[string]string{"api-key": "generic", "Content-Type": OTLPContentTypeHeader}, cfg.OTLPTraceHeaders())
	assert.Equal(t, map[string]string{"api-key": "generic"}, cfg.OTLPMetricsHeaders())
	assert.Equal(t, map[string]string{"api-key": "generic"}, cfg.OTLPLogsHeaders())
}

func TestOTLPTLSFiles(t *testing.T) {
	t.Run("unset", func(t *testing.T) {
		cfg := loadConfig()

		for _, files := range tlsFilesOf(cfg) {
			assert.Equal(t, OTLPTLSFiles{}, files)
		}
	})

	t.Run("signal and generic levels are kept apart", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", "/generic-ca.pem")
		t.Setenv("OTEL_EXPORTER_OTLP_CLIENT_CERTIFICATE", "/generic-cert.pem")
		t.Setenv("OTEL_EXPORTER_OTLP_CLIENT_KEY", "/generic-key.pem")
		t.Setenv("OTEL_EXPORTER_OTLP_LOGS_CERTIFICATE", "/logs-ca.pem")
		t.Setenv("OTEL_EXPORTER_OTLP_LOGS_CLIENT_CERTIFICATE", "/logs-cert.pem")
		t.Setenv("OTEL_EXPORTER_OTLP_LOGS_CLIENT_KEY", "/logs-key.pem")
		t.Setenv("OTEL_EXPORTER_OTLP_METRICS_CERTIFICATE", "/metrics-ca.pem")
		t.Setenv("OTEL_EXPORTER_OTLP_METRICS_CLIENT_CERTIFICATE", "/metrics-cert.pem")
		t.Setenv("OTEL_EXPORTER_OTLP_METRICS_CLIENT_KEY", "/metrics-key.pem")

		cfg := loadConfig()

		generic := OTLPTLSFiles{Certificate: "/generic-ca.pem", ClientCertificate: "/generic-cert.pem", ClientKey: "/generic-key.pem"}
		logs, logsGeneric := cfg.OTLPLogsTLSFiles()
		assert.Equal(t, OTLPTLSFiles{Certificate: "/logs-ca.pem", ClientCertificate: "/logs-cert.pem", ClientKey: "/logs-key.pem"}, logs)
		assert.Equal(t, generic, logsGeneric)
		metrics, metricsGeneric := cfg.RuntimeMetricsTLSFiles()
		assert.Equal(t, OTLPTLSFiles{Certificate: "/metrics-ca.pem", ClientCertificate: "/metrics-cert.pem", ClientKey: "/metrics-key.pem"}, metrics)
		assert.Equal(t, generic, metricsGeneric)
	})

	t.Run("empty signal value leaves only the generic level", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", "/generic-ca.pem")
		t.Setenv("OTEL_EXPORTER_OTLP_LOGS_CERTIFICATE", "")
		t.Setenv("OTEL_EXPORTER_OTLP_METRICS_CERTIFICATE", "")

		cfg := loadConfig()

		logs, logsGeneric := cfg.OTLPLogsTLSFiles()
		assert.Equal(t, OTLPTLSFiles{}, logs)
		assert.Equal(t, "/generic-ca.pem", logsGeneric.Certificate)
		metrics, metricsGeneric := cfg.RuntimeMetricsTLSFiles()
		assert.Equal(t, OTLPTLSFiles{}, metrics)
		assert.Equal(t, "/generic-ca.pem", metricsGeneric.Certificate)
	})

	t.Run("keys are listed in the supported configurations", func(t *testing.T) {
		for _, signal := range []string{"", "LOGS_", "METRICS_"} {
			t.Setenv("OTEL_EXPORTER_OTLP_"+signal+"CERTIFICATE", "/ca.pem")
			t.Setenv("OTEL_EXPORTER_OTLP_"+signal+"CLIENT_CERTIFICATE", "/cert.pem")
			t.Setenv("OTEL_EXPORTER_OTLP_"+signal+"CLIENT_KEY", "/key.pem")
		}
		tp := new(log.RecordLogger)
		defer log.UseLogger(tp)()

		loadConfig()

		assert.NotContains(t, strings.Join(tp.Logs(), "\n"), "unlisted environment variable")
	})
}

func tlsFilesOf(cfg *Config) []OTLPTLSFiles {
	logs, logsGeneric := cfg.OTLPLogsTLSFiles()
	metrics, metricsGeneric := cfg.RuntimeMetricsTLSFiles()
	return []OTLPTLSFiles{logs, logsGeneric, metrics, metricsGeneric}
}

func TestOTLPExportMode(t *testing.T) {
	t.Run("disabled by default", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		cfg := Get()
		require.NotNil(t, cfg)

		assert.False(t, cfg.OTLPExportMode())
	})

	t.Run("enabled by OTEL_TRACES_EXPORTER=otlp", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("OTEL_TRACES_EXPORTER", "otlp")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.True(t, cfg.OTLPExportMode())
	})

	t.Run("not enabled by unsupported exporter value", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("OTEL_TRACES_EXPORTER", "jaeger")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.False(t, cfg.OTLPExportMode())
	})

	t.Run("not enabled by OTEL_TRACES_EXPORTER=none", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("OTEL_TRACES_EXPORTER", "none")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.False(t, cfg.OTLPExportMode())
	})

	t.Run("DD_TRACE_AGENT_PROTOCOL_VERSION overrides OTEL_TRACES_EXPORTER", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("OTEL_TRACES_EXPORTER", "otlp")
		t.Setenv("DD_TRACE_AGENT_PROTOCOL_VERSION", "1.0")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.False(t, cfg.OTLPExportMode(), "otlpExportMode should be false when DD_TRACE_AGENT_PROTOCOL_VERSION is explicitly set")
		assert.Equal(t, TraceProtocolV1, cfg.RequestedTraceProtocol())
	})

	t.Run("DD_TRACE_AGENT_PROTOCOL_VERSION=0.4 still overrides OTEL_TRACES_EXPORTER", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("OTEL_TRACES_EXPORTER", "otlp")
		t.Setenv("DD_TRACE_AGENT_PROTOCOL_VERSION", "0.4")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.False(t, cfg.OTLPExportMode(), "otlpExportMode should be false when DD_TRACE_AGENT_PROTOCOL_VERSION is explicitly set, even to the default value")
		assert.Equal(t, TraceProtocolV04, cfg.RequestedTraceProtocol())
	})

	t.Run("SetOTLPExportMode toggles mode", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		cfg := Get()
		require.NotNil(t, cfg)

		assert.False(t, cfg.OTLPExportMode())

		cfg.SetOTLPExportMode(true, telemetry.OriginCode)
		assert.True(t, cfg.OTLPExportMode())

		cfg.SetOTLPExportMode(false, telemetry.OriginCode)
		assert.False(t, cfg.OTLPExportMode())
	})
}

func TestInvalidSpanAttributeSchemaFallsBackWithoutSharedWarning(t *testing.T) {
	resetGlobalState()
	defer resetGlobalState()
	t.Setenv("DD_TRACE_SPAN_ATTRIBUTE_SCHEMA", "invalid")
	tp := new(log.RecordLogger)
	defer log.UseLogger(tp)()

	cfg := Get()
	assert.Equal(t, 0, cfg.SpanAttributeSchemaVersion())
	const warning = "DD_TRACE_SPAN_ATTRIBUTE_SCHEMA=invalid is not a valid value, setting to default of v0"
	assert.NotContains(t, strings.Join(tp.Logs(), "\n"), warning)
}

func TestOTelSemanticsEnforcesConfigurationOverrides(t *testing.T) {
	const (
		protocolOverrideLog = "Enabling DD_TRACE_OTEL_SEMANTICS_ENABLED overrode DD_TRACE_AGENT_PROTOCOL_VERSION's OTLP opt-out"
		schemaOverrideLog   = "Enabling DD_TRACE_OTEL_SEMANTICS_ENABLED overrode DD_TRACE_SPAN_ATTRIBUTE_SCHEMA to v0"
		peerOverrideLog     = "Enabling DD_TRACE_OTEL_SEMANTICS_ENABLED overrode DD_TRACE_PEER_SERVICE_DEFAULTS_ENABLED to false"
	)

	t.Run("forces OTLP export", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()
		rec := new(telemetrytest.RecordClient)
		defer telemetry.MockClient(rec)()
		t.Setenv("DD_TRACE_OTEL_SEMANTICS_ENABLED", "true")

		cfg := Get()
		assert.True(t, cfg.OTLPExportMode())
		assert.True(t, slices.ContainsFunc(rec.Configuration, func(c telemetry.Configuration) bool {
			return c.Name == "OTEL_TRACES_EXPORTER" && c.Value == "otlp" && c.Origin == telemetry.OriginCalculated
		}))
		cfg.SetOTLPExportMode(false, telemetry.OriginCode)
		assert.True(t, cfg.OTLPExportMode())
	})

	t.Run("wins over Datadog trace protocol", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()
		rec := new(telemetrytest.RecordClient)
		defer telemetry.MockClient(rec)()
		t.Setenv("DD_TRACE_OTEL_SEMANTICS_ENABLED", "true")
		t.Setenv("DD_TRACE_AGENT_PROTOCOL_VERSION", "0.4")

		cfg := Get()
		assert.True(t, cfg.OTLPExportMode())
		assert.Equal(t, TraceProtocolV04, cfg.RequestedTraceProtocol())
		assert.Contains(t, rec.Logs, telemetrytest.LogLine{Level: telemetry.LogWarn, Text: protocolOverrideLog})
	})

	t.Run("calculates conflicting schema and peer service defaults", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()
		rec := new(telemetrytest.RecordClient)
		defer telemetry.MockClient(rec)()
		t.Setenv("DD_TRACE_OTEL_SEMANTICS_ENABLED", "true")
		t.Setenv("DD_TRACE_SPAN_ATTRIBUTE_SCHEMA", "v1")
		t.Setenv("DD_TRACE_PEER_SERVICE_DEFAULTS_ENABLED", "true")

		cfg := Get()
		assert.Equal(t, 0, cfg.SpanAttributeSchemaVersion())
		assert.False(t, cfg.PeerServiceDefaultsEnabled())
		assert.True(t, slices.ContainsFunc(rec.Configuration, func(c telemetry.Configuration) bool {
			return c.Name == "DD_TRACE_OTEL_SEMANTICS_ENABLED" && c.Value == "true" && c.Origin == telemetry.OriginEnvVar
		}))
		assert.Contains(t, rec.Logs, telemetrytest.LogLine{Level: telemetry.LogWarn, Text: schemaOverrideLog})
		assert.Contains(t, rec.Logs, telemetrytest.LogLine{Level: telemetry.LogWarn, Text: peerOverrideLog})
		assert.True(t, slices.ContainsFunc(rec.Configuration, func(c telemetry.Configuration) bool {
			return c.Name == "DD_TRACE_SPAN_ATTRIBUTE_SCHEMA" && c.Value == "v0" && c.Origin == telemetry.OriginCalculated
		}))
		assert.True(t, slices.ContainsFunc(rec.Configuration, func(c telemetry.Configuration) bool {
			return c.Name == "DD_TRACE_PEER_SERVICE_DEFAULTS_ENABLED" && c.Value == false && c.Origin == telemetry.OriginCalculated
		}))
	})

	t.Run("schema v1 implication also calculates peer defaults false", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()
		rec := new(telemetrytest.RecordClient)
		defer telemetry.MockClient(rec)()
		t.Setenv("DD_TRACE_OTEL_SEMANTICS_ENABLED", "true")
		t.Setenv("DD_TRACE_SPAN_ATTRIBUTE_SCHEMA", "v1")

		cfg := Get()
		assert.Equal(t, 0, cfg.SpanAttributeSchemaVersion())
		assert.False(t, cfg.PeerServiceDefaultsEnabled())
		assert.Contains(t, rec.Logs, telemetrytest.LogLine{Level: telemetry.LogWarn, Text: schemaOverrideLog})
		assert.Contains(t, rec.Logs, telemetrytest.LogLine{Level: telemetry.LogWarn, Text: peerOverrideLog})
	})

	t.Run("does not log non-conflicting defaults", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()
		rec := new(telemetrytest.RecordClient)
		defer telemetry.MockClient(rec)()
		t.Setenv("DD_TRACE_OTEL_SEMANTICS_ENABLED", "true")

		cfg := Get()
		assert.Equal(t, 0, cfg.SpanAttributeSchemaVersion())
		assert.False(t, cfg.PeerServiceDefaultsEnabled())
		assert.NotContains(t, rec.Logs, telemetrytest.LogLine{Level: telemetry.LogWarn, Text: protocolOverrideLog})
		assert.NotContains(t, rec.Logs, telemetrytest.LogLine{Level: telemetry.LogWarn, Text: schemaOverrideLog})
		assert.NotContains(t, rec.Logs, telemetrytest.LogLine{Level: telemetry.LogWarn, Text: peerOverrideLog})
	})

	t.Run("resolution overrides programmatic peer defaults", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()
		t.Setenv("DD_TRACE_OTEL_SEMANTICS_ENABLED", "true")

		cfg := Get()
		cfg.SetPeerServiceDefaultsEnabled(true, telemetry.OriginCode)
		assert.True(t, cfg.PeerServiceDefaultsEnabled())

		cfg.ResolveOTelSemanticsConfig()
		assert.False(t, cfg.PeerServiceDefaultsEnabled())
	})
}

func TestOTLPSpanMetricsConfig(t *testing.T) {
	t.Run("disabled by default when OTLP trace export is off", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		cfg := Get()
		require.NotNil(t, cfg)

		assert.False(t, cfg.OTLPSpanMetricsEnabled())
	})

	for _, spanMetrics := range []string{"", "true", "false"} {
		for _, statsComputation := range []string{"", "true", "false"} {
			for _, generalMetrics := range []string{"", "true", "false"} {
				name := "span metrics=" + spanMetrics + "/stats computation=" + statsComputation + "/general metrics=" + generalMetrics
				t.Run(name, func(t *testing.T) {
					resetGlobalState()
					defer resetGlobalState()

					t.Setenv("OTEL_TRACES_EXPORTER", "otlp")
					t.Setenv("OTEL_TRACES_SPAN_METRICS_ENABLED", spanMetrics)
					t.Setenv("DD_TRACE_STATS_COMPUTATION_ENABLED", statsComputation)
					t.Setenv("DD_METRICS_OTEL_ENABLED", generalMetrics)

					assert.Equal(t, spanMetrics == "true", Get().OTLPSpanMetricsEnabled())
					// Explicit span-metrics=false must not disable explicitly-enabled native stats.
					if spanMetrics == "false" && statsComputation == "true" {
						assert.True(t, Get().StatsComputationEnabled())
					}
				})
			}
		}
	}

	for _, generalMetrics := range []string{"", "true", "false"} {
		t.Run("native stats default with general metrics="+generalMetrics, func(t *testing.T) {
			resetGlobalState()
			defer resetGlobalState()

			t.Setenv("OTEL_TRACES_EXPORTER", "")
			t.Setenv("OTEL_TRACES_SPAN_METRICS_ENABLED", "")
			t.Setenv("DD_TRACE_STATS_COMPUTATION_ENABLED", "")
			t.Setenv("DD_METRICS_OTEL_ENABLED", generalMetrics)

			cfg := Get()
			assert.True(t, cfg.StatsComputationEnabled())
			assert.False(t, cfg.OTLPSpanMetricsEnabled())
		})
	}

	t.Run("explicit true enables OTLP span metrics with native traces", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("OTEL_TRACES_EXPORTER", "")
		t.Setenv("OTEL_TRACES_SPAN_METRICS_ENABLED", "true")

		assert.True(t, Get().OTLPSpanMetricsEnabled())
	})

	t.Run("explicit false reports calculated stats-computation via setter", func(t *testing.T) {
		// OTEL_TRACES_SPAN_METRICS_ENABLED=false with DD_TRACE_STATS_COMPUTATION_ENABLED
		// left at its default must disable native stats computation, and — unlike
		// the old raw field write — report the change to config telemetry.
		resetGlobalState()
		defer resetGlobalState()

		rec := new(telemetrytest.RecordClient)
		defer telemetry.MockClient(rec)()

		t.Setenv("OTEL_TRACES_SPAN_METRICS_ENABLED", "false")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.False(t, cfg.StatsComputationEnabled())

		var found bool
		for _, c := range rec.Configuration {
			if c.Name == "DD_TRACE_STATS_COMPUTATION_ENABLED" && c.Origin == telemetry.OriginCalculated {
				found = true
				assert.Equal(t, false, c.Value)
			}
		}
		assert.True(t, found, "expected a calculated-origin DD_TRACE_STATS_COMPUTATION_ENABLED report")
	})

	t.Run("does not force v0.4 trace protocol", func(t *testing.T) {
		// Regression pin: RequestedTraceProtocol used to special-case
		// OTLPSpanMetricsEnabled and return v0.4 unconditionally. The Agent has
		// always accepted v1.0 payloads regardless of whether OTLP span metrics
		// are in use, so that coupling is removed.
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("OTEL_TRACES_SPAN_METRICS_ENABLED", "true")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.True(t, cfg.OTLPSpanMetricsEnabled())
		assert.Equal(t, TraceProtocolV1, cfg.RequestedTraceProtocol())
	})

	t.Run("OTelSemanticsEnabled disabled by default", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		cfg := Get()
		require.NotNil(t, cfg)

		assert.False(t, cfg.OTelSemanticsEnabled())
	})

	t.Run("OTelSemanticsEnabled via DD_TRACE_OTEL_SEMANTICS_ENABLED", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("DD_TRACE_OTEL_SEMANTICS_ENABLED", "true")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.True(t, cfg.OTelSemanticsEnabled())
	})
}

func TestOTLPMetricsURLResolution(t *testing.T) {
	t.Run("defaults to localhost:4318/v1/metrics", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		cfg := Get()
		require.NotNil(t, cfg)

		assert.Equal(t, "http://localhost:4318/v1/metrics", cfg.OTLPMetricsURL())
	})

	t.Run("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT overrides", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "http://collector:4317")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.Equal(t, "http://collector:4317", cfg.OTLPMetricsURL())
	})

	t.Run("endpoint with path is used as-is", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "http://collector:4318/v1/metrics")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.Equal(t, "http://collector:4318/v1/metrics", cfg.OTLPMetricsURL())
	})

	t.Run("OTEL_EXPORTER_OTLP_ENDPOINT is fallback for metrics", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://shared-collector:4318")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.Equal(t, "http://shared-collector:4318/v1/metrics", cfg.OTLPMetricsURL())
	})

	t.Run("OTEL_EXPORTER_OTLP_ENDPOINT with path prefix always appends /v1/metrics", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://collector:4318/prefix")

		cfg := Get()
		require.NotNil(t, cfg)

		// Generic endpoint is a base URL per OTel spec; /v1/metrics must be appended
		// even when the base URL already has a path prefix (e.g. a reverse proxy).
		assert.Equal(t, "http://collector:4318/prefix/v1/metrics", cfg.OTLPMetricsURL())
	})

	t.Run("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT takes precedence over generic", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://generic:4318")
		t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "http://metrics-specific:4318")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.Equal(t, "http://metrics-specific:4318", cfg.OTLPMetricsURL())
	})

	t.Run("uses agent host when no OTLP endpoint configured", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("DD_AGENT_HOST", "custom-agent")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.Equal(t, "http://custom-agent:4318/v1/metrics", cfg.OTLPMetricsURL())
	})

	t.Run("invalid endpoint falls back to default", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "not-a-url")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.Equal(t, "http://localhost:4318/v1/metrics", cfg.OTLPMetricsURL())
	})
}

func TestOTLPMetricsHeaders(t *testing.T) {
	t.Run("nil when no headers configured", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		cfg := Get()
		require.NotNil(t, cfg)

		assert.Nil(t, cfg.OTLPMetricsHeaders())
	})

	t.Run("generic OTEL_EXPORTER_OTLP_HEADERS used as fallback", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "api-key=secret123,x-tenant=acme")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.Equal(t, map[string]string{"api-key": "secret123", "x-tenant": "acme"}, cfg.OTLPMetricsHeaders())
	})

	t.Run("signal-specific headers replace generic headers", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "x-generic=old,authorization=generic")
		t.Setenv("OTEL_EXPORTER_OTLP_METRICS_HEADERS", "authorization=signal")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.Equal(t, map[string]string{"authorization": "signal"}, cfg.OTLPMetricsHeaders())
	})

	t.Run("generic headers used when signal-specific headers have no usable entry", func(t *testing.T) {
		for _, metricsHeaders := range []string{"", "invalid=bad%"} {
			t.Run(metricsHeaders, func(t *testing.T) {
				resetGlobalState()
				defer resetGlobalState()

				t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "x-generic=old,authorization=generic")
				t.Setenv("OTEL_EXPORTER_OTLP_METRICS_HEADERS", metricsHeaders)

				cfg := Get()
				require.NotNil(t, cfg)

				assert.Equal(t, map[string]string{
					"x-generic":     "old",
					"authorization": "generic",
				}, cfg.OTLPMetricsHeaders())
			})
		}
	})

	t.Run("not affected by trace headers sharing the generic fallback", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "authorization=generic")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.Equal(t, map[string]string{"authorization": "generic"}, cfg.OTLPMetricsHeaders())
	})
}

func TestOTLPMetricsFlushInterval(t *testing.T) {
	t.Run("defaults to 10 seconds", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		cfg := Get()
		require.NotNil(t, cfg)

		assert.Equal(t, OTLPMetricsFlushInterval, cfg.OTLPMetricsFlushInterval())
	})

	t.Run("_DD_TRACE_STATS_INTERVAL overrides in milliseconds", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("_DD_TRACE_STATS_INTERVAL", "1000")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.Equal(t, time.Second, cfg.OTLPMetricsFlushInterval())
	})

	t.Run("invalid value falls back to default", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("_DD_TRACE_STATS_INTERVAL", "not-a-number")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.Equal(t, OTLPMetricsFlushInterval, cfg.OTLPMetricsFlushInterval())
	})
}

func TestOTLPMetricsProtocol(t *testing.T) {
	t.Run("defaults to http/protobuf", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		cfg := Get()
		require.NotNil(t, cfg)
		assert.Equal(t, "http/protobuf", cfg.OTLPMetricsProtocol())
	})

	t.Run("http/json via OTEL_EXPORTER_OTLP_METRICS_PROTOCOL", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("OTEL_EXPORTER_OTLP_METRICS_PROTOCOL", "http/json")

		cfg := Get()
		require.NotNil(t, cfg)
		assert.Equal(t, "http/json", cfg.OTLPMetricsProtocol())
	})

	t.Run("falls back to OTEL_EXPORTER_OTLP_PROTOCOL when signal-specific not set", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/json")

		cfg := Get()
		require.NotNil(t, cfg)
		assert.Equal(t, "http/json", cfg.OTLPMetricsProtocol())
	})

	t.Run("signal-specific takes precedence over generic", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/json")
		t.Setenv("OTEL_EXPORTER_OTLP_METRICS_PROTOCOL", "http/protobuf")

		cfg := Get()
		require.NotNil(t, cfg)
		assert.Equal(t, "http/protobuf", cfg.OTLPMetricsProtocol())
	})

	t.Run("unknown value in signal-specific falls back to http/protobuf", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("OTEL_EXPORTER_OTLP_METRICS_PROTOCOL", "grpc")

		cfg := Get()
		require.NotNil(t, cfg)
		assert.Equal(t, "http/protobuf", cfg.OTLPMetricsProtocol())
	})

	t.Run("unknown value in generic falls back to http/protobuf", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "grpc")

		cfg := Get()
		require.NotNil(t, cfg)
		assert.Equal(t, "http/protobuf", cfg.OTLPMetricsProtocol())
	})
}

func TestOTLPLogsProtocol(t *testing.T) {
	t.Run("defaults to http/protobuf", func(t *testing.T) {
		protocol := loadConfig().OTLPLogsProtocol()
		assert.Equal(t, "http/protobuf", protocol)
	})

	t.Run("uses OTEL_EXPORTER_OTLP_PROTOCOL", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "grpc")
		protocol := loadConfig().OTLPLogsProtocol()
		assert.Equal(t, "grpc", protocol)
	})

	t.Run("OTEL_EXPORTER_OTLP_LOGS_PROTOCOL wins over generic", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "grpc")
		t.Setenv("OTEL_EXPORTER_OTLP_LOGS_PROTOCOL", "http/protobuf")
		protocol := loadConfig().OTLPLogsProtocol()
		assert.Equal(t, "http/protobuf", protocol)
	})

	t.Run("trims and lowercases protocol", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_LOGS_PROTOCOL", "  GRPC  ")
		protocol := loadConfig().OTLPLogsProtocol()
		assert.Equal(t, "grpc", protocol)
	})

	t.Run("accepts http/json from the signal key and from the generic key", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_LOGS_PROTOCOL", "HTTP/JSON")
		assert.Equal(t, "http/json", loadConfig().OTLPLogsProtocol())

		t.Setenv("OTEL_EXPORTER_OTLP_LOGS_PROTOCOL", "")
		t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/json")
		assert.Equal(t, "http/json", loadConfig().OTLPLogsProtocol())
	})

	t.Run("unsupported OTEL_EXPORTER_OTLP_LOGS_PROTOCOL falls back to generic", func(t *testing.T) {
		logger := new(log.RecordLogger)
		defer log.UseLogger(logger)()
		t.Setenv("DD_LOGS_OTEL_ENABLED", "true")
		t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "grpc")
		t.Setenv("OTEL_EXPORTER_OTLP_LOGS_PROTOCOL", "websocket")
		assert.Equal(t, "grpc", loadConfig().OTLPLogsProtocol())
		assert.Contains(t, strings.Join(logger.Logs(), "\n"), "Unsupported OTEL_EXPORTER_OTLP_LOGS_PROTOCOL value")
	})
}

func TestOTLPLogsEndpoint(t *testing.T) {
	t.Run("empty when no env vars set", func(t *testing.T) {
		cfg := loadConfig()
		assert.Empty(t, cfg.OTLPLogsEndpoint())
		assert.Empty(t, cfg.OTLPLogsHTTPURL())
	})

	t.Run("uses OTEL_EXPORTER_OTLP_ENDPOINT", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://custom:4318")
		cfg := loadConfig()
		assert.Equal(t, "http://custom:4318", cfg.OTLPLogsEndpoint())
		assert.Equal(t, "http://custom:4318/v1/logs", cfg.OTLPLogsHTTPURL())
	})

	t.Run("uses OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "http://custom:4318")
		cfg := loadConfig()
		assert.Equal(t, "http://custom:4318", cfg.OTLPLogsEndpoint())
		assert.Equal(t, "http://custom:4318", cfg.OTLPLogsHTTPURL())
	})

	t.Run("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT wins over generic", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://generic:4318")
		t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "http://logs:4318")
		cfg := loadConfig()
		assert.Equal(t, "http://logs:4318", cfg.OTLPLogsEndpoint())
		assert.Equal(t, "http://logs:4318", cfg.OTLPLogsHTTPURL())
	})

	t.Run("unparsable OTEL_EXPORTER_OTLP_LOGS_ENDPOINT falls back to generic", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://generic:4318")
		t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "::bad")
		cfg := loadConfig()
		assert.Equal(t, "http://generic:4318", cfg.OTLPLogsEndpoint())
		assert.Equal(t, "http://generic:4318/v1/logs", cfg.OTLPLogsHTTPURL())
	})
}

func TestOTLPLogsTransportEndpoints(t *testing.T) {
	for _, tc := range []struct {
		name         string
		env          map[string]string
		grpcTarget   string
		grpcInsecure bool
		httpEndpoint string
		httpInsecure bool
	}{
		{name: "default", grpcTarget: "localhost:4317", grpcInsecure: true, httpEndpoint: "localhost:4318", httpInsecure: true},
		{name: "agent host", env: map[string]string{"DD_AGENT_HOST": "agent"}, grpcTarget: "agent:4317", grpcInsecure: true, httpEndpoint: "agent:4318", httpInsecure: true},
		{name: "https agent", env: map[string]string{"DD_TRACE_AGENT_URL": "https://agent:8126"}, grpcTarget: "agent:4317", httpEndpoint: "agent:4318"},
		{name: "unix agent", env: map[string]string{"DD_TRACE_AGENT_URL": "unix:///var/run/datadog/apm.socket"}, grpcTarget: "localhost:4317", grpcInsecure: true, httpEndpoint: "localhost:4318", httpInsecure: true},
		{name: "unix agent with host", env: map[string]string{"DD_TRACE_AGENT_URL": "unix:///var/run/datadog/apm.socket", "DD_AGENT_HOST": "agent"}, grpcTarget: "agent:4317", grpcInsecure: true, httpEndpoint: "agent:4318", httpInsecure: true},
		{name: "http endpoint", env: map[string]string{"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT": "http://collector:4317/ignored"}, grpcTarget: "collector:4317", grpcInsecure: true, httpEndpoint: "localhost:4318", httpInsecure: true},
		{name: "grpc endpoint", env: map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "grpc://collector:4317"}, grpcTarget: "collector:4317", grpcInsecure: true, httpEndpoint: "localhost:4318", httpInsecure: true},
		{name: "https endpoint", env: map[string]string{"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT": "https://collector:4317"}, grpcTarget: "collector:4317", httpEndpoint: "localhost:4318", httpInsecure: true},
		{name: "other scheme endpoint", env: map[string]string{"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT": "dns://collector:4317"}, grpcTarget: "collector:4317", grpcInsecure: true, httpEndpoint: "localhost:4318", httpInsecure: true},
		{name: "endpoint without scheme", env: map[string]string{"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT": "//collector:4317"}, grpcTarget: "collector:4317", httpEndpoint: "localhost:4318", httpInsecure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			cfg := loadConfig()
			target, insecure := cfg.OTLPLogsGRPCEndpoint()
			assert.Equal(t, tc.grpcTarget, target)
			assert.Equal(t, tc.grpcInsecure, insecure)
			endpoint, path, insecure := cfg.OTLPLogsAgentHTTPEndpoint()
			assert.Equal(t, tc.httpEndpoint, endpoint)
			assert.Equal(t, "/v1/logs", path)
			assert.Equal(t, tc.httpInsecure, insecure)
		})
	}
}

func TestOTLPLogsHeaders(t *testing.T) {
	t.Run("empty when no headers configured", func(t *testing.T) {
		assert.Empty(t, loadConfig().OTLPLogsHeaders())
	})

	t.Run("uses OTEL_EXPORTER_OTLP_HEADERS", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "key1=value1,key2=value2")
		headers := loadConfig().OTLPLogsHeaders()
		assert.Equal(t, map[string]string{
			"key1": "value1",
			"key2": "value2",
		}, headers)
	})

	t.Run("OTEL_EXPORTER_OTLP_LOGS_HEADERS wins over generic", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "generic=value")
		t.Setenv("OTEL_EXPORTER_OTLP_LOGS_HEADERS", "logs=specific")
		headers := loadConfig().OTLPLogsHeaders()
		assert.Equal(t, map[string]string{
			"logs": "specific",
		}, headers)
	})

	for name, tc := range map[string]struct {
		raw      string
		expected map[string]string
	}{
		"trims spaces": {
			"  key = value  ,  key2=value2  ",
			map[string]string{"key": "value", "key2": "value2"},
		},
		"ignores entries without equals": {
			"key1=value1,invalid,key2=value2",
			map[string]string{"key1": "value1", "key2": "value2"},
		},
		"keeps equals signs in values": {
			"key=value=with=equals",
			map[string]string{"key": "value=with=equals"},
		},
		"ignores entries with empty key": {
			"=value,key=value2",
			map[string]string{"key": "value2"},
		},
		"ignores entries with invalid header names": {
			"bad key=value,bad:key=value,key=value2",
			map[string]string{"key": "value2"},
		},
		"keeps spaces inside values": {
			"Authorization=Bearer token123,Content-Type=application/json",
			map[string]string{"Authorization": "Bearer token123", "Content-Type": "application/json"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("OTEL_EXPORTER_OTLP_LOGS_HEADERS", tc.raw)
			assert.Equal(t, tc.expected, loadConfig().OTLPLogsHeaders())
		})
	}

	for name, logs := range map[string]string{
		"no valid entry":            "invalid",
		"only invalid header names": "bad key=value",
		"only invalid escapes":      "key=bad%GG",
	} {
		t.Run("falls back to generic when OTEL_EXPORTER_OTLP_LOGS_HEADERS has "+name, func(t *testing.T) {
			t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "generic=value")
			t.Setenv("OTEL_EXPORTER_OTLP_LOGS_HEADERS", logs)
			assert.Equal(t, map[string]string{"generic": "value"}, loadConfig().OTLPLogsHeaders())
		})
	}

	for _, key := range []string{"OTEL_EXPORTER_OTLP_HEADERS", "OTEL_EXPORTER_OTLP_LOGS_HEADERS"} {
		t.Run("percent-decodes "+key, func(t *testing.T) {
			t.Setenv(key, "api-key=hello%20world%2Cvalue%3D1,percent=%25,lowercase=%2c%3d,plus=a+b%2Bc,once=%2520,empty=,plain=unchanged,x%2Dkey=value,short=bad%2,invalid=bad%GG,trailing=bad%")
			assert.Equal(t, map[string]string{
				"api-key":   "hello world,value=1",
				"percent":   "%",
				"lowercase": ",=",
				"plus":      "a+b+c",
				"once":      "%20",
				"empty":     "",
				"plain":     "unchanged",
				"x%2Dkey":   "value",
			}, loadConfig().OTLPLogsHeaders())
		})
	}

	t.Run("returns a copy", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_LOGS_HEADERS", "key=value")
		cfg := loadConfig()
		cfg.OTLPLogsHeaders()["key"] = "changed"
		assert.Equal(t, "value", cfg.OTLPLogsHeaders()["key"])
	})
}

func TestOTLPLogsTimeout(t *testing.T) {
	t.Run("defaults to 10 seconds", func(t *testing.T) {
		timeout := loadConfig().OTLPLogsTimeout()
		assert.Equal(t, 10*time.Second, timeout)
	})

	t.Run("uses OTEL_EXPORTER_OTLP_TIMEOUT", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_TIMEOUT", "5000")
		timeout := loadConfig().OTLPLogsTimeout()
		assert.Equal(t, 5*time.Second, timeout)
	})

	t.Run("OTEL_EXPORTER_OTLP_LOGS_TIMEOUT wins over generic", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_TIMEOUT", "5000")
		t.Setenv("OTEL_EXPORTER_OTLP_LOGS_TIMEOUT", "10000")
		timeout := loadConfig().OTLPLogsTimeout()
		assert.Equal(t, 10*time.Second, timeout)
	})

	for _, raw := range []string{"invalid", "1000.5", "-1000"} {
		t.Run("invalid logs timeout falls back to generic: "+raw, func(t *testing.T) {
			t.Setenv("OTEL_EXPORTER_OTLP_TIMEOUT", "5000")
			t.Setenv("OTEL_EXPORTER_OTLP_LOGS_TIMEOUT", raw)
			assert.Equal(t, 5*time.Second, loadConfig().OTLPLogsTimeout())
		})

		t.Run("invalid generic timeout falls back to default: "+raw, func(t *testing.T) {
			t.Setenv("OTEL_EXPORTER_OTLP_TIMEOUT", raw)
			assert.Equal(t, 10*time.Second, loadConfig().OTLPLogsTimeout())
		})
	}

	t.Run("accepts zero", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_LOGS_TIMEOUT", "0")
		assert.Equal(t, time.Duration(0), loadConfig().OTLPLogsTimeout())
	})
}

func TestOTLPLogsConfigTelemetry(t *testing.T) {
	t.Run("reports non-sensitive OTLP configurations and omits header values", func(t *testing.T) {
		recorder := &telemetrytest.RecordClient{}
		defer telemetry.MockClient(recorder)()

		t.Setenv("OTEL_EXPORTER_OTLP_TIMEOUT", "5000")
		t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "api-key=SENTINEL_OTLP_BASE")
		t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf")
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://example.com:4318")
		t.Setenv("OTEL_EXPORTER_OTLP_LOGS_TIMEOUT", "8000")
		t.Setenv("OTEL_EXPORTER_OTLP_LOGS_HEADERS", "log-key=SENTINEL_OTLP_LOGS")
		t.Setenv("OTEL_EXPORTER_OTLP_LOGS_PROTOCOL", "grpc")
		t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "http://logs.example.com:4317")

		loadConfig()

		telemetrytest.CheckConfig(t, recorder.Configuration, "OTEL_EXPORTER_OTLP_TIMEOUT", "5000")
		telemetrytest.CheckConfig(t, recorder.Configuration, "OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf")
		telemetrytest.CheckConfig(t, recorder.Configuration, "OTEL_EXPORTER_OTLP_ENDPOINT", "http://example.com:4318")
		telemetrytest.CheckConfig(t, recorder.Configuration, "OTEL_EXPORTER_OTLP_LOGS_TIMEOUT", "8000")
		telemetrytest.CheckConfig(t, recorder.Configuration, "OTEL_EXPORTER_OTLP_LOGS_PROTOCOL", "grpc")
		telemetrytest.CheckConfig(t, recorder.Configuration, "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "http://logs.example.com:4317")

		// The OTLP header variants must not be reported in configuration telemetry, and
		// no reported configuration value may contain a header sentinel.
		for _, cfg := range recorder.Configuration {
			assert.NotEqual(t, "OTEL_EXPORTER_OTLP_HEADERS", cfg.Name)
			assert.NotEqual(t, "OTEL_EXPORTER_OTLP_LOGS_HEADERS", cfg.Name)
			if s, ok := cfg.Value.(string); ok {
				assert.NotContains(t, s, "SENTINEL_OTLP",
					"configuration value for %s must not contain an OTLP header sentinel", cfg.Name)
			}
		}
	})

	t.Run("reports default timeouts when env vars not set", func(t *testing.T) {
		recorder := &telemetrytest.RecordClient{}
		defer telemetry.MockClient(recorder)()

		loadConfig()

		telemetrytest.CheckConfig(t, recorder.Configuration, "OTEL_EXPORTER_OTLP_TIMEOUT", defaultOTLPTimeout.Milliseconds())
		telemetrytest.CheckConfig(t, recorder.Configuration, "OTEL_EXPORTER_OTLP_LOGS_TIMEOUT", defaultOTLPTimeout.Milliseconds())
		for _, cfg := range recorder.Configuration {
			if cfg.Name == "OTEL_EXPORTER_OTLP_TIMEOUT" || cfg.Name == "OTEL_EXPORTER_OTLP_LOGS_TIMEOUT" {
				assert.Equal(t, telemetry.OriginDefault, cfg.Origin)
			}
		}
	})

	t.Run("reports each generic setting once for all signals", func(t *testing.T) {
		recorder := &telemetrytest.RecordClient{}
		defer telemetry.MockClient(recorder)()

		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://example.com:4318")
		t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf")

		loadConfig()

		// The endpoint is still read twice: once for the OTLP signals, once by the
		// environment-only runtime metrics reader. The protocol is read only by the OTLP signals.
		for key, want := range map[string]int{"OTEL_EXPORTER_OTLP_ENDPOINT": 2, "OTEL_EXPORTER_OTLP_PROTOCOL": 1} {
			var reports int
			for _, cfg := range recorder.Configuration {
				if cfg.Name == key && cfg.Origin == telemetry.OriginEnvVar {
					reports++
				}
			}
			assert.Equal(t, want, reports, key)
		}
	})
}

func TestHostnameConfiguration(t *testing.T) {
	t.Run("default behavior - hostname empty when not configured", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		cfg := Get()
		require.NotNil(t, cfg)

		assert.Empty(t, cfg.Hostname(), "Hostname should be empty by default")
		assert.False(t, cfg.ReportHostname(), "ReportHostname should be false by default")
	})

	t.Run("DD_TRACE_REPORT_HOSTNAME=true enables hostname lookup", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("DD_TRACE_REPORT_HOSTNAME", "true")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.NotEmpty(t, cfg.Hostname(), "Hostname should be set when DD_TRACE_REPORT_HOSTNAME=true")
		assert.True(t, cfg.ReportHostname(), "ReportHostname should be true when DD_TRACE_REPORT_HOSTNAME=true")
		assert.NoError(t, cfg.HostnameLookupError(), "HostnameLookupError should be nil on successful lookup")
	})

	t.Run("DD_TRACE_REPORT_HOSTNAME=false keeps hostname empty", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("DD_TRACE_REPORT_HOSTNAME", "false")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.Empty(t, cfg.Hostname(), "Hostname should be empty when DD_TRACE_REPORT_HOSTNAME=false")
		assert.False(t, cfg.ReportHostname(), "ReportHostname should be false when DD_TRACE_REPORT_HOSTNAME=false")
	})

	t.Run("DD_TRACE_SOURCE_HOSTNAME sets explicit hostname", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("DD_TRACE_SOURCE_HOSTNAME", "custom-hostname")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.Equal(t, "custom-hostname", cfg.Hostname(), "Hostname should match DD_TRACE_SOURCE_HOSTNAME")
		assert.True(t, cfg.ReportHostname(), "ReportHostname should be true when DD_TRACE_SOURCE_HOSTNAME is set")
	})

	t.Run("DD_TRACE_SOURCE_HOSTNAME takes precedence over DD_TRACE_REPORT_HOSTNAME", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("DD_TRACE_REPORT_HOSTNAME", "true")
		t.Setenv("DD_TRACE_SOURCE_HOSTNAME", "override-hostname")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.Equal(t, "override-hostname", cfg.Hostname(), "DD_TRACE_SOURCE_HOSTNAME should take precedence")
		assert.True(t, cfg.ReportHostname(), "ReportHostname should be true")
	})

	t.Run("empty DD_TRACE_SOURCE_HOSTNAME is used when explicitly set", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("DD_TRACE_REPORT_HOSTNAME", "true")
		t.Setenv("DD_TRACE_SOURCE_HOSTNAME", "")

		cfg := Get()
		require.NotNil(t, cfg)

		// Empty string explicitly set should override the looked-up hostname
		assert.Empty(t, cfg.Hostname(), "Empty DD_TRACE_SOURCE_HOSTNAME should override hostname lookup")
		assert.True(t, cfg.ReportHostname(), "ReportHostname should be true when DD_TRACE_SOURCE_HOSTNAME is explicitly set")
	})
}

func TestProductConflict(t *testing.T) {
	t.Run("first-in-wins", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		cfg := Get()

		cfg.SetServiceName("tracer-svc", OriginCode, ProductTracer)
		assert.Equal(t, "tracer-svc", cfg.ServiceName())

		cfg.SetServiceName("profiler-svc", OriginCode, ProductProfiler)
		assert.Equal(t, "tracer-svc", cfg.ServiceName(), "first-in-wins: profiler should be rejected")
	})

	t.Run("same product can update", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		cfg := Get()

		cfg.SetEnv("staging", OriginCode, ProductTracer)
		assert.Equal(t, "staging", cfg.Env())

		cfg.SetEnv("production", OriginCode, ProductTracer)
		assert.Equal(t, "production", cfg.Env(), "same product should be allowed to update")
	})

	t.Run("env var bypasses gate", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		cfg := Get()

		cfg.SetVersion("1.0", OriginCode, ProductTracer)
		assert.Equal(t, "1.0", cfg.Version())

		cfg.SetVersion("2.0", telemetry.OriginEnvVar)
		assert.Equal(t, "2.0", cfg.Version(), "env var origin should bypass the gate")
	})

	t.Run("no product bypasses gate", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		cfg := Get()

		cfg.SetServiceName("first", OriginCode, ProductTracer)
		assert.Equal(t, "first", cfg.ServiceName())

		cfg.SetServiceName("second", OriginCode)
		assert.Equal(t, "second", cfg.ServiceName(), "call without product should bypass the gate")
	})

	t.Run("independent fields", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		cfg := Get()

		cfg.SetServiceName("tracer-svc", OriginCode, ProductTracer)
		cfg.SetEnv("profiler-env", OriginCode, ProductProfiler)

		assert.Equal(t, "tracer-svc", cfg.ServiceName())
		assert.Equal(t, "profiler-env", cfg.Env(), "different fields should not conflict")
	})

	t.Run("same value different products is not a conflict", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		cfg := Get()

		cfg.SetServiceName("my-svc", OriginCode, ProductTracer)
		cfg.SetServiceName("my-svc", OriginCode, ProductProfiler)

		assert.Equal(t, "my-svc", cfg.ServiceName(),
			"same value from different products should be allowed")
	})

	t.Run("site first-in-wins", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		cfg := Get()

		cfg.SetSite("tracer.datadoghq.com", OriginCode, ProductTracer)
		assert.Equal(t, "tracer.datadoghq.com", cfg.Site())

		cfg.SetSite("profiler.datadoghq.com", OriginCode, ProductProfiler)
		assert.Equal(t, "tracer.datadoghq.com", cfg.Site(), "first-in-wins: profiler should be rejected")
	})
}

func TestAdditiveConfigs(t *testing.T) {
	t.Run("feature flags merge across products", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		cfg := Get()

		cfg.SetFeatureFlags([]string{"feat_a", "feat_b"}, OriginCode, ProductTracer)
		cfg.SetFeatureFlags([]string{"feat_c"}, OriginCode, ProductProfiler)

		flags := cfg.FeatureFlags()
		assert.Contains(t, flags, "feat_a")
		assert.Contains(t, flags, "feat_b")
		assert.Contains(t, flags, "feat_c")
	})

	t.Run("feature flags deduplicate across products", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		cfg := Get()

		cfg.SetFeatureFlags([]string{"shared_feat"}, OriginCode, ProductTracer)
		cfg.SetFeatureFlags([]string{"shared_feat"}, OriginCode, ProductProfiler)

		flags := cfg.FeatureFlags()
		assert.Contains(t, flags, "shared_feat")
		assert.Len(t, flags, 1, "duplicate flags should be deduplicated")
	})

	t.Run("service mappings merge across products", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		cfg := Get()

		cfg.SetServiceMapping("web", "frontend", OriginCode, ProductTracer)
		cfg.SetServiceMapping("db", "backend", OriginCode, ProductProfiler)

		mappings := cfg.ServiceMappings()
		assert.Equal(t, "frontend", mappings["web"])
		assert.Equal(t, "backend", mappings["db"])
	})

	t.Run("service mappings deduplicate across products", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		cfg := Get()

		cfg.SetServiceMapping("web", "frontend", OriginCode, ProductTracer)
		cfg.SetServiceMapping("web", "frontend", OriginCode, ProductProfiler)

		mappings := cfg.ServiceMappings()
		assert.Equal(t, "frontend", mappings["web"])
		assert.Len(t, mappings, 1, "identical mapping from two products should not create duplicates")
	})

	t.Run("service mapping same key different value overwrites", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		cfg := Get()

		cfg.SetServiceMapping("web", "frontend-v1", OriginCode, ProductTracer)
		cfg.SetServiceMapping("web", "frontend-v2", OriginCode, ProductProfiler)

		to, ok := cfg.ServiceMapping("web")
		assert.True(t, ok)
		assert.Equal(t, "frontend-v2", to, "last write wins for same mapping key")
	})
}

func TestAPIKey(t *testing.T) {
	t.Run("from env", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()
		t.Setenv("DD_API_KEY", "test-api-key-32charslongfake12")
		cfg := Get()
		require.NotNil(t, cfg)
		assert.Equal(t, "test-api-key-32charslongfake12", cfg.APIKey())
	})
	t.Run("default empty when unset", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()
		cfg := Get()
		require.NotNil(t, cfg)
		assert.Equal(t, "", cfg.APIKey())
	})
}

func TestCIVisibilityAgentlessActive(t *testing.T) {
	// Agentless is only "active" when CI Visibility is also enabled.
	// Agentless alone must not flip agent-bypass behavior in normal tracer mode.
	cases := []struct {
		name      string
		ciVis     string
		agentless string
		want      bool
	}{
		{"both unset", "", "", false},
		{"agentless only", "", "true", false},
		{"ci vis only", "true", "", false},
		{"both set", "true", "true", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetGlobalState()
			defer resetGlobalState()
			if tc.ciVis != "" {
				t.Setenv(constants.CIVisibilityEnabledEnvironmentVariable, tc.ciVis)
			}
			if tc.agentless != "" {
				t.Setenv(constants.CIVisibilityAgentlessEnabledEnvironmentVariable, tc.agentless)
			}
			cfg := CreateNew()
			assert.Equal(t, tc.want, cfg.CIVisibilityAgentlessActive())
		})
	}
}

func TestLogLevel(t *testing.T) {
	for _, tc := range []struct {
		name      string
		env       map[string]string
		wantLevel log.Level
		wantDebug bool
	}{
		{name: "unset", wantLevel: log.LevelInfo},
		{name: "otel info", env: map[string]string{"OTEL_LOG_LEVEL": "info"}, wantLevel: log.LevelInfo},
		{name: "otel warn", env: map[string]string{"OTEL_LOG_LEVEL": "warn"}, wantLevel: log.LevelWarn},
		{name: "otel error", env: map[string]string{"OTEL_LOG_LEVEL": "error"}, wantLevel: log.LevelError},
		{name: "otel case-insensitive", env: map[string]string{"OTEL_LOG_LEVEL": "ErRoR"}, wantLevel: log.LevelError},
		{name: "otel debug", env: map[string]string{"OTEL_LOG_LEVEL": "debug"}, wantLevel: log.LevelDebug, wantDebug: true},
		{name: "otel empty", env: map[string]string{"OTEL_LOG_LEVEL": ""}, wantLevel: log.LevelInfo},
		{name: "otel invalid", env: map[string]string{"OTEL_LOG_LEVEL": "not-a-log-level"}, wantLevel: log.LevelInfo},
		{
			name:      "dd debug wins over otel error",
			env:       map[string]string{"DD_TRACE_DEBUG": "true", "OTEL_LOG_LEVEL": "error"},
			wantLevel: log.LevelDebug, wantDebug: true,
		},
		{
			name:      "dd debug disabled hides otel debug",
			env:       map[string]string{"DD_TRACE_DEBUG": "false", "OTEL_LOG_LEVEL": "debug"},
			wantLevel: log.LevelInfo,
		},
		{
			name:      "dd debug disabled keeps otel warn",
			env:       map[string]string{"DD_TRACE_DEBUG": "false", "OTEL_LOG_LEVEL": "warn"},
			wantLevel: log.LevelWarn,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetGlobalState()
			defer resetGlobalState()
			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			cfg := Get()
			assert.Equal(t, tc.wantLevel, cfg.LogLevel())
			assert.Equal(t, tc.wantDebug, cfg.Debug())
			assert.Equal(t, tc.wantLevel, log.GetLevel(), "loading the config should apply its threshold")
		})
	}

	t.Run("loading keeps an unconfigured threshold", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()
		log.SetLevel(log.LevelError)

		Get()
		assert.Equal(t, log.LevelError, log.GetLevel())
	})

	t.Run("load-time diagnostics honor the threshold", func(t *testing.T) {
		for _, tc := range []struct {
			otelLogLevel string
			wantWarning  bool
		}{
			{otelLogLevel: "", wantWarning: true},
			{otelLogLevel: "warn", wantWarning: true},
			{otelLogLevel: "error", wantWarning: false},
		} {
			t.Run(cmp.Or(tc.otelLogLevel, "unset"), func(t *testing.T) {
				resetGlobalState()
				defer resetGlobalState()
				rl := new(log.RecordLogger)
				defer log.UseLogger(rl)()
				t.Setenv("OTEL_LOG_LEVEL", tc.otelLogLevel)
				t.Setenv("OTEL_LOGS_EXPORTER", "otlp")

				Get()
				warned := slices.ContainsFunc(rl.Logs(), func(l string) bool {
					return strings.Contains(l, "WARN: OTEL_LOGS_EXPORTER is not supported")
				})
				assert.Equal(t, tc.wantWarning, warned, rl.Logs())
			})
		}
	})

	t.Run("debug option lowers env debug mode", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()
		t.Setenv("DD_TRACE_DEBUG", "true")

		cfg := Get()
		assert.Equal(t, log.LevelDebug, log.GetLevel())
		cfg.SetDebug(false, telemetry.OriginCode)
		assert.Equal(t, log.LevelInfo, cfg.LogLevel())
	})

	t.Run("debug option overrides otel threshold", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()
		t.Setenv("OTEL_LOG_LEVEL", "error")

		cfg := Get()
		cfg.SetDebug(true, telemetry.OriginCode)
		assert.Equal(t, log.LevelDebug, cfg.LogLevel())

		cfg.SetDebug(false, telemetry.OriginCode)
		assert.Equal(t, log.LevelError, cfg.LogLevel())
	})
}

func TestAgentTimeout(t *testing.T) {
	t.Run("default is 10s when unset", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		cfg := Get()
		require.NotNil(t, cfg)

		assert.Equal(t, 10*time.Second, cfg.AgentTimeout())
	})

	t.Run("DD_TRACE_AGENT_TIMEOUT overrides default", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("DD_TRACE_AGENT_TIMEOUT", "30")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.Equal(t, 30*time.Second, cfg.AgentTimeout())
	})

	t.Run("invalid DD_TRACE_AGENT_TIMEOUT falls back to default", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("DD_TRACE_AGENT_TIMEOUT", "not-a-number")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.Equal(t, 10*time.Second, cfg.AgentTimeout())
	})

	t.Run("negative DD_TRACE_AGENT_TIMEOUT falls back to default", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("DD_TRACE_AGENT_TIMEOUT", "-5")

		cfg := Get()
		require.NotNil(t, cfg)

		assert.Equal(t, 10*time.Second, cfg.AgentTimeout())
	})

	t.Run("SetAgentTimeout updates value", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		cfg := Get()
		require.NotNil(t, cfg)

		cfg.SetAgentTimeout(45*time.Second, OriginCalculated)
		assert.Equal(t, 45*time.Second, cfg.AgentTimeout())
	})
}

func TestSamplingRulesFileFallback(t *testing.T) {
	writeRulesFile := func(t *testing.T, contents string) string {
		t.Helper()
		f, err := os.CreateTemp(t.TempDir(), "sampling-rules-*.json")
		require.NoError(t, err)
		_, err = f.WriteString(contents)
		require.NoError(t, err)
		require.NoError(t, f.Close())
		return f.Name()
	}

	t.Run("DD_TRACE_SAMPLING_RULES_FILE is used when inline is unset", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		path := writeRulesFile(t, `[{"name": "web.request", "sample_rate": 1.0}]`)
		t.Setenv("DD_TRACE_SAMPLING_RULES_FILE", path)

		cfg := Get()
		require.NotNil(t, cfg)
		require.Len(t, cfg.TraceSamplingRules(), 1)
	})

	t.Run("DD_TRACE_SAMPLING_RULES takes precedence over _FILE", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		path := writeRulesFile(t, `[{"name": "from-file", "sample_rate": 1.0}]`)
		t.Setenv("DD_TRACE_SAMPLING_RULES_FILE", path)
		t.Setenv("DD_TRACE_SAMPLING_RULES", `[{"name": "web.request", "sample_rate": 0.5}]`)

		cfg := Get()
		require.NotNil(t, cfg)
		require.Len(t, cfg.TraceSamplingRules(), 1)
		assert.True(t, cfg.TraceSamplingRules()[0].Name.MatchString("web.request"))
	})

	t.Run("DD_SPAN_SAMPLING_RULES_FILE is used when inline is unset", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		path := writeRulesFile(t, `[{"service": "test.?", "name": "web.*", "sample_rate": 1.0, "max_per_second": 100}]`)
		t.Setenv("DD_SPAN_SAMPLING_RULES_FILE", path)

		cfg := Get()
		require.NotNil(t, cfg)
		require.Len(t, cfg.SpanSamplingRules(), 1)
	})

	t.Run("unreadable _FILE path does not panic and yields no rules", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("DD_TRACE_SAMPLING_RULES_FILE", "/nonexistent/path/rules.json")

		cfg := Get()
		require.NotNil(t, cfg)
		assert.Empty(t, cfg.TraceSamplingRules())
	})
}

// TestSamplingRulesEnvPrecedenceOverCode verifies that DD_TRACE_SAMPLING_RULES and
// DD_SPAN_SAMPLING_RULES (whether inline or via _FILE) take precedence over
// programmatic WithSamplingRules calls (origin=OriginCode), per the precedence
// documented in ddtrace/tracer/doc.go.
func TestSamplingRulesEnvPrecedenceOverCode(t *testing.T) {
	codeRules := samplingrules.TraceSamplingRules(samplingrules.Rule{Rate: 0.9})
	codeSpanRules := samplingrules.SpanSamplingRules(samplingrules.Rule{Rate: 0.9})

	t.Run("trace: env-set rules block a later code call", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("DD_TRACE_SAMPLING_RULES", `[{"name": "web.request", "sample_rate": 0.5}]`)

		cfg := Get()
		require.NotNil(t, cfg)
		before := cfg.TraceSamplingRules()
		require.Len(t, before, 1)

		cfg.SetTraceSamplingRules(codeRules, telemetry.OriginCode, ProductTracer)

		assert.Equal(t, before, cfg.TraceSamplingRules(),
			"WithSamplingRules must not override rules already set via DD_TRACE_SAMPLING_RULES")
	})

	t.Run("span: env-set rules block a later code call", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("DD_SPAN_SAMPLING_RULES", `[{"service": "test.?", "name": "web.*", "sample_rate": 1.0}]`)

		cfg := Get()
		require.NotNil(t, cfg)
		before := cfg.SpanSamplingRules()
		require.Len(t, before, 1)

		cfg.SetSpanSamplingRules(codeSpanRules, telemetry.OriginCode, ProductTracer)

		assert.Equal(t, before, cfg.SpanSamplingRules(),
			"WithSamplingRules must not override rules already set via DD_SPAN_SAMPLING_RULES")
	})

	t.Run("trace: code call applies when nothing else set it", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		cfg := Get()
		require.NotNil(t, cfg)
		require.Empty(t, cfg.TraceSamplingRules())

		cfg.SetTraceSamplingRules(codeRules, telemetry.OriginCode, ProductTracer)

		assert.Equal(t, codeRules, cfg.TraceSamplingRules())
	})

	t.Run("trace: a second code call from the same product still applies", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		cfg := Get()
		require.NotNil(t, cfg)

		cfg.SetTraceSamplingRules(codeRules, telemetry.OriginCode, ProductTracer)
		otherRules := samplingrules.TraceSamplingRules(samplingrules.Rule{Rate: 0.1})
		cfg.SetTraceSamplingRules(otherRules, telemetry.OriginCode, ProductTracer)

		assert.Equal(t, otherRules, cfg.TraceSamplingRules())
	})
}

func TestLLMObsEnvVars(t *testing.T) {
	t.Run("defaults when unset", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		cfg := Get()
		assert.False(t, cfg.LLMObsEnabled())
		assert.Empty(t, cfg.LLMObsMLApp())
		assert.Empty(t, cfg.LLMObsProjectName())
		assert.Nil(t, cfg.LLMObsAgentlessEnabled())
	})

	t.Run("loads from env vars", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("DD_LLMOBS_ENABLED", "true")
		t.Setenv("DD_LLMOBS_ML_APP", "my-app")
		t.Setenv("DD_LLMOBS_PROJECT_NAME", "my-project")
		t.Setenv("DD_LLMOBS_AGENTLESS_ENABLED", "false")

		cfg := Get()
		assert.True(t, cfg.LLMObsEnabled())
		assert.Equal(t, "my-app", cfg.LLMObsMLApp())
		assert.Equal(t, "my-project", cfg.LLMObsProjectName())
		require.NotNil(t, cfg.LLMObsAgentlessEnabled())
		assert.False(t, *cfg.LLMObsAgentlessEnabled())
	})

	t.Run("DD_LLMOBS_AGENTLESS_ENABLED unset stays nil, not false", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		// Regression guard for the p.IsSet check in loadConfig: unset must stay
		// nil (tri-state), not collapse to GetBool's zero-value false.
		cfg := Get()
		assert.Nil(t, cfg.LLMObsAgentlessEnabled())
	})

	t.Run("DD_LLMOBS_AGENTLESS_ENABLED unparseable value stays nil, not false", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()
		// Regression guard: an unparseable value must be treated the same as
		// unset (nil), not silently coerced into an explicit false. Before the
		// fix, IsSet only checked the string was non-empty, so GetBool's
		// parse-error fallback to its default (false) was mistaken for an
		// explicit false.
		t.Setenv("DD_LLMOBS_AGENTLESS_ENABLED", "garbage")
		cfg := Get()
		assert.Nil(t, cfg.LLMObsAgentlessEnabled())
	})
}

func TestLLMObsPromptEnvVars(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()
		cfg := Get()
		assert.Equal(t, time.Minute, cfg.LLMObsPromptsCacheTTL())
		assert.Equal(t, 5*time.Second, cfg.LLMObsPromptsTimeout())
		assert.False(t, cfg.LLMObsPromptsFileCacheEnabled())
		assert.Empty(t, cfg.LLMObsPromptsCacheDir())
	})

	for _, test := range []struct {
		name, ttl, ttlAlias, timeout, timeoutAlias string
		wantTTL, wantTimeout                       time.Duration
	}{
		{name: "values", ttl: "1.5", timeout: "0", wantTTL: 1500 * time.Millisecond, wantTimeout: 0},
		{name: "aliases", ttlAlias: "2", timeoutAlias: "3", wantTTL: 2 * time.Second, wantTimeout: 3 * time.Second},
		{name: "canonical wins over alias", ttl: "4", ttlAlias: "2", timeout: "6", timeoutAlias: "3", wantTTL: 4 * time.Second, wantTimeout: 6 * time.Second},
		{name: "nonpositive ttl disables", ttl: "-1", wantTTL: -time.Second, wantTimeout: 5 * time.Second},
		{name: "invalid", ttl: "NaN", timeout: "-1", wantTTL: time.Minute, wantTimeout: 5 * time.Second},
		{name: "overflow", ttl: "1e100", timeout: "1e100", wantTTL: time.Minute, wantTimeout: 5 * time.Second},
		{name: "maximum duration", ttl: strconv.FormatFloat(maxDurationSeconds, 'g', -1, 64), timeout: strconv.FormatFloat(maxDurationSeconds, 'g', -1, 64), wantTTL: time.Duration(maxDurationSeconds) * time.Second, wantTimeout: time.Duration(maxDurationSeconds) * time.Second},
	} {
		t.Run(test.name, func(t *testing.T) {
			resetGlobalState()
			defer resetGlobalState()
			if test.ttl != "" {
				t.Setenv("DD_LLMOBS_PROMPTS_CACHE_TTL", test.ttl)
			}
			if test.ttlAlias != "" {
				t.Setenv("DD_LLMOBS_PROMPTS_CACHE_TTL_SECONDS", test.ttlAlias)
			}
			if test.timeout != "" {
				t.Setenv("DD_LLMOBS_PROMPTS_TIMEOUT", test.timeout)
			}
			if test.timeoutAlias != "" {
				t.Setenv("DD_LLMOBS_PROMPTS_TIMEOUT_SECONDS", test.timeoutAlias)
			}
			cfg := Get()
			assert.Equal(t, test.wantTTL, cfg.LLMObsPromptsCacheTTL())
			assert.Equal(t, test.wantTimeout, cfg.LLMObsPromptsTimeout())
		})
	}

	t.Run("file cache", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()
		t.Setenv("DD_LLMOBS_PROMPTS_FILE_CACHE_ENABLED", "true")
		t.Setenv("DD_LLMOBS_PROMPTS_CACHE_DIR", "/tmp/prompts")
		cfg := Get()
		assert.True(t, cfg.LLMObsPromptsFileCacheEnabled())
		assert.Equal(t, "/tmp/prompts", cfg.LLMObsPromptsCacheDir())
	})
}

func TestReportEffectiveStatsComputation(t *testing.T) {
	resetGlobalState()
	defer resetGlobalState()

	rec := new(telemetrytest.RecordClient)
	defer telemetry.MockClient(rec)()

	cfg := Get()
	require.NotNil(t, cfg)
	before := cfg.StatsComputationEnabled()

	// The first report must fire even though false is the zero value — this
	// is exactly what the tri-state (vs. a plain atomic.Bool) buys.
	assert.True(t, cfg.ReportEffectiveStatsComputation(false))
	assert.False(t, cfg.ReportEffectiveStatsComputation(false), "repeating the same value must not re-report")
	assert.True(t, cfg.ReportEffectiveStatsComputation(true), "a changed value must report")
	assert.False(t, cfg.ReportEffectiveStatsComputation(true), "repeating the new value must not re-report")

	// StatsComputationEnabled itself must be untouched by any of this.
	assert.Equal(t, before, cfg.StatsComputationEnabled())

	var reports []bool
	for _, c := range rec.Configuration {
		if c.Name == "DD_TRACE_STATS_COMPUTATION_ENABLED" && c.Origin == telemetry.OriginCalculated {
			reports = append(reports, c.Value.(bool))
		}
	}
	assert.Equal(t, []bool{false, true}, reports)
}

func TestExperimentalFlaggingProviderEnabled(t *testing.T) {
	t.Run("unset", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		cfg := Get()
		enabled, explicit := cfg.ExperimentalFlaggingProviderEnabled()
		assert.False(t, enabled)
		assert.False(t, explicit)
	})

	t.Run("explicitly set", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("DD_EXPERIMENTAL_FLAGGING_PROVIDER_ENABLED", "true")
		cfg := Get()
		enabled, explicit := cfg.ExperimentalFlaggingProviderEnabled()
		assert.True(t, enabled)
		assert.True(t, explicit)
	})
}

func TestFeatureFlagsEnabled(t *testing.T) {
	t.Run("unset stays not-explicit", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		cfg := Get()
		enabled, explicit := cfg.FeatureFlagsEnabled()
		assert.False(t, explicit)
		assert.False(t, enabled)
	})

	t.Run("explicit true", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("DD_FEATURE_FLAGS_ENABLED", "true")
		cfg := Get()
		enabled, explicit := cfg.FeatureFlagsEnabled()
		assert.True(t, explicit)
		assert.True(t, enabled)
	})

	t.Run("explicit false", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("DD_FEATURE_FLAGS_ENABLED", "false")
		cfg := Get()
		enabled, explicit := cfg.FeatureFlagsEnabled()
		assert.True(t, explicit)
		assert.False(t, enabled)
	})

	t.Run("unparseable value stays not-explicit", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		// Regression guard: an unparseable value must be treated the same as
		// unset (not explicit), not silently coerced into an explicit false.
		t.Setenv("DD_FEATURE_FLAGS_ENABLED", "garbage")
		cfg := Get()
		_, explicit := cfg.FeatureFlagsEnabled()
		assert.False(t, explicit)
	})
}

func TestFlagEvalTelemetryOptOutEnabled(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{"", false},
		{"true", true},
		{"false", false},
		{"invalid", false},
	} {
		t.Run(tc.value, func(t *testing.T) {
			t.Setenv("DD_FEATURE_FLAGS_EVALUATION_TELEMETRY_PER_SUBJECT_OPT_OUT_ENABLED", tc.value)
			assert.Equal(t, tc.want, loadConfig().FlagEvalTelemetryOptOutEnabled())
		})
	}
}

func TestFeatureFlagsExposuresDatadogLoggingEnabled(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{"", true}, {"true", true}, {"false", false}, {"invalid", true},
	} {
		t.Run(tc.value, func(t *testing.T) {
			t.Setenv("DD_FEATURE_FLAGS_EXPOSURES_DATADOG_LOGGING_ENABLED", tc.value)
			assert.Equal(t, tc.want, loadConfig().FeatureFlagsExposuresDatadogLoggingEnabled())
		})
	}
}

func TestFeatureFlagsExperimentationOptOutMode(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value *string
		want  string
	}{
		{"unset", nil, "disabled"},
		{"empty", new(""), "disabled"},
		{"disabled", new("disabled"), "disabled"},
		{"immediate", new("immediate"), "immediate"},
		{"normalization deferred to provider", new(" IMMEDIATE "), " IMMEDIATE "},
		{"validation deferred to provider", new("unsupported"), "unsupported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const key = "DD_FEATURE_FLAGS_EXPERIMENTATION_OPT_OUT_MODE"
			t.Setenv(key, "")
			if tc.value == nil {
				require.NoError(t, os.Unsetenv(key))
			} else {
				t.Setenv(key, *tc.value)
			}
			assert.Equal(t, tc.want, loadConfig().FeatureFlagsExperimentationOptOutMode())
		})
	}
}

func TestFeatureFlagsConfigurationSource(t *testing.T) {
	t.Run("default", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		cfg := Get()
		source, explicit := cfg.FeatureFlagsConfigurationSource()
		assert.Equal(t, "agentless", source)
		assert.False(t, explicit)
	})

	t.Run("explicitly set", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		t.Setenv("DD_FEATURE_FLAGS_CONFIGURATION_SOURCE", "remote_config")
		cfg := Get()
		source, explicit := cfg.FeatureFlagsConfigurationSource()
		assert.Equal(t, "remote_config", source)
		assert.True(t, explicit)
	})

	t.Run("blank but set is still explicit", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		// A whitespace-only value is explicit here on purpose: deciding what a
		// blank source means belongs to openfeature.resolveSource, which falls
		// through to the later precedence rules. Coercing it to non-explicit at
		// this layer would hide the distinction from that decision.
		t.Setenv("DD_FEATURE_FLAGS_CONFIGURATION_SOURCE", "   ")
		cfg := Get()
		source, explicit := cfg.FeatureFlagsConfigurationSource()
		assert.Equal(t, "   ", source)
		assert.True(t, explicit)
	})
}

func TestFeatureFlagsAgentlessBaseURL(t *testing.T) {
	resetGlobalState()
	defer resetGlobalState()

	t.Setenv("DD_FEATURE_FLAGS_CONFIGURATION_SOURCE_AGENTLESS_BASE_URL", "https://example.com")
	cfg := Get()
	assert.Equal(t, "https://example.com", cfg.FeatureFlagsAgentlessBaseURL())
}

func TestFeatureFlagsAgentlessPollInterval(t *testing.T) {
	for _, tt := range []struct {
		value    string
		expected time.Duration
	}{
		{"", 30 * time.Second},
		{"0", 30 * time.Second},
		{"-1", 30 * time.Second},
		{"3601", 30 * time.Second},
		{"abc", 30 * time.Second},
		{"3600", 3600 * time.Second},
		{"60", 60 * time.Second},
	} {
		t.Run(tt.value, func(t *testing.T) {
			resetGlobalState()
			defer resetGlobalState()

			if tt.value != "" {
				t.Setenv("DD_FEATURE_FLAGS_CONFIGURATION_SOURCE_AGENTLESS_POLL_INTERVAL_SECONDS", tt.value)
			}
			cfg := Get()
			assert.Equal(t, tt.expected, cfg.FeatureFlagsAgentlessPollInterval())
		})
	}
}

func TestFeatureFlagsAgentlessRequestTimeout(t *testing.T) {
	for _, tt := range []struct {
		value    string
		expected time.Duration
	}{
		{"", 5 * time.Second},
		{"0", 5 * time.Second},
		{"-5", 5 * time.Second},
		{"x", 5 * time.Second},
		{"10", 10 * time.Second},
		{"300", 300 * time.Second},
		{"301", 5 * time.Second},
		// Regression guard: without an upper bound, this value overflows int64
		// once converted to a time.Duration and multiplied by time.Second,
		// wrapping to a negative duration that would disable the HTTP client's
		// timeout enforcement entirely.
		{"9223372037", 5 * time.Second},
	} {
		t.Run(tt.value, func(t *testing.T) {
			resetGlobalState()
			defer resetGlobalState()

			if tt.value != "" {
				t.Setenv("DD_FEATURE_FLAGS_CONFIGURATION_SOURCE_AGENTLESS_REQUEST_TIMEOUT_SECONDS", tt.value)
			}
			cfg := Get()
			assert.Equal(t, tt.expected, cfg.FeatureFlagsAgentlessRequestTimeout())
		})
	}
}

func TestFlaggingProviderInitTimeout(t *testing.T) {
	for _, tt := range []struct {
		value    string
		expected time.Duration
	}{
		{"", 10000 * time.Millisecond},
		{"0", 10000 * time.Millisecond},
		{"-1", 10000 * time.Millisecond},
		{"abc", 10000 * time.Millisecond},
		{"5000", 5000 * time.Millisecond},
		{"9223372036854775807", 10000 * time.Millisecond}, // math.MaxInt64: overflows on conversion, must fall back
	} {
		t.Run(tt.value, func(t *testing.T) {
			resetGlobalState()
			defer resetGlobalState()

			if tt.value != "" {
				t.Setenv("DD_EXPERIMENTAL_FLAGGING_PROVIDER_INITIALIZATION_TIMEOUT_MS", tt.value)
			}
			cfg := Get()
			assert.Equal(t, tt.expected, cfg.FlaggingProviderInitTimeout())
		})
	}
}

func TestResolveBLRPMaxQueueSize(t *testing.T) {
	t.Run("falls back to default on zero", func(t *testing.T) {
		t.Setenv("OTEL_BLRP_MAX_QUEUE_SIZE", "0")
		size := loadConfig().BLRPMaxQueueSize()
		assert.Equal(t, 2048, size)
	})

	t.Run("falls back to default on negative", func(t *testing.T) {
		t.Setenv("OTEL_BLRP_MAX_QUEUE_SIZE", "-100")
		size := loadConfig().BLRPMaxQueueSize()
		assert.Equal(t, 2048, size)
	})
}

func TestResolveBLRPScheduleDelay(t *testing.T) {
	for _, tc := range []struct {
		value    string
		expected time.Duration
	}{
		{value: "", expected: time.Second},
		{value: "invalid", expected: time.Second},
		{value: "0", expected: time.Second},
		{value: "-100", expected: time.Second},
		{value: "500", expected: 500 * time.Millisecond},
	} {
		t.Run(tc.value, func(t *testing.T) {
			t.Setenv("OTEL_BLRP_SCHEDULE_DELAY", tc.value)
			assert.Equal(t, tc.expected, loadConfig().BLRPScheduleDelay())
		})
	}
}

func TestResolveBLRPExportTimeout(t *testing.T) {
	for _, tc := range []struct {
		value    string
		expected time.Duration
	}{
		{value: "", expected: 30 * time.Second},
		{value: "invalid", expected: 30 * time.Second},
		{value: "0", expected: 30 * time.Second},
		{value: "-100", expected: 30 * time.Second},
		{value: "15000", expected: 15 * time.Second},
	} {
		t.Run(tc.value, func(t *testing.T) {
			t.Setenv("OTEL_BLRP_EXPORT_TIMEOUT", tc.value)
			assert.Equal(t, tc.expected, loadConfig().BLRPExportTimeout())
		})
	}
}

func TestResolveBLRPMaxExportBatchSize(t *testing.T) {
	t.Run("falls back to default on zero", func(t *testing.T) {
		t.Setenv("OTEL_BLRP_MAX_EXPORT_BATCH_SIZE", "0")
		size := loadConfig().BLRPMaxExportBatchSize()
		assert.Equal(t, 512, size)
	})

	t.Run("falls back to default on negative", func(t *testing.T) {
		t.Setenv("OTEL_BLRP_MAX_EXPORT_BATCH_SIZE", "-100")
		size := loadConfig().BLRPMaxExportBatchSize()
		assert.Equal(t, 512, size)
	})
}

func TestRuntimeMetricsProtocol(t *testing.T) {
	for _, tc := range []struct{ name, generic, signal, expected string }{
		{"signal over generic", "http/protobuf", "grpc", "grpc"},
		{"generic fallback", "grpc", "", "grpc"},
		{"normalized", "  GRPC  ", "", "grpc"},
		{"http/json from signal", "", "HTTP/JSON", "http/json"},
		{"http/json from generic", "http/json", "", "http/json"},
		{"empty defaults to http/protobuf", "", "", "http/protobuf"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", tc.generic)
			t.Setenv("OTEL_EXPORTER_OTLP_METRICS_PROTOCOL", tc.signal)
			assert.Equal(t, tc.expected, loadConfig().RuntimeMetricsProtocol())
		})
	}

	t.Run("unsupported value warns and falls back to http/protobuf", func(t *testing.T) {
		logger := new(log.RecordLogger)
		defer log.UseLogger(logger)()
		t.Setenv("DD_METRICS_OTEL_ENABLED", "true")
		t.Setenv("OTEL_EXPORTER_OTLP_METRICS_PROTOCOL", "websocket")
		assert.Equal(t, "http/protobuf", loadConfig().RuntimeMetricsProtocol())
		assert.Contains(t, strings.Join(logger.Logs(), "\n"), "Unsupported OTEL_EXPORTER_OTLP_METRICS_PROTOCOL value")
	})

	t.Run("unsupported value does not warn when OTel metrics are off", func(t *testing.T) {
		logger := new(log.RecordLogger)
		defer log.UseLogger(logger)()
		t.Setenv("DD_METRICS_OTEL_ENABLED", "false")
		t.Setenv("OTEL_EXPORTER_OTLP_METRICS_PROTOCOL", "websocket")
		assert.Equal(t, "http/protobuf", loadConfig().RuntimeMetricsProtocol())
		assert.NotContains(t, strings.Join(logger.Logs(), "\n"), "Unsupported OTEL_EXPORTER_OTLP_METRICS_PROTOCOL value")
	})
}

func TestOTLPCompression(t *testing.T) {
	t.Run("defaults to none", func(t *testing.T) {
		cfg := loadConfig()
		assert.Equal(t, "none", cfg.OTLPLogsCompression())
		assert.Equal(t, "none", cfg.RuntimeMetricsCompression())
	})

	t.Run("generic key applies to both signals", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_COMPRESSION", " GZIP ")
		cfg := loadConfig()
		assert.Equal(t, "gzip", cfg.OTLPLogsCompression())
		assert.Equal(t, "gzip", cfg.RuntimeMetricsCompression())
	})

	t.Run("signal key wins over generic", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_COMPRESSION", "gzip")
		t.Setenv("OTEL_EXPORTER_OTLP_LOGS_COMPRESSION", "none")
		t.Setenv("OTEL_EXPORTER_OTLP_METRICS_COMPRESSION", "none")
		cfg := loadConfig()
		assert.Equal(t, "none", cfg.OTLPLogsCompression())
		assert.Equal(t, "none", cfg.RuntimeMetricsCompression())
	})

	t.Run("unsupported value warns and falls back to none", func(t *testing.T) {
		logger := new(log.RecordLogger)
		defer log.UseLogger(logger)()
		t.Setenv("DD_LOGS_OTEL_ENABLED", "true")
		t.Setenv("OTEL_EXPORTER_OTLP_LOGS_COMPRESSION", "zstd")
		assert.Equal(t, "none", loadConfig().OTLPLogsCompression())
		assert.Contains(t, strings.Join(logger.Logs(), "\n"), "Unsupported OTEL_EXPORTER_OTLP_LOGS_COMPRESSION value")
	})
}

func TestRuntimeMetricsEndpoint(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		env                            map[string]string
		httpHost, httpPath, grpcTarget string
		insecure                       bool
		httpURL, grpcURL               string
	}{
		{"default", nil, "localhost:4318", "/v1/metrics", "localhost:4317", true, "http://localhost:4318/v1/metrics", "http://localhost:4317"},
		{"agent URL", map[string]string{"DD_TRACE_AGENT_URL": "http://agent:8126/v1.0/traces", "DD_AGENT_HOST": "host"}, "agent:4318", "/v1/metrics", "agent:4317", true, "http://agent:4318/v1/metrics", "http://agent:4317"},
		{"https agent URL", map[string]string{"DD_TRACE_AGENT_URL": "https://agent"}, "agent:4318", "/v1/metrics", "agent:4317", false, "https://agent:4318/v1/metrics", "https://agent:4317"},
		{"invalid agent URL", map[string]string{"DD_TRACE_AGENT_URL": "://invalid-url", "DD_AGENT_HOST": "host"}, "host:4318", "/v1/metrics", "host:4317", true, "http://host:4318/v1/metrics", "http://host:4317"},
		{"unsupported agent URL scheme", map[string]string{"DD_TRACE_AGENT_URL": "tcp://agent:8126", "DD_AGENT_HOST": "host"}, "host:4318", "/v1/metrics", "host:4317", true, "http://host:4318/v1/metrics", "http://host:4317"},
		{"unix agent URL", map[string]string{"DD_TRACE_AGENT_URL": "unix:///var/run/datadog/apm.socket", "DD_AGENT_HOST": "host"}, "localhost:4318", "/v1/metrics", "localhost:4317", true, "http://localhost:4318/v1/metrics", "http://localhost:4317"},
		{"generic prefix", map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://collector:4318/prefix/"}, "collector:4318", "/prefix/v1/metrics", "collector:4318/prefix", true, "http://collector:4318/prefix/v1/metrics", "http://collector:4318/prefix"},
		{"signal exact", map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://generic:4318/prefix", "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT": "https://signal:443/custom/"}, "signal:443", "/custom/", "signal:443/custom", false, "https://signal:443/custom/", "https://signal:443/custom"},
		{"signal root", map[string]string{"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT": "http://signal:4318"}, "signal:4318", "/", "signal:4318", true, "http://signal:4318/", "http://signal:4318"},
		{"invalid signal", map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://generic:4318", "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT": "http://%"}, "generic:4318", "/v1/metrics", "generic:4318", true, "http://generic:4318/v1/metrics", "http://generic:4318"},
		{"both invalid", map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://%", "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT": "http://%"}, "localhost:4318", "/v1/metrics", "localhost:4317", false, "https://localhost:4318/v1/metrics", "https://localhost:4317"},
		{"whitespace", map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "   "}, "localhost:4318", "/v1/metrics", "localhost:4317", false, "https://localhost:4318/v1/metrics", "https://localhost:4317"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			cfg := loadConfig()
			httpHost, httpPath, insecure := cfg.RuntimeMetricsHTTPEndpoint()
			assert.Equal(t, tc.httpHost, httpHost)
			assert.Equal(t, tc.httpPath, httpPath)
			assert.Equal(t, tc.insecure, insecure)
			grpcTarget, _ := cfg.RuntimeMetricsGRPCEndpoint()
			assert.Equal(t, tc.grpcTarget, grpcTarget)
			assert.Equal(t, tc.httpURL, cfg.RuntimeMetricsHTTPURL())
			assert.Equal(t, tc.grpcURL, cfg.RuntimeMetricsGRPCURL())
		})
	}
}

func TestRuntimeMetricsInsecurePrecedence(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "https://collector:4318")
	t.Setenv("OTEL_EXPORTER_OTLP_INSECURE", "true")
	_, _, insecure := loadConfig().RuntimeMetricsHTTPEndpoint()
	assert.True(t, insecure)
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_INSECURE", "false")
	_, _, insecure = loadConfig().RuntimeMetricsHTTPEndpoint()
	assert.False(t, insecure)
}

func TestRuntimeMetricsHeaders(t *testing.T) {
	for _, tc := range []struct {
		name, signal string
		expected     map[string]string
	}{
		{"generic", "", map[string]string{"Authorization": "Bearer token"}},
		{"blank signal", "  ", map[string]string{"Authorization": "Bearer token"}},
		{"signal replaces", "x-key=a%2Bb", map[string]string{"x-key": "a+b"}},
		{"invalid signal replaces", "invalid,bad key=value,bad=%XX,=value", nil},
		{"mixed", "bad key=x,good=some%20value,empty=", map[string]string{"good": "some value", "empty": ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "Authorization=Bearer%20token")
			t.Setenv("OTEL_EXPORTER_OTLP_METRICS_HEADERS", tc.signal)
			assert.Equal(t, tc.expected, loadConfig().RuntimeMetricsHeaders())
		})
	}
}

func TestRuntimeMetricsReaderResolution(t *testing.T) {
	for _, tc := range []struct {
		raw               string
		interval, timeout time.Duration
	}{
		{"", 10 * time.Second, 7500 * time.Millisecond},
		{"bad", 10 * time.Second, 7500 * time.Millisecond},
		{"0", 10 * time.Second, 7500 * time.Millisecond},
		{"-1", 10 * time.Second, 7500 * time.Millisecond},
		{"25", 25 * time.Millisecond, 25 * time.Millisecond},
		{" 25 ", 10 * time.Second, 7500 * time.Millisecond},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			t.Setenv("OTEL_METRIC_EXPORT_INTERVAL", tc.raw)
			t.Setenv("OTEL_METRIC_EXPORT_TIMEOUT", tc.raw)
			cfg := loadConfig()
			assert.Equal(t, tc.interval, cfg.RuntimeMetricsExportInterval())
			assert.Equal(t, tc.timeout, cfg.RuntimeMetricsExportTimeout())
		})
	}
}

func TestRuntimeMetricsReaderOverflow(t *testing.T) {
	t.Setenv("OTEL_METRIC_EXPORT_INTERVAL", "9223372036854775807")
	t.Setenv("OTEL_METRIC_EXPORT_TIMEOUT", "9223372036854775807")
	cfg := loadConfig()
	if strconv.IntSize == 64 {
		assert.Equal(t, -time.Millisecond, cfg.RuntimeMetricsExportInterval())
		assert.Equal(t, -time.Millisecond, cfg.RuntimeMetricsExportTimeout())
	} else {
		assert.Equal(t, defaultRuntimeMetricsExportInterval, cfg.RuntimeMetricsExportInterval())
		assert.Equal(t, defaultRuntimeMetricsExportTimeout, cfg.RuntimeMetricsExportTimeout())
	}
}

func TestRuntimeMetricsTemporality(t *testing.T) {
	for _, tc := range []struct {
		raw, expected string
		wantWarn      bool
	}{
		{"", "delta", false},
		{" CUMULATIVE ", "cumulative", false},
		{"DELTA", "delta", false},
		{"lowmemory", "delta", true},
		{"unknown", "delta", true},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			t.Setenv("DD_METRICS_OTEL_ENABLED", "true")
			t.Setenv("OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE", tc.raw)
			tp := new(log.RecordLogger)
			defer log.UseLogger(tp)()
			assert.Equal(t, tc.expected, loadConfig().RuntimeMetricsTemporalityPreference())
			logs := strings.Join(tp.Logs(), "\n")
			if tc.wantWarn {
				assert.Contains(t, logs, "Unsupported OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE")
				return
			}
			assert.NotContains(t, logs, "OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE")
		})
	}
}

func TestRuntimeMetricsTemporalityNoWarningWhenDisabled(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE", "unknown")
	tp := new(log.RecordLogger)
	defer log.UseLogger(tp)()
	assert.Equal(t, "delta", loadConfig().RuntimeMetricsTemporalityPreference())
	assert.NotContains(t, strings.Join(tp.Logs(), "\n"), "OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE")
}

func TestOTLPTraceURLInvalidSignalFallback(t *testing.T) {
	for _, endpoint := range []string{"grpc://traces-collector:4317", "traces-collector:4318/v1/traces"} {
		t.Run(endpoint, func(t *testing.T) {
			t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", endpoint)
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://collector:4318/base")
			assert.Equal(t, "http://collector:4318/base/v1/traces", loadConfig().OTLPTraceURL())
		})
	}
}

func TestInjectDatadogAttributeEnabled(t *testing.T) {
	services := []struct {
		name    string
		env     string
		enabled func(*Config) bool
	}{
		{"kinesis", "DD_TRACE_KINESIS_INJECT_DATADOG_ATTRIBUTE_ENABLED", (*Config).KinesisInjectDatadogAttributeEnabled},
		{"eventbridge", "DD_TRACE_EVENTBRIDGE_INJECT_DATADOG_ATTRIBUTE_ENABLED", (*Config).EventBridgeInjectDatadogAttributeEnabled},
		{"sqs", "DD_TRACE_SQS_INJECT_DATADOG_ATTRIBUTE_ENABLED", (*Config).SQSInjectDatadogAttributeEnabled},
		{"sns", "DD_TRACE_SNS_INJECT_DATADOG_ATTRIBUTE_ENABLED", (*Config).SNSInjectDatadogAttributeEnabled},
		{"sfn", "DD_TRACE_SFN_INJECT_DATADOG_ATTRIBUTE_ENABLED", (*Config).SFNInjectDatadogAttributeEnabled},
	}
	// Neutralize values inherited from the environment of the test process. The subtests set the
	// one they need.
	for _, s := range services {
		t.Setenv(s.env, "")
	}

	t.Run("default", func(t *testing.T) {
		resetGlobalState()
		defer resetGlobalState()

		cfg := Get()
		for _, s := range services {
			assert.True(t, s.enabled(cfg), s.name)
		}
	})

	for _, disabled := range services {
		t.Run("only "+disabled.name+" disabled", func(t *testing.T) {
			resetGlobalState()
			defer resetGlobalState()
			t.Setenv(disabled.env, "false")

			cfg := Get()
			for _, s := range services {
				assert.Equal(t, s.name != disabled.name, s.enabled(cfg), s.name)
			}
		})
	}
}

func TestOtelResourceAttributesWithSpaces(t *testing.T) {
	t.Run("single tag with a space and a trailing comma", func(t *testing.T) {
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "service.name=my app,")

		assert.Equal(t, map[string]any{"service": "my app"}, loadConfig().GlobalTags())
	})

	t.Run("several tags with spaces", func(t *testing.T) {
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "service.name=my app,custom=a b")

		assert.Equal(t, map[string]any{"service": "my app", "custom": "a b"}, loadConfig().GlobalTags())
	})
}

func TestOtelResourceAttributesGlobalTags(t *testing.T) {
	t.Run("a ':' in a key is kept in the tag name", func(t *testing.T) {
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "a:b=v,k=x")

		assert.Equal(t, map[string]any{"a:b": "v", "k": "x"}, loadConfig().GlobalTags())
	})

	t.Run("percent-encoded separators are decoded", func(t *testing.T) {
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "resource.test=comma%2Cequals%3Dvalue")

		assert.Equal(t, "comma,equals=value", loadConfig().GlobalTags()["resource.test"])
	})

	t.Run("percent-encoded spaces and colons are decoded", func(t *testing.T) {
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "k=hello%20world,a%3Ab=v")

		assert.Equal(t, map[string]any{"k": "hello world", "a:b": "v"}, loadConfig().GlobalTags())
	})

	t.Run("an unencoded '%' discards the whole value", func(t *testing.T) {
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "service.name=otel,discount=50%")

		assert.Nil(t, loadConfig().GlobalTags())
	})

	t.Run("DD_TAGS wins over OTEL_RESOURCE_ATTRIBUTES", func(t *testing.T) {
		t.Setenv("DD_TAGS", "k:v")
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "other=x")

		assert.Equal(t, map[string]any{"k": "v"}, loadConfig().GlobalTags())
	})
}

func TestDiscardedOtelResourceAttributesFallBackToDDValues(t *testing.T) {
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "service.name=otel-service,service.version=9.9.9,deployment.environment=otel-env,invalid")
	t.Setenv("DD_SERVICE", "dd-service")
	t.Setenv("DD_VERSION", "1.2.3")
	t.Setenv("DD_ENV", "dd-env")

	cfg := loadConfig()

	assert.Equal(t, "dd-service", cfg.ServiceName())
	assert.Equal(t, "1.2.3", cfg.Version())
	assert.Equal(t, "dd-env", cfg.Env())
}
