// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package coverage

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"time"

	"github.com/DataDog/dd-trace-go/v2/internal/env"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
)

// A counting collector measures what goroutines run for a test after its
// window closed. When goroutines still carry the slot of a closing window, it
// keeps the slot for the window's test instead of moving them to slot 0, so
// that their later work lands in the slot; once none of them carries it any
// more, it records what landed there for the test, and frees the slot. What it
// records goes to the unowned part of Shared, where the work of goroutines
// moved to slot 0 goes too.

// lineCoverageExposureDirEnv names the directory where a counting collector
// writes its report, one file per process. Without it, the collector does not
// count.
const lineCoverageExposureDirEnv = "LINECOV_EXPOSURE_DIR"

// walkProbeSlot is a slot that no window leases in a counting collector.
// Retargeting it walks every goroutine and moves none: it prices the walk that
// a collector that does not count does when it closes a window whose slot
// goroutines still carry.
const walkProbeSlot = lineCoverageSlotCount - 1

type (
	// exposureCounter is the state of a counting collector, guarded by the
	// collector's mutex.
	exposureCounter struct {
		dir     string
		kept    []*exposureEntry // oldest first
		entries []*exposureEntry
		maxKept int
		evicted int
		// Durations of the parts of closing windows, in nanoseconds.
		keepNanos    []int64 // collecting the rows of a slot that goroutines still carry
		walkNanos    []int64 // retargeting walkProbeSlot, once per kept slot
		closeNanos   []int64 // detaching, collecting and releasing a slot no goroutine carries
		releaseNanos []int64 // collecting a kept slot once no goroutine carries it
	}

	// exposureEntry is a slot kept for the test of a closed window.
	exposureEntry struct {
		suiteID, testID   uint64
		slot              uint32
		closed            time.Time
		carriersAtClose   int32
		goroutinesAtClose int
		// carriersAtEnd is the number of goroutines that still carried the slot
		// when the process stopped, or when a window took the slot back.
		carriersAtEnd int32
		released      bool // no goroutine carried the slot any more
		evicted       bool // a window took the slot back, and moved its goroutines to slot 0
		held          time.Duration
		late          []blockRef
	}

	exposureReport struct {
		Executable        string                `json:"executable"`
		PID               int                   `json:"pid"`
		Slots             int                   `json:"slots"`
		Packages          int                   `json:"packages"`
		UnalignedPackages int                   `json:"unalignedPackages"`
		WidePackages      int                   `json:"widePackages"`
		MaxKept           int                   `json:"maxKept"`
		Evicted           int                   `json:"evicted"`
		Missed            int                   `json:"missed"`
		KeptAtEnd         int                   `json:"keptAtEnd"`
		KeepNanos         []int64               `json:"keepNanos"`
		WalkNanos         []int64               `json:"walkNanos"`
		CloseNanos        []int64               `json:"closeNanos"`
		ReleaseNanos      []int64               `json:"releaseNanos"`
		Entries           []exposureReportEntry `json:"entries"`
	}

	exposureReportEntry struct {
		SuiteID           uint64               `json:"suiteId,string"`
		SpanID            uint64               `json:"spanId,string"`
		Slot              uint32               `json:"slot"`
		CarriersAtClose   int32                `json:"carriersAtClose"`
		GoroutinesAtClose int                  `json:"goroutinesAtClose"`
		CarriersAtEnd     int32                `json:"carriersAtEnd"`
		Released          bool                 `json:"released"`
		Evicted           bool                 `json:"evicted"`
		HeldNanos         int64                `json:"heldNanos"`
		Files             []exposureReportFile `json:"files"`
	}

	exposureReportFile struct {
		File  string  `json:"file"`
		Lines []int32 `json:"lines"`
	}
)

// enableExposureFromEnv makes c a counting collector when the environment
// names a directory for its report.
func (c *lineCoverageCollector) enableExposureFromEnv() {
	if dir := env.Get(lineCoverageExposureDirEnv); dir != "" {
		c.enableExposure(dir)
		log.Debug("civisibility.linecov: counting what goroutines run after their test, report in %s", dir)
	}
}

// enableExposure makes c a counting collector that writes its report to dir.
// Call it before the first window opens.
func (c *lineCoverageCollector) enableExposure(dir string) {
	c.free = slices.DeleteFunc(c.free, func(slot uint32) bool { return slot == walkProbeSlot })
	c.exposure = &exposureCounter{dir: dir}
}

// close gives up the slot of w, which the calling goroutine no longer
// carries. It keeps the slot for the window's test while other goroutines
// carry it, after collecting what the window ran; otherwise it does what
// Close does without counting.
func (x *exposureCounter) close(c *lineCoverageCollector, w *LineCoverageWindow, slot uint32, suiteID, testID uint64) {
	start := time.Now()
	carriers := runtimeLineCoverageSlotRefs(slot)
	if carriers <= 0 {
		dirty, detached := detachSlot(slot)
		w.blocks = c.collect(slot, true, w.blocks)
		c.release(slot, dirty, detached)
		closeNanos := time.Since(start).Nanoseconds()
		c.mu.Lock()
		defer c.mu.Unlock()
		x.closeNanos = append(x.closeNanos, closeNanos)
		x.releaseExited(c)
		return
	}
	w.blocks = c.collect(slot, true, w.blocks)
	keepNanos := time.Since(start).Nanoseconds()
	walkStart := time.Now()
	runtimeLineCoverageRetarget(walkProbeSlot)
	walkNanos := time.Since(walkStart).Nanoseconds()
	e := &exposureEntry{
		suiteID:           suiteID,
		testID:            testID,
		slot:              slot,
		closed:            time.Now(),
		carriersAtClose:   carriers,
		goroutinesAtClose: runtime.NumGoroutine(),
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.windows[slot] = nil
	x.kept = append(x.kept, e)
	x.entries = append(x.entries, e)
	x.maxKept = max(x.maxKept, len(x.kept))
	x.keepNanos = append(x.keepNanos, keepNanos)
	x.walkNanos = append(x.walkNanos, walkNanos)
}

// releaseExited frees the kept slots that no goroutine carries any more,
// after collecting what landed in them. The caller holds the collector's
// mutex.
func (x *exposureCounter) releaseExited(c *lineCoverageCollector) {
	kept := x.kept[:0]
	for _, e := range x.kept {
		if runtimeLineCoverageSlotRefs(e.slot) > 0 {
			kept = append(kept, e)
			continue
		}
		start := time.Now()
		e.late = c.collect(e.slot, true, e.late)
		x.releaseNanos = append(x.releaseNanos, time.Since(start).Nanoseconds())
		e.released = true
		e.held = time.Since(e.closed)
		c.late = append(c.late, e.late...)
		c.free = append(c.free, e.slot)
	}
	clear(x.kept[len(kept):])
	x.kept = kept
}

// evict takes back the oldest kept slot whose goroutines move to slot 0, as
// a collector that does not count moves them when the window closes, and
// returns it, or 0 when no slot is kept. The caller holds the collector's
// mutex.
func (x *exposureCounter) evict(c *lineCoverageCollector) uint32 {
	for len(x.kept) > 0 {
		e := x.kept[0]
		x.kept = x.kept[1:]
		e.late = c.collect(e.slot, true, e.late)
		_, detached := detachSlot(e.slot)
		e.late = c.collect(e.slot, true, e.late)
		e.evicted = true
		e.held = time.Since(e.closed)
		e.carriersAtEnd = runtimeLineCoverageSlotRefs(e.slot)
		x.evicted++
		c.late = append(c.late, e.late...)
		if !detached {
			c.poisoned = append(c.poisoned, e.slot)
			continue
		}
		return e.slot
	}
	return 0
}

// stop collects the slots still kept when the process stops, without
// clearing them, and returns their blocks. The caller holds the collector's
// mutex.
func (x *exposureCounter) stop(c *lineCoverageCollector) []blockRef {
	x.releaseExited(c)
	var late []blockRef
	for _, e := range x.kept {
		e.carriersAtEnd = runtimeLineCoverageSlotRefs(e.slot)
		e.held = time.Since(e.closed)
		e.late = c.collect(e.slot, false, e.late)
		late = append(late, e.late...)
	}
	return late
}

// report returns the report of the counting collector. The caller holds the
// collector's mutex.
func (x *exposureCounter) report(c *lineCoverageCollector) exposureReport {
	r := exposureReport{
		Executable:   os.Args[0],
		PID:          os.Getpid(),
		Slots:        len(c.free) + len(c.dirty) + len(c.poisoned) + len(x.kept),
		Packages:     len(c.packages),
		MaxKept:      x.maxKept,
		Evicted:      x.evicted,
		Missed:       c.missed,
		KeptAtEnd:    len(x.kept),
		KeepNanos:    slices.Clone(x.keepNanos),
		WalkNanos:    slices.Clone(x.walkNanos),
		CloseNanos:   slices.Clone(x.closeNanos),
		ReleaseNanos: slices.Clone(x.releaseNanos),
	}
	for _, slot := range c.windows {
		if slot != nil {
			r.Slots++
		}
	}
	for _, p := range c.packages {
		if !p.aligned {
			r.UnalignedPackages++
		}
		if p.wide {
			r.WidePackages++
		}
	}
	for _, e := range x.entries {
		entry := exposureReportEntry{
			SuiteID:           e.suiteID,
			SpanID:            e.testID,
			Slot:              e.slot,
			CarriersAtClose:   e.carriersAtClose,
			GoroutinesAtClose: e.goroutinesAtClose,
			CarriersAtEnd:     e.carriersAtEnd,
			Released:          e.released,
			Evicted:           e.evicted,
			HeldNanos:         e.held.Nanoseconds(),
			Files:             []exposureReportFile{},
		}
		for _, f := range c.fileCoverage(e.late, false) {
			entry.Files = append(entry.Files, exposureReportFile{File: f.FileName, Lines: bitmapLines(f.Bitmap)})
		}
		r.Entries = append(r.Entries, entry)
	}
	return r
}

// write writes r to a new file in dir.
func (r exposureReport) write(dir string) {
	data, err := json.Marshal(r)
	if err == nil {
		err = os.MkdirAll(dir, 0o755)
	}
	if err == nil {
		name := "exposure-" + strconv.Itoa(r.PID) + "-" + strconv.FormatInt(time.Now().UnixNano(), 10) + ".json"
		err = os.WriteFile(filepath.Join(dir, name), data, 0o644)
	}
	if err != nil {
		log.Error("civisibility.linecov: writing the exposure report failed: %s", err.Error())
	}
}
