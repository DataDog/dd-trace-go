// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package pprof2otlp

import (
	"errors"
	"fmt"

	"github.com/DataDog/dd-trace-go/v2/profiler/internal/pproflite"
)

// pprofIndex holds the immutable metadata decoded from a single pprof payload.
// Samples can precede their strings, mappings, functions, and locations on the
// wire, so indexPprof reads metadata in a first pass and collectSamples streams
// samples in a second pass. IDs need not be dense or ordered.
type pprofIndex struct {
	strings     []string
	sampleTypes []pproflite.ValueType
	periodType  pproflite.ValueType

	time, duration, period int64
	mappings               map[uint64]pproflite.Mapping
	functions              map[uint64]pproflite.Function
	locationIDs            map[uint64]int // pprof location ID -> index in locations
	locations              []indexedLocation
	lines                  []pproflite.Line // flat backing store for indexedLocation[start:end]
}

type indexedLocation struct {
	mapping, address uint64
	start, end       int
}

func indexPprof(d *pproflite.Decoder) (pprofIndex, error) {
	p := pprofIndex{
		mappings:    make(map[uint64]pproflite.Mapping),
		functions:   make(map[uint64]pproflite.Function),
		locationIDs: make(map[uint64]int),
	}
	err := d.FieldEach(func(f pproflite.Field) error {
		switch f := f.(type) {
		case *pproflite.StringTable:
			p.strings = append(p.strings, string(f.Value))
		case *pproflite.SampleType:
			p.sampleTypes = append(p.sampleTypes, f.ValueType)
		case *pproflite.PeriodType:
			p.periodType = f.ValueType
		case *pproflite.TimeNanos:
			if p.time != 0 {
				return errors.New("concatenated profiles")
			}
			p.time = f.Value
		case *pproflite.DurationNanos:
			p.duration = f.Value
		case *pproflite.Period:
			p.period = f.Value
		case *pproflite.Mapping:
			return indexID(p.mappings, "mapping", f.ID, *f)
		case *pproflite.Function:
			return indexID(p.functions, "function", f.ID, *f)
		case *pproflite.Location:
			if err := indexID(p.locationIDs, "location", f.ID, len(p.locations)); err != nil {
				return err
			}
			start := len(p.lines)
			p.lines = append(p.lines, f.Line...)
			p.locations = append(p.locations, indexedLocation{
				mapping: f.MappingID,
				address: f.Address,
				start:   start,
				end:     len(p.lines),
			})
		}
		return nil
	},
		pproflite.StringTableDecoder, pproflite.SampleTypeDecoder, pproflite.PeriodTypeDecoder,
		pproflite.TimeNanosDecoder, pproflite.DurationNanosDecoder, pproflite.PeriodDecoder,
		pproflite.MappingDecoder, pproflite.FunctionDecoder, pproflite.LocationDecoder,
	)
	if err != nil {
		return p, err
	}
	return p, p.validate()
}

func indexID[T any](table map[uint64]T, kind string, id uint64, value T) error {
	if _, exists := table[id]; id == 0 || exists {
		return fmt.Errorf("invalid or duplicate %s ID %d", kind, id)
	}
	table[id] = value
	return nil
}

func (p *pprofIndex) validString(i int64) bool {
	return uint64(i) < uint64(len(p.strings))
}

func (p *pprofIndex) validate() error {
	if len(p.strings) == 0 || p.strings[0] != "" {
		return errors.New("missing empty pprof string at index 0")
	}
	if p.time < 0 || p.duration < 0 {
		return errors.New("invalid timestamp or duration")
	}
	for _, i := range [...]int64{p.periodType.Type, p.periodType.Unit} {
		if !p.validString(i) {
			return fmt.Errorf("invalid profile string index %d", i)
		}
	}
	for _, typ := range p.sampleTypes {
		if !p.validString(typ.Type) || !p.validString(typ.Unit) {
			return errors.New("invalid sample type string index")
		}
	}
	for _, m := range p.mappings {
		if !p.validString(m.Filename) || !p.validString(m.BuildID) {
			return fmt.Errorf("invalid string index in mapping %d", m.ID)
		}
	}
	for _, f := range p.functions {
		if !p.validString(f.Name) || !p.validString(f.SystemName) || !p.validString(f.FileName) {
			return fmt.Errorf("invalid string index in function %d", f.ID)
		}
	}
	for _, loc := range p.locations {
		if _, ok := p.mappings[loc.mapping]; loc.mapping != 0 && !ok {
			return fmt.Errorf("unknown mapping ID %d", loc.mapping)
		}
	}
	for _, line := range p.lines {
		if _, ok := p.functions[line.FunctionID]; !ok {
			return fmt.Errorf("unknown function ID %d", line.FunctionID)
		}
	}
	return nil
}
