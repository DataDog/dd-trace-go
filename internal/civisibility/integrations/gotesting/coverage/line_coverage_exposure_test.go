// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package coverage

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// exitGoroutine simulates the exit of a goroutine that carries slot.
func (rt *fakeRuntime) exitGoroutine(slot uint32) {
	rt.refs[slot]--
	if rt.others[slot]--; rt.others[slot] == 0 {
		delete(rt.others, slot)
	}
}

func TestLineCoverageExposure(t *testing.T) {
	workspace := setTestWorkspace(t)
	file := filepath.Join(workspace, "a.go")
	rt := &fakeRuntime{packages: []fakePackage{
		newFakePackage("example/a", []string{file}, []testBlock{{0, 1, 1, false}, {0, 2, 2, false}, {0, 3, 3, false}}, false),
	}}
	c, sent := startTestCollector(t, rt)
	dir := t.TempDir()
	c.enableExposure(dir)
	assert.NotContains(t, c.free, uint32(walkProbeSlot))

	// A goroutine of the first test outlives it, and runs block 1 after the
	// window closed: the slot stays with the test while the goroutine lives.
	w := OpenLineCoverageWindow()
	first := rt.slot
	rt.startGoroutine()
	rt.probe(0, 0)
	w.Close(1, 10)
	assert.EqualValues(t, 0, rt.slot)
	assert.EqualValues(t, 1, rt.others[first])
	require.Len(t, c.exposure.kept, 1)
	rt.packages[0].store(first, 5, 1)

	w = OpenLineCoverageWindow()
	assert.NotEqual(t, first, rt.slot)
	rt.probe(0, 2)
	rt.exitGoroutine(first)
	w.Close(1, 11)
	assert.Empty(t, c.exposure.kept)
	assert.Contains(t, c.free, first)

	// With no slot free, a window takes back the oldest kept slot, and its
	// goroutines move to slot 0.
	w = OpenLineCoverageWindow()
	third := rt.slot
	rt.startGoroutine()
	w.Close(1, 12)
	rt.packages[0].store(third, 2, 2)
	c.free, c.dirty = nil, nil
	w = OpenLineCoverageWindow()
	assert.Equal(t, third, rt.slot)
	assert.Empty(t, rt.others)
	w.Close(1, 13)

	// A goroutine that still runs when the process stops.
	w = OpenLineCoverageWindow()
	assert.Equal(t, third, rt.slot)
	rt.startGoroutine()
	w.Close(1, 14)
	rt.packages[0].store(third, 1, 0)

	c.stop()
	records := (*sent)[0]
	require.Len(t, records, 6)
	assert.Equal(t, map[string][]int32{"a.go": {1}}, recordLines(t, records[0]))
	assert.Equal(t, map[string][]int32{"a.go": {3}}, recordLines(t, records[1]))
	assert.Empty(t, recordLines(t, records[2]))
	assert.Empty(t, recordLines(t, records[3]))
	assert.Empty(t, recordLines(t, records[4]))
	assert.Equal(t, "unowned", records[5]["shared"])
	assert.Equal(t, map[string][]int32{"a.go": {1, 2, 3}}, recordLines(t, records[5]))

	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, files, 1)
	data, err := os.ReadFile(filepath.Join(dir, files[0].Name()))
	require.NoError(t, err)
	var report exposureReport
	require.NoError(t, json.Unmarshal(data, &report))
	assert.Equal(t, 1, report.Evicted)
	assert.Equal(t, 1, report.MaxKept)
	assert.Equal(t, 1, report.KeptAtEnd)
	assert.Len(t, report.KeepNanos, 3)
	assert.Len(t, report.WalkNanos, 3)
	assert.Len(t, report.CloseNanos, 2)
	assert.Len(t, report.ReleaseNanos, 1)
	require.Len(t, report.Entries, 3)
	byTest := map[uint64]exposureReportEntry{}
	for _, e := range report.Entries {
		assert.EqualValues(t, 1, e.CarriersAtClose)
		byTest[e.SpanID] = e
	}
	assert.True(t, byTest[10].Released)
	assert.Equal(t, []exposureReportFile{{File: "a.go", Lines: []int32{2}}}, byTest[10].Files)
	assert.True(t, byTest[12].Evicted)
	assert.EqualValues(t, 0, byTest[12].CarriersAtEnd)
	assert.Equal(t, []exposureReportFile{{File: "a.go", Lines: []int32{3}}}, byTest[12].Files)
	assert.False(t, byTest[14].Released || byTest[14].Evicted)
	assert.EqualValues(t, 1, byTest[14].CarriersAtEnd)
	assert.Equal(t, []exposureReportFile{{File: "a.go", Lines: []int32{1}}}, byTest[14].Files)
}
