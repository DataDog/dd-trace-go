// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package tracer

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tinylib/msgp/msgp"

	"github.com/DataDog/dd-trace-go/v2/internal/statsdtest"
)

// isV04WireByte reports whether b is the first byte of a msgpack array — the
// shape of a v0.4 trace payload.
func isV04WireByte(b byte) bool {
	return b == msgpackArray16 || b == msgpackArray32 || b&0xf0 == msgpackArrayFix
}

// TestEmptyPayloadRotatesOnProtocolDowngrade pins that an idle writer does not
// hold a stale v1 payload after the agent withdraws /v1.0/traces. Neither
// add() nor flush() otherwise re-reads the effective protocol once a payload
// exists — so without rotateStalePayload, a writer that saw no traffic across
// the downgrade keeps its v1 payload indefinitely, and the first trace to
// arrive afterwards is pushed into it and POSTed to /v1.0/traces, where it is
// rejected.
func TestEmptyPayloadRotatesOnProtocolDowngrade(t *testing.T) {
	agent := startTestAgent(t)
	tr := newTracerTest(t, agent, WithSendRetries(0))
	defer stopTracerTest(tr)

	require.Equal(t, traceProtocolV1, tr.config.effectiveTraceProtocol(), "sanity check: agent must resolve to v1")

	w := newAgentTraceWriter(tr.config, newPrioritySampler(), tr.statsd)
	require.Equal(t, traceProtocolV1, w.payload.protocol(), "payload created while v1 was in effect must be v1")

	// Drive the downgrade through the real /info path, not a raw config
	// mutation, so refreshAgentFeatures's real state transition is exercised too.
	agent.SetInfo(`{"endpoints":["/v0.4/traces","/v0.6/stats"],"client_drop_p0s":true}`)
	tr.refreshAgentFeatures()
	require.Equal(t, traceProtocolV04, tr.config.effectiveTraceProtocol(), "sanity check: the poll must downgrade")

	// The writer was idle across the downgrade and a trace arrives before any
	// scheduled flush: add() itself, not just flush(), must rotate the stale
	// v1 payload so this trace is not pushed into it.
	agent.Reset()
	w.add([]*Span{makeSpan(1)})
	require.Equal(t, traceProtocolV04, w.payload.protocol(), "a trace accepted after a protocol downgrade must not land in the stale payload")

	w.flush()
	w.wg.Wait()
	assert.Equal(t, []string{tracesAPIPath}, agent.Requests(), "the post-downgrade trace must land on /v0.4/traces")
}

// TestNonEmptyPayloadSealsOnProtocolDowngrade pins that a writer holding at
// least one already-buffered trace does not keep absorbing new traces into
// that stale payload after the agent withdraws /v1.0/traces.
// rotateStalePayload only rotates a payload for free when it is empty, so a
// non-empty stale payload needs add() to seal it with a real flush() instead
// — otherwise every trace accepted between the downgrade and the next
// scheduled flush would also be encoded as v1 and rejected by the agent
// alongside the trace that was already buffered before the downgrade.
func TestNonEmptyPayloadSealsOnProtocolDowngrade(t *testing.T) {
	agent := startTestAgent(t)
	tr := newTracerTest(t, agent, WithSendRetries(0))
	defer stopTracerTest(tr)

	require.Equal(t, traceProtocolV1, tr.config.effectiveTraceProtocol(), "sanity check: agent must resolve to v1")

	w := newAgentTraceWriter(tr.config, newPrioritySampler(), tr.statsd)
	w.add([]*Span{makeSpan(1)})
	require.Equal(t, traceProtocolV1, w.payload.protocol(), "payload created while v1 was in effect must be v1")
	require.Equal(t, 1, w.payload.itemCount(), "sanity check: the pre-downgrade trace must be buffered")

	// Drive the downgrade through the real /info path, not a raw config
	// mutation, so refreshAgentFeatures's real state transition is exercised too.
	agent.SetInfo(`{"endpoints":["/v0.4/traces","/v0.6/stats"],"client_drop_p0s":true}`)
	tr.refreshAgentFeatures()
	require.Equal(t, traceProtocolV04, tr.config.effectiveTraceProtocol(), "sanity check: the poll must downgrade")

	agent.Reset()
	// The writer already holds a buffered v1 trace across the downgrade: add()
	// must seal it via flush() before pushing this trace, rather than mixing
	// it into the stale payload.
	w.add([]*Span{makeSpan(2)})
	w.wg.Wait() // wait for the seal flush spawned inside add() before ordering-sensitive assertions below
	require.Equal(t, traceProtocolV04, w.payload.protocol(), "a trace accepted after a protocol downgrade must not land in the sealed payload")
	require.Equal(t, 1, w.payload.itemCount(), "the sealed payload's trace must not carry over into the new one")

	w.flush()
	w.wg.Wait()

	assert.Equal(t, []string{tracesAPIPathV1, tracesAPIPath}, agent.Requests(),
		"the pre-downgrade trace must go out sealed on v1.0 and the post-downgrade trace on v0.4")
}

// failingMarshaler implements msgp.Marshaler and always fails to encode, so
// a span carrying it as a meta_struct value makes payloadV04.push return an
// error deterministically -- v1's chunk encoding only warns and skips a
// failing meta_struct value (see payload_v1.go), so this only reaches push's
// error return under v0.4.
type failingMarshaler struct{}

func (failingMarshaler) MarshalMsg([]byte) ([]byte, error) {
	return nil, errors.New("injected marshal failure for TestAddSendsSealedPayloadWhenPushFails")
}

// TestAddSendsSealedPayloadWhenPushFails pins a bug where add() sealed a
// stale, non-empty payload for async send on a protocol transition, but
// returned early -- without sending it -- if the incoming trace then failed
// to encode into the replacement payload. The sealed payload held valid,
// already-buffered traces; an unrelated encoding error on the new trace must
// not orphan them.
func TestAddSendsSealedPayloadWhenPushFails(t *testing.T) {
	agent := startTestAgent(t)
	tr := newTracerTest(t, agent, WithSendRetries(0))
	defer stopTracerTest(tr)

	require.Equal(t, traceProtocolV1, tr.config.effectiveTraceProtocol(), "sanity check: agent must resolve to v1")

	w := newAgentTraceWriter(tr.config, newPrioritySampler(), tr.statsd)
	w.add([]*Span{makeSpan(1)})
	require.Equal(t, traceProtocolV1, w.payload.protocol(), "payload created while v1 was in effect must be v1")
	require.Equal(t, 1, w.payload.itemCount(), "sanity check: the pre-transition trace is buffered")

	// Force a protocol transition so add()'s seal path activates.
	require.True(t, tr.config.advanceTraceProtocolState(protoV04))
	require.Equal(t, traceProtocolV04, tr.config.effectiveTraceProtocol())

	// The incoming trace fails to encode into the new (v0.4) payload.
	bad := makeSpan(2)
	bad.SetMetaStruct("boom", failingMarshaler{})
	w.add([]*Span{bad})

	w.wg.Wait() // wait for the seal's async send spawned inside add()
	assert.Equal(t, []string{tracesAPIPathV1}, agent.Requests(),
		"the sealed pre-transition trace must still be sent, not orphaned by the unrelated push error")
}

// TestConcurrentProtocolChangeDuringFlush runs a flush loop and an
// agent-info-refresh loop concurrently and asserts that every observed
// request's wire format matches its intake path. Run with -race: making the
// protocol dynamic is only safe because the payload carries its own protocol,
// so there is no mutable shared "current protocol" for the two loops to race
// on.
func TestConcurrentProtocolChangeDuringFlush(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping concurrent protocol-switch test in short mode")
	}
	agent := startTestAgent(t)
	tr := newTracerTest(t, agent)
	defer stopTracerTest(tr)

	stop := make(chan struct{})
	var wg sync.WaitGroup

	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			s := tr.StartSpan("op")
			s.Finish()
			tr.Flush()
		}
	})

	wg.Go(func() {
		v1 := true
		for {
			select {
			case <-stop:
				return
			default:
			}
			if v1 {
				agent.SetInfo(`{"endpoints":["/v0.4/traces","/v1.0/traces","/v0.6/stats"],"client_drop_p0s":true}`)
			} else {
				agent.SetInfo(`{"endpoints":["/v0.4/traces","/v0.6/stats"],"client_drop_p0s":true}`)
			}
			v1 = !v1
			tr.refreshAgentFeatures()
		}
	})

	time.Sleep(200 * time.Millisecond)
	close(stop)
	wg.Wait()
	tr.Flush()

	requests := agent.Requests()
	firstBytes := agent.RequestFirstBytes()
	require.Equal(t, len(requests), len(firstBytes))
	for i, path := range requests {
		switch path {
		case tracesAPIPathV1:
			assert.True(t, isV1WireByte(firstBytes[i]), "request %d: %s must carry a msgpack map body, got 0x%02x", i, path, firstBytes[i])
		case tracesAPIPath:
			assert.True(t, isV04WireByte(firstBytes[i]), "request %d: %s must carry a msgpack array body, got 0x%02x", i, path, firstBytes[i])
		default:
			t.Fatalf("unexpected request path %q", path)
		}
	}
}

// TestConcurrentAddNeverResurrectsDowngradedPayload stresses the interleaving
// behind a real regression: add() used to read the effective protocol before
// acquiring h.mu, so a call could read v1, get descheduled, let a concurrent
// add() race ahead -- observe the downgrade, correctly install and populate a
// v0.4 payload -- and then, on resuming, treat that newer, correct payload as
// "stale" purely because of its own outdated reading, sealing it away and
// replacing it with a freshly built v1 payload instead. That resurrected v1
// after the protocol state had already conclusively (and permanently, see
// trace_protocol_state.go) moved to v0.4.
//
// The fix moved the protocol read inside h.mu, so this exact interleaving is
// no longer reachable: whichever add() call is holding the lock always reads
// the protocol atomically with respect to h.payload, and no goroutine can
// observe a "stale" mismatch caused by its own outdated snapshot. That makes
// the old bug impossible to reproduce deterministically against the fixed
// code -- which is the point of the fix -- so this stresses it heavily
// instead: many goroutines hammering add() while the protocol downgrades
// mid-flight, then asserting the writer settles into agreement with the
// (monotone, now-terminal) effective protocol and that nothing ever reaches
// /v1.0/traces after the downgrade has taken hold. Run with -race.
func TestConcurrentAddNeverResurrectsDowngradedPayload(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping concurrent protocol-downgrade stress test in short mode")
	}
	agent := startTestAgent(t)
	tr := newTracerTest(t, agent, WithSendRetries(0))
	defer stopTracerTest(tr)

	require.Equal(t, traceProtocolV1, tr.config.effectiveTraceProtocol(), "sanity check: agent must resolve to v1")

	w := newAgentTraceWriter(tr.config, newPrioritySampler(), tr.statsd)
	// Seed a real trace into the payload before the race starts, so it is
	// never empty when the downgrade lands. rotateStalePayload swaps an empty
	// stale payload for free, without sending it -- if the downgrade instead
	// won the race against every storm add() below while the payload was
	// still the empty one newAgentTraceWriter created, that free rotation
	// would consume the one legitimate v1->v0.4 transition with no
	// /v1.0/traces request at all, leaving a lone resurrected v1 request
	// looking like the expected one instead of the regression it is.
	w.add([]*Span{makeSpan(1)})
	require.Equal(t, traceProtocolV1, w.payload.protocol(), "sanity check: the seed trace must land in a v1 payload")

	const goroutines = 32
	const itersPerGoroutine = 200

	var addWG sync.WaitGroup
	start := make(chan struct{})
	for range goroutines {
		addWG.Go(func() {
			<-start
			for range itersPerGoroutine {
				// makeSpan(1) -- its argument is the number of meta/metric
				// tags to attach, not an identifier, so keep it minimal here:
				// this test only needs cheap traces to stress the lock, not
				// large ones.
				w.add([]*Span{makeSpan(1)})
			}
		})
	}

	var downgradeWG sync.WaitGroup
	downgradeWG.Go(func() {
		<-start
		agent.SetInfo(`{"endpoints":["/v0.4/traces","/v0.6/stats"],"client_drop_p0s":true}`)
		tr.refreshAgentFeatures()
	})

	close(start)
	addWG.Wait()
	downgradeWG.Wait()

	require.Equal(t, traceProtocolV04, tr.config.effectiveTraceProtocol(), "sanity check: the downgrade must have applied")

	// Drain every async send the storm's add() calls spawned (the seal that
	// fires when a call detects a protocol mismatch sends the sealed payload
	// in the background -- see add()'s sealed branch), then flush whatever
	// add() left behind in h.payload. Deliberately not an extra add(): a
	// manufactured add() here would read the now-settled protocol itself and
	// silently repair a resurrected payload before anything inspects it,
	// laundering the exact regression this test exists to catch. flush()
	// makes no such repair -- it sends h.payload under its own recorded
	// protocol, whatever that is -- so a still-resurrected v1 payload shows
	// up here as a genuine /v1.0/traces request instead of being fixed away.
	w.wg.Wait()
	w.flush()
	w.wg.Wait()

	// Exactly one /v1.0/traces request is expected: because the seed above
	// guarantees the payload is never empty, whichever add()/flush() call
	// first observes the (monotone, one-way) downgrade must seal and send a
	// real v1 payload -- there is no free, unsent rotation path available to
	// consume that transition silently. A reintroduced stale-read race
	// resurrects a second v1 payload after the downgrade settled; whether
	// that resurrection happens mid-storm (caught by the very next add()
	// detecting the mismatch again) or lingers unflushed until the flush()
	// above, it always ends up as an extra /v1.0/traces request here.
	v1Requests := 0
	for _, path := range agent.Requests() {
		if path == tracesAPIPathV1 {
			v1Requests++
		}
	}
	assert.Equal(t, 1, v1Requests, "exactly one /v1.0/traces request -- the seeded pre-downgrade payload's seal -- may occur across the storm and its flush; more indicates a payload resurrected after the downgrade settled, fewer means the seeded seal itself went missing")

	agent.Reset()

	for range 10 {
		w.add([]*Span{makeSpan(1)})
	}
	w.flush()
	w.wg.Wait()

	for _, path := range agent.Requests() {
		assert.Equal(t, tracesAPIPath, path, "once the protocol has settled at v0.4, every request must land there")
	}
}

// failingSpan returns a span that fails to encode under v0.4 after its
// encoder already wrote tagSize bytes of meta. A large tagSize makes the
// msgp.Writer flush those bytes into the payload buffer before the failure.
func failingSpan(id int, tagSize int) *Span {
	s := makeSpan(id)
	s.SetTag("payload", strings.Repeat("a", tagSize))
	// SetMetaStruct needs a global tracer that supports meta_struct. Set the
	// value directly instead.
	s.mu.Lock()
	s.setMetaStructLocked("boom", failingMarshaler{})
	s.mu.Unlock()
	return s
}

// TestPayloadV04PushFailureLeavesNoBytes pins that a failed push leaves the
// payload as it was. Before the fix, the bytes encoded before the failure
// stayed in the buffer without being counted as an item: they corrupted the
// msgpack stream, and they counted against payloadSizeLimit.
func TestPayloadV04PushFailureLeavesNoBytes(t *testing.T) {
	p := newPayload(traceProtocolV04)
	_, err := p.push(newSpanList(2))
	require.NoError(t, err)
	before := p.size()

	_, err = p.push(spanList{failingSpan(1, 1<<20)})
	require.Error(t, err)
	assert.Equal(t, before, p.size(), "a failed push must not leave bytes in the payload")
	assert.Equal(t, 1, p.itemCount())

	_, err = p.push(newSpanList(3))
	require.NoError(t, err)
	var got spanLists
	require.NoError(t, msgp.Decode(p, &got), "the payload must stay decodable after a failed push")
	assert.Len(t, got, 2)
}

// TestAddAcceptsTraceAfterLargeFailedPush pins the payload bound against a
// failed encode. A trace that fails to encode after it wrote at least
// payloadSizeLimit bytes must not leave a full buffer with zero items behind:
// the bound in add() would then drop every later trace with
// reason:payload_full, and flush() leaves a payload with zero items in place.
func TestAddAcceptsTraceAfterLargeFailedPush(t *testing.T) {
	agent := startTestAgent(t)
	tr := newTracerTest(t, agent, WithSendRetries(0))
	defer stopTracerTest(tr)
	require.True(t, tr.config.advanceTraceProtocolState(protoV04))
	require.Equal(t, traceProtocolV04, tr.config.effectiveTraceProtocol())

	var tg statsdtest.TestStatsdClient
	w := newAgentTraceWriter(tr.config, newPrioritySampler(), &tg)
	w.add([]*Span{failingSpan(1, int(payloadSizeLimit))})
	w.add([]*Span{makeSpan(2)})

	var encodingDrops, payloadFullDrops int64
	for _, c := range tg.GetCallsByName("datadog.tracer.traces_dropped") {
		// add() reports encoding errors with Incr, which records no value:
		// count the calls.
		if slices.Contains(c.Tags(), "reason:encoding_error") {
			encodingDrops++
		}
		if slices.Contains(c.Tags(), "reason:payload_full") {
			payloadFullDrops += c.IntVal()
		}
	}
	assert.Equal(t, int64(1), encodingDrops, "only the trace that failed to encode is dropped")
	assert.Zero(t, payloadFullDrops, "the failed encode must not fill the payload")
	w.mu.Lock()
	buffered := w.payload.itemCount()
	w.mu.Unlock()
	assert.Equal(t, 1, buffered, "the valid trace must be buffered")
}

func TestAddSplitsDeferredPayloadAtAgentLimit(t *testing.T) {
	for _, protocol := range testTraceProtocols {
		for _, tc := range []struct {
			name       string
			limit      int64
			secondSize int
		}{
			{"fallback", 0, 7 << 20},
			{"proxy", 25 << 20, 7 << 20},
			{"large-standalone", 0, 22 << 20},
			{"advertised", 6 << 20, 3 << 20},
		} {
			t.Run(protocol.name+"/"+tc.name, func(t *testing.T) {
				agent := startTestAgent(t)
				if tc.limit > 0 {
					agent.SetInfo(fmt.Sprintf(`{"endpoints":["/v1.0/traces","/v0.4/traces"],"config":{"max_request_bytes":%d}}`, tc.limit))
				}
				tr := newAgentTracerTest(t, agent, protocol)
				defer stopTracerTest(tr)
				require.Equal(t, tc.limit, tr.config.agent.load().maxRequestBytes)
				w := newAgentTraceWriter(tr.config, newPrioritySampler(), tr.statsd)
				first, second := makeSpan(1), makeSpan(2)
				first.SetTag("payload", strings.Repeat("a", 4<<20))
				second.SetTag("payload", strings.Repeat("b", tc.secondSize))
				w.add([]*Span{first})
				before := w.payload.stats()

				for range cap(w.climit) {
					w.climit <- struct{}{}
				}
				w.tryFlush()
				// While all slots are busy, reject only the incoming trace.
				w.add([]*Span{second})
				require.Equal(t, before, w.payload.stats())

				// Once slots open, send the two traces in separate requests.
				<-w.climit
				<-w.climit
				w.add([]*Span{second})
				w.flush()
				w.wg.Wait()

				require.Equal(t, []string{protocol.path, protocol.path}, agent.Requests())
			})
		}
	}
}

func TestAddRejectsOversizedStandaloneTraceDuringStall(t *testing.T) {
	for _, protocol := range testTraceProtocols {
		t.Run(protocol.name, func(t *testing.T) {
			agent := startTestAgent(t)
			tr := newAgentTracerTest(t, agent, protocol)
			defer stopTracerTest(tr)
			var tg statsdtest.TestStatsdClient
			w := newAgentTraceWriter(tr.config, newPrioritySampler(), &tg)
			for range cap(w.climit) {
				w.climit <- struct{}{}
			}
			large := makeSpan(1)
			large.SetTag("payload", strings.Repeat("x", 26<<20))
			w.add([]*Span{large})
			require.Zero(t, w.payload.itemCount())

			agent.SetInfo(`{"endpoints":["/v1.0/traces","/v0.4/traces"],"config":{"max_request_bytes":1048576}}`)
			tr.refreshAgentFeatures()
			large = makeSpan(2)
			large.SetTag("payload", strings.Repeat("x", 2<<20))
			w.add([]*Span{large})
			require.Zero(t, w.payload.itemCount())
			w.add([]*Span{makeSpan(3)})
			require.Equal(t, 1, w.payload.itemCount())
			<-w.climit
			w.flush()
			w.wg.Wait()
			require.Equal(t, []string{protocol.path}, agent.Requests())
			drops := tg.GetCallsByName("datadog.tracer.traces_dropped")
			require.Len(t, drops, 2)
			for _, drop := range drops {
				assert.Contains(t, drop.Tags(), "reason:trace_too_large")
			}
		})
	}
}
