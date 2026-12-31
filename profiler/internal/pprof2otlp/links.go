// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package pprof2otlp

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"strconv"

	"github.com/DataDog/dd-trace-go/v2/internal/traceprof"
	"github.com/DataDog/dd-trace-go/v2/profiler/internal/otlplite"
	"github.com/DataDog/dd-trace-go/v2/profiler/internal/pproflite"
)

// linkLabels validates CPU sample label references and extracts an unambiguous
// trace/span pair. Other profile types do not use sample labels.
func (p *pprofIndex) linkLabels(labels []pproflite.Label) (trace, span string, err error) {
	var traces, spans int
	for _, l := range labels {
		if !p.validString(l.Key) || !p.validString(l.Str) || (l.Str == 0 && !p.validString(l.NumUnit)) {
			return "", "", errors.New("invalid sample label string index")
		}
		if l.Str == 0 {
			continue
		}
		switch p.strings[l.Key] {
		case traceprof.TraceID:
			trace = p.strings[l.Str]
			traces++
		case traceprof.SpanID:
			span = p.strings[l.Str]
			spans++
		}
	}
	if traces != 1 || spans != 1 {
		return "", "", nil
	}
	return trace, span, nil
}

// link interns a trace/span pair into the OTLP dictionary, returning 0 if
// either ID is missing or malformed. It does not synthesize omitted IDs.
func (d *dictionary) link(trace, span string) int32 {
	var ids otlplite.Link
	if len(trace) != hex.EncodedLen(len(ids.TraceID)) || span == "" {
		return 0
	}
	if _, err := hex.Decode(ids.TraceID[:], []byte(trace)); err != nil || ids.TraceID == [16]byte{} {
		return 0
	}
	spanID, err := strconv.ParseUint(span, 10, 64)
	if err != nil || spanID == 0 {
		return 0
	}
	binary.BigEndian.PutUint64(ids.SpanID[:], spanID)
	if idx, ok := d.links[ids]; ok {
		return idx
	}
	idx := int32(len(d.links) + 1)
	d.enc.Link(ids)
	d.links[ids] = idx
	return idx
}
