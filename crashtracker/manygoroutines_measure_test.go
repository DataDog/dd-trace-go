// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package crashtracker

import (
	"bytes"
	"fmt"
	"runtime"
	"testing"
	"time"
)

// manyGoroutinesDumpSize is just under maxCrashDumpSize (32 MiB).
const manyGoroutinesDumpSize = 31 * 1024 * 1024

// manyGoroutinesDump builds a SIGQUIT-style dump of at least targetSize bytes
// made of many shallow goroutines, and returns it with the goroutine count.
func manyGoroutinesDump(targetSize int) (dump []byte, goroutines int) {
	var buf bytes.Buffer
	buf.WriteString("SIGQUIT: quit\n\n")
	goroutineNum := 1
	for buf.Len() < targetSize {
		fmt.Fprintf(&buf, "goroutine %d [chan receive]:\n", goroutineNum)
		fmt.Fprintf(&buf, "main.worker()\n\t/tmp/crashdemo/main.go:%d +0x1c\n", goroutineNum)
		fmt.Fprintf(&buf, "created by main.main in goroutine 1\n\t/tmp/crashdemo/main.go:5 +0x24\n\n")
		goroutineNum++
	}
	return buf.Bytes(), goroutineNum - 1
}

func TestParseCrashDumpManyGoroutinesStaysWithinSupervisorMemoryBudget(t *testing.T) {
	dump, goroutines := manyGoroutinesDump(manyGoroutinesDumpSize)
	t.Logf("synthetic dump: %d bytes, %d goroutines", len(dump), goroutines)

	runtime.GC()
	var baseline runtime.MemStats
	runtime.ReadMemStats(&baseline)
	observedPeak := baseline.HeapAlloc
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		sample := func() {
			var current runtime.MemStats
			runtime.ReadMemStats(&current)
			observedPeak = max(observedPeak, current.HeapAlloc)
		}
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				sample()
				return
			case <-ticker.C:
				sample()
			}
		}
	}()

	report := parseCrashDump(dump)
	close(stop)
	<-done
	runtime.KeepAlive(report)

	observedAboveBaseline := observedPeak - baseline.HeapAlloc
	t.Logf("threads parsed (pre-cap would have been %d, capThreads reduced to): %d", goroutines, len(report.Error.Threads))
	t.Logf("observed peak HeapAlloc above baseline during parseCrashDump: %d bytes (%.1f MiB)",
		observedAboveBaseline, float64(observedAboveBaseline)/(1024*1024))

	if observedAboveBaseline > supervisorMemoryLimit {
		t.Errorf("observed peak parsing HeapAlloc = %.1f MiB, want under the supervisor's %.0f MiB GOMEMLIMIT budget for this many-shallow-goroutines shape",
			float64(observedAboveBaseline)/(1024*1024), float64(supervisorMemoryLimit)/(1024*1024))
	}
}
