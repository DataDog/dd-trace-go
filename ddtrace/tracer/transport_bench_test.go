// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package tracer

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DataDog/dd-trace-go/v2/internal"
)

func BenchmarkHTTPTransportSend(b *testing.B) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"rate_by_service":{}}`))
	}))
	defer server.Close()

	transport := newHTTPTransport(server.URL, internal.DefaultHTTPClient(5*time.Second, false), datadogHeaders())

	payloadSizes := []struct {
		name     string
		numSpans int
		spanSize int
	}{
		{"small_1span", 1, 1},
		{"medium_10spans", 10, 1},
		{"large_100spans", 100, 1},
		{"xlarge_1000spans", 1000, 1},
	}

	for _, size := range payloadSizes {
		b.Run(size.name, func(b *testing.B) {
			payload := newPayload(traceProtocolV04)
			spans := make([]*Span, size.numSpans)
			for i := 0; i < size.numSpans; i++ {
				span := newBasicSpan("transport-test")
				span.meta.Set("data", strings.Repeat("x", size.spanSize*1024))
				spans[i] = span
			}
			_, _ = payload.push(spans)

			b.ReportAllocs()
			b.ResetTimer()

			for b.Loop() {
				payload.reset()
				rc, err := transport.send(payload)
				if err == nil {
					rc.Close()
				}
			}
		})
	}
}

// drainRoundTripper reads and closes the request body, then returns an empty
// 200 response. It keeps the network out of BenchmarkHTTPTransportSendNoNetwork.
type drainRoundTripper struct{}

func (drainRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	_, _ = io.Copy(io.Discard, req.Body)
	_ = req.Body.Close()
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: req}, nil
}

// BenchmarkHTTPTransportSendNoNetwork measures the cost of one
// httpTransport.send attempt for each protocol. BenchmarkPayloadVersions only
// encodes payloads, so it does not count the request body that send allocates
// on each attempt (pv1Body for v1.0).
func BenchmarkHTTPTransportSendNoNetwork(b *testing.B) {
	client := &http.Client{Transport: drainRoundTripper{}}
	transport := newHTTPTransport("http://localhost:8126", client, datadogHeaders())
	spans := newSpanList(10)
	for _, tc := range []struct {
		name     string
		protocol float64
	}{
		{"v0.4", traceProtocolV04},
		{"v1.0", traceProtocolV1},
	} {
		b.Run(tc.name, func(b *testing.B) {
			p := newPayload(tc.protocol)
			if _, err := p.push(spans); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				p.reset()
				rc, err := transport.send(p)
				if err != nil {
					b.Fatal(err)
				}
				_ = rc.Close()
			}
		})
	}
}

func BenchmarkTransportSendConcurrent(b *testing.B) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"rate_by_service":{}}`))
	}))
	defer server.Close()

	transport := newHTTPTransport(server.URL, internal.DefaultHTTPClient(5*time.Second, false), datadogHeaders())
	concurrencyLevels := []int{1, 2, 4, 8}

	for _, concurrency := range concurrencyLevels {
		b.Run(fmt.Sprintf("concurrency_%d", concurrency), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()

			for b.Loop() {
				var wg sync.WaitGroup

				for range concurrency {
					wg.Go(func() {

						payload := newPayload(traceProtocolV04)
						spans := []*Span{newBasicSpan("concurrent-transport-test")}
						_, _ = payload.push(spans)

						rc, err := transport.send(payload)
						if err == nil {
							rc.Close()
						}
					})
				}

				wg.Wait()
			}
		})
	}
}
