// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package crashtracker

import (
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestStderrLineScannerKeepsLastCrashLines(t *testing.T) {
	var scanner stderrLineScanner
	for _, chunk := range []string{
		"fatal error: old\n\ngoroutine 1 [running]:\nruntime: goroutine stack exceeds 123-byte limit\nno",
		"t a fatal error: ignore\nruntime: goroutine sta",
		"ck exceeds 32768-byte limit\r\nfat",
		"al error: stack overflow\r\n\r\nruntime stack:\r\n",
		"normal log line\n",
		"after the crash lines",
	} {
		scanner.scan([]byte(chunk))
	}
	if got, want := stderrFatalMessage(scanner.snapshot()), "stack overflow (goroutine stack exceeds 32768-byte limit)"; got != want {
		t.Errorf("fatal message = %q, want %q", got, want)
	}
}

func TestStderrLineScannerRaceReportAcrossChunks(t *testing.T) {
	var scanner stderrLineScanner
	chunks := []string{
		"fatal error: concurrent map writes\n" + stderrRaceReportSeparator[:8],
		stderrRaceReportSeparator[8:] + "\nWARNING: DATA ",
		"RACE\nRead at 0x1 by goroutine",
		" 7:\n  main.readMap()\n    /app/main.go:10 +0x1\n" +
			"Previous write at 0x2 by goroutine ",
		"9:\n  main.writeMap()\n    /app/main.go:11 +0x1\n" +
			stderrRaceReportSeparator + "\n\ngoroutine 5 [running]:\nruntime.mapassign_fast64()\n",
	}
	for _, chunk := range chunks {
		scanner.scan([]byte(chunk))
	}
	if got, want := scanner.snapshot().fatal, "fatal error: concurrent map writes"; got != want {
		t.Errorf("fatal = %q, want %q", got, want)
	}
}

func TestStderrLineScannerRejectsUnvalidatedFatalLines(t *testing.T) {
	for _, tt := range []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "descendant_log_without_traceback",
			input: "fatal error: database connection refused\nnext log line\n",
			want:  "",
		},
		{
			name:  "oversized_message",
			input: "fatal error: " + strings.Repeat("x", maxFatalMessageSize+1) + "\n\ngoroutine 1 [running]:\n",
			want:  "",
		},
		{
			name:  "control_character",
			input: "fatal error: bad\x00msg\n\ngoroutine 1 [running]:\n",
			want:  "",
		},
		{
			name:  "system_traceback_goroutine_header",
			input: "fatal error: concurrent map writes\n\ngoroutine 1 gp=0xc000002380 m=0 mp=0x1234 [running]:\n",
			want:  "fatal error: concurrent map writes",
		},
		{
			name:  "signal_header_then_goroutine",
			input: "fatal error: unexpected signal during runtime execution\n[signal SIGSEGV: segmentation violation code=0x1 addr=0x0 pc=0x1]\n\ngoroutine 7 [running]:\n",
			want:  "fatal error: unexpected signal during runtime execution",
		},
		{
			name: "race_report_before_fatal_traceback",
			input: "fatal error: concurrent map writes\n" +
				"==================\nWARNING: DATA RACE\nWrite at 0x0 by goroutine 7:\n" +
				"  main.writeMap()\n    /app/main.go:10 +0x1\n" +
				"Previous write at 0x1 by goroutine 9:\n" +
				"  main.writeMap()\n    /app/main.go:11 +0x1\n" +
				"==================\n\ngoroutine 5 [running]:\nruntime.mapassign_fast64()\n",
			want: "fatal error: concurrent map writes",
		},
		{
			name: "race_report_real_go_layout_before_fatal_traceback",
			input: "fatal error: concurrent map writes\n==================\nWARNING: DATA RACE\n" +
				"Write at 0x00c000012345 by goroutine 7:\n" +
				"  main.store()\n      /tmp/race/main.go:14 +0x3c\n" +
				"  main.racer()\n      /tmp/race/main.go:23 +0x50\n\n" +
				"Previous write at 0x00c000012345 by main goroutine:\n" +
				"  main.store()\n      /tmp/race/main.go:14 +0x3c\n" +
				"  main.main()\n      /tmp/race/main.go:10 +0x7c\n\n" +
				"Goroutine 7 (running) created at:\n" +
				"  main.startRacer()\n      /tmp/race/main.go:19 +0x8c\n" +
				"  main.main()\n      /tmp/race/main.go:9 +0x6c\n" +
				"==================\n\ngoroutine 5 [running]:\n",
			want: "fatal error: concurrent map writes",
		},
		{
			name: "race_report_after_traceback_blank",
			input: "fatal error: concurrent map writes\n\n" +
				"==================\nWARNING: DATA RACE\nRead at 0x2 by main goroutine:\n" +
				"  main.readMap()\n    /app/main.go:12 +0x1\n" +
				"Previous write at 0x3 by goroutine 9:\n" +
				"  main.writeMap()\n    /app/main.go:13 +0x1\n" +
				"==================\ngoroutine 5 [running]:\nruntime.mapassign_fast64()\n",
			want: "fatal error: concurrent map writes",
		},
		{
			name: "race_report_with_stack_restore_failure_markers",
			input: "fatal error: concurrent map writes\n==================\nWARNING: DATA RACE\n" +
				"Read at 0x1 by goroutine 7:\n  [failed to restore the stack]\n" +
				"Previous write at 0x2 by goroutine 9:\n  [failed to restore the stack]\n" +
				"==================\n\ngoroutine 5 [running]:\n",
			want: "fatal error: concurrent map writes",
		},
		{
			name: "race_report_with_interleaved_logs_before_access_stacks",
			input: "fatal error: concurrent map writes\n==================\nWARNING: DATA RACE\n" +
				"Read at 0x1 by goroutine 7:\nother process log\n" +
				"  main.readMap()\nother process log\n    /app/main.go:10 +0x1\n" +
				"Previous write at 0x2 by goroutine 9:\nother process log\n" +
				"  main.writeMap()\nother process log\n    /app/main.go:11 +0x1\n" +
				"==================\n\ngoroutine 5 [running]:\n",
			want: "fatal error: concurrent map writes",
		},
		{
			name: "incomplete_race_report_does_not_confirm_fatal",
			input: "fatal error: concurrent map writes\n==================\nWARNING: DATA RACE\n" +
				"not a complete report\n\ngoroutine 5 [running]:\n",
			want: "",
		},
		{
			name: "race_report_boundary_discards_incomplete_previous_access",
			input: "fatal error: unrelated log\n==================\nWARNING: DATA RACE\n" +
				"Write at 0x1 by goroutine 7:\n  main.writeMap()\n    /app/main.go:10 +0x1\n" +
				"==================\nWARNING: DATA RACE\n" +
				"Previous write at 0x2 by goroutine 9:\n  main.writeMap()\n    /app/main.go:11 +0x1\n" +
				"==================\n\ngoroutine 5 [running]:\n",
			want: "",
		},
		{
			name: "empty_race_report_does_not_confirm_fatal",
			input: "fatal error: unrelated log\n==================\nWARNING: DATA RACE\n" +
				"==================\n\ngoroutine 5 [running]:\n",
			want: "",
		},
		{
			name: "race_report_without_conflicting_access_does_not_confirm_fatal",
			input: "fatal error: unrelated log\n==================\nWARNING: DATA RACE\n" +
				"Write at 0x1 by goroutine 7:\n==================\n\ngoroutine 5 [running]:\n",
			want: "",
		},
		{
			name: "invalid_race_access_does_not_confirm_fatal",
			input: "fatal error: unrelated log\n==================\nWARNING: DATA RACE\n" +
				"Write at 0xinvalid by goroutine 7:\n==================\n\ngoroutine 5 [running]:\n",
			want: "",
		},
		{
			name: "race_report_without_access_stacks_does_not_confirm_fatal",
			input: "fatal error: unrelated log\n==================\nWARNING: DATA RACE\n" +
				"Read at 0x1 by goroutine 7:\nother process log\n" +
				"Previous write at 0x2 by goroutine 9:\n" +
				"==================\n\ngoroutine 5 [running]:\n",
			want: "",
		},
		{
			name: "race_report_without_previous_access_stack_does_not_confirm_fatal",
			input: "fatal error: unrelated log\n==================\nWARNING: DATA RACE\n" +
				"Read at 0x1 by goroutine 7:\n  [failed to restore the stack]\n" +
				"Previous write at 0x2 by goroutine 9:\nother process log\n" +
				"==================\n\ngoroutine 5 [running]:\n",
			want: "",
		},
		{
			name: "race_report_does_not_use_creation_stack_as_access_stack",
			input: "fatal error: unrelated log\n==================\nWARNING: DATA RACE\n" +
				"Read at 0x1 by goroutine 7:\n  main.readMap()\n    /app/main.go:10 +0x1\n" +
				"Previous write at 0x2 by goroutine 9:\n" +
				"Goroutine 9 (running) created at:\n  main.startWorker()\n" +
				"    /app/main.go:20 +0x1\n==================\n\ngoroutine 5 [running]:\n",
			want: "",
		},
		{
			name: "race_report_without_closing_separator_does_not_confirm_fatal",
			input: "fatal error: unrelated log\n==================\nWARNING: DATA RACE\n" +
				"Read at 0x1 by goroutine 7:\n  main.readMap()\n    /app/main.go:10 +0x1\n" +
				"Previous write at 0x2 by goroutine 9:\n  main.writeMap()\n    /app/main.go:11 +0x1\n" +
				"\ngoroutine 5 [running]:\n",
			want: "",
		},
		{
			name: "invalid_previous_race_access_does_not_confirm_fatal",
			input: "fatal error: unrelated log\n==================\nWARNING: DATA RACE\n" +
				"Read at 0x1 by goroutine 7:\n  main.readMap()\n    /app/main.go:10 +0x1\n" +
				"Previous write at 0xinvalid by goroutine 9:\n" +
				"==================\n\ngoroutine 5 [running]:\n",
			want: "",
		},
		{
			name:  "long_prefix_does_not_leak_across_newline",
			input: strings.Repeat("x", maxStderrLineSize+10) + "\nfatal error: concurrent map writes\n\ngoroutine 1 [running]:",
			want:  "fatal error: concurrent map writes",
		},
		{
			name:  "interleaved_new_fatal_clears_previous_fatal",
			input: "fatal error: stale child crash\n\ngoroutine 1 [running]:\nfatal error: real crash\napp log line\n\ngoroutine 2 [running]:\n",
			want:  "",
		},
		{
			name:  "tab_indented_fatal_replaces_previous_fatal",
			input: "fatal error: stale child crash\n\ngoroutine 1 [running]:\n\tfatal error: deferred crash\n\ngoroutine 2 [running]:\n",
			want:  "fatal error: deferred crash",
		},
		{
			name:  "tab_indented_unconfirmed_fatal_clears_previous_fatal",
			input: "fatal error: stale child crash\n\ngoroutine 1 [running]:\n\tfatal error: deferred crash\ninterleaved log\n",
			want:  "",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var scanner stderrLineScanner
			scanner.scan([]byte(tt.input))
			if got := scanner.snapshot().fatal; got != tt.want {
				t.Errorf("fatal = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestStderrTeeFinishTimeout(t *testing.T) {
	tee := newTestStderrTee(t)
	want := stderrCrashLines{
		fatal:      "fatal error: stack overflow",
		stackLimit: "runtime: goroutine stack exceeds 32768-byte limit",
	}
	_, err := io.WriteString(tee.write, want.stackLimit+"\n"+want.fatal+"\n\nruntime stack:\n")
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		tee.mu.Lock()
		defer tee.mu.Unlock()
		return tee.scanner.snapshot() == want
	}, 5*time.Second, time.Millisecond)

	result := make(chan stderrCrashLines, 1)
	go func() { result <- tee.finish(0) }()
	select {
	case got := <-result:
		require.Equal(t, want, got)
	case <-time.After(5 * time.Second):
		t.Fatal("finish did not return with the write end open")
	}
	select {
	case <-tee.done:
	case <-time.After(5 * time.Second):
		t.Fatal("copy did not stop after finish timed out")
	}
	require.ErrorIs(t, tee.read.Close(), os.ErrClosed)
}

func TestStderrTeeAbort(t *testing.T) {
	tee := newTestStderrTee(t)
	done := make(chan struct{})
	go func() {
		tee.abort()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("abort did not return with the write end open")
	}
	select {
	case <-tee.done:
	default:
		t.Fatal("copy did not stop before abort returned")
	}
	for _, f := range []*os.File{tee.read, tee.write, tee.sink} {
		require.ErrorIs(t, f.Close(), os.ErrClosed, "%s is still open", f.Name())
	}
}

func newTestStderrTee(t *testing.T) *stderrTee {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = w.Close()
		_ = r.Close()
	})
	sink, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sink.Close() })
	tee := &stderrTee{read: r, write: w, sink: sink, done: make(chan struct{})}
	go tee.copy()
	return tee
}

func TestStderrLineScannerSignalHeadersAndPanic(t *testing.T) {
	for _, tt := range []struct {
		name      string
		input     string
		wantSig   string
		wantPanic bool
	}{
		{name: "SIGABRT", input: "SIGABRT: abort\nPC=0x1\n", wantSig: "SIGABRT: abort"},
		{name: "SIGSEGV", input: "SIGSEGV: segmentation violation\n", wantSig: "SIGSEGV: segmentation violation"},
		{name: "SIGQUIT_excluded", input: "SIGQUIT: quit\nPC=0x1\n"},
		{name: "panic", input: "panic: boom\n", wantPanic: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var scanner stderrLineScanner
			scanner.scan([]byte(tt.input))
			got := scanner.snapshot()
			if got.signalHeader != tt.wantSig || got.panicked != tt.wantPanic {
				t.Errorf("snapshot() = (signal=%q, panicked=%t), want (signal=%q, panicked=%t)", got.signalHeader, got.panicked, tt.wantSig, tt.wantPanic)
			}
		})
	}
}
