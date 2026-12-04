// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package tracer

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/DataDog/dd-trace-go/v2/internal/samplernames"
)

// parseUint64 parses a uint64 from either an unsigned 64 bit base-10 string
// or a signed 64 bit base-10 string representing an unsigned integer
func parseUint64(str string) (uint64, error) {
	if strings.HasPrefix(str, "-") {
		id, err := strconv.ParseInt(str, 10, 64)
		if err != nil {
			return 0, err
		}
		return uint64(id), nil
	}
	return strconv.ParseUint(str, 10, 64)
}

func isValidPropagatableTag(k, v string) error {
	if len(k) == 0 {
		return errors.New("key length must be greater than zero")
	}
	for _, ch := range k {
		if ch < 32 || ch > 126 || ch == ' ' || ch == '=' || ch == ',' {
			return fmt.Errorf("key contains an invalid character %d", ch)
		}
	}
	if len(v) == 0 {
		return errors.New("value length must be greater than zero")
	}
	for _, ch := range v {
		if ch < 32 || ch > 126 || ch == ',' {
			return fmt.Errorf("value contains an invalid character %d", ch)
		}
	}
	return nil
}

func parsePropagatableTraceTags(s string) (map[string]string, error) {
	tags, _, err := parsePropagatableTraceTagsWithValidity(s)
	return tags, err
}

// parsePropagatableTraceTagsWithValidity parses an x-datadog-tags header value
// into a tag map and reports whether s is verbatim-valid for direct passthrough
// on re-injection (all keys/values satisfy isValidPropagatableTag, no duplicate
// keys, and no W3C header keys that marshalPropagatingTags omits).
func parsePropagatableTraceTagsWithValidity(s string) (map[string]string, bool, error) {
	if len(s) == 0 {
		return nil, false, nil
	}
	var tags map[string]string
	if n := strings.Count(s, ",") + 1; n > 8 {
		tags = make(map[string]string, n)
	} else {
		tags = make(map[string]string)
	}
	searchingKey, start := true, 0
	verbatimValid := true
	var key string
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch ch {
		case '=':
			if searchingKey {
				if i-start == 0 {
					return nil, false, errors.New("invalid format")
				}
				key = s[start:i]
				searchingKey, start = false, i+1
			}
		case ',':
			if searchingKey || i-start == 0 {
				return nil, false, errors.New("invalid format")
			}
			if verbatimValid {
				if !isDatadogPropagatingTag(key) {
					verbatimValid = false
				} else if _, dup := tags[key]; dup {
					verbatimValid = false
				}
			}
			tags[key] = s[start:i]
			searchingKey, start = true, i+1
		default:
			if verbatimValid {
				if searchingKey {
					if ch < 33 || ch > 126 {
						verbatimValid = false
					}
				} else if ch < 32 || ch > 126 {
					verbatimValid = false
				}
			}
		}
	}
	if searchingKey || len(s)-start == 0 {
		return nil, false, errors.New("invalid format")
	}
	if verbatimValid {
		if !isDatadogPropagatingTag(key) {
			verbatimValid = false
		} else if _, dup := tags[key]; dup {
			verbatimValid = false
		}
	}
	tags[key] = s[start:]
	return tags, verbatimValid, nil
}

func dereference(value any) any {
	// Falling into one of the cases will dereference the pointer and return the
	// value of the pointer. It adds one allocation due to casting.
	switch v := value.(type) {
	case *bool:
		return dereferenceGeneric(v)
	case *string:
		return dereferenceGeneric(v)
	// Supported type by toFloat64
	case *byte:
		return dereferenceGeneric(v)
	case *float32:
		return dereferenceGeneric(v)
	case *float64:
		return dereferenceGeneric(v)
	case *int:
		return dereferenceGeneric(v)
	case *int8:
		return dereferenceGeneric(v)
	case *int16:
		return dereferenceGeneric(v)
	case *int32:
		return dereferenceGeneric(v)
	case *int64:
		return dereferenceGeneric(v)
	case *uint:
		return dereferenceGeneric(v)
	case *uint16:
		return dereferenceGeneric(v)
	case *uint32:
		return dereferenceGeneric(v)
	case *uint64:
		return dereferenceGeneric(v)
	case *samplernames.SamplerName:
		if v == nil {
			return samplernames.Unknown
		}
		return *v
	}
	return value
}

func dereferenceGeneric[T any](value *T) T {
	if value == nil {
		var v T
		return v
	}
	return *value
}
