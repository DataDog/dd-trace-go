// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package tracer

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	internalconfig "github.com/DataDog/dd-trace-go/v2/internal/config"
	"github.com/DataDog/dd-trace-go/v2/internal/statsdtest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lossProbeTripper is a fake Agent for v1.0 trace sends. It fails the first
// send when failNext is set and keeps that body open, like the reproducer in
// PR #5944. Every successful send is decoded, and the span IDs it contains are
// recorded in received.
type lossProbeTripper struct {
	failNext  bool
	closeNext bool
	bodies    []io.ReadCloser
	received  map[uint64]int
	decodeErr []error
	// deferRead makes successful sends keep their body unread, like a
	// transport that reads the body after RoundTrip returns.
	deferRead bool
	deferred  []io.ReadCloser
}

// decodeAndRecord decodes one v1 payload and records its span IDs.
func (rt *lossProbeTripper) decodeAndRecord(raw []byte) {
	got := newPayloadV1()
	if _, err := bytes.NewBuffer(raw).WriteTo(got); err != nil {
		rt.decodeErr = append(rt.decodeErr, err)
		return
	}
	if _, err := got.decodeBuffer(); err != nil {
		rt.decodeErr = append(rt.decodeErr, err)
		return
	}
	for _, c := range got.chunks {
		for _, s := range c.spans {
			rt.received[s.spanID]++
		}
	}
}

func (rt *lossProbeTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Path != tracesAPIPathV1 {
		if req.Body != nil {
			_, _ = io.Copy(io.Discard, req.Body)
			_ = req.Body.Close()
		}
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Body:       io.NopCloser(strings.NewReader("")),
		}, nil
	}
	rt.bodies = append(rt.bodies, req.Body)
	if rt.failNext {
		rt.failNext = false
		rt.closeNext = true
		return nil, errors.New("simulated round trip failure")
	}
	if rt.deferRead {
		rt.deferred = append(rt.deferred, req.Body)
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{"rate_by_service":{}}`)),
		}, nil
	}
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		rt.decodeErr = append(rt.decodeErr, err)
	} else {
		rt.decodeAndRecord(raw)
	}
	if rt.closeNext {
		rt.closeNext = false
		_ = req.Body.Close()
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(`{"rate_by_service":{}}`)),
	}, nil
}

// TestV1LateCloseSpanLoss checks whether the pool race in PR #5944 can drop
// spans on the v1.0 path. It reaches the same state as the reproducer: a
// failed attempt keeps its body open, and the payload returns to the pool
// before that body closes. It then sends new spans and checks that the fake
// Agent receives every one of them.
func TestV1LateCloseSpanLoss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var tg statsdtest.TestStatsdClient
		trip := &lossProbeTripper{received: map[uint64]int{}}
		cfg, err := newTestConfig(
			WithHTTPClient(&http.Client{Transport: trip}),
			WithSendRetries(1),
			WithRetryInterval(1),
			func(c *config) {
				c.internalConfig.SetTraceProtocol(traceProtocolV1, internalconfig.OriginCode)
			},
		)
		require.NoError(t, err)
		setTraceProtocolStateForTest(cfg, protoV1)
		require.Equal(t, traceProtocolV1, cfg.effectiveTraceProtocol())

		writer := newAgentTraceWriter(cfg, newPrioritySampler(), &tg)
		sent := map[uint64]bool{}
		add := func() {
			sp := makeSpan(1)
			sent[sp.spanID] = true
			writer.add([]*Span{sp})
		}

		// Reach the reproducer state: a failed attempt whose body stays open
		// while its payload returns to the pool.
		var attempt1Body io.ReadCloser
		var payloadA *payloadV1
		for pass := 0; ; pass++ {
			if pass == 100 {
				// The fix keeps the payload out of the pool until its body
				// closes, so the pool never hands it back here. Continue
				// without the recycle, and log it.
				t.Logf("payload of the failed attempt was never recycled")
				break
			}
			trip.failNext = true
			add()
			writer.flush()
			writer.wg.Wait()
			last := len(trip.bodies)
			attempt1Body = trip.bodies[last-2]
			payloadA = v1PayloadOf(t, attempt1Body)

			add()
			writer.flush()
			writer.wg.Wait()
			if v1PayloadOf(t, writer.payload) == payloadA {
				break
			}
		}

		// The late close of the failed attempt lands now.
		_ = attempt1Body.Close()

		// Send new spans over several flushes. The bodies stay unread until
		// all flushes finish, as a transport may read them late.
		trip.deferRead = true
		for i := 0; i < 5; i++ {
			add()
			add()
			writer.flush()
			writer.wg.Wait()
		}
		for _, b := range trip.deferred {
			raw, err := io.ReadAll(b)
			if err != nil {
				trip.decodeErr = append(trip.decodeErr, err)
				continue
			}
			trip.decodeAndRecord(raw)
			_ = b.Close()
		}

		for _, b := range trip.bodies {
			_ = b.Close()
		}

		assert.Empty(t, trip.decodeErr, "the fake Agent could not decode a successful payload")
		var missing []uint64
		for id := range sent {
			if trip.received[id] == 0 {
				missing = append(missing, id)
			}
		}
		assert.Empty(t, missing, "spans sent but never received by the fake Agent")
		t.Logf("sent=%d received=%d missing=%d", len(sent), len(trip.received), len(missing))
	})
}

