// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package grpcutil

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc/metadata"
)

func TestMDCarrierSet(t *testing.T) {
	assert := assert.New(t)
	md := metadata.MD{}
	mdc := MDCarrier(md)

	// add one item
	mdc.Set("k1", "v1")
	assert.Len(md, 1)
	assert.Len(md["k1"], 1)
	assert.Equal("v1", md["k1"][0])

	// add a second value
	mdc.Set("k1", "v2")
	assert.Len(md, 1)
	assert.Len(md["k1"], 2)
	assert.Equal("v1", md["k1"][0])
	assert.Equal("v2", md["k1"][1])

	// add a second item
	mdc.Set("k2", "v21")
	assert.Len(md, 2)
	assert.Len(md["k2"], 1)
	assert.Equal("v21", md["k2"][0])
}

func TestMDCarrierGet(t *testing.T) {
	assert := assert.New(t)
	md := metadata.Pairs("k1", "v1", "k2", "v2", "k2", "v22")
	mdc := MDCarrier(md)

	assert.Equal("v1", mdc.Get("k1"))
	assert.Equal("v2", mdc.Get("k2"))
}

func TestMDCarrierForeachKey(t *testing.T) {
	want := metadata.Pairs("k1", "v1", "k2", "v2", "k2", "v22")
	got := metadata.MD{}
	wantc := MDCarrier(want)
	gotc := MDCarrier(got)

	err := wantc.ForeachKey(func(k, v string) error {
		gotc.Set(k, v)
		return nil
	})

	assert.Nil(t, err)
	assert.Equal(t, want, got)
}

func TestMDCarrierSetOmitsInvalidMetadataKeys(t *testing.T) {
	md := metadata.MD{}
	mdc := MDCarrier(md)

	// Valid keys (including uppercase letters that lowercase to [0-9a-z_.-]).
	mdc.Set("baggage", "tenant%41=v")
	mdc.Set("X-Datadog-Trace-Id", "1234")
	mdc.Set("ot-baggage-valid_key-1.2", "ok")

	// Invalid gRPC metadata keys must be omitted rather than poisoning md.
	mdc.Set("", "empty")
	mdc.Set("ot-baggage-tenant%2541", "v")
	mdc.Set("ot-baggage-key+plus", "v")
	mdc.Set("ot-baggage-key!bang", "v")
	mdc.Set("ot-baggage-key space", "v")
	mdc.Set(":authority", "pseudo")

	assert.Equal(t, metadata.MD{
		"baggage":                  {"tenant%41=v"},
		"x-datadog-trace-id":       {"1234"},
		"ot-baggage-valid_key-1.2": {"ok"},
	}, md)
}

func TestMDWriter(t *testing.T) {
	t.Run("slab_and_overflow", func(t *testing.T) {
		md := make(metadata.MD, 10)
		w := NewMDWriter(md)

		keys := []string{
			"x-datadog-trace-id",
			"x-datadog-parent-id",
			"x-datadog-sampling-priority",
			"x-datadog-tags",
			"traceparent",
			"tracestate",
			"baggage",
			"x-datadog-origin",
			"extra-key-beyond-slab",
		}
		for i, k := range keys {
			w.Set(k, "val-"+string(rune('0'+i)))
		}
		for i, k := range keys {
			assert.Equal(t, []string{"val-" + string(rune('0'+i))}, md[k])
		}
		// Slab-backed slices must have cap == 1 so external append cannot alias adjacent slab slots.
		for _, k := range keys[:8] {
			assert.Equal(t, 1, cap(md[k]), "slab-backed entry %q must have cap 1", k)
		}
		md[keys[0]] = append(md[keys[0]], "appended-externally")
		assert.Equal(t, []string{"val-0", "appended-externally"}, md[keys[0]])
		assert.Equal(t, []string{"val-1"}, md[keys[1]], "external append must not overwrite adjacent slab entry")
	})

	t.Run("duplicate_existing_and_invalid_keys", func(t *testing.T) {
		md := metadata.Pairs("existing", "orig")
		w := NewMDWriter(md)

		w.Set("k1", "v1")
		w.Set("k2", "v2")
		w.Set("K1", "v1b") // duplicate of slab-backed key via uppercase
		w.Set("existing", "added")
		w.Set("", "empty")
		w.Set(":authority", "pseudo")
		w.Set("ot-baggage-bad%key", "v")

		assert.Equal(t, metadata.MD{
			"existing": {"orig", "added"},
			"k1":       {"v1", "v1b"},
			"k2":       {"v2"},
		}, md)

		got := metadata.MD{}
		err := w.ForeachKey(func(k, v string) error {
			got[k] = append(got[k], v)
			return nil
		})
		assert.NoError(t, err)
		assert.Equal(t, md, got)
	})
}

var benchMDSink metadata.MD

func BenchmarkMDCarrierSet(b *testing.B) {
	b.Run("MDCarrier", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			md := make(metadata.MD, 8)
			c := MDCarrier(md)
			c.Set("x-datadog-trace-id", "9219028207762307503")
			c.Set("x-datadog-parent-id", "7525005002014855056")
			c.Set("x-datadog-sampling-priority", "1")
			c.Set("x-datadog-tags", "_dd.p.dm=-0,_dd.p.tid=663b1f0000000000")
			c.Set("traceparent", "00-663b1f00000000007ff02a1d3e4f5a6b-686d3a1b2c3d4e5f-01")
			c.Set("tracestate", "dd=s:1;p:686d3a1b2c3d4e5f;t.dm:-0")
			benchMDSink = md
		}
	})

	b.Run("MDWriter", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			md := make(metadata.MD, 8)
			w := NewMDWriter(md)
			w.Set("x-datadog-trace-id", "9219028207762307503")
			w.Set("x-datadog-parent-id", "7525005002014855056")
			w.Set("x-datadog-sampling-priority", "1")
			w.Set("x-datadog-tags", "_dd.p.dm=-0,_dd.p.tid=663b1f0000000000")
			w.Set("traceparent", "00-663b1f00000000007ff02a1d3e4f5a6b-686d3a1b2c3d4e5f-01")
			w.Set("tracestate", "dd=s:1;p:686d3a1b2c3d4e5f;t.dm:-0")
			benchMDSink = md
		}
	})
}
