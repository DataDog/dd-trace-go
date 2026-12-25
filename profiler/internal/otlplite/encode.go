// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package otlplite

import (
	"maps"
	"slices"

	"github.com/richardartoul/molecule/src/protowire"
)

// Protobuf field numbers follow profiles_service.proto and profiles.proto from
// proto/slim/otlp v1development v0.3.0, plus common.proto and resource.proto.
const (
	// ExportProfilesServiceRequest
	fieldExportResourceProfiles = 1
	fieldExportDictionary       = 2

	// ResourceProfiles
	fieldResourceProfilesResource      = 1
	fieldResourceProfilesScopeProfiles = 2

	// Resource
	fieldResourceAttributes = 1

	// ScopeProfiles
	fieldScopeProfilesScope    = 1
	fieldScopeProfilesProfiles = 2

	// InstrumentationScope
	fieldScopeName    = 1
	fieldScopeVersion = 2

	// Profile
	fieldProfileSampleType   = 1
	fieldProfileSamples      = 2
	fieldProfileTimeUnixNano = 3
	fieldProfileDurationNano = 4
	fieldProfilePeriodType   = 5
	fieldProfilePeriod       = 6

	// ValueType
	fieldValueTypeType = 1
	fieldValueTypeUnit = 2

	// Sample
	fieldSampleStackIndex = 1
	fieldSampleLinkIndex  = 3
	fieldSampleValues     = 4

	// ProfilesDictionary
	fieldDictMappingTable   = 1
	fieldDictLocationTable  = 2
	fieldDictFunctionTable  = 3
	fieldDictLinkTable      = 4
	fieldDictStringTable    = 5
	fieldDictAttributeTable = 6
	fieldDictStackTable     = 7

	// Mapping
	fieldMappingMemoryStart      = 1
	fieldMappingMemoryLimit      = 2
	fieldMappingFileOffset       = 3
	fieldMappingFilenameStrindex = 4
	fieldMappingAttributeIndices = 5

	// Location
	fieldLocationMappingIndex     = 1
	fieldLocationAddress          = 2
	fieldLocationLines            = 3
	fieldLocationAttributeIndices = 4

	// Line
	fieldLineFunctionIndex = 1
	fieldLineLine          = 2

	// Function
	fieldFunctionNameStrindex       = 1
	fieldFunctionSystemNameStrindex = 2
	fieldFunctionFilenameStrindex   = 3
	fieldFunctionStartLine          = 4

	// Link
	fieldLinkTraceID = 1
	fieldLinkSpanID  = 2

	// KeyValue (resource attribute)
	fieldKeyValueKey   = 1
	fieldKeyValueValue = 2

	// KeyValueAndUnit (dictionary attribute)
	fieldKeyValueAndUnitKeyStrindex = 1
	fieldKeyValueAndUnitValue       = 2

	// AnyValue (oneof)
	fieldAnyValueString = 1
	fieldAnyValueBool   = 2
	fieldAnyValueInt    = 3

	// Stack
	fieldStackLocationIndices = 1
)

// RequestEncoder imperatively encodes one OTLP ExportProfilesServiceRequest.
//
// Typical call sequence:
//
//	enc.Reset(dst, resourceAttrs)
//	  enc.StartScope(name, version)
//	    enc.StartProfile(meta)
//	      enc.Sample(s)
//	    enc.EndProfile()
//	  enc.EndScope()
//	wire := enc.Finish()
//
// Dictionary entries (String, Mapping, Location, Function, Link, Attribute,
// Stack) may be appended at any time between Reset and Finish; within each
// table, insertion order defines the 1-based dictionary indices (index 0 is
// reserved and written automatically by Reset).
//
// RequestEncoder reuses its internal dictionary buffer across requests and
// does not retain dst after Finish. It is not safe for concurrent use.
type RequestEncoder struct {
	req  wire
	dict wire

	resourceStart int
	scopeStart    int
	profileStart  int
}

// Reset begins encoding a new ExportProfilesServiceRequest appended to dst,
// writing the Resource attributes and the reserved zero-index entries in the
// shared ProfilesDictionary.
func (e *RequestEncoder) Reset(dst []byte, resourceAttrs map[string]Value) {
	e.req = wire{buf: dst}
	e.resourceStart = e.req.start(fieldExportResourceProfiles)

	res := e.req.start(fieldResourceProfilesResource)
	for _, key := range slices.Sorted(maps.Keys(resourceAttrs)) {
		e.req.attribute(fieldResourceAttributes, key, resourceAttrs[key])
	}
	e.req.end(res)

	// Reset dictionary and write the reserved zero entry for every table.
	// Repeated empty entries must be written so subsequent entries start at 1.
	e.dict.buf = e.dict.buf[:0]
	e.Mapping(Mapping{})
	e.Location(Location{})
	e.Function(Function{})
	e.Link(Link{})
	e.String("")
	e.Attribute(DictionaryAttribute{})
	e.Stack(nil)
}

// DiscardLargeBuffer releases the internal dictionary buffer if its capacity
// exceeds maxCapacity bytes.
func (e *RequestEncoder) DiscardLargeBuffer(maxCapacity int) {
	if cap(e.dict.buf) > maxCapacity {
		e.dict.buf = nil
	}
}

// StartScope opens a new ScopeProfiles entry with the given instrumentation
// scope name and version. Pair with EndScope.
func (e *RequestEncoder) StartScope(name, version string) {
	e.scopeStart = e.req.start(fieldResourceProfilesScopeProfiles)
	scope := e.req.start(fieldScopeProfilesScope)
	e.req.string(fieldScopeName, name)
	e.req.string(fieldScopeVersion, version)
	e.req.end(scope)
}

func (e *RequestEncoder) EndScope() {
	e.req.end(e.scopeStart)
}

// StartProfile opens a new Profile entry within the current scope and writes
// its metadata fields. Pair with EndProfile after writing samples.
func (e *RequestEncoder) StartProfile(p Profile) {
	e.profileStart = e.req.start(fieldScopeProfilesProfiles)
	e.req.valueType(fieldProfileSampleType, p.SampleType)
	if p.Time != 0 {
		e.req.fixed64(fieldProfileTimeUnixNano, p.Time)
	}
	e.req.varint(fieldProfileDurationNano, p.Duration)
	e.req.valueType(fieldProfilePeriodType, p.PeriodType)
	e.req.varint(fieldProfilePeriod, uint64(p.Period))
}

func (e *RequestEncoder) Sample(s Sample) {
	m := e.req.start(fieldProfileSamples)
	e.req.varint(fieldSampleStackIndex, uint64(s.Stack))
	e.req.varint(fieldSampleLinkIndex, uint64(s.Link))
	if len(s.Values) != 0 {
		packed := e.req.start(fieldSampleValues)
		for _, v := range s.Values {
			e.req.buf = protowire.AppendVarint(e.req.buf, uint64(v))
		}
		e.req.end(packed)
	}
	e.req.end(m)
}

func (e *RequestEncoder) EndProfile() {
	e.req.end(e.profileStart)
}

// Finish closes the ResourceProfiles field, appends the ProfilesDictionary
// field, and returns the completed ExportProfilesServiceRequest bytes.
// RequestEncoder releases its reference to the returned slice.
func (e *RequestEncoder) Finish() []byte {
	e.req.end(e.resourceStart)
	e.req.bytes(fieldExportDictionary, e.dict.buf)
	out := e.req.buf
	e.req.buf = nil
	return out
}

func (e *RequestEncoder) Mapping(v Mapping) {
	w := &e.dict
	m := w.start(fieldDictMappingTable)
	w.varint(fieldMappingMemoryStart, v.Start)
	w.varint(fieldMappingMemoryLimit, v.Limit)
	w.varint(fieldMappingFileOffset, v.Offset)
	w.varint(fieldMappingFilenameStrindex, uint64(v.Filename))
	w.packedIndices(fieldMappingAttributeIndices, v.Attributes)
	w.end(m)
}

func (e *RequestEncoder) Location(v Location) {
	w := &e.dict
	m := w.start(fieldDictLocationTable)
	w.varint(fieldLocationMappingIndex, uint64(v.Mapping))
	w.varint(fieldLocationAddress, v.Address)
	for _, line := range v.Lines {
		lm := w.start(fieldLocationLines)
		w.varint(fieldLineFunctionIndex, uint64(line.Function))
		w.varint(fieldLineLine, uint64(line.Line))
		w.end(lm)
	}
	w.packedIndices(fieldLocationAttributeIndices, v.Attributes)
	w.end(m)
}

func (e *RequestEncoder) Function(v Function) {
	w := &e.dict
	m := w.start(fieldDictFunctionTable)
	w.varint(fieldFunctionNameStrindex, uint64(v.Name))
	w.varint(fieldFunctionSystemNameStrindex, uint64(v.SystemName))
	w.varint(fieldFunctionFilenameStrindex, uint64(v.Filename))
	w.varint(fieldFunctionStartLine, uint64(v.StartLine))
	w.end(m)
}

func (e *RequestEncoder) Link(v Link) {
	w := &e.dict
	m := w.start(fieldDictLinkTable)
	if v.TraceID != [16]byte{} {
		w.bytes(fieldLinkTraceID, v.TraceID[:])
	}
	if v.SpanID != [8]byte{} {
		w.bytes(fieldLinkSpanID, v.SpanID[:])
	}
	w.end(m)
}

func (e *RequestEncoder) String(v string) {
	e.dict.stringAlways(fieldDictStringTable, v)
}

func (e *RequestEncoder) Attribute(v DictionaryAttribute) {
	w := &e.dict
	m := w.start(fieldDictAttributeTable)
	w.varint(fieldKeyValueAndUnitKeyStrindex, uint64(v.Key))
	w.anyValue(fieldKeyValueAndUnitValue, v.Value)
	w.end(m)
}

func (e *RequestEncoder) Stack(locations []int32) {
	w := &e.dict
	m := w.start(fieldDictStackTable)
	w.packedIndices(fieldStackLocationIndices, locations)
	w.end(m)
}

type wire struct {
	buf []byte
}

func (w *wire) valueType(field uint64, t ValueType) {
	m := w.start(field)
	w.varint(fieldValueTypeType, uint64(t.Type))
	w.varint(fieldValueTypeUnit, uint64(t.Unit))
	w.end(m)
}

func (w *wire) attribute(field uint64, key string, value Value) {
	m := w.start(field)
	w.string(fieldKeyValueKey, key)
	w.anyValue(fieldKeyValueValue, value)
	w.end(m)
}

func (w *wire) anyValue(field uint64, v Value) {
	m := w.start(field)
	if v != nil {
		v.encodeValue(w)
	}
	w.end(m)
}

// AnyValue is a oneof: default-valued members (e.g. "", false, 0) must still
// be encoded so the decoder knows which oneof branch is set.
func (v StringValue) encodeValue(w *wire) { w.stringAlways(fieldAnyValueString, string(v)) }
func (v IntValue) encodeValue(w *wire)    { w.varintAlways(fieldAnyValueInt, uint64(v)) }

func (v BoolValue) encodeValue(w *wire) {
	var n uint64
	if v {
		n = 1
	}
	w.varintAlways(fieldAnyValueBool, n)
}

func (w *wire) packedIndices(field uint64, values []int32) {
	if len(values) == 0 {
		return
	}
	m := w.start(field)
	for _, v := range values {
		w.buf = protowire.AppendVarint(w.buf, uint64(v))
	}
	w.end(m)
}

func (w *wire) tag(field uint64, typ protowire.Type) {
	w.buf = protowire.AppendVarint(w.buf, field<<3|uint64(typ))
}

// Scalar writers omit proto3 default values (0, ""). *Always variants write
// unconditionally for oneof branches and repeated dictionary tables.
func (w *wire) varint(field uint64, n uint64) {
	if n != 0 {
		w.varintAlways(field, n)
	}
}

func (w *wire) varintAlways(field uint64, n uint64) {
	w.tag(field, protowire.VarintType)
	w.buf = protowire.AppendVarint(w.buf, n)
}

func (w *wire) fixed64(field uint64, n uint64) {
	w.tag(field, protowire.Fixed64Type)
	w.buf = protowire.AppendFixed64(w.buf, n)
}

func (w *wire) string(field uint64, s string) {
	if s != "" {
		w.stringAlways(field, s)
	}
}

func (w *wire) stringAlways(field uint64, s string) {
	w.lengthPrefix(field, len(s))
	w.buf = append(w.buf, s...)
}

func (w *wire) bytes(field uint64, b []byte) {
	w.lengthPrefix(field, len(b))
	w.buf = append(w.buf, b...)
}

func (w *wire) lengthPrefix(field uint64, n int) {
	w.tag(field, protowire.BytesType)
	w.buf = protowire.AppendVarint(w.buf, uint64(n))
}

// start reserves 1 byte for the length prefix so messages under 128 bytes
// patch in place in end; larger messages shift right to fit a multi-byte
// varint length. This avoids keeping a separate buffer per nesting level.
func (w *wire) start(field uint64) int {
	w.tag(field, protowire.BytesType)
	w.buf = append(w.buf, 0)
	return len(w.buf)
}

func (w *wire) end(start int) {
	n := len(w.buf) - start
	if n < 128 {
		w.buf[start-1] = byte(n)
		return
	}
	var scratch [10]byte
	length := protowire.AppendVarint(scratch[:0], uint64(n))
	extra := len(length) - 1
	w.buf = append(w.buf, scratch[:extra]...)
	copy(w.buf[start+extra:], w.buf[start:start+n])
	copy(w.buf[start-1:], length)
}
