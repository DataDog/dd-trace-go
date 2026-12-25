// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package pprof2otlp

import (
	"encoding/binary"
	"strings"

	"github.com/DataDog/dd-trace-go/v2/profiler/internal/otlplite"
)

// dictionary deduplicates OTLP ProfilesDictionary entries across all pprof
// payloads in a single request and streams new entries to enc.
//
// Invariant: index 0 of every OTLP dictionary table is reserved for the empty
// sentinel written by RequestEncoder.Reset. None of the maps below store index
// 0; each intern method returns 0 for empty/zero inputs and assigns
// int32(len(table)+1) for every new entry.
type dictionary struct {
	enc       *otlplite.RequestEncoder
	strings   map[string]int32
	attrs     map[tableAttribute]int32
	mappings  map[mappingKey]int32
	functions map[functionKey]int32
	locations map[string]int32 // key: varint-encoded (address, mapping, lines...)
	stacks    map[string]int32 // key: little-endian uint32 sequence of location indices
	links     map[otlplite.Link]int32

	stackKeyScratch []byte
}

func newDictionary(enc *otlplite.RequestEncoder) dictionary {
	return dictionary{
		enc:       enc,
		strings:   make(map[string]int32),
		attrs:     make(map[tableAttribute]int32),
		mappings:  make(map[mappingKey]int32),
		functions: make(map[functionKey]int32),
		locations: make(map[string]int32),
		stacks:    make(map[string]int32),
		links:     make(map[otlplite.Link]int32),
	}
}

func (d *dictionary) str(s string) int32 {
	if s == "" {
		return 0
	}
	if idx, ok := d.strings[s]; ok {
		return idx
	}
	idx := int32(len(d.strings) + 1)
	d.enc.String(s)
	d.strings[s] = idx
	return idx
}

type tableAttribute struct {
	key, value string
	boolean    bool
}

func (d *dictionary) attr(key tableAttribute) int32 {
	if idx, ok := d.attrs[key]; ok {
		return idx
	}
	idx := int32(len(d.attrs) + 1)
	entry := otlplite.DictionaryAttribute{Key: d.str(key.key)}
	if key.boolean {
		entry.Value = otlplite.BoolValue(true)
	} else {
		entry.Value = otlplite.StringValue(key.value)
	}
	d.enc.Attribute(entry)
	d.attrs[key] = idx
	return idx
}

type functionKey struct {
	name, systemName, filename string
	startLine                  int64
}

func (d *dictionary) function(key functionKey) int32 {
	if key == (functionKey{}) {
		return 0
	}
	if idx, ok := d.functions[key]; ok {
		return idx
	}
	idx := int32(len(d.functions) + 1)
	d.enc.Function(otlplite.Function{
		Name:       d.str(key.name),
		SystemName: d.str(key.systemName),
		Filename:   d.str(key.filename),
		StartLine:  key.startLine,
	})
	d.functions[key] = idx
	return idx
}

func (d *dictionary) location(p *pprofIndex, loc indexedLocation, mapping int32) int32 {
	lines := p.lines[loc.start:loc.end]
	if loc.address == 0 && mapping == 0 && len(lines) == 0 {
		return 0
	}
	var keyScratch [128]byte
	var lineScratch [8]otlplite.Line
	key := binary.AppendUvarint(keyScratch[:0], loc.address)
	key = binary.AppendUvarint(key, uint64(mapping))
	out := otlplite.Location{
		Address: loc.address,
		Mapping: mapping,
		Lines:   lineScratch[:0],
	}
	// Frame type is determined solely by the canonical functions, so it does
	// not need to be included in the deduplication key separately.
	isGo := len(lines) != 0
	for _, line := range lines {
		f := p.functions[line.FunctionID]
		fnKey := functionKey{
			name:       p.strings[f.Name],
			systemName: p.strings[f.SystemName],
			filename:   p.strings[f.FileName],
			startLine:  f.StartLine,
		}
		isGo = isGo && isGoFrame(fnKey.name, fnKey.filename)
		fn := d.function(fnKey)
		out.Lines = append(out.Lines, otlplite.Line{Function: fn, Line: line.Line})
		key = binary.AppendUvarint(key, uint64(fn))
		key = binary.AppendVarint(key, line.Line)
	}
	if idx, ok := d.locations[string(key)]; ok {
		return idx
	}
	idx := int32(len(d.locations) + 1)
	if isGo {
		out.Attributes = []int32{d.attr(tableAttribute{key: "profile.frame.type", value: "go"})}
	}
	d.enc.Location(out)
	d.locations[string(key)] = idx
	return idx
}

func (d *dictionary) stack(locations []int32) int32 {
	if len(locations) == 0 {
		return 0
	}
	key := d.stackKeyScratch[:0]
	for _, loc := range locations {
		key = binary.LittleEndian.AppendUint32(key, uint32(loc))
	}
	d.stackKeyScratch = key
	if idx, ok := d.stacks[string(key)]; ok {
		return idx
	}
	idx := int32(len(d.stacks) + 1)
	d.enc.Stack(locations)
	d.stacks[string(key)] = idx
	return idx
}

func isGoFrame(name, filename string) bool {
	// These runtime symbols attribute CPU time when the real stack is
	// unavailable. The source file of the marker does not describe that stack.
	switch strings.TrimPrefix(name, "runtime.") {
	case "_External", "_ExternalCode", "_LostExternalCode", "_VDSO", "_System", "_GC", "_LostSIGPROFDuringAtomic64":
		return false
	}
	return strings.HasSuffix(filename, ".go") ||
		(strings.HasSuffix(filename, ".s") && (strings.HasPrefix(name, "runtime.") || strings.HasPrefix(name, "internal/runtime/")))
}
