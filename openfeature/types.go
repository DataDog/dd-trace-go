// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025 Datadog, Inc.

package openfeature

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// universalFlagsConfiguration represents the universal feature flags configuration structure.
// of the openfeature standard for server-side flag configurations.
type universalFlagsConfiguration struct {
	// CreatedAt is the timestamp when the configuration was created (RFC 3339 datetime)
	CreatedAt time.Time `json:"createdAt"`
	// Format should always be "SERVER" for server-side configurations
	Format string `json:"format"`
	// Environment contains information about the environment this configuration applies to
	Environment environment `json:"environment"`
	// ObserveFullEvaluationData reports whether this environment consents to emitting the raw
	// targeting key and evaluation context. Environment-scoped in origin but lives at the UFC
	// root, as a sibling of Environment. Plain bool (no omitempty, no pointer) so an absent
	// or malformed value fails closed to false.
	ObserveFullEvaluationData bool `json:"observeFullEvaluationData"`
	// Flags is a map of feature flag keys to their configurations
	Flags map[string]*flag `json:"flags"`
	// invalidFlags contains errors for flags that could not be parsed or validated.
	invalidFlags map[string]error

	// Configurations are immutable after publication. Cache boxed environment strings
	// on each configuration so evaluations can reuse them in their metadata maps.
	environmentMetadataOnce sync.Once
	environmentIDMetadata   any
	environmentNameMetadata any
}

func (config *universalFlagsConfiguration) environmentMetadata() (id, name any) {
	config.environmentMetadataOnce.Do(func() {
		config.environmentIDMetadata = config.Environment.ID
		config.environmentNameMetadata = config.Environment.Name
	})
	return config.environmentIDMetadata, config.environmentNameMetadata
}

// UnmarshalJSON parses flags independently so one invalid flag does not reject
// the complete configuration. The shadow struct is the sole populator: any new field on
// universalFlagsConfiguration must be added and copied here or it reads as zero forever.
//
// observeFullEvaluationData is taken as json.RawMessage and then interpreted leniently:
// null, absent, or a wrong-typed value all fall to false. Rejecting the whole UFC on a
// malformed consent value would fail closed on availability — agentless swallows the parse
// error, leaving a fresh pod with no last-known-good UFC and stranding every flag on the
// SDK default. Fail-closed on privacy must not cascade into fail-closed on availability.
func (config *universalFlagsConfiguration) UnmarshalJSON(data []byte) error {
	var raw struct {
		CreatedAt                 time.Time                  `json:"createdAt"`
		Format                    string                     `json:"format"`
		Environment               environment                `json:"environment"`
		ObserveFullEvaluationData json.RawMessage            `json:"observeFullEvaluationData"`
		Flags                     map[string]json.RawMessage `json:"flags"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}

	config.CreatedAt = raw.CreatedAt
	config.Format = raw.Format
	config.Environment = raw.Environment
	// Decoding into a reused object must also discard its previous metadata cache.
	config.environmentMetadataOnce = sync.Once{}
	config.ObserveFullEvaluationData = parseLenientBool(raw.ObserveFullEvaluationData)
	config.Flags = make(map[string]*flag, len(raw.Flags))
	config.invalidFlags = make(map[string]error)

	for flagKey, flagData := range raw.Flags {
		var parsedFlag flag
		if err := json.Unmarshal(flagData, &parsedFlag); err != nil {
			config.invalidFlags[flagKey] = err
			continue
		}
		if err := validateFlag(flagKey, &parsedFlag); err != nil {
			config.invalidFlags[flagKey] = err
			continue
		}
		// Prepare flag-wide activation validity once, including allocations that
		// targeting or an earlier match may make unreachable during evaluation.
		for _, allocation := range parsedFlag.Allocations {
			if allocation.invalidActivation {
				parsedFlag.invalidActivation = true
				break
			}
		}
		config.Flags[flagKey] = &parsedFlag
	}

	return nil
}

// environment represents environment information for the configuration.
type environment struct {
	ID string `json:"id,omitempty"`
	// Name is the environment name (e.g., "production", "staging")
	Name string `json:"name"`
}

// valueType represents the data type of variation values for a feature flag.
type valueType string

const (
	// valueTypeBoolean represents a boolean flag type
	valueTypeBoolean valueType = "BOOLEAN"
	// valueTypeInteger represents an integer flag type
	valueTypeInteger valueType = "INTEGER"
	// valueTypeNumeric represents a numeric (float) flag type
	valueTypeNumeric valueType = "NUMERIC"
	// valueTypeString represents a string flag type
	valueTypeString valueType = "STRING"
	// valueTypeJSON represents a JSON (any structure) flag type
	valueTypeJSON valueType = "JSON"
)

// flag represents the configuration for a single feature flag.
// It contains variants and allocation rules that determine which variant
// a user receives based on targeting conditions.
type flag struct {
	// Key is the unique identifier for this feature flag
	Key string `json:"key"`
	// Enabled indicates whether the flag is active
	Enabled bool `json:"enabled"`
	// VariationType specifies the data type of variation values
	VariationType valueType `json:"variationType"`
	// Variations is a map of variant keys to their configurations
	Variations map[string]*variant `json:"variations"`
	// Allocations define targeting and traffic distribution rules
	// They are evaluated in order, and the first matching allocation wins
	Allocations []*allocation `json:"allocations"`
	// invalidActivation is consumed only by opted-out future-mode evaluations.
	invalidActivation bool
}

// variant represents a single variation/variation of a feature flag.
type variant struct {
	// Key uniquely identifies this variant
	Key string `json:"key"`
	// Value is the actual value for this variant
	// The type depends on the flag's VariationType:
	// - BOOLEAN: bool
	// - INTEGER: int64, or float64 when the literal is not an integer or exceeds int64
	// - NUMERIC: int64 for integer literals, float64 otherwise
	// - STRING: string
	// - JSON: any JSON value; numbers inside it follow the same int64/float64 rule
	Value any `json:"value"`
}

// UnmarshalJSON decodes the value without losing JSON number precision: an
// integer literal that fits in int64 becomes an int64, and every other number,
// including -0, becomes a float64. Integers above 2^53 therefore stay exact.
func (v *variant) UnmarshalJSON(data []byte) error {
	var raw struct {
		Key   string          `json:"key"`
		Value json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	value, err := decodeVariantValue(raw.Value)
	if err != nil {
		return err
	}
	v.Key = raw.Key
	v.Value = value
	return nil
}

func decodeVariantValue(data json.RawMessage) (any, error) {
	if len(data) == 0 {
		return nil, nil
	}
	if err := checkJSONNumbers(data); err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	return convertJSONNumbers(value)
}

// checkJSONNumbers rejects a value that holds a number no float64 can hold,
// such as 1e400. It reads every literal, so a number under a duplicate object
// key is checked even though decoding keeps only the last value for that key.
func checkJSONNumbers(data json.RawMessage) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if number, ok := token.(json.Number); ok {
			if _, err := parseJSONNumber(number); err != nil {
				return err
			}
		}
	}
}

// parseJSONNumber returns an int64 for an integer literal that fits in int64,
// and a float64 otherwise. The literal -0 stays a float64 negative zero, as
// encoding/json decodes it.
func parseJSONNumber(number json.Number) (any, error) {
	literal := number.String()
	if literal != "-0" {
		if i, err := strconv.ParseInt(literal, 10, 64); err == nil {
			return i, nil
		}
	}
	f, err := strconv.ParseFloat(literal, 64)
	if err != nil {
		return nil, fmt.Errorf("invalid JSON number %s: %w", literal, err)
	}
	return f, nil
}

// convertJSONNumbers replaces each json.Number with an int64 or a float64.
func convertJSONNumbers(value any) (any, error) {
	switch v := value.(type) {
	case json.Number:
		return parseJSONNumber(v)
	case map[string]any:
		for key, item := range v {
			converted, err := convertJSONNumbers(item)
			if err != nil {
				return nil, err
			}
			v[key] = converted
		}
	case []any:
		for i, item := range v {
			converted, err := convertJSONNumbers(item)
			if err != nil {
				return nil, err
			}
			v[i] = converted
		}
	}
	return value, nil
}

// allocation defines how traffic should be allocated to variants.
// It includes targeting rules and traffic distribution (sharding) configuration.
type allocation struct {
	// Key uniquely identifies this allocation
	Key string `json:"key"`
	// Rules are targeting rules that must be satisfied for this allocation to apply
	// At least one rule must match (OR logic between rules)
	Rules []*rule `json:"rules"`
	// StartAt is the optional start time for this allocation (RFC 3339)
	StartAt *time.Time `json:"startAt,omitempty"`
	// EndAt is the optional end time for this allocation (RFC 3339)
	EndAt *time.Time `json:"endAt,omitempty"`
	// RandomizationActivatedAt identifies when randomization first became active.
	RandomizationActivatedAt *time.Time `json:"randomizationActivatedAt,omitempty"`
	// A nil timestamp with invalidActivation=false means missing/null metadata.
	invalidActivation bool
	// Splits define how to distribute traffic among variants
	Splits []*split `json:"splits"`
	// DoLog indicates whether to log events for this allocation (defaults to true)
	DoLog *bool `json:"doLog,omitempty"`
}

// UnmarshalJSON prepares activation independently of the other allocation fields.
// Invalid activation remains distinct from missing metadata without rejecting
// evaluations that do not use an activation cutoff. Other decoding errors retain
// their existing per-flag rejection behavior.
func (a *allocation) UnmarshalJSON(data []byte) error {
	type plain allocation
	var raw struct {
		*plain
		RandomizationActivatedAt json.RawMessage `json:"randomizationActivatedAt"`
	}
	raw.plain = (*plain)(a)
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	a.RandomizationActivatedAt = nil
	a.invalidActivation = false
	if len(raw.RandomizationActivatedAt) > 0 {
		var activatedAt *time.Time
		if err := json.Unmarshal(raw.RandomizationActivatedAt, &activatedAt); err != nil {
			a.invalidActivation = true
		} else {
			a.RandomizationActivatedAt = activatedAt
		}
	}
	return nil
}

// rule represents a targeting rule containing conditions.
// All conditions within a rule must be satisfied (AND logic).
type rule struct {
	// Conditions are the individual conditions that must all be true
	Conditions []*condition `json:"conditions"`
}

// conditionOperator represents the comparison operator for a condition.
type conditionOperator string

const (
	// operatorLT checks if attribute < value (value: number)
	operatorLT conditionOperator = "LT"
	// operatorLTE checks if attribute <= value (value: number)
	operatorLTE conditionOperator = "LTE"
	// operatorGT checks if attribute > value (value: number)
	operatorGT conditionOperator = "GT"
	// operatorGTE checks if attribute >= value (value: number)
	operatorGTE conditionOperator = "GTE"

	// Semantic version operators compare string attributes to string values.
	operatorSemverEQ  conditionOperator = "SEMVER_EQ"
	operatorSemverNEQ conditionOperator = "SEMVER_NEQ"
	operatorSemverLT  conditionOperator = "SEMVER_LT"
	operatorSemverLTE conditionOperator = "SEMVER_LTE"
	operatorSemverGT  conditionOperator = "SEMVER_GT"
	operatorSemverGTE conditionOperator = "SEMVER_GTE"

	// operatorMatches checks if attribute matches regex pattern (value: string regex)
	operatorMatches conditionOperator = "MATCHES"
	// operatorNotMatches checks if attribute doesn't match regex pattern (value: string regex)
	operatorNotMatches conditionOperator = "NOT_MATCHES"

	// operatorOneOf checks if attribute is in the list (value: []string)
	operatorOneOf conditionOperator = "ONE_OF"
	// operatorNotOneOf checks if attribute is not in the list (value: []string)
	operatorNotOneOf conditionOperator = "NOT_ONE_OF"

	// operatorIsNull checks if attribute is null/absent (value: bool)
	// If value is true, attribute must be absent; if false, attribute must be present
	operatorIsNull conditionOperator = "IS_NULL"
)

// condition represents a single condition for attribute-based targeting.
type condition struct {
	// Operator is the comparison operator to use
	Operator conditionOperator `json:"operator"`
	// Attribute is the name of the attribute to evaluate (e.g., "user_id", "country")
	Attribute string `json:"attribute"`
	// Value is the value to compare against
	// Type depends on the operator:
	// - Numeric operators (LT, LTE, GT, GTE): number (int64 or float64)
	// - Semantic version operators (SEMVER_EQ, SEMVER_NEQ, SEMVER_LT, SEMVER_LTE, SEMVER_GT, SEMVER_GTE): string
	// - Regex operators (MATCHES, NOT_MATCHES): string (regex pattern)
	// - List operators (ONE_OF, NOT_ONE_OF): []any or []string
	// - Null check (IS_NULL): bool
	Value any `json:"value"`
	// semverComparand is the validated, parsed SemVer condition value.
	semverComparand *parsedSemver
}

// split defines how traffic should be distributed for a specific variant.
type split struct {
	// Shards define the traffic segments this split applies to
	// All shards must match for the split to apply (AND logic)
	Shards []*shard `json:"shards"`
	// VariationKey is the key of the variation to return if this split matches
	VariationKey     string        `json:"variationKey"`
	SerialID         *uint32       `json:"serialId,omitempty"`
	Features         splitFeatures `json:"features,omitempty"`
	compiledFeatures atomic.Pointer[compiledSplitFeatures]
}

// shard defines a portion of traffic using consistent hashing.
// It uses a salt value and hash ranges to deterministically assign users to segments.
type shard struct {
	// Salt is used in hash calculation for traffic distribution
	Salt string `json:"salt"`
	// Ranges are the hash ranges this shard covers
	Ranges []*shardRange `json:"ranges"`
	// TotalShards is the total number of possible shards (typically 8192)
	TotalShards int `json:"totalShards"`
}

// shardRange represents a range of hash values included in a shard.
type shardRange struct {
	// Start is the beginning of the range (inclusive)
	Start int `json:"start"`
	// End is the end of the range (exclusive)
	End int `json:"end"`
}
