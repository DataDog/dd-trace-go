// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package crashtracker

import (
	"bytes"
	"os"
	"os/exec"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/DataDog/dd-trace-go/v2/internal/log"
)

const (
	stderrCopyBufferSize          = 32 * 1024
	maxStderrLineSize             = 4 * 1024
	maxFatalMessageSize           = 256
	stderrFatalPrefix             = "fatal error: "
	stderrPanicPrefix             = "panic: "
	stderrStackLimitPrefix        = "runtime: goroutine stack exceeds "
	stderrRaceReportSeparator     = "=================="
	stderrRaceReportWarning       = "WARNING: DATA RACE"
	stderrRaceStackRestoreFailure = "  [failed to restore the stack]"
)

var qualifyingSignalHeaderPrefixes = [][]byte{
	[]byte("SIGSEGV: "),
	[]byte("SIGBUS: "),
	[]byte("SIGILL: "),
	[]byte("SIGFPE: "),
	[]byte("SIGTRAP: "),
	[]byte("SIGABRT: "),
}

type stderrFatalState uint8

const (
	stderrFatalNone stderrFatalState = iota
	stderrFatalHeader
	stderrFatalBlank
	stderrFatalRaceWarning
	stderrFatalRaceAccess
	stderrFatalRaceAccessFunction
	stderrFatalRaceAccessLocation
	stderrFatalRaceAccessStack
	stderrFatalRacePreviousFunction
	stderrFatalRacePreviousLocation
	stderrFatalRaceBody
)

// stderrCrashLines holds the last validated crash lines for the crash report.
type stderrCrashLines struct {
	fatal           string
	stackLimit      string
	signalHeader    string
	panicked        bool
	pendingFatal    string
	fatalState      stderrFatalState
	raceResumeState stderrFatalState
}

func (l *stderrCrashLines) remember(line []byte) {
	line = bytes.TrimRight(line, "\r")
	if l.rememberImmediateMarker(line) {
		return
	}
	if l.rememberRaceReport(line) {
		return
	}
	l.confirmFatal(line)
}

func (l *stderrCrashLines) rememberImmediateMarker(line []byte) bool {
	trimmed := bytes.TrimPrefix(line, []byte{'\t'})
	if bytes.HasPrefix(trimmed, []byte(stderrFatalPrefix)) {
		// Invalidate any earlier committed fatal line so a prior fatal block
		// cannot attach to a later crash whose header interleaves or fails.
		l.fatal = ""
		l.raceResumeState = stderrFatalNone
		msg := bytes.TrimSpace(trimmed[len(stderrFatalPrefix):])
		if isValidFatalMessage(msg) {
			l.pendingFatal = string(trimmed)
			l.fatalState = stderrFatalHeader
		} else {
			l.pendingFatal = ""
			l.fatalState = stderrFatalNone
		}
		return true
	}
	if bytes.HasPrefix(line, []byte(stderrPanicPrefix)) {
		l.panicked = true
		l.discardPendingFatal()
		return true
	}
	if isQualifyingSignalHeader(line) {
		l.signalHeader = string(line)
		l.discardPendingFatal()
		return true
	}
	if bytes.HasPrefix(line, []byte(stderrStackLimitPrefix)) {
		if stackLimitRe.Match(line) {
			l.stackLimit = string(line)
		}
		l.discardPendingFatal()
		return true
	}
	return false
}

func (l *stderrCrashLines) confirmFatal(line []byte) {
	switch l.fatalState {
	case stderrFatalHeader:
		switch {
		case len(line) == 0:
			l.fatalState = stderrFatalBlank
		case bytes.HasPrefix(line, []byte("[signal ")) && bytes.HasSuffix(line, []byte("]")):
		default:
			l.pendingFatal = ""
			l.fatalState = stderrFatalNone
		}
	case stderrFatalBlank:
		if bytes.Equal(line, []byte("runtime stack:")) || isGoroutineHeaderBytes(line) {
			l.fatal = l.pendingFatal
		}
		l.pendingFatal = ""
		l.fatalState = stderrFatalNone
	}
}

// rememberRaceReport keeps a fatal header only after both accesses include stack evidence.
func (l *stderrCrashLines) rememberRaceReport(line []byte) bool {
	switch l.fatalState {
	case stderrFatalHeader, stderrFatalBlank:
		if bytes.Equal(line, []byte(stderrRaceReportSeparator)) {
			l.raceResumeState = l.fatalState
			l.fatalState = stderrFatalRaceWarning
			return true
		}
	case stderrFatalRaceWarning:
		if bytes.Equal(line, []byte(stderrRaceReportWarning)) {
			l.fatalState = stderrFatalRaceAccess
		} else {
			l.discardPendingFatal()
		}
		return true
	case stderrFatalRaceAccess:
		return l.rememberRaceAccess(line)
	case stderrFatalRaceAccessFunction, stderrFatalRaceAccessLocation:
		return l.rememberRaceAccessFrame(line)
	case stderrFatalRaceAccessStack:
		return l.rememberPreviousRaceAccess(line)
	case stderrFatalRacePreviousFunction, stderrFatalRacePreviousLocation:
		return l.rememberPreviousRaceAccessFrame(line)
	case stderrFatalRaceBody:
		if bytes.Equal(line, []byte(stderrRaceReportSeparator)) {
			l.fatalState = l.raceResumeState
			l.raceResumeState = stderrFatalNone
		}
		return true
	}
	return false
}

func (l *stderrCrashLines) rememberRaceAccess(line []byte) bool {
	if isRaceAccessLine(line) {
		l.fatalState = stderrFatalRaceAccessFunction
	} else {
		l.discardPendingFatal()
	}
	return true
}

func (l *stderrCrashLines) rememberRaceAccessFrame(line []byte) bool {
	if isRaceStackBoundary(line) {
		l.discardPendingFatal()
		return true
	}
	switch l.fatalState {
	case stderrFatalRaceAccessFunction:
		switch {
		case isRaceStackRestoreFailureLine(line):
			l.fatalState = stderrFatalRaceAccessStack
		case isRaceStackFunctionLine(line):
			l.fatalState = stderrFatalRaceAccessLocation
		}
	case stderrFatalRaceAccessLocation:
		if isRaceStackRestoreFailureLine(line) || isRaceStackLocationLine(line) {
			l.fatalState = stderrFatalRaceAccessStack
		}
	}
	return true
}

func (l *stderrCrashLines) rememberPreviousRaceAccess(line []byte) bool {
	switch {
	case isPreviousRaceAccessLine(line):
		l.fatalState = stderrFatalRacePreviousFunction
	case isRaceStackBoundary(line):
		l.discardPendingFatal()
	}
	return true
}

func (l *stderrCrashLines) rememberPreviousRaceAccessFrame(line []byte) bool {
	if isRaceStackBoundary(line) {
		l.discardPendingFatal()
		return true
	}
	switch l.fatalState {
	case stderrFatalRacePreviousFunction:
		switch {
		case isRaceStackRestoreFailureLine(line):
			l.fatalState = stderrFatalRaceBody
		case isRaceStackFunctionLine(line):
			l.fatalState = stderrFatalRacePreviousLocation
		}
	case stderrFatalRacePreviousLocation:
		if isRaceStackRestoreFailureLine(line) || isRaceStackLocationLine(line) {
			l.fatalState = stderrFatalRaceBody
		}
	}
	return true
}

func isRaceStackBoundary(line []byte) bool {
	return bytes.Equal(line, []byte(stderrRaceReportSeparator)) ||
		isRaceGoroutineCreationHeader(line) ||
		bytes.HasPrefix(line, []byte("Read at 0x")) ||
		bytes.HasPrefix(line, []byte("Write at 0x")) ||
		bytes.HasPrefix(line, []byte("Previous read at 0x")) ||
		bytes.HasPrefix(line, []byte("Previous write at 0x"))
}

func isRaceGoroutineCreationHeader(line []byte) bool {
	return bytes.HasPrefix(line, []byte("Goroutine ")) &&
		bytes.HasSuffix(line, []byte(") created at:"))
}

func (l *stderrCrashLines) discardPendingFatal() {
	l.pendingFatal = ""
	l.fatalState = stderrFatalNone
	l.raceResumeState = stderrFatalNone
}

type raceAccess struct {
	address     []byte
	goroutineID []byte
}

func isRaceAccessLine(line []byte) bool {
	_, ok := parseRaceAccessLine(line, "Read at 0x", "Write at 0x")
	return ok
}

func isPreviousRaceAccessLine(line []byte) bool {
	_, ok := parseRaceAccessLine(line, "Previous read at 0x", "Previous write at 0x")
	return ok
}

func parseRaceAccessLine(line []byte, readPrefix, writePrefix string) (raceAccess, bool) {
	if !bytes.HasPrefix(line, []byte(readPrefix)) && !bytes.HasPrefix(line, []byte(writePrefix)) {
		return raceAccess{}, false
	}
	_, rest, ok := bytes.Cut(line, []byte("0x"))
	if !ok {
		return raceAccess{}, false
	}
	address, goroutine, ok := bytes.Cut(rest, []byte(" by "))
	access := raceAccess{address: address, goroutineID: goroutine}
	if !ok || !isHexAddress(access.address) || !isRaceGoroutine(access.goroutineID) {
		return raceAccess{}, false
	}
	return access, true
}

func isHexAddress(address []byte) bool {
	if len(address) == 0 {
		return false
	}
	for _, digit := range address {
		decimal := digit >= '0' && digit <= '9'
		lowerHex := digit >= 'a' && digit <= 'f'
		upperHex := digit >= 'A' && digit <= 'F'
		if !decimal && !lowerHex && !upperHex {
			return false
		}
	}
	return true
}

func isRaceGoroutine(goroutine []byte) bool {
	if bytes.Equal(goroutine, []byte("main goroutine:")) {
		return true
	}
	id, ok := bytes.CutPrefix(goroutine, []byte("goroutine "))
	if !ok || len(id) < 2 || id[len(id)-1] != ':' {
		return false
	}
	for _, digit := range id[:len(id)-1] {
		if digit < '0' || digit > '9' {
			return false
		}
	}
	return true
}

func isRaceStackRestoreFailureLine(line []byte) bool {
	return bytes.Equal(line, []byte(stderrRaceStackRestoreFailure))
}

func isRaceStackFunctionLine(line []byte) bool {
	if !bytes.HasPrefix(line, []byte("  ")) || bytes.HasPrefix(line, []byte("    ")) {
		return false
	}
	function := bytes.TrimSpace(line)
	open := bytes.IndexByte(function, '(')
	return open > 0 && bytes.HasSuffix(function, []byte(")"))
}

func isRaceStackLocationLine(line []byte) bool {
	if !bytes.HasPrefix(line, []byte("    ")) {
		return false
	}
	location := bytes.TrimSpace(line)
	colon := bytes.LastIndexByte(location, ':')
	if colon < 0 || colon == len(location)-1 {
		return false
	}
	lineNumber := location[colon+1:]
	for index, digit := range lineNumber {
		if digit < '0' || digit > '9' {
			return index > 0 && digit == ' '
		}
	}
	return len(lineNumber) > 0
}

func isQualifyingSignalHeader(line []byte) bool {
	for _, prefix := range qualifyingSignalHeaderPrefixes {
		if bytes.HasPrefix(line, prefix) {
			return true
		}
	}
	return false
}

func isValidFatalMessage(msg []byte) bool {
	if len(msg) == 0 || len(msg) > maxFatalMessageSize {
		return false
	}
	for len(msg) > 0 {
		r, size := utf8.DecodeRune(msg)
		if r == utf8.RuneError && size == 1 || !unicode.IsPrint(r) {
			return false
		}
		msg = msg[size:]
	}
	return true
}

func isGoroutineHeaderBytes(line []byte) bool {
	return goroutineHeaderRe.Match(line)
}

// stderrLineScanner caps the stored part of a line, not the bytes it scans.
// Only a newline can start a new line, even after the buffer fills.
type stderrLineScanner struct {
	line  [maxStderrLineSize]byte
	size  int
	lines stderrCrashLines
}

func (s *stderrLineScanner) scan(p []byte) {
	for len(p) != 0 {
		line, rest, newline := bytes.Cut(p, []byte{'\n'})
		if s.size == 0 && newline {
			s.lines.remember(line[:min(len(line), maxStderrLineSize)])
			p = rest
			continue
		}
		s.size += copy(s.line[s.size:], line)
		if !newline {
			return
		}
		s.lines.remember(s.line[:s.size])
		s.size = 0
		p = rest
	}
}

func (s *stderrLineScanner) snapshot() stderrCrashLines {
	lines := s.lines
	if s.size > 0 {
		lines.remember(s.line[:s.size])
	}
	return stderrCrashLines{
		fatal:        lines.fatal,
		stackLimit:   lines.stackLimit,
		signalHeader: lines.signalHeader,
		panicked:     lines.panicked,
	}
}

// stderrTee copies the application's stderr to the original stderr and saves
// only the crash lines. A nil *stderrTee is valid and does nothing.
type stderrTee struct {
	read  *os.File // the supervisor end of the pipe
	write *os.File // the application end of the pipe
	sink  *os.File // a duplicate of the original stderr
	done  chan struct{}

	mu      sync.Mutex
	scanner stderrLineScanner
}

// startStderrTee makes the application write its stderr to a pipe that the
// supervisor copies to the original stderr. It returns nil, and leaves the
// stderr of the application alone, when a tee does not apply or cannot start.
func startStderrTee(cmd *exec.Cmd, terminalMode bool) *stderrTee {
	sink := openStderrSink(terminalMode)
	if sink == nil {
		return nil
	}
	r, w, err := os.Pipe()
	if err != nil {
		log.Warn("crashtracker: create stderr pipe: %v", err.Error()) //errtrack:ignore pipe creation failure
		_ = sink.Close()
		return nil
	}
	t := &stderrTee{read: r, write: w, sink: sink, done: make(chan struct{})}
	cmd.Stderr = w
	go t.copy()
	return t
}

// copy forwards the application's stderr until the pipe reaches EOF. A failed
// write to the original stderr drops that chunk. The loop keeps reading, so
// the application never blocks on a broken stderr.
func (t *stderrTee) copy() {
	defer close(t.done)
	buf := make([]byte, stderrCopyBufferSize)
	for {
		n, err := t.read.Read(buf)
		if n > 0 {
			t.mu.Lock()
			t.scanner.scan(buf[:n])
			t.mu.Unlock()
			_, _ = t.sink.Write(buf[:n])
		}
		if err != nil {
			return
		}
	}
}

// childStarted closes the supervisor's copy of the application end of the pipe.
// The reader then reaches EOF when the application and its descendants close
// theirs.
func (t *stderrTee) childStarted() {
	if t != nil {
		_ = t.write.Close()
	}
}

// abort undoes the tee after a failed start of the application.
func (t *stderrTee) abort() {
	if t == nil {
		return
	}
	_ = t.write.Close()
	_ = t.read.Close()
	<-t.done
	_ = t.sink.Close()
}

// finish waits up to timeout for the copy to reach EOF, so that no byte is
// lost after a normal exit. A descendant of the application can hold the pipe
// open. Then finish returns the crash lines that the tee saw before timeout.
func (t *stderrTee) finish(timeout time.Duration) stderrCrashLines {
	if t == nil {
		return stderrCrashLines{}
	}
	select {
	case <-t.done:
	case <-time.After(timeout):
		_ = t.read.Close()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.scanner.snapshot()
}
