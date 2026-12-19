// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package openfeature

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/DataDog/dd-trace-go/v2/internal"
)

// minIndexedListSize is the smallest ONE_OF list that gets a membershipIndex.
// A one-element list is cheaper to scan.
const minIndexedListSize = 2

// maxExactFloatInt bounds the integers that a float64 represents exactly.
const maxExactFloatInt = 1 << 53

// membershipIndex answers ONE_OF for one condition list in constant time, with
// the result of isOneOf. isOneOf turns each element into a string and compares
// the attribute with each one by the attribute's type: strings by equality,
// signed and unsigned integers by strconv.ParseInt and strconv.ParseUint,
// floats by strconv.ParseFloat, booleans by strconv.ParseBool, and any other
// value by its fmt %v form. The index keeps one set for each of these
// comparisons, so the lookup for an attribute only reads the set for its type.
// It is immutable after construction and safe for concurrent use.
type membershipIndex struct {
	// strings holds every element; it answers string attributes and, by their
	// %v form, attributes of any other type.
	strings map[string]struct{}
	// ints holds the elements that strconv.ParseInt accepts.
	ints map[int64]struct{}
	// uints holds the elements above math.MaxInt64 that strconv.ParseUint
	// accepts; below it, ints answers. When an element such as "+1" or "-0"
	// parses as a non-negative int but not as a uint, uintsComplete is set and
	// uints holds every element that strconv.ParseUint accepts.
	uints         map[uint64]struct{}
	uintsComplete bool
	// floats holds the bits of the elements that strconv.ParseFloat accepts,
	// with -0 stored as 0 and NaN left out, as NaN equals nothing. It is nil
	// when every such element is an int in ints that float64 represents exactly,
	// so ints answers float attributes too.
	floats map[uint64]struct{}
	// hasTrue and hasFalse record the values that strconv.ParseBool accepts.
	hasTrue, hasFalse bool
}

// newMembershipIndex builds the index for a ONE_OF condition value. It returns
// nil for a list shorter than minIndexedListSize or a value that is not a list,
// which isOneOf then scans.
func newMembershipIndex(conditionValue any) *membershipIndex {
	var items []string
	switch cv := conditionValue.(type) {
	case []string:
		items = cv
	case []any:
		if len(cv) < minIndexedListSize {
			return nil
		}
		// Convert elements as isOneOf does.
		items = make([]string, len(cv))
		for i, v := range cv {
			if s, ok := v.(string); ok {
				items[i] = s
			} else {
				items[i] = fmt.Sprintf("%v", v)
			}
		}
	default:
		return nil
	}
	if len(items) < minIndexedListSize {
		return nil
	}

	idx := &membershipIndex{strings: make(map[string]struct{}, len(items))}
	floatsFromInts := true
	signedNonNegative := false
	for _, item := range items {
		idx.strings[item] = struct{}{}
		// The strconv functions allocate an error for each element they reject,
		// so the parses run only on elements that may be accepted.
		if isDecimalInt(item) {
			if i, err := strconv.ParseInt(item, 10, 64); err == nil {
				if idx.ints == nil {
					idx.ints = make(map[int64]struct{})
				}
				idx.ints[i] = struct{}{}
				if i >= 0 && (item[0] == '+' || item[0] == '-') {
					signedNonNegative = true
				}
				if i > maxExactFloatInt || i < -maxExactFloatInt {
					floatsFromInts = false
				}
			} else {
				// Beyond int64: ParseFloat accepts it, and ParseUint may.
				floatsFromInts = false
				if u, err := strconv.ParseUint(item, 10, 64); err == nil {
					idx.addUint(u)
				}
			}
		} else if mayParseFloat(item) {
			if _, err := strconv.ParseFloat(item, 64); err == nil {
				floatsFromInts = false
			}
		}
		if b, ok := parseBool(item); ok {
			if b {
				idx.hasTrue = true
			} else {
				idx.hasFalse = true
			}
		}
	}
	if signedNonNegative {
		idx.uintsComplete = true
		for _, item := range items {
			if !isDecimalInt(item) || item[0] == '+' || item[0] == '-' {
				continue
			}
			if u, err := strconv.ParseUint(item, 10, 64); err == nil {
				idx.addUint(u)
			}
		}
	}
	if !floatsFromInts {
		idx.floats = make(map[uint64]struct{})
		for _, item := range items {
			if !isDecimalInt(item) && !mayParseFloat(item) {
				continue
			}
			if f, err := strconv.ParseFloat(item, 64); err == nil && !math.IsNaN(f) {
				idx.floats[floatKey(f)] = struct{}{}
			}
		}
	}
	return idx
}

// isDecimalInt reports whether s has the form [+-]?[0-9]+. strconv.ParseInt and
// strconv.ParseUint in base 10 reject anything else.
func isDecimalInt(s string) bool {
	if s != "" && (s[0] == '+' || s[0] == '-') {
		s = s[1:]
	}
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// mayParseFloat reports false for strings that strconv.ParseFloat rejects for
// their characters alone: a float holds digits, '.', '_', 'e', hex digits and 'p'
// after a 0x prefix, and a sign at the start or after an exponent, unless it is
// Inf, Infinity or NaN.
func mayParseFloat(s string) bool {
	if s != "" && (s[0] == '+' || s[0] == '-') {
		s = s[1:]
	}
	if s == "" {
		return false
	}
	switch s[0] {
	case 'i', 'I', 'n', 'N':
		return strings.EqualFold(s, "inf") || strings.EqualFold(s, "infinity") || strings.EqualFold(s, "nan")
	}
	hex := len(s) > 1 && s[0] == '0' && (s[1] == 'x' || s[1] == 'X')
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c >= '0' && c <= '9', c == '.', c == '_', c == 'e', c == 'E':
		case hex && (i == 1 || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' || c == 'p' || c == 'P'):
		case c == '+' || c == '-':
			if i == 0 {
				return false
			}
			if p := s[i-1]; p != 'e' && p != 'E' && p != 'p' && p != 'P' {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// parseBool is strconv.ParseBool without the error allocation.
func parseBool(s string) (value, ok bool) {
	switch s {
	case "1", "t", "T", "TRUE", "true", "True":
		return true, true
	case "0", "f", "F", "FALSE", "false", "False":
		return false, true
	}
	return false, false
}

func (idx *membershipIndex) addUint(u uint64) {
	if idx.uints == nil {
		idx.uints = make(map[uint64]struct{})
	}
	idx.uints[u] = struct{}{}
}

// floatKey returns the bits of f with -0 stored as 0, so that keys are equal
// when the values compare equal.
func floatKey(f float64) uint64 {
	if f == 0 {
		return 0
	}
	return math.Float64bits(f)
}

// contains reports whether isOneOf would find attributeValue in the list.
func (idx *membershipIndex) contains(attributeValue any) bool {
	switch av := attributeValue.(type) {
	case string:
		_, ok := idx.strings[av]
		return ok
	case int, int8, int16, int32, int64:
		i, err := internal.ToInt64(av)
		if err != nil {
			return false
		}
		_, ok := idx.ints[i]
		return ok
	case uint, uint8, uint16, uint32, uint64:
		u, err := internal.ToUint64(av)
		if err != nil {
			return false
		}
		if u > math.MaxInt64 || idx.uintsComplete {
			_, ok := idx.uints[u]
			return ok
		}
		_, ok := idx.ints[int64(u)]
		return ok
	case float32, float64:
		f, ok := internal.ToFloat64(av)
		if !ok || math.IsNaN(f) {
			return false
		}
		if idx.floats != nil {
			_, ok = idx.floats[floatKey(f)]
			return ok
		}
		if f != math.Trunc(f) || f > maxExactFloatInt || f < -maxExactFloatInt {
			return false
		}
		_, ok = idx.ints[int64(f)]
		return ok
	case bool:
		if av {
			return idx.hasTrue
		}
		return idx.hasFalse
	default:
		_, ok := idx.strings[fmt.Sprintf("%v", av)]
		return ok
	}
}
