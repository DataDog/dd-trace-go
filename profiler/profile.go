// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package profiler

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"runtime/pprof"
	"runtime/trace"
	"strconv"
	"time"

	"github.com/DataDog/dd-trace-go/v2/profiler/internal/fastdelta"
	"github.com/DataDog/dd-trace-go/v2/profiler/internal/pprofutils"
)

// ProfileType represents a type of profile that the profiler is able to run.
type ProfileType int

const (
	// HeapProfile reports memory allocation samples; used to monitor current
	// and historical memory usage, and to check for memory leaks.
	HeapProfile ProfileType = iota
	// CPUProfile determines where a program spends its time while actively consuming
	// CPU cycles (as opposed to while sleeping or waiting for I/O).
	CPUProfile
	// BlockProfile shows where goroutines block waiting on mutex and channel
	// operations. The block profile is not enabled by default and may cause
	// noticeable CPU overhead. We recommend against enabling it, see
	// DefaultBlockRate for more information.
	BlockProfile
	// MutexProfile reports the lock contentions. When you think your CPU is not fully utilized due
	// to a mutex contention, use this profile. Mutex profile is not enabled by default.
	MutexProfile
	// GoroutineProfile reports stack traces of all current goroutines
	GoroutineProfile
	// This is a placeholder for the now-deleted goroutine wait profile so
	// that the publicly-exported constants stay the same.
	_
	// MetricsProfile reports top-line metrics associated with user-specified profiles
	MetricsProfile

	// executionTrace is the runtime/trace execution tracer.
	// This is private, as this trace requires special explicit configuration and
	// shouldn't just be added to WithProfileTypes
	executionTrace

	// GoroutineLeakProfile reports tracebacks of goroutines permanently
	// blocked in synchronization. It requires Go 1.27 or later, or Go 1.26,
	// in which case the program must be built with
	// GOEXPERIMENT=goroutineleakprofile
	GoroutineLeakProfile
)

// profileType holds the implementation details of a ProfileType.
type profileType struct {
	// Type gets populated automatically by ProfileType.lookup().
	Type ProfileType
	// Name specifies the profile name as used with pprof.Lookup(name) (in
	// collectGenericProfile) and returned by ProfileType.String(). For profile
	// types that don't use this approach (e.g. CPU) the name isn't used for
	// anything.
	Name string
	// Filename is the filename used for uploading the profile to the datadog
	// backend which is aware of them. Delta profiles are prefixed with "delta-"
	// automatically. In theory this could be derrived from the Name field, but
	// this isn't done due to idiosyncratic filename used by the
	// GoroutineProfile.
	Filename string
	// Collect collects the given profile and returns the data for it. Most
	// profiles will be in pprof format, i.e. gzip compressed proto buf data.
	Collect func(p *profiler) ([]byte, error)
	// DeltaValues identifies which values in profile samples should be modified
	// when delta profiling is enabled. Empty DeltaValues means delta profiling is
	// not supported for this profile type
	DeltaValues []pprofutils.ValueType
}

// profileTypes maps every ProfileType to its implementation.
var profileTypes = map[ProfileType]profileType{
	CPUProfile: {
		Name:     "cpu",
		Filename: "cpu.pprof",
		Collect: func(p *profiler) ([]byte, error) {
			var buf bytes.Buffer
			var outBuf bytes.Buffer
			// Start the CPU profiler at the end of the profiling
			// period so that we're sure to capture the CPU usage of
			// this library, which mostly happens at the end
			p.interruptibleSleep(p.cfg.period - p.cfg.cpuDuration)
			if p.cfg.cpuProfileRate != 0 {
				// The profile has to be set each time before
				// profiling is started. Otherwise,
				// runtime/pprof.StartCPUProfile will set the
				// rate itself.
				runtime.SetCPUProfileRate(p.cfg.cpuProfileRate)
			}

			if err := pprof.StartCPUProfile(&outBuf); err != nil {
				return nil, err
			}
			p.interruptibleSleep(p.cfg.cpuDuration)

			// We want the CPU profiler to finish last so that it can
			// properly record all of our profile processing work for
			// the other profile types
			p.pendingProfiles.Wait()
			pprof.StopCPUProfile()

			stripLabels := appsecEnabled()
			c := p.compressors[CPUProfile]
			if stripLabels {
				if p.stripCPUCompressor == nil {
					_, outputCompression := compressionStrategy(CPUProfile, false, p.cfg.compressionConfig)
					var err error
					p.stripCPUCompressor, err = p.compressionBuilder.Build(noCompression, outputCompression)
					if err != nil {
						return nil, err
					}
					// Drop the old compressor, which we won't use again.
					// This is safe because we arrange for CPU profiling to stop
					// after all other profilers, meaning we won't race with any
					// other access to p.compressors
					delete(p.compressors, CPUProfile)
				}
				c = p.stripCPUCompressor
			}
			c.Reset(&buf)
			var writeErr error
			if stripLabels {
				writeErr = stripPPROFLabels(outBuf.Bytes(), c)
			} else {
				_, writeErr = outBuf.WriteTo(c)
			}
			closeErr := c.Close()
			return buf.Bytes(), cmp.Or(writeErr, closeErr)
		},
	},
	// HeapProfile is complex due to how the Go runtime exposes it. It contains 4
	// sample types alloc_objects/count, alloc_space/bytes, inuse_objects/count,
	// inuse_space/bytes. The first two represent allocations over the lifetime
	// of the process, so we do delta profiling for them. The last two are
	// snapshots of the current heap state, so we leave them as-is.
	HeapProfile: {
		Name:     "heap",
		Filename: "heap.pprof",
		Collect:  collectGenericProfile("heap", HeapProfile),
		DeltaValues: []pprofutils.ValueType{
			{Type: "alloc_objects", Unit: "count"},
			{Type: "alloc_space", Unit: "bytes"},
		},
	},
	MutexProfile: {
		Name:     "mutex",
		Filename: "mutex.pprof",
		Collect:  collectGenericProfile("mutex", MutexProfile),
		DeltaValues: []pprofutils.ValueType{
			{Type: "contentions", Unit: "count"},
			{Type: "delay", Unit: "nanoseconds"},
		},
	},
	BlockProfile: {
		Name:     "block",
		Filename: "block.pprof",
		Collect:  collectGenericProfile("block", BlockProfile),
		DeltaValues: []pprofutils.ValueType{
			{Type: "contentions", Unit: "count"},
			{Type: "delay", Unit: "nanoseconds"},
		},
	},
	GoroutineProfile: {
		Name:     "goroutine",
		Filename: "goroutines.pprof",
		Collect:  collectGenericProfile("goroutine", GoroutineProfile),
	},
	MetricsProfile: {
		Name:     "metrics",
		Filename: "metrics.json",
		Collect: func(p *profiler) ([]byte, error) {
			var buf bytes.Buffer
			c := p.compressors[MetricsProfile]
			c.Reset(&buf)
			interrupted := p.interruptibleSleep(p.cfg.period)
			err := p.met.report(now(), c)
			err = cmp.Or(err, c.Close())
			if err != nil && interrupted {
				err = errProfilerStopped
			}
			return buf.Bytes(), err
		},
	},
	executionTrace: {
		Name:     "execution-trace",
		Filename: "go.trace",
		Collect: func(p *profiler) ([]byte, error) {
			p.lastTrace = time.Now()
			buf := new(bytes.Buffer)
			outBuf := new(bytes.Buffer)
			lt := newLimitedTraceCollector(outBuf, int64(p.cfg.traceConfig.Limit))
			if err := trace.Start(lt); err != nil {
				return nil, err
			}
			traceLogCPUProfileRate(p.cfg.cpuProfileRate)
			select {
			case <-p.exit: // Profiling was stopped
			case <-time.After(p.cfg.period): // The profiling cycle has ended
			case <-lt.done: // The trace size limit was exceeded
			}
			trace.Stop()

			c := p.compressors[executionTrace]
			c.Reset(buf)
			_, writeErr := outBuf.WriteTo(c)
			closeErr := c.Close()
			return buf.Bytes(), cmp.Or(writeErr, closeErr)
		},
	},
	GoroutineLeakProfile: {
		Name:     "goroutine-leak",
		Filename: "goroutineleak.pprof",
		Collect:  collectGenericProfile("goroutineleak", GoroutineLeakProfile),
	},
}

// traceLogCPUProfileRate logs the cpuProfileRate to the execution tracer if
// its not 0. This gives us a better chance to correctly guess the CPU duration
// of traceEvCPUSample events. It will not work correctly if the user is
// calling runtime.SetCPUProfileRate() themselves, and there is no way to
// handle this scenario given the current APIs. See
// https://github.com/golang/go/issues/60701 for a proposal to improve the
// situation.
func traceLogCPUProfileRate(cpuProfileRate int) {
	if cpuProfileRate != 0 {
		trace.Log(context.Background(), "cpuProfileRate", strconv.Itoa(cpuProfileRate))
	}
}

// defaultExecutionTraceSizeLimit is the default upper bound, in bytes,
// of an executiont trace.
//
// 5MB was selected to give reasonable latency for processing, both online and
// using offline tools. This is a conservative estimate--we could possibly get
// away with 10MB and still have a tolerable experience.
const defaultExecutionTraceSizeLimit = 5 * 1024 * 1024

type limitedTraceCollector struct {
	w       io.Writer
	limit   int64
	written int64
	// done is closed to signal that the limit has been exceeded
	done chan struct{}
}

func newLimitedTraceCollector(w io.Writer, limit int64) *limitedTraceCollector {
	return &limitedTraceCollector{w: w, limit: limit, done: make(chan struct{})}
}

// Write calls the underlying writer's Write method, and stops tracing if the
// limit has been reached.
func (l *limitedTraceCollector) Write(p []byte) (n int, err error) {
	n, err = l.w.Write(p)
	if err != nil {
		// TODO: still count n against the limit?
		return
	}
	l.written += int64(n)
	if l.written >= l.limit {
		select {
		case <-l.done:
		default:
			close(l.done)
		}
	}
	return
}

func collectGenericProfile(name string, pt ProfileType) func(p *profiler) ([]byte, error) {
	return func(p *profiler) ([]byte, error) {
		dp, ok := p.deltas[pt]
		if ok && p.cfg.deltaProfiles {
			return p.collectDeltaProfile(name, dp)
		}

		p.interruptibleSleep(p.cfg.period)

		var buf bytes.Buffer
		c := p.compressors[pt]
		c.Reset(&buf)
		err := p.lookupProfile(name, c, 0)
		err = cmp.Or(err, c.Close())
		return buf.Bytes(), err
	}
}

// collectDeltaProfile returns the difference between the profiles at the start
// and at the end of the profiling period.
func (p *profiler) collectDeltaProfile(name string, dp *fastDeltaProfiler) ([]byte, error) {
	// The runtime profiles are cumulative since process start. Take a baseline
	// in the first period, so that its delta doesn't include older values.
	// Later periods use the profile from the end of the previous period.
	var baselineErr error
	if !dp.baselineTaken {
		dp.baselineTaken = true
		var buf bytes.Buffer
		if baselineErr = p.lookupProfile(name, &buf, 0); baselineErr == nil {
			baselineErr = dp.SetBaseline(buf.Bytes())
		}
	}

	if p.interruptibleSleep(p.cfg.period) && !p.cfg.flushOnExit {
		// The profile would be dropped, so don't delay Stop by collecting it.
		return nil, errProfilerStopped
	}

	var buf bytes.Buffer
	if err := p.lookupProfile(name, &buf, 0); err != nil {
		return nil, err
	}

	start := time.Now()
	delta, err := dp.Delta(buf.Bytes())
	tags := append(p.cfg.tags.Slice(), "profile_type:"+name)
	p.cfg.statsd.Timing("datadog.profiling.go.delta_time", time.Since(start), tags, 1)
	if baselineErr != nil {
		// Without a baseline this is not a delta. Drop it, but it has set the
		// baseline for the next period.
		return nil, fmt.Errorf("delta profile baseline error: %s", baselineErr.Error())
	}
	if err != nil {
		return nil, fmt.Errorf("delta profile error: %s", err.Error())
	}
	return delta, err
}

// lookup returns t's profileType implementation.
func (t ProfileType) lookup() profileType {
	c, ok := profileTypes[t]
	if ok {
		c.Type = t
		return c
	}
	return profileType{
		Type:     t,
		Name:     "unknown",
		Filename: "unknown",
		Collect: func(_ *profiler) ([]byte, error) {
			return nil, errors.New("profile type not implemented")
		},
	}
}

// String returns the name of the profile.
func (t ProfileType) String() string {
	return t.lookup().Name
}

// Filename is the identifier used on upload.
func (t ProfileType) Filename() string {
	return t.lookup().Filename
}

// Tag used on profile metadata
func (t ProfileType) Tag() string {
	return fmt.Sprintf("profile_type:%s", t)
}

// UnmarshalText parses a profile type from text.
func (t *ProfileType) UnmarshalText(text []byte) error {
	switch string(text) {
	case "cpu":
		*t = CPUProfile
	case "heap":
		*t = HeapProfile
	case "block":
		*t = BlockProfile
	case "mutex":
		*t = MutexProfile
	case "goroutine":
		*t = GoroutineProfile
	case "goroutineleak":
		*t = GoroutineLeakProfile
	default:
		return fmt.Errorf("unknown profile type: %s", text)
	}

	return nil
}

// profile specifies a profiles data (gzipped protobuf, json), and the types contained within it.
type profile struct {
	// name indicates profile type and format (e.g. cpu.pprof, metrics.json)
	name string
	pt   ProfileType
	data []byte
}

// batch is a collection of profiles of different types, collected at roughly the same time. It maps
// to what the Datadog UI calls a profile.
type batch struct {
	seq            uint64 // seq is the value of the profile_seq tag
	start, end     time.Time
	host           string
	profiles       []*profile
	endpointCounts map[string]uint64
	// extraTags are tags which might vary depending on which profile types
	// actually run in a given profiling cycle
	extraTags []string
	// customAttributes are pprof label keys which should be available as
	// attributes for filtering profiles in our UI
	customAttributes []string
}

func (b *batch) addProfile(p *profile) {
	b.profiles = append(b.profiles, p)
}

func (p *profiler) runProfile(pt ProfileType) ([]*profile, error) {
	start := now()
	t := pt.lookup()
	data, err := t.Collect(p)
	if err != nil {
		return nil, err
	}
	end := now()
	tags := append(p.cfg.tags.Slice(), pt.Tag())
	filename := t.Filename
	// TODO(fg): Consider making Collect() return the filename.
	if p.cfg.deltaProfiles && len(t.DeltaValues) > 0 {
		filename = "delta-" + filename
	}
	p.cfg.statsd.Timing("datadog.profiling.go.collect_time", end.Sub(start), tags, 1)
	return []*profile{{name: filename, pt: pt, data: data}}, nil
}

type fastDeltaProfiler struct {
	dc         *fastdelta.DeltaComputer
	buf        bytes.Buffer
	gzr        gzip.Reader
	compressor compressor
	// baselineTaken is true once we tried to take the baseline profile.
	baselineTaken bool
}

func newFastDeltaProfiler(compressor compressor, v ...pprofutils.ValueType) *fastDeltaProfiler {
	fd := &fastDeltaProfiler{
		dc:         fastdelta.NewDeltaComputer(v...),
		compressor: compressor,
	}
	return fd
}

func isGzipData(data []byte) bool {
	return bytes.HasPrefix(data, []byte{0x1f, 0x8b})
}

// SetBaseline makes data the profile that the next call to Delta is compared to.
// It doesn't use the compressor, because that can be shared and in use by another
// profile type for the whole profiling period.
func (fdp *fastDeltaProfiler) SetBaseline(data []byte) error {
	data, err := fdp.decompress(data)
	if err != nil {
		return err
	}
	return fdp.dc.Delta(data, io.Discard)
}

func (fdp *fastDeltaProfiler) Delta(data []byte) (b []byte, err error) {
	data, err = fdp.decompress(data)
	if err != nil {
		return nil, err
	}

	fdp.buf.Reset()
	c := fdp.compressor
	c.Reset(&fdp.buf)

	deltaErr := fdp.dc.Delta(data, c)
	closeErr := c.Close()
	if deltaErr != nil {
		return nil, fmt.Errorf("error computing delta: %w", deltaErr)
	} else if closeErr != nil {
		return nil, fmt.Errorf("error flushing compressor: %w", closeErr)
	}
	// The returned slice will be retained in case the profile upload fails,
	// so we need to return a copy of the buffer's bytes to avoid a data
	// race.
	b = make([]byte, len(fdp.buf.Bytes()))
	copy(b, fdp.buf.Bytes())
	return b, nil
}

// decompress returns data without gzip compression, if it has any.
func (fdp *fastDeltaProfiler) decompress(data []byte) ([]byte, error) {
	if !isGzipData(data) {
		return data, nil
	}
	if err := fdp.gzr.Reset(bytes.NewReader(data)); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(&fdp.gzr)
	if err != nil {
		return nil, fmt.Errorf("decompressing profile: %s", err.Error())
	}
	return data, nil
}

// now returns current time in UTC.
func now() time.Time {
	return time.Now().UTC()
}
