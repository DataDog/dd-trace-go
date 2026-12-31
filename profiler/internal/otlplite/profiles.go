// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

// Package otlplite encodes the subset of OTLP profiles emitted by the Go profiler.
// It does not interpret pprof or deduplicate dictionary entries.
//
// The encoded wire message is an ExportProfilesServiceRequest:
//
//	ExportProfilesServiceRequest
//	  resource_profiles (1): ResourceProfiles
//	    resource (1): Resource { attributes }
//	    scope_profiles (2): repeated ScopeProfiles
//	      scope (1): InstrumentationScope { name, version }
//	      profiles (2): repeated Profile
//	        sample_type (1), samples (2), time_unix_nano (3),
//	        duration_nano (4), period_type (5), period (6)
//	  dictionary (2): ProfilesDictionary
//	    mapping_table (1), location_table (2), function_table (3),
//	    link_table (4), string_table (5), attribute_table (6), stack_table (7)
package otlplite

// Value is an OTLP AnyValue attribute supported by the Go profiler.
// A nil Value encodes an empty AnyValue, as used by the reserved dictionary entry.
type Value interface{ encodeValue(*wire) }

type StringValue string
type BoolValue bool
type IntValue int64

type Profile struct {
	SampleType ValueType
	PeriodType ValueType
	Time       uint64 // Unix nanoseconds
	Duration   uint64 // nanoseconds
	Period     int64  // in PeriodType units
}

type ValueType struct {
	Type int32 // string_table index
	Unit int32 // string_table index
}

type Sample struct {
	Stack  int32 // stack_table index
	Link   int32 // link_table index (0 if unlinked)
	Values []int64
}

type Mapping struct {
	Start      uint64
	Limit      uint64
	Offset     uint64
	Filename   int32   // string_table index
	Attributes []int32 // attribute_table indices
}

type Location struct {
	Mapping    int32 // mapping_table index (0 if unknown)
	Address    uint64
	Lines      []Line  // innermost first
	Attributes []int32 // attribute_table indices
}

type Line struct {
	Function int32 // function_table index
	Line     int64 // 1-based (0 if unknown)
}

type Function struct {
	Name       int32 // string_table index
	SystemName int32 // string_table index
	Filename   int32 // string_table index
	StartLine  int64
}

type Link struct {
	TraceID [16]byte
	SpanID  [8]byte
}

type DictionaryAttribute struct {
	Key   int32 // string_table index
	Value Value
}
