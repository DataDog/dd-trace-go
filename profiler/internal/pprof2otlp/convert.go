// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

// Package pprof2otlp converts batches of Go runtime pprof profiles into an
// OTLP ExportProfilesServiceRequest.
//
// Conversion model:
//   - Each Encode call produces one ResourceProfiles entry, one ScopeProfiles
//     entry (for the given instrumentation scope), and one shared
//     ProfilesDictionary for all payloads in the batch.
//   - Each input pprof payload contributes one OTLP Profile per pprof
//     SampleType (splitting each pprof Sample, which carries one value per
//     SampleType, into one OTLP Profile per SampleType).
//   - Standard Go sample type names (cpu, samples, inuse_*, alloc_*) are
//     renamed to match the Datadog eBPF profiler's OTLP conventions.
//   - Only mappings, functions, locations, and strings reachable from samples
//     are emitted into the shared dictionary.
//   - Non-trace/span pprof sample labels and non-GNU build ID mappings are
//     dropped. For CPU profiles, trace/span labels become OTLP sample links,
//     and unlinked samples with the same stack are summed because their other
//     distinguishing labels have been dropped.
package pprof2otlp

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"

	"github.com/DataDog/dd-trace-go/v2/profiler/internal/otlplite"
	"github.com/DataDog/dd-trace-go/v2/profiler/internal/pproflite"
)

// Encoder converts runtime pprof protobufs to OTLP and reuses scratch buffers
// and gzip state across batches. Its zero value is ready to use. It is not
// safe for concurrent use.
type Encoder struct {
	input        bytes.Reader
	gzip         gzip.Reader
	raw          bytes.Buffer
	otlp         otlplite.RequestEncoder
	wireCapacity int
}

// Encode converts gzipped or uncompressed runtime pprof protobufs into one
// ExportProfilesServiceRequest. attrs are attached as OTLP Resource attributes,
// and scope/version populate the ScopeProfiles' InstrumentationScope.
// The returned slice is owned by the caller and independent of later Encode calls.
func (e *Encoder) Encode(payloads [][]byte, attrs map[string]otlplite.Value, scope, version string) ([]byte, error) {
	// Large profiles are allowed, but don't retain their buffers between batches.
	const maxRetainedProfile = 8 << 20
	defer func() {
		if e.raw.Cap() > maxRetainedProfile {
			e.raw = bytes.Buffer{}
		}
		e.otlp.DiscardLargeBuffer(maxRetainedProfile)
	}()

	// Use the last encoded batch size as a capacity hint, not a reusable buffer:
	// the caller owns the returned bytes and may retain them for retries.
	e.otlp.Reset(make([]byte, 0, e.wireCapacity), attrs)
	e.otlp.StartScope(scope, version)
	dict := newDictionary(&e.otlp)
	dec := pproflite.NewDecoder(nil)

	for i, payload := range payloads {
		raw, err := e.uncompress(payload)
		if err != nil {
			return nil, fmt.Errorf("decode pprof payload %d: decompressing: %w", i, err)
		}
		dec.Reset(raw)
		p, err := indexPprof(dec)
		if err != nil {
			return nil, fmt.Errorf("decode pprof payload %d: %w", i, err)
		}
		if err := convertPprof(&e.otlp, &dict, dec, &p); err != nil {
			return nil, fmt.Errorf("decode pprof payload %d: %w", i, err)
		}
	}

	e.otlp.EndScope()
	wire := e.otlp.Finish()
	e.wireCapacity = min(len(wire)+16, maxRetainedProfile)
	return wire, nil
}

func (e *Encoder) uncompress(payload []byte) ([]byte, error) {
	if !bytes.HasPrefix(payload, []byte{0x1f, 0x8b}) {
		return payload, nil
	}
	e.input.Reset(payload)
	defer e.input.Reset(nil)
	if err := e.gzip.Reset(&e.input); err != nil {
		return nil, err
	}
	e.raw.Reset()
	_, err := e.raw.ReadFrom(&e.gzip)
	closeErr := e.gzip.Close()
	if err != nil {
		return nil, err
	}
	return e.raw.Bytes(), closeErr
}

func convertPprof(enc *otlplite.RequestEncoder, dict *dictionary, d *pproflite.Decoder, p *pprofIndex) error {
	if len(p.sampleTypes) == 0 {
		return d.FieldEach(func(pproflite.Field) error {
			return errors.New("missing sample type information")
		}, pproflite.SampleDecoder)
	}

	isCPU := isCPUProfile(p)
	periodType := otlplite.ValueType{
		Type: dict.str(p.strings[p.periodType.Type]),
		Unit: dict.str(p.strings[p.periodType.Unit]),
	}
	sampleTypes := make([]otlplite.ValueType, len(p.sampleTypes))
	for i, typ := range p.sampleTypes {
		name, unit := p.strings[typ.Type], p.strings[typ.Unit]
		sampleTypes[i] = otlplite.ValueType{
			Type: dict.str(otlpSampleType(name, unit, isCPU)),
			Unit: dict.str(unit),
		}
	}

	samples, err := collectSamples(d, p, dict, isCPU)
	if err != nil {
		return err
	}

	for typeIdx, sampleType := range sampleTypes {
		enc.StartProfile(otlplite.Profile{
			SampleType: sampleType,
			PeriodType: periodType,
			Time:       uint64(p.time),
			Duration:   uint64(p.duration),
			Period:     p.period,
		})
		for sampleIdx, group := range samples.groups {
			enc.Sample(otlplite.Sample{
				Stack:  group.key.stack,
				Link:   group.key.link,
				Values: samples.valuesForType(sampleIdx, typeIdx),
			})
		}
		enc.EndProfile()
	}
	return nil
}

func isCPUProfile(p *pprofIndex) bool {
	for _, typ := range p.sampleTypes {
		if p.strings[typ.Type] == "cpu" && p.strings[typ.Unit] == "nanoseconds" {
			return true
		}
	}
	return false
}

// otlpSampleType converts a Go runtime pprof sample type to the equivalent
// OTLP sample type name used by the Datadog eBPF profiler.
func otlpSampleType(name, unit string, isCPU bool) string {
	switch {
	case name == "cpu" && unit == "nanoseconds":
		return "cpu-time"
	case isCPU && name == "samples" && unit == "count":
		return "cpu-samples"
	case name == "inuse_objects" && unit == "count":
		return "heap-live-samples"
	case name == "inuse_space" && unit == "bytes":
		return "heap-live-size"
	case name == "alloc_objects" && unit == "count":
		return "alloc-samples"
	case name == "alloc_space" && unit == "bytes":
		return "alloc-size"
	default:
		return name
	}
}

type sampleKey struct{ stack, link int32 }

type sampleGroup struct {
	key   sampleKey
	extra []int64 // 2nd, 3rd, ... pprof sample value sets for this key, flattened by nTypes
}

// groupedSamples stores pprof samples grouped by (stack, link) without
// per-sample slice allocations: the first value set for group i lives at
// first[i*nTypes : (i+1)*nTypes], and any additional unmerged value sets are
// appended to groups[i].extra (flattened by nTypes).
type groupedSamples struct {
	nTypes       int
	index        map[sampleKey]int
	groups       []sampleGroup // first-seen order
	first        []int64
	valueScratch []int64
}

func newGroupedSamples(nTypes int) groupedSamples {
	return groupedSamples{
		nTypes: nTypes,
		index:  make(map[sampleKey]int),
	}
}

// add records one pprof sample's values under key. When sum is true, duplicate
// keys are summed into the existing group; otherwise they are appended.
func (g *groupedSamples) add(key sampleKey, values []int64, sum bool) {
	if sampleIdx, exists := g.index[key]; exists {
		if sum {
			base := sampleIdx * g.nTypes
			for i, v := range values {
				g.first[base+i] += v
			}
		} else {
			g.groups[sampleIdx].extra = append(g.groups[sampleIdx].extra, values...)
		}
		return
	}
	g.index[key] = len(g.groups)
	g.groups = append(g.groups, sampleGroup{key: key})
	g.first = append(g.first, values...)
}

// valuesForType returns all observations for sample group sampleIdx and
// SampleType index typeIdx. The returned slice is only valid until the next
// call to valuesForType.
func (g *groupedSamples) valuesForType(sampleIdx, typeIdx int) []int64 {
	firstIdx := sampleIdx*g.nTypes + typeIdx
	extra := g.groups[sampleIdx].extra
	if len(extra) == 0 {
		return g.first[firstIdx : firstIdx+1]
	}
	g.valueScratch = append(g.valueScratch[:0], g.first[firstIdx])
	for offset := typeIdx; offset < len(extra); offset += g.nTypes {
		g.valueScratch = append(g.valueScratch, extra[offset])
	}
	return g.valueScratch
}

// collectSamples streams pprof Sample messages (pass 2 over d) and groups them
// by (stack, link). Note: pproflite.Decoder.FieldEach always scans from the
// start of its input buffer.
func collectSamples(d *pproflite.Decoder, p *pprofIndex, dict *dictionary, isCPU bool) (groupedSamples, error) {
	samples := newGroupedSamples(len(p.sampleTypes))
	cache := newPayloadCache(p)

	err := d.FieldEach(func(f pproflite.Field) error {
		sample := f.(*pproflite.Sample)
		if len(sample.Value) != samples.nTypes {
			return fmt.Errorf("sample has %d values for %d sample types", len(sample.Value), samples.nTypes)
		}
		stack, err := cache.stackIndex(dict, p, sample.LocationID)
		if err != nil {
			return err
		}
		key := sampleKey{stack: stack}
		if isCPU {
			trace, span, err := p.linkLabels(sample.Label)
			if err != nil {
				return err
			}
			key.link = dict.link(trace, span)
		}
		// Unlinked CPU samples are summed by stack because their non-link
		// pprof labels are dropped in OTLP. Linked CPU samples and heap
		// samples keep individual observations in Sample.Values.
		sumDuplicates := isCPU && key.link == 0
		samples.add(key, sample.Value, sumDuplicates)
		return nil
	}, pproflite.SampleDecoder)
	return samples, err
}

// payloadCache caches pprof-ID-to-OTLP-index conversions for one pprof payload
// so pprofIndex remains immutable after decoding.
type payloadCache struct {
	mappings     map[uint64]int32
	locations    []int32 // indexed by pprofIndex.locations index; -1 until resolved
	stackScratch []int32
}

func newPayloadCache(p *pprofIndex) payloadCache {
	locs := make([]int32, len(p.locations))
	for i := range locs {
		locs[i] = -1
	}
	return payloadCache{
		mappings:  make(map[uint64]int32, len(p.mappings)),
		locations: locs,
	}
}

func (c *payloadCache) stackIndex(dict *dictionary, p *pprofIndex, locationIDs []uint64) (int32, error) {
	indices := c.stackScratch[:0]
	for _, id := range locationIDs {
		locPos, ok := p.locationIDs[id]
		if !ok {
			return 0, fmt.Errorf("unknown sample location ID %d", id)
		}
		otlpLoc := c.locations[locPos]
		if otlpLoc < 0 {
			loc := p.locations[locPos]
			var mapping int32
			if loc.mapping != 0 {
				mapping, ok = c.mappings[loc.mapping]
				if !ok {
					mapping = dict.mapping(p.mappings[loc.mapping], p.strings)
					c.mappings[loc.mapping] = mapping
				}
			}
			otlpLoc = dict.location(p, loc, mapping)
			c.locations[locPos] = otlpLoc
		}
		indices = append(indices, otlpLoc)
	}
	c.stackScratch = indices
	return dict.stack(indices), nil
}
