// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package openfeature

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type membershipString string

type membershipStringer struct{ id int }

func (s membershipStringer) String() string { return "acct-" + strconv.Itoa(s.id) }

// membershipElements are the list elements the differential test draws from,
// grouped so that a list can hold only some kinds and reach every index shape:
// lists of small ints only, with signed non-negative ints, with floats, and so on.
var membershipElements = [][]any{
	// Small decimal ints, as strings and as JSON numbers.
	{"0", "1", "2", "7", "42", "-42", "1000", "007", "042", 0.0, 1.0, 42.0, -42.0},
	// Signed forms that ParseInt accepts and ParseUint rejects.
	{"+0", "-0", "+1", "+42", "-00", "+007"},
	// Ints beyond the exact float64 range and the int64 range.
	{"9007199254740992", "9007199254740993", "-9007199254740993", "9223372036854775807",
		"-9223372036854775808", "9223372036854775808", "18446744073709551615", "18446744073709551616",
		9007199254740993.0, 1e21},
	// Strings that only ParseFloat accepts, and float JSON numbers.
	{"4.2e1", "42.0", "42.5", "0.1", "-0.0", "1e400", "0x1p4", "0x2A", "1_000", ".5", "5.",
		"NaN", "nan", "Inf", "+Inf", "-Infinity", "infinity", 4.2, 42.5, 0.1, math.Copysign(0, -1)},
	// Strings with whitespace, booleans and their spellings.
	{" 42 ", "42 ", "\t1", "true", "TRUE", "True", "t", "T", "false", "F", "f", "FALSE", "yes", true, false},
	// Other strings, including %v forms of non-string values.
	{"", "acct-1", "acct-2", "<nil>", "map[a:1]", "map[a:1 b:2]", "[1 2]", "[]", "{}", "%!v", "é", "acct-1 "},
	// Non-string JSON values.
	{nil, map[string]any{"a": 1.0}, map[string]any{"b": 2.0, "a": 1.0}, []any{1.0, 2.0}, []any{}, map[string]any{}},
}

// membershipAttributes are the attributes looked up in every list.
var membershipAttributes = []any{
	"0", "42", "042", "+42", "-0", "4.2e1", " 42 ", "true", "t", "1", "<nil>", "map[a:1]", "[1 2]",
	"acct-1", "", "NaN", "18446744073709551615", "9223372036854775808",
	0, 1, 42, -42, 7, int8(42), int16(-42), int32(1000), int64(math.MaxInt64), int64(math.MinInt64),
	int64(9007199254740993), int64(9007199254740992),
	uint(0), uint(1), uint8(42), uint16(7), uint32(1000), uint64(math.MaxUint64), uint64(1 << 63),
	uint64(math.MaxInt64),
	0.0, math.Copysign(0, -1), 1.0, 42.0, -42.0, 42.5, 4.2, 0.1, 9007199254740992.0, 9007199254740994.0,
	1e21, 1e300, math.NaN(), math.Inf(1), math.Inf(-1), float32(42), float32(0.1), float32(0.5), 16.0,
	true, false,
	json.Number("42"), membershipString("acct-1"), membershipStringer{1}, &membershipStringer{2},
	[]any{1, 2}, []int{1, 2}, map[string]any{"a": 1}, map[string]any{"a": 1, "b": 2}, map[string]int{},
	time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), struct{}{},
}

// randomMembershipList draws a list from a random subset of the element groups.
func randomMembershipList(rng *rand.Rand) []any {
	var pool []any
	for len(pool) == 0 {
		for _, group := range membershipElements {
			if rng.IntN(3) == 0 {
				pool = append(pool, group...)
			}
		}
	}
	list := make([]any, minIndexedListSize+rng.IntN(30))
	for i := range list {
		list[i] = pool[rng.IntN(len(pool))]
	}
	return list
}

// TestMembershipIndexMatchesScan compares the index with the isOneOf scan for
// ONE_OF and NOT_ONE_OF over random lists and every attribute type.
func TestMembershipIndexMatchesScan(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	lookups := 0
	for range 4000 {
		list := randomMembershipList(rng)
		indexed := &condition{Attribute: "attr", Value: list, membership: newMembershipIndex(list)}
		require.NotNil(t, indexed.membership)
		scanned := &condition{Attribute: "attr", Value: list}

		attributes := append(append([]any(nil), membershipAttributes...), list...)
		for _, attribute := range attributes {
			if attribute == nil {
				continue // evaluateCondition rejects absent attributes before the operator.
			}
			context := map[string]any{"attr": attribute}
			for _, operator := range []conditionOperator{operatorOneOf, operatorNotOneOf} {
				indexed.Operator, scanned.Operator = operator, operator
				want := evaluateCondition(scanned, context)
				if got := evaluateCondition(indexed, context); got != want {
					t.Fatalf("%s %#v (%T) in %#v: index %v, scan %v", operator, attribute, attribute, list, got, want)
				}
				lookups++
			}
		}
	}
	t.Logf("%d lookups", lookups)
}

func TestMembershipIndexStringLists(t *testing.T) {
	lists := [][]string{
		{"0", "-0"},
		{"+1", "1"},
		{"9223372036854775808", "1"},
		{"4.2e1", "acct"},
		{"true", "0"},
	}
	for _, list := range lists {
		idx := newMembershipIndex(list)
		require.NotNil(t, idx)
		for _, attribute := range membershipAttributes {
			assert.Equal(t, isOneOf(attribute, list), idx.contains(attribute), "%#v in %q", attribute, list)
		}
	}
}

func TestMembershipIndexCases(t *testing.T) {
	cases := []struct {
		list      []any
		attribute any
		want      bool
	}{
		{[]any{"042", "x"}, 42, true},        // ParseInt leniency.
		{[]any{"042", "x"}, "42", false},     // Strings compare exactly.
		{[]any{"+42", "x"}, uint(42), false}, // ParseUint rejects a sign.
		{[]any{"+42", "x"}, 42, true},        // ParseInt accepts it.
		{[]any{"-0", "x"}, uint(0), false},   // So "-0" is not a uint.
		{[]any{"-0", "x"}, 0.0, true},        // -0 == 0.
		{[]any{"0", "x"}, math.Copysign(0, -1), true},
		{[]any{"4.2e1", "x"}, 42.0, true},      // ParseFloat only.
		{[]any{"4.2e1", "x"}, 42, false},       // Not ParseInt.
		{[]any{"NaN", "x"}, math.NaN(), false}, // NaN equals nothing.
		{[]any{"Inf", "x"}, math.Inf(1), true},
		{[]any{"1e400", "x"}, math.Inf(1), false},                  // ParseFloat range error.
		{[]any{"9007199254740993", "x"}, 9007199254740992.0, true}, // Rounds to 2^53.
		{[]any{"9007199254740993", "x"}, int64(9007199254740992), false},
		{[]any{"18446744073709551615", "x"}, uint64(math.MaxUint64), true},
		{[]any{"1", "x"}, true, true}, // ParseBool("1").
		{[]any{"F", "x"}, false, true},
		{[]any{42.0, "x"}, "42", true}, // A JSON number prints as %v.
		{[]any{nil, "x"}, "<nil>", true},
		{[]any{map[string]any{"b": 2.0, "a": 1.0}, "x"}, map[string]any{"a": 1, "b": 2}, true},
		{[]any{"acct-1", "x"}, membershipString("acct-1"), true},
		{[]any{"acct-1", "x"}, membershipStringer{1}, true},
	}
	for _, tc := range cases {
		idx := newMembershipIndex(tc.list)
		require.NotNil(t, idx)
		assert.Equal(t, tc.want, isOneOf(tc.attribute, tc.list), "scan: %#v in %#v", tc.attribute, tc.list)
		assert.Equal(t, tc.want, idx.contains(tc.attribute), "index: %#v in %#v", tc.attribute, tc.list)
	}
}

func TestMembershipIndexLargeList(t *testing.T) {
	list := make([]any, 10_000)
	for i := range list {
		list[i] = strconv.Itoa(i)
	}
	idx := newMembershipIndex(list)
	require.NotNil(t, idx)
	assert.Nil(t, idx.floats, "integer lists answer floats from ints")
	assert.False(t, idx.uintsComplete)
	for _, attribute := range []any{"0", "9999", "10000", 0, 9999, 10000, uint(9999), 9999.0, 9999.5, -1} {
		assert.Equal(t, isOneOf(attribute, list), idx.contains(attribute), "%#v", attribute)
	}
}

func TestMembershipIndexLookupDoesNotAllocate(t *testing.T) {
	list := []any{"1", "2", "acct-3", 4.5, "+6"}
	idx := newMembershipIndex(list)
	for _, attribute := range []any{"acct-3", 2, uint(6), 4.5, 2.0, true} {
		allocs := testing.AllocsPerRun(100, func() { idx.contains(attribute) })
		assert.Zero(t, allocs, "%#v", attribute)
	}
}

func TestNewMembershipIndexSize(t *testing.T) {
	assert.Nil(t, newMembershipIndex([]any{"a"}))
	assert.Nil(t, newMembershipIndex([]string{"a"}))
	assert.Nil(t, newMembershipIndex([]any{}))
	assert.Nil(t, newMembershipIndex("a"))
	assert.NotNil(t, newMembershipIndex([]any{"a", "b"}))
	assert.NotNil(t, newMembershipIndex([]string{"a", "b"}))
}

func TestParserBuildsMembershipIndex(t *testing.T) {
	data := []byte(`{
		"format": "SERVER",
		"flags": {
			"f": {
				"key": "f", "enabled": true, "variationType": "BOOLEAN",
				"variations": {"on": {"key": "on", "value": true}},
				"allocations": [{
					"key": "a",
					"rules": [{"conditions": [
						{"attribute": "one", "operator": "ONE_OF", "value": ["a"]},
						{"attribute": "many", "operator": "ONE_OF", "value": ["a", "b"]},
						{"attribute": "not", "operator": "NOT_ONE_OF", "value": ["1", 2]},
						{"attribute": "regex", "operator": "MATCHES", "value": "a"}
					]}],
					"splits": [{"variationKey": "on", "shards": []}]
				}]
			}
		}
	}`)
	var config universalFlagsConfiguration
	require.NoError(t, json.Unmarshal(data, &config))
	require.NoError(t, validateConfiguration(&config))
	conditions := config.Flags["f"].Allocations[0].Rules[0].Conditions
	assert.Nil(t, conditions[0].membership, "one-element lists are scanned")
	assert.Equal(t, []any{"a"}, conditions[0].Value)
	require.NotNil(t, conditions[1].membership)
	require.NotNil(t, conditions[2].membership)
	assert.Nil(t, conditions[1].Value, "indexed lists are released")
	assert.Nil(t, conditions[2].Value)
	assert.Nil(t, conditions[3].membership)

	result := evaluateFlag(config.Flags["f"], false,
		map[string]any{"one": "a", "many": "b", "not": 3, "regex": "a"}, time.Now(), experimentationExclusion{})
	assert.Equal(t, true, result.Value, fmt.Sprint(result.Error))
	result = evaluateFlag(config.Flags["f"], false,
		map[string]any{"one": "a", "many": "b", "not": 2, "regex": "a"}, time.Now(), experimentationExclusion{})
	assert.Equal(t, false, result.Value)
}

// TestMembershipParsePrefilters checks that the prefilters never reject a string
// that strconv accepts, over every string of up to four characters from an
// alphabet of the characters that matter to strconv.
func TestMembershipParsePrefilters(t *testing.T) {
	alphabet := []byte("019+-.eExXpPaf_iInNtT ")
	check := func(s string) {
		if _, err := strconv.ParseInt(s, 10, 64); err == nil && !isDecimalInt(s) {
			t.Errorf("isDecimalInt(%q) = false, ParseInt accepts it", s)
		}
		if _, err := strconv.ParseUint(s, 10, 64); err == nil && (!isDecimalInt(s) || s[0] == '+' || s[0] == '-') {
			t.Errorf("ParseUint accepts %q, which the uint prefilter skips", s)
		}
		if _, err := strconv.ParseFloat(s, 64); err == nil && !isDecimalInt(s) && !mayParseFloat(s) {
			t.Errorf("mayParseFloat(%q) = false, ParseFloat accepts it", s)
		}
		want, wantErr := strconv.ParseBool(s)
		if got, ok := parseBool(s); ok != (wantErr == nil) || got != want {
			t.Errorf("parseBool(%q) = %v, %v; ParseBool = %v, %v", s, got, ok, want, wantErr)
		}
	}
	var walk func(prefix []byte)
	walk = func(prefix []byte) {
		check(string(prefix))
		if len(prefix) == 4 {
			return
		}
		for _, c := range alphabet {
			walk(append(prefix, c))
		}
	}
	walk(nil)
	for _, s := range []string{"TRUE", "False", "infinity", "-Infinity", "+NaN", "0x1p-4", "0X1P+4", "0x_1p0",
		"1e+400", "9223372036854775808", "18446744073709551616", "1_000", "4.2e1", "0XAP0", "0x1.Fp1"} {
		check(s)
	}
}

func TestNewMembershipIndexAllocations(t *testing.T) {
	list := make([]any, 1000)
	for i := range list {
		list[i] = fmt.Sprintf("550e8400-e29b-41d4-a716-%012d", i)
	}
	allocs := testing.AllocsPerRun(10, func() { newMembershipIndex(list) })
	// The items slice, the index and the string set; no strconv errors.
	assert.Less(t, allocs, 20.0)

	// Hex IDs and words that start like Inf or NaN skip ParseFloat, apart from
	// the few hex IDs that also read as decimal numbers.
	for i := range list {
		switch i % 3 {
		case 0:
			list[i] = fmt.Sprintf("%032x", uint64(i)*0x9E3779B97F4A7C15)
		case 1:
			list[i] = fmt.Sprintf("ios-%d", i)
		default:
			list[i] = fmt.Sprintf("nyc-%d", i)
		}
	}
	allocs = testing.AllocsPerRun(10, func() { newMembershipIndex(list) })
	assert.Less(t, allocs, 20.0)
}
