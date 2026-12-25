// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package profiler

import (
	"bytes"
	"errors"
	"fmt"
	"go/version"
	"io"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DataDog/dd-trace-go/v2/profiler/internal/pprofutils"

	pprofile "github.com/google/pprof/profile"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDeltaProfile(t *testing.T) {
	var (
		deltaPeriod = DefaultPeriod
		timeA       = time.Now().Truncate(time.Minute)
		timeB       = timeA.Add(deltaPeriod)
	)

	tests := []struct {
		Types        []ProfileType
		Prof1        textProfile
		Prof2        textProfile
		WantDelta    textProfile
		WantDuration time.Duration
	}{
		// For the mutex and block profile, we derive the delta for all sample
		// types, so we can test with a generic sample profile.
		{
			Types: []ProfileType{MutexProfile, BlockProfile},
			Prof1: textProfile{
				Time: timeA,
				Text: `
contentions/count delay/nanoseconds
main 3 1
main;bar 2 1
main;foo 5 1
`,
			},
			Prof2: textProfile{
				Time: timeB,
				Text: `
contentions/count delay/nanoseconds
main 4 1
main;bar 2 1
main;foo 8 1
main;foobar 7 1
`,
			},
			WantDelta: textProfile{
				Time: timeA,
				Text: `
contentions/count delay/nanoseconds
main;foobar 7 1
main;foo 3 0
main 1 0
`,
			},
			WantDuration: deltaPeriod,
		},

		// For the heap profile, we must only derive deltas for the
		// alloc_objects/count and alloc_space/bytes sample type, so we use a
		// more realistic example and make sure it is handled accurately.
		{
			Types: []ProfileType{HeapProfile},
			Prof1: textProfile{
				Time: timeA,
				Text: `
alloc_objects/count alloc_space/bytes inuse_objects/count inuse_space/bytes
main 3 6 12 24
main;bar 2 4 8 16
main;foo 5 10 20 40
`,
			},
			Prof2: textProfile{
				Time: timeB,
				Text: `
alloc_objects/count alloc_space/bytes inuse_objects/count inuse_space/bytes
main 4 8 16 32
main;bar 2 4 8 16
main;foo 8 16 32 64
main;foobar 7 14 28 56
`,
			},
			WantDelta: textProfile{
				Time: timeA,
				Text: `
alloc_objects/count alloc_space/bytes inuse_objects/count inuse_space/bytes
main;foobar 7 14 28 56
main;foo 3 6 32 64
main 1 2 16 32
main;bar 0 0 8 16
`,
			},
			WantDuration: deltaPeriod,
		},
	}

	deltaProfiler := func(t *testing.T, prof1, prof2 []byte, pt ProfileType, delta bool) (out1 []byte, out2 []byte) {
		p := [][]byte{prof1, prof2}
		testLookupProfile = func(name string, w io.Writer, debug int) error {
			data := p[0]
			if len(p) > 1 {
				p = p[1:]
			}
			_, err := w.Write(data)
			return err
		}
		t.Cleanup(func() { testLookupProfile = nil })
		attachment := pt.Filename()
		if delta {
			attachment = "delta-" + attachment
		}
		backend := startTestProfiler(t, 2, WithProfileTypes(pt), WithPeriod(10*time.Millisecond), WithDeltaProfiles(delta))
		out1 = backend.ReceiveProfile(t).attachments[attachment]
		out2 = backend.ReceiveProfile(t).attachments[attachment]
		return
	}

	t.Setenv("DD_PROFILING_DEBUG_COMPRESSION_SETTINGS", "legacy")
	for _, test := range tests {
		for _, profType := range test.Types {
			t.Run(profType.String(), func(t *testing.T) {
				t.Run("enabled", func(t *testing.T) {
					prof1 := test.Prof1.Protobuf()
					prof2 := test.Prof2.Protobuf()
					// prof1 is the baseline, so the first upload is the delta.
					out, _ := deltaProfiler(t, prof1, prof2, profType, true)

					// Compare the text rather than protobuf for the delta,
					// and we'll separately check the timestamp below
					require.Equal(t, test.WantDelta.String(), protobufToText(out))

					// check delta prof details like timestamps and duration
					deltaProf, err := pprofile.ParseData(out)
					require.NoError(t, err)
					require.Equal(t, test.Prof2.Time.UnixNano(), deltaProf.TimeNanos)
					require.Equal(t, deltaPeriod.Nanoseconds(), deltaProf.DurationNanos)
				})

				t.Run("disabled", func(t *testing.T) {
					prof1 := test.Prof1.Protobuf()
					prof2 := test.Prof2.Protobuf()
					out1, out2 := deltaProfiler(t, prof1, prof2, profType, false)
					requirePprofEqual(t, prof1, out1)
					requirePprofEqual(t, prof2, out2)
				})
			})
		}
	}
}

// TestDeltaProfileBaseline checks that the first delta profile after every
// start only covers its own profiling period.
func TestDeltaProfileBaseline(t *testing.T) {
	for _, pt := range []ProfileType{HeapProfile, MutexProfile, BlockProfile} {
		t.Run(pt.String(), func(t *testing.T) {
			// Pretend that a lot happened before the profiler was started.
			fakeCumulativeProfile(t, pt, 100, nil)
			for _, run := range []string{"start", "restart"} {
				backend := startTestProfiler(t, 1, WithProfileTypes(pt), WithPeriod(10*time.Millisecond))
				data := backend.ReceiveProfile(t).attachments["delta-"+pt.Filename()]
				Stop()
				requireOnePeriod(t, data, run)
			}
		})
	}
}

// TestDeltaProfileBaselineError checks that a failed baseline only costs us the
// first delta profile.
func TestDeltaProfileBaselineError(t *testing.T) {
	tests := map[string]func(w io.Writer) error{
		"lookup": func(io.Writer) error { return errors.New("lookup failed") },
		"parse": func(w io.Writer) error {
			_, err := w.Write([]byte("not a profile"))
			return err
		},
	}
	for name, failBaseline := range tests {
		t.Run(name, func(t *testing.T) {
			fakeCumulativeProfile(t, HeapProfile, 100, failBaseline)
			backend := startTestProfiler(t, 2, WithProfileTypes(HeapProfile), WithPeriod(10*time.Millisecond))
			require.NotContains(t, backend.ReceiveProfile(t).attachments, "delta-heap.pprof")
			requireOnePeriod(t, backend.ReceiveProfile(t).attachments["delta-heap.pprof"], "second profile")
		})
	}
}

// TestDeltaProfileBaselineStop checks that Start does not wait for the
// baseline, and that Stop does not collect another profile after it.
func TestDeltaProfileBaselineStop(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	calls := fakeCumulativeProfile(t, HeapProfile, 0, func(io.Writer) error {
		close(started)
		<-release
		return nil
	})
	startTestProfiler(t, 1, WithProfileTypes(HeapProfile), WithPeriod(time.Hour))
	select {
	case <-started:
	case <-time.After(4 * time.Second):
		close(release)
		t.Fatal("no baseline was collected")
	}

	exit := activeProfiler.exit
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		Stop()
	}()
	<-exit
	close(release)
	<-stopped
	require.EqualValues(t, 1, calls.Load())
}

// fakeCumulativeProfile replaces the profile collection until the test is done.
// Every collected profile adds 1 to all values, which start at offset, and is
// one second older than the next one. If first is not nil, it replaces the first
// collection. The returned counter holds the number of collections.
func fakeCumulativeProfile(t *testing.T, pt ProfileType, offset int64, first func(w io.Writer) error) *atomic.Int64 {
	// The pprof parser can't read the default compression.
	t.Setenv("DD_PROFILING_DEBUG_COMPRESSION_SETTINGS", "legacy")
	header, values := "contentions/count delay/nanoseconds", 2
	if pt == HeapProfile {
		header, values = "alloc_objects/count alloc_space/bytes inuse_objects/count inuse_space/bytes", 4
	}
	start := time.Now()
	calls := new(atomic.Int64)
	testLookupProfile = func(_ string, w io.Writer, _ int) error {
		n := calls.Add(1)
		if n == 1 && first != nil {
			return first(w)
		}
		_, err := w.Write(textProfile{
			Time: start.Add(time.Duration(n) * time.Second),
			Text: header + "\nmain" + strings.Repeat(fmt.Sprintf(" %d", offset+n), values),
		}.Protobuf())
		return err
	}
	// Stop first, so that this is safe even if the test fails early.
	t.Cleanup(func() {
		Stop()
		testLookupProfile = nil
	})
	return calls
}

// requireOnePeriod checks that data is a delta between two successive profiles
// from fakeCumulativeProfile.
func requireOnePeriod(t *testing.T, data []byte, msg string) {
	t.Helper()
	prof, err := pprofile.ParseData(data)
	require.NoError(t, err, msg)
	require.Len(t, prof.Sample, 1, msg)
	require.Equal(t, []int64{1, 1}, prof.Sample[0].Value[:2], msg)
	require.Equal(t, time.Second, time.Duration(prof.DurationNanos), msg)
}

// textProfile is a test helper for converting folded text to pprof protobuf
// profiles.
// See https://github.com/brendangregg/FlameGraph#2-fold-stacks
type textProfile struct {
	Text string
	Time time.Time
}

// Protobuf converts the profile to pprof's protobuf format or panics if there
// is an error.
func (t textProfile) Protobuf() []byte {
	out := &bytes.Buffer{}
	prof, err := pprofutils.Text{}.Convert(strings.NewReader(t.String()))
	if err != nil {
		panic(err)
	}
	if !t.Time.IsZero() {
		prof.TimeNanos = t.Time.UnixNano()
	}
	for _, st := range prof.SampleType {
		if st.Type == "alloc_space" {
			// this is a heap profile, add the correct period type
			// to make pprofile.Merge happy since the C allocation
			// profiler assumes it's generating a profile to merge
			// with the real heap profile.
			prof.PeriodType = &pprofile.ValueType{Type: "space", Unit: "bytes"}
			break
		}
	}
	if err := prof.Write(out); err != nil {
		panic(err)
	}
	return out.Bytes()
}

// String returns text without leading or trailing whitespace other than a
// trailing newline.
func (t textProfile) String() string {
	return strings.TrimSpace(t.Text) + "\n"
}

// protobufToText is a test helper that converts a protobuf pprof profile to
// text format or panics if there is an error.
func protobufToText(pprofData []byte) string {
	prof, err := pprofile.ParseData(pprofData)
	if err != nil {
		panic(err)
	}
	out := &bytes.Buffer{}
	if err := (pprofutils.Protobuf{SampleTypes: true}).Convert(prof, out); err != nil {
		panic(err)
	}
	return out.String()
}

// TestProfileTypeSoundness fails if somebody tries to add a new profile type
// without adding it to enabledProfileTypes as well.
func TestProfileTypeSoundness(t *testing.T) {
	t.Run("enabledProfileTypes", func(t *testing.T) {
		allProfileTypes := make([]ProfileType, 0, len(profileTypes))
		for pt := range profileTypes {
			if version.Compare(runtime.Version(), "go1.27") < 0 && pt == GoroutineLeakProfile {
				// We don't accept GoroutineLeakProfile for Go
				// 1.26 unless the experiment is enabled, and
				// we're not going to test for that here.
				continue
			}
			allProfileTypes = append(allProfileTypes, pt)
		}
		p, err := newProfiler(WithProfileTypes(allProfileTypes...))
		require.NoError(t, err)
		types := p.enabledProfileTypes()
		require.ElementsMatch(t, types, allProfileTypes)

		for _, pt := range allProfileTypes {
			// This will panic if we didn't register a legacy
			// compression configuration for the profile type.
			legacyOutputCompression(pt, false)
		}
	})

	t.Run("profileTypes", func(t *testing.T) {
		err := Start(WithProfileTypes(ProfileType(-1)))
		require.EqualError(t, err, "unknown profile type: -1")
	})
}

func TestUnmarshalText(t *testing.T) {
	tests := []struct {
		Text            []byte
		WantProfileType ProfileType
	}{
		{
			Text:            []byte("cpu"),
			WantProfileType: CPUProfile,
		},
		{
			Text:            []byte("heap"),
			WantProfileType: HeapProfile,
		},
		{
			Text:            []byte("mutex"),
			WantProfileType: MutexProfile,
		},
		{
			Text:            []byte("goroutine"),
			WantProfileType: GoroutineProfile,
		},
		{
			Text:            []byte("block"),
			WantProfileType: BlockProfile,
		},
	}

	for _, test := range tests {
		var p ProfileType
		err := p.UnmarshalText(test.Text)
		require.NoError(t, err)
		assert.Equal(t, test.WantProfileType, p)
	}
}

func requirePprofEqual(t *testing.T, a, b []byte) {
	t.Helper()
	pprofA, err := pprofile.ParseData(a)
	require.NoError(t, err)
	pprofB, err := pprofile.ParseData(b)
	require.NoError(t, err)
	pprofA.Scale(-1)
	pprofDiff, err := pprofile.Merge([]*pprofile.Profile{pprofA, pprofB})
	require.NoError(t, err)
	require.Len(t, pprofDiff.Sample, 0)
}
