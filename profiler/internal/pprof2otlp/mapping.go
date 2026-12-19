// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package pprof2otlp

import (
	"strings"

	"github.com/DataDog/dd-trace-go/v2/profiler/internal/otlplite"
	"github.com/DataDog/dd-trace-go/v2/profiler/internal/pproflite"
)

type mappingKey struct {
	start, limit, offset uint64
	file                 string
	buildID              int32
	hasFunctions         bool
}

// mapping interns a pprof Mapping into the OTLP dictionary. It returns 0 if
// the mapping does not carry a hex-encoded GNU build ID.
func (d *dictionary) mapping(m pproflite.Mapping, strs []string) int32 {
	file, id := strs[m.Filename], strs[m.BuildID]
	// runtime/pprof supplies a hex-encoded GNU build ID for ELF files (and
	// path+mtime on Windows). Only GNU build IDs are emitted for now; other
	// formats would require extra client-side work.
	if id == "" || len(id)%2 != 0 || strings.Trim(id, "0123456789abcdef") != "" {
		return 0
	}
	buildID := tableAttribute{key: "process.executable.build_id.gnu", value: id}
	// runtime/pprof only emits HasFunctions among the mapping flags.
	key := mappingKey{
		start:        m.MemoryStart,
		limit:        m.MemoryLimit,
		offset:       m.FileOffset,
		file:         file,
		buildID:      d.attr(buildID),
		hasFunctions: m.HasFunctions,
	}
	if idx, ok := d.mappings[key]; ok {
		return idx
	}
	idx := int32(len(d.mappings) + 1)
	attrs := [2]int32{key.buildID}
	out := otlplite.Mapping{
		Start:      m.MemoryStart,
		Limit:      m.MemoryLimit,
		Offset:     m.FileOffset,
		Filename:   d.str(file),
		Attributes: attrs[:1],
	}
	if key.hasFunctions {
		out.Attributes = append(out.Attributes, d.attr(tableAttribute{key: "pprof.mapping.has_functions", boolean: true}))
	}
	d.enc.Mapping(out)
	d.mappings[key] = idx
	return idx
}
