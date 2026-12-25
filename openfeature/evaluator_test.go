// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025 Datadog, Inc.

package openfeature

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	of "github.com/open-feature/go-sdk/openfeature"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/internal"
	internalffe "github.com/DataDog/dd-trace-go/v2/internal/openfeature"
)

type evaluatorTestProvider struct {
	of.NoopProvider
	evaluations chan of.FlattenedContext
}

func (evaluatorTestProvider) Metadata() of.Metadata {
	return of.Metadata{Name: datadogProviderName}
}

func (provider evaluatorTestProvider) ObjectEvaluation(_ context.Context, _ string, _ any, evaluationContext of.FlattenedContext) of.InterfaceResolutionDetail {
	provider.evaluations <- evaluationContext
	return of.InterfaceResolutionDetail{Value: map[string]any{"value": "ok"}}
}

type waitingEvaluatorTestProvider struct {
	evaluatorTestProvider
	started chan<- struct{}
	ready   <-chan struct{}
}

func (provider waitingEvaluatorTestProvider) Init(of.EvaluationContext) error {
	close(provider.started)
	<-provider.ready
	return nil
}

func (waitingEvaluatorTestProvider) Shutdown() {}

func TestRegisteredEvaluatorUsesDefaultDatadogProvider(t *testing.T) {
	of.Shutdown()
	provider := evaluatorTestProvider{evaluations: make(chan of.FlattenedContext, 1)}
	if err := of.SetProviderAndWait(provider); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { of.Shutdown() })

	evaluate, err := internalffe.NewEvaluator("test-domain")
	if err != nil {
		t.Fatal(err)
	}
	value, err := evaluate(context.Background(), "flag", "alice", map[string]any{"tier": "gold"})
	if err != nil || value.(map[string]any)["value"] != "ok" {
		t.Fatalf("value=%#v err=%v", value, err)
	}
	evaluationContext := <-provider.evaluations
	if evaluationContext[of.TargetingKey] != "alice" || evaluationContext["tier"] != "gold" {
		t.Fatalf("evaluation context=%#v", evaluationContext)
	}
}

func TestRegisteredEvaluatorWaitsForProvider(t *testing.T) {
	of.Shutdown()
	started := make(chan struct{})
	ready := make(chan struct{})
	provider := waitingEvaluatorTestProvider{
		evaluatorTestProvider: evaluatorTestProvider{evaluations: make(chan of.FlattenedContext, 1)},
		started:               started,
		ready:                 ready,
	}
	if err := of.SetProvider(provider); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { of.Shutdown() })
	<-started

	evaluate, err := internalffe.NewEvaluator("test-domain")
	if err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := evaluate(canceled, "flag", "alice", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("error=%v, want context canceled", err)
	}
	select {
	case <-provider.evaluations:
		t.Fatal("flag evaluated before provider was ready")
	default:
	}
	close(ready)
	if _, err := evaluate(context.Background(), "flag", "alice", nil); err != nil {
		t.Fatal(err)
	}
}

func TestEvaluateShard(t *testing.T) {
	t.Run("targeting key hashes to correct shard", func(t *testing.T) {
		targetingKey := "user-123"
		salt := "test-salt"
		totalShards := 8192

		// First compute where this key actually hashes
		actualShard := computeShardIndex(salt, targetingKey, totalShards)

		// Test that a range containing this shard matches
		shard := &shard{
			Salt: salt,
			Ranges: []*shardRange{
				{Start: actualShard, End: actualShard + 1},
			},
			TotalShards: totalShards,
		}
		context := map[string]any{
			"targetingKey": targetingKey,
		}

		result, err := evaluateShard(shard, context)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !result {
			t.Errorf("expected shard to match when range includes computed shard %d", actualShard)
		}
	})

	t.Run("targeting key not in range", func(t *testing.T) {
		targetingKey := "user-123"
		salt := "test-salt"
		totalShards := 8192

		// Compute where this key hashes
		actualShard := computeShardIndex(salt, targetingKey, totalShards)

		// Create a range that definitely doesn't include this shard
		excludedStart := (actualShard + 100) % totalShards
		excludedEnd := (actualShard + 110) % totalShards
		if excludedEnd < excludedStart {
			excludedEnd = totalShards
		}

		shard := &shard{
			Salt: salt,
			Ranges: []*shardRange{
				{Start: excludedStart, End: excludedEnd},
			},
			TotalShards: totalShards,
		}
		context := map[string]any{
			"targetingKey": targetingKey,
		}

		result, err := evaluateShard(shard, context)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if result {
			t.Errorf("expected shard not to match when range excludes computed shard")
		}
	})

	t.Run("no targeting key", func(t *testing.T) {
		shard := &shard{
			Salt: "test-salt",
			Ranges: []*shardRange{
				{Start: 0, End: 8192},
			},
			TotalShards: 8192,
		}
		context := map[string]any{}

		result, err := evaluateShard(shard, context)
		if result {
			t.Errorf("expected shard not to match when no targeting key present")
		}
		if !errors.Is(err, errTargetingKeyMissing) {
			t.Errorf("expected errTargetingKeyMissing, got %v", err)
		}
	})

	t.Run("full range always matches", func(t *testing.T) {
		shard := &shard{
			Salt: "test-salt",
			Ranges: []*shardRange{
				{Start: 0, End: 8192}, // 100% of traffic
			},
			TotalShards: 8192,
		}
		context := map[string]any{
			"targetingKey": "any-user",
		}

		result, err := evaluateShard(shard, context)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !result {
			t.Errorf("expected shard to match when range covers all shards")
		}
	})
}

func TestComputeShardIndex(t *testing.T) {
	// Test consistency: same input should always produce same output
	key1 := computeShardIndex("salt1", "user-123", 8192)
	key2 := computeShardIndex("salt1", "user-123", 8192)
	if key1 != key2 {
		t.Errorf("shard index should be consistent: %d != %d", key1, key2)
	}

	// Test different inputs produce different outputs
	key3 := computeShardIndex("salt2", "user-123", 8192)
	if key1 == key3 {
		t.Logf("warning: different salts produced same shard (possible but unlikely)")
	}

	// Test that output is within bounds
	if key1 < 0 || key1 >= 8192 {
		t.Errorf("shard index out of bounds: %d", key1)
	}
}

func TestEvaluateSemverCondition(t *testing.T) {
	tests := []struct {
		name      string
		operator  conditionOperator
		attribute any
		comparand any
		want      bool
	}{
		{name: "equal", operator: operatorSemverEQ, attribute: "1.2.3", comparand: "1.2.3", want: true},
		{name: "equal mismatch", operator: operatorSemverEQ, attribute: "1.2.4", comparand: "1.2.3"},
		{name: "not equal", operator: operatorSemverNEQ, attribute: "1.2.4", comparand: "1.2.3", want: true},
		{name: "not equal mismatch", operator: operatorSemverNEQ, attribute: "1.2.3", comparand: "1.2.3"},
		{name: "less than", operator: operatorSemverLT, attribute: "1.9.9", comparand: "2.0.0", want: true},
		{name: "less than mismatch", operator: operatorSemverLT, attribute: "2.0.0", comparand: "2.0.0"},
		{name: "less than or equal", operator: operatorSemverLTE, attribute: "2.0.0", comparand: "2.0.0", want: true},
		{name: "less than or equal mismatch", operator: operatorSemverLTE, attribute: "2.0.1", comparand: "2.0.0"},
		{name: "greater than", operator: operatorSemverGT, attribute: "1.0.1", comparand: "1.0.0", want: true},
		{name: "greater than mismatch", operator: operatorSemverGT, attribute: "1.0.0", comparand: "1.0.0"},
		{name: "greater than or equal", operator: operatorSemverGTE, attribute: "1.0.0", comparand: "1.0.0", want: true},
		{name: "greater than or equal mismatch", operator: operatorSemverGTE, attribute: "0.9.9", comparand: "1.0.0"},
		{name: "prerelease before release", operator: operatorSemverLT, attribute: "1.0.0-beta.1", comparand: "1.0.0", want: true},
		{name: "numeric prerelease ordering", operator: operatorSemverLT, attribute: "1.0.0-beta.2", comparand: "1.0.0-beta.11", want: true},
		{name: "equal ignores build metadata", operator: operatorSemverEQ, attribute: "4.0.0+build.42", comparand: "4.0.0", want: true},
		{name: "equal ignores dotted build metadata", operator: operatorSemverEQ, attribute: "4.0.0+exp.sha.5114f85", comparand: "4.0.0", want: true},
		{name: "not equal ignores build metadata", operator: operatorSemverNEQ, attribute: "4.0.0+build.42", comparand: "4.0.0"},
		{name: "less than ignores build metadata", operator: operatorSemverLT, attribute: "4.0.0+build.42", comparand: "4.0.0"},
		{name: "less than or equal ignores build metadata", operator: operatorSemverLTE, attribute: "4.0.0+build.42", comparand: "4.0.0", want: true},
		{name: "greater than ignores build metadata", operator: operatorSemverGT, attribute: "4.0.0+build.42", comparand: "4.0.0"},
		{name: "greater than or equal ignores build metadata", operator: operatorSemverGTE, attribute: "4.0.0+build.42", comparand: "4.0.0", want: true},
		{name: "different build metadata has equal precedence", operator: operatorSemverEQ, attribute: "1.0.0+linux", comparand: "1.0.0+darwin", want: true},
		{name: "invalid attribute", operator: operatorSemverNEQ, attribute: "not-a-version", comparand: "1.0.0"},
		{name: "two-part attribute", operator: operatorSemverGTE, attribute: "1.2", comparand: "1.0.0", want: true},
		{name: "prefixed attribute", operator: operatorSemverGTE, attribute: "v1.2.3", comparand: "1.0.0"},
		{name: "overflowing attribute", operator: operatorSemverGTE, attribute: "18446744073709551616.0.0", comparand: "1.0.0"},
		{name: "non-string attribute", operator: operatorSemverEQ, attribute: 1.2, comparand: "1.2.0"},
		{name: "invalid comparand", operator: operatorSemverNEQ, attribute: "1.2.3", comparand: "not-a-version"},
		{name: "non-string comparand", operator: operatorSemverEQ, attribute: "1.2.3", comparand: 1.2},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			comparand, _ := tt.comparand.(string)
			var parsedComparand *parsedSemver
			if parsed, ok := parseSemver(comparand); ok {
				parsedComparand = &parsed
			}
			condition := &condition{
				Operator:        tt.operator,
				Attribute:       "version",
				Value:           tt.comparand,
				semverComparand: parsedComparand,
			}
			context := map[string]any{"version": tt.attribute}
			if got := evaluateCondition(condition, context); got != tt.want {
				t.Errorf("evaluateCondition() = %v, want %v", got, tt.want)
			}
		})
	}

	t.Run("missing attribute", func(t *testing.T) {
		comparand, ok := parseSemver("1.2.3")
		if !ok {
			t.Fatal("parseSemver failed")
		}
		condition := &condition{
			Operator:        operatorSemverEQ,
			Attribute:       "version",
			Value:           "1.2.3",
			semverComparand: &comparand,
		}
		if evaluateCondition(condition, map[string]any{}) {
			t.Error("expected a missing attribute not to match")
		}
	})

	t.Run("unsupported operator", func(t *testing.T) {
		comparand, ok := parseSemver("1.2.3")
		if !ok {
			t.Fatal("parseSemver failed")
		}
		if evaluateSemverCondition("1.2.3", &comparand, conditionOperator("UNKNOWN")) {
			t.Error("expected an unsupported operator not to match")
		}
	})
}

func TestValidateVariantType(t *testing.T) {
	tests := []struct {
		name         string
		value        any
		expectedType valueType
		expectError  bool
	}{
		{"boolean valid", true, valueTypeBoolean, false},
		{"boolean invalid", "true", valueTypeBoolean, true},
		{"string valid", "hello", valueTypeString, false},
		{"string invalid", 123, valueTypeString, true},
		{"integer valid int", 42, valueTypeInteger, false},
		{"integer valid int64", int64(42), valueTypeInteger, false},
		{"integer valid float64 whole", float64(42), valueTypeInteger, false},
		{"integer invalid float64 decimal", 42.5, valueTypeInteger, true},
		{"numeric valid int", 42, valueTypeNumeric, false},
		{"numeric valid float", 42.5, valueTypeNumeric, false},
		{"numeric invalid", "42", valueTypeNumeric, true},
		{"json accepts anything", map[string]any{"key": "value"}, valueTypeJSON, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateVariantType(tt.value, tt.expectedType)
			if (err != nil) != tt.expectError {
				t.Errorf("expected error=%v, got error=%v", tt.expectError, err)
			}
		})
	}
}

func TestVariantValuesKeepJSONNumberPrecision(t *testing.T) {
	data := []byte(`{"format":"SERVER","flags":{
		"json":{"key":"json","enabled":true,"variationType":"JSON",
			"variations":{"v":{"key":"v","value":{
				"small":5,"aboveMaxSafeInteger":9007199254740993,
				"int64Max":9223372036854775807,"int64Min":-9223372036854775808,
				"aboveInt64":18446744073709551616,"float":5.0,"fraction":0.25,"exponent":1e2,"negativeZero":-0,
				"nested":{"ids":[9007199254740993,-3]}}}},
			"allocations":[{"key":"a","splits":[{"variationKey":"v","shards":[]}],"doLog":true}]},
		"integer":{"key":"integer","enabled":true,"variationType":"INTEGER",
			"variations":{"v":{"key":"v","value":9007199254740993}},
			"allocations":[{"key":"a","splits":[{"variationKey":"v","shards":[]}],"doLog":true}]},
		"numeric":{"key":"numeric","enabled":true,"variationType":"NUMERIC",
			"variations":{"v":{"key":"v","value":3}},
			"allocations":[{"key":"a","splits":[{"variationKey":"v","shards":[]}],"doLog":true}]},
		"out-of-range":{"key":"out-of-range","enabled":true,"variationType":"NUMERIC",
			"variations":{"v":{"key":"v","value":1e400}},
			"allocations":[{"key":"a","splits":[{"variationKey":"v","shards":[]}],"doLog":true}]},
		"out-of-range-duplicate-key":{"key":"out-of-range-duplicate-key","enabled":true,"variationType":"JSON",
			"variations":{"v":{"key":"v","value":{"x":1e400,"x":1}}},
			"allocations":[{"key":"a","splits":[{"variationKey":"v","shards":[]}],"doLog":true}]}}}`)
	var cfg universalFlagsConfiguration
	require.NoError(t, json.Unmarshal(data, &cfg))
	require.Contains(t, cfg.invalidFlags, "out-of-range", "a number no float64 can hold rejects its flag")
	require.Contains(t, cfg.invalidFlags, "out-of-range-duplicate-key",
		"a number no float64 can hold rejects its flag even when a later duplicate key replaces it")

	provider := newDatadogProvider(ProviderConfig{})
	cleanupProvider(t, provider)
	provider.configuration = &cfg
	ctx := context.Background()
	evalCtx := map[string]any{"targetingKey": "subject"}

	object := provider.ObjectEvaluation(ctx, "json", nil, evalCtx)
	require.Empty(t, object.ResolutionDetail().ErrorCode)
	assert.Equal(t, map[string]any{
		"small":               int64(5),
		"aboveMaxSafeInteger": int64(9007199254740993),
		"int64Max":            int64(math.MaxInt64),
		"int64Min":            int64(math.MinInt64),
		"aboveInt64":          float64(18446744073709551616),
		"float":               float64(5),
		"fraction":            0.25,
		"exponent":            float64(100),
		"negativeZero":        math.Copysign(0, -1),
		"nested":              map[string]any{"ids": []any{int64(9007199254740993), int64(-3)}},
	}, object.Value)
	negativeZero, ok := object.Value.(map[string]any)["negativeZero"].(float64)
	require.True(t, ok, "-0 decodes to a float64")
	assert.True(t, math.Signbit(negativeZero), "-0 keeps its sign")

	integer := provider.IntEvaluation(ctx, "integer", 0, evalCtx)
	require.Empty(t, integer.ResolutionDetail().ErrorCode)
	assert.Equal(t, int64(9007199254740993), integer.Value)

	numeric := provider.FloatEvaluation(ctx, "numeric", 0, evalCtx)
	require.Empty(t, numeric.ResolutionDetail().ErrorCode)
	assert.Equal(t, float64(3), numeric.Value)
}

func TestEvaluateFlag_VariantTypeMismatchReturnsParseError(t *testing.T) {
	// When the configuration declares a flag type (e.g., INTEGER) but the variant
	// value doesn't match (e.g., a string), we should return errParseError so that
	// toResolutionError maps it to PARSE_ERROR.
	tests := []struct {
		name          string
		variationType valueType
		variantValue  any
	}{
		{
			name:          "INTEGER flag with string value",
			variationType: valueTypeInteger,
			variantValue:  "not-an-integer",
		},
		{
			name:          "BOOLEAN flag with string value",
			variationType: valueTypeBoolean,
			variantValue:  "true",
		},
		{
			name:          "NUMERIC flag with string value",
			variationType: valueTypeNumeric,
			variantValue:  "42.5",
		},
		{
			name:          "STRING flag with integer value",
			variationType: valueTypeString,
			variantValue:  123,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			flag := &flag{
				Key:           "test-flag",
				Enabled:       true,
				VariationType: tt.variationType,
				Variations: map[string]*variant{
					"v1": {Key: "v1", Value: tt.variantValue},
				},
				Allocations: []*allocation{
					{
						Key: "allocation1",
						Splits: []*split{
							{
								VariationKey: "v1",
							},
						},
					},
				},
			}

			result := evaluateFlag(flag, nil, map[string]any{"targetingKey": "user-123"}, time.Now(), experimentationExclusion{})

			if result.Reason != of.ErrorReason {
				t.Errorf("expected ErrorReason, got %s", result.Reason)
			}
			if result.Error == nil {
				t.Fatal("expected error, got nil")
			}
			// Verify the error wraps errParseError so toResolutionError maps to PARSE_ERROR
			if !errors.Is(result.Error, errParseError) {
				t.Errorf("expected error to wrap errParseError, got: %v", result.Error)
			}
		})
	}
}

type fixtureEvaluationResult struct {
	Value any `json:"value"`
	// RawValue keeps the expected value's JSON text so numbers compare exactly.
	RawValue  json.RawMessage           `json:"-"`
	Reason    string                    `json:"reason"`
	ErrorCode string                    `json:"errorCode"`
	SerialID  json.RawMessage           `json:"serialId"`
	DoLog     *bool                     `json:"doLog"`
	Features  map[string]map[string]any `json:"features"`
}

func (r *fixtureEvaluationResult) UnmarshalJSON(data []byte) error {
	type plain fixtureEvaluationResult
	var raw struct {
		*plain
		Value json.RawMessage `json:"value"`
	}
	raw.plain = (*plain)(r)
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	r.RawValue = raw.Value
	r.Value = nil
	if len(raw.Value) == 0 {
		return nil
	}
	return json.Unmarshal(raw.Value, &r.Value)
}

func isJSONIntegerLiteral(n json.Number) bool {
	return !strings.ContainsAny(n.String(), ".eE")
}

// assertFixtureValue compares got with the expected JSON text without
// coercion. A number matches when it has the same value: an integer result must
// equal the literal exactly, and a float64 result must equal the literal's
// nearest float64 (or, for an integer literal, hold it exactly). This allows native integer and float representations of a
// JSON number, as the fixtures specify, but catches integers above 2^53 that
// lost precision.
func assertFixtureValue(t *testing.T, want json.RawMessage, got any, msg string) {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(want))
	decoder.UseNumber()
	var expected any
	require.NoError(t, decoder.Decode(&expected))
	if !fixtureValueEqual(expected, got) {
		t.Errorf("%s: got %#v, want %s", msg, got, want)
	}
}

func fixtureValueEqual(want, got any) bool {
	switch w := want.(type) {
	case json.Number:
		return fixtureNumberEqual(w, got)
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok || len(g) != len(w) {
			return false
		}
		for key, item := range w {
			gotItem, present := g[key]
			if !present || !fixtureValueEqual(item, gotItem) {
				return false
			}
		}
		return true
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) != len(w) {
			return false
		}
		for i := range w {
			if !fixtureValueEqual(w[i], g[i]) {
				return false
			}
		}
		return true
	default:
		return want == got
	}
}

func fixtureNumberEqual(want json.Number, got any) bool {
	var exact big.Rat
	if _, ok := exact.SetString(want.String()); !ok {
		return false
	}
	switch g := got.(type) {
	case float64:
		if isJSONIntegerLiteral(want) {
			// A float result must hold an integer literal exactly.
			gotExact, ok := new(big.Rat).SetString(strconv.FormatFloat(g, 'f', -1, 64))
			return ok && exact.Cmp(gotExact) == 0
		}
		f, err := strconv.ParseFloat(want.String(), 64)
		return err == nil && f == g
	case int, int8, int16, int32, int64:
		i, err := internal.ToInt64(g)
		return err == nil && exact.Cmp(new(big.Rat).SetInt64(i)) == 0
	case uint, uint8, uint16, uint32, uint64:
		u, err := internal.ToUint64(g)
		return err == nil && exact.Cmp(new(big.Rat).SetInt(new(big.Int).SetUint64(u))) == 0
	default:
		return false
	}
}

type fixtureEvaluationCase struct {
	Flag         string                             `json:"flag"`
	DefaultValue any                                `json:"defaultValue"`
	TargetingKey *string                            `json:"targetingKey"`
	Attributes   map[string]any                     `json:"attributes"`
	Result       fixtureEvaluationResult            `json:"result"`
	Capabilities map[string]fixtureEvaluationResult `json:"capabilities"`
}

func TestEvaluateFlag_JSONFixtures(t *testing.T) {
	fixtureDir := "ffe-system-test-data"
	configData, err := os.ReadFile(filepath.Join(fixtureDir, "ufc-config.json"))
	if err != nil {
		t.Fatalf("read canonical FFE fixtures: %v (initialize them with `git submodule update --init --recursive`)", err)
	}
	var cfg universalFlagsConfiguration
	if err := json.Unmarshal(configData, &cfg); err != nil {
		t.Fatal(err)
	}

	provider := newDatadogProvider(ProviderConfig{})
	cleanupProvider(t, provider)
	provider.updateConfiguration(&cfg)
	if err := of.SetProviderAndWait(provider); err != nil {
		t.Fatalf("set provider: %v", err)
	}
	client := of.NewClient("fixture-test")
	immediateProvider := newDatadogProvider(ProviderConfig{
		ExperimentationOptOutMode: ExperimentationOptOutImmediate,
	})
	cleanupProvider(t, immediateProvider)
	t.Cleanup(immediateProvider.Shutdown)
	// Reuse the configuration without starting telemetry workers for capability checks.
	immediateProvider.configuration = &cfg
	futureProvider := newDatadogProvider(ProviderConfig{
		ExperimentationOptOutMode: ExperimentationOptOutFutureExperimentsOnly,
	})
	cleanupProvider(t, futureProvider)
	t.Cleanup(futureProvider.Shutdown)
	futureProvider.configuration = &cfg
	capabilityProviders := map[string]*DatadogProvider{
		"experimentationOptOutImmediate":             immediateProvider,
		"experimentationOptOutFutureExperimentsOnly": futureProvider,
	}
	capabilityCases := make(map[string]int)
	// Minimums pin each semantic family independently; additional cases are welcome.
	// A global capability count can hide a missing family behind another file.
	requiredFamilies := map[string]map[string]int{
		"test-case-experimentation-opt-out.json": {
			"experimentationOptOutImmediate":             26,
			"experimentationOptOutFutureExperimentsOnly": 26,
		},
		"test-case-experimentation-opt-out-future.json": {
			"experimentationOptOutFutureExperimentsOnly": 16,
		},
	}
	familyCases := make(map[string]map[string]int)

	files, err := filepath.Glob(filepath.Join(fixtureDir, "evaluation-cases", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no canonical FFE evaluation-case fixtures found (initialize them with `git submodule update --init --recursive`)")
	}

	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var cases []fixtureEvaluationCase
		if err := json.Unmarshal(data, &cases); err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}
		// Count discovered cases, not selected subtests, so -run filters remain usable.
		counts := make(map[string]int)
		familyCases[filepath.Base(file)] = counts
		for _, tc := range cases {
			for capability := range tc.Capabilities {
				capabilityCases[capability]++
				counts[capability]++
			}
		}
		t.Run(filepath.Base(file), func(t *testing.T) {
			for i, tc := range cases {
				tkLabel := "<nil>"
				if tc.TargetingKey != nil {
					tkLabel = *tc.TargetingKey
				}
				t.Run(fmt.Sprintf("case%d/%s", i, tkLabel), func(t *testing.T) {
					ctx := make(map[string]any, len(tc.Attributes)+1)
					maps.Copy(ctx, tc.Attributes)
					if tc.TargetingKey != nil {
						ctx["targetingKey"] = *tc.TargetingKey
					}

					result := evaluateConfiguredFlag(&cfg, tc.Flag, tc.DefaultValue, ctx, time.Now(), experimentationExclusion{})

					assertFixtureValue(t, tc.Result.RawValue, result.Value, "value")
					if tc.Result.Reason != "" && result.Reason != of.Reason(tc.Result.Reason) {
						t.Errorf("reason: got %q, want %q", result.Reason, tc.Result.Reason)
					}
					if tc.Result.SerialID != nil {
						// Omission is unspecified; JSON null asserts absence, unlike zero.
						var expected *uint32
						require.NoError(t, json.Unmarshal(tc.Result.SerialID, &expected))
						actual, present := result.Metadata[metadataSplitSerialIDKey]
						assert.Equal(t, expected != nil, present, "serial ID presence")
						if expected != nil {
							assert.Equal(t, *expected, actual, "serial ID")
						}
					}
					if tc.Result.DoLog != nil {
						assert.Equal(t, *tc.Result.DoLog, result.Metadata[metadataDoLogKey], "doLog")
					}
					if tc.Result.Features != nil {
						assertFixtureFeatures(t, &cfg, tc, result)
					}
					if tc.Result.ErrorCode != "" {
						evaluationContext := of.NewEvaluationContext("", tc.Attributes)
						if tc.TargetingKey != nil {
							evaluationContext = of.NewEvaluationContext(*tc.TargetingKey, tc.Attributes)
						}
						details, err := client.ObjectValueDetails(context.Background(), tc.Flag, tc.DefaultValue, evaluationContext)
						if err == nil {
							t.Error("expected SDK evaluation error, got nil")
						}
						if details.ErrorCode != of.ErrorCode(tc.Result.ErrorCode) {
							t.Errorf("error code: got %q, want %q", details.ErrorCode, tc.Result.ErrorCode)
						}
					}
					for capability, expected := range tc.Capabilities {
						p, supported := capabilityProviders[capability]
						if !supported {
							continue
						}
						t.Run(capability, func(t *testing.T) {
							result := p.ObjectEvaluation(context.Background(), tc.Flag, tc.DefaultValue, ctx)
							assertFixtureValue(t, expected.RawValue, result.Value, "capability result value")
							if result.Reason != of.Reason(expected.Reason) {
								t.Errorf("reason: got %q, want %q", result.Reason, expected.Reason)
							}
							if code := result.ResolutionDetail().ErrorCode; code != of.ErrorCode(expected.ErrorCode) {
								t.Errorf("error code: got %q, want %q", code, expected.ErrorCode)
							}
						})
					}
				})
			}
		})
	}
	for family, minimums := range requiredFamilies {
		for capability, minimum := range minimums {
			if count := familyCases[family][capability]; count < minimum {
				t.Errorf("canonical fixture family %q has %d cases for capability %q; require at least %d", family, count, capability, minimum)
			}
		}
	}
	for capability := range capabilityProviders {
		if capabilityCases[capability] == 0 {
			t.Errorf("no canonical fixture cases found for supported capability %q", capability)
		}
	}
}

// assertFixtureFeatures runs every case declaring result.features through the
// real client hooks and synchronous writers. Expectations come only from the
// shared fixtures, including empty maps and features selected with doLog=false.
func assertFixtureFeatures(t *testing.T, cfg *universalFlagsConfiguration, tc fixtureEvaluationCase, selected evaluationResult) {
	t.Helper()
	assertFeatures := func(destination string, actual map[string]any) {
		t.Helper()
		expected, present := tc.Result.Features[destination]
		require.True(t, present, "missing %s feature expectation", destination)
		if actual == nil {
			actual = map[string]any{}
		}
		assert.Equal(t, expected, actual, "%s features", destination)
	}
	assertFeatures("EXPOSURE", decodedFeatureValues(selected.Metadata, metadataExposureFeaturesKey))
	assertFeatures("EVALUATION", decodedFeatureValues(selected.Metadata, metadataEvaluationFeaturesKey))

	// A fresh cache per case prevents identical subjects in independent fixtures
	// from suppressing delivery. The sink decodes actual serialized EVP payloads.
	h := newOptOutHarness(t, ProviderConfig{})
	// As in newOptOutHarness, install without starting background flush workers.
	h.provider.mu.Lock()
	h.provider.configuration = cfg
	h.provider.mu.Unlock()
	var callbacks []ExposureEvaluation
	h.client.AddHooks(NewExposureHook(func(e ExposureEvaluation) { callbacks = append(callbacks, e) }))
	targetingKey := ""
	if tc.TargetingKey != nil {
		targetingKey = *tc.TargetingKey
	}
	details, err := h.client.ObjectValueDetails(context.Background(), tc.Flag, tc.DefaultValue,
		of.NewEvaluationContext(targetingKey, tc.Attributes))
	require.NoError(t, err)
	assert.Equal(t, tc.Result.Value, details.Value)
	assert.Equal(t, of.Reason(tc.Result.Reason), details.Reason)
	require.Len(t, callbacks, 1)
	assertFeatures("HOOK", callbacks[0].Features())
	if tc.Result.DoLog != nil {
		assert.Equal(t, *tc.Result.DoLog, callbacks[0].ShouldSend())
	}
	assert.False(t, callbacks[0].IsCacheHit())

	h.provider.exposureWriter.flush()
	h.provider.flagEvalLoggingWriter.drainAndFlush()
	if tc.Result.DoLog != nil {
		if *tc.Result.DoLog {
			require.Len(t, h.sink.exposures, 1)
		} else {
			assert.Empty(t, h.sink.exposures, "doLog=false suppresses exposure delivery, not selected features")
		}
	}
	for _, exposure := range h.sink.exposures {
		assert.Equal(t, tc.Flag, exposure.Flag.Key)
		assertFeatures("EXPOSURE", exposure.Features)
	}
	require.Len(t, h.sink.events, 1)
	assert.Equal(t, tc.Flag, h.sink.events[0].Flag.Key)
	assert.Equal(t, int64(1), h.sink.events[0].EvaluationCount)
	assertFeatures("EVALUATION", h.sink.events[0].Features)
}
