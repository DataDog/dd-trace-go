// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024 Datadog, Inc.

package gocontrolplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"testing"
	"time"

	envoyextprocfilter "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/ext_proc/v3"
	envoyextproc "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	envoytypes "github.com/envoyproxy/go-control-plane/envoy/type/v3"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/httptrace"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils"

	v3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/structpb"
)

// findSetHeader searches for a header by key name in a slice of HeaderValueOption,
// returning (value, true) if found, or ("", false) if not found. This is
// order-independent since http.Header iteration is non-deterministic.
func findSetHeader(headers []*v3.HeaderValueOption, key string) (string, bool) {
	for _, h := range headers {
		if h.GetHeader().Key == key {
			return string(h.GetHeader().RawValue), true
		}
	}
	return "", false
}

// requireSetHeader asserts that a header with the given key exists in headers
// and that its value equals the expected value.
func requireSetHeader(t *testing.T, headers []*v3.HeaderValueOption, key, expectedValue string) {
	t.Helper()
	val, ok := findSetHeader(headers, key)
	require.True(t, ok, "expected header %q to be present in SetHeaders", key)
	require.Equal(t, expectedValue, val, "unexpected value for header %q", key)
}

func TestAppSec(t *testing.T) {
	t.Setenv("DD_APPSEC_RULES", "../../../internal/appsec/testdata/user_rules.json")
	t.Setenv("DD_APPSEC_WAF_TIMEOUT", "10ms")

	testutils.StartAppSec(t)

	setup := func() (envoyextproc.ExternalProcessorClient, mocktracer.Tracer, func()) {
		rig, err := newEnvoyAppsecRig(t, GCPServiceExtensionIntegration, false, nil)
		require.NoError(t, err)

		mt := mocktracer.Start()

		return rig.client, mt, func() {
			rig.Close()
			mt.Stop()
		}
	}

	t.Run("monitoring-event-on-request-headers", func(t *testing.T) {
		client, mt, cleanup := setup()
		defer cleanup()

		ctx := context.Background()
		stream, err := client.Process(ctx)
		require.NoError(t, err)

		end2EndStreamRequest(t, stream, "/", "POST", map[string]string{"User-Agent": "dd-test-scanner-log"}, map[string]string{}, false, false, "", "")

		err = stream.CloseSend()
		require.NoError(t, err)
		_, _ = stream.Recv() // to flush the spans

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)
		checkForAppsecEvent(t, finished, map[string]int{"ua0-600-55x": 1})
	})

	t.Run("monitoring-event-on-response-headers-without-body", func(t *testing.T) {
		client, mt, cleanup := setup()
		defer cleanup()

		ctx := context.Background()
		stream, err := client.Process(ctx)
		require.NoError(t, err)

		end2EndStreamRequest(t, stream, "/", "GET", map[string]string{"User-Agent": "Chromium", "Content-Type": "application/json"}, map[string]string{"test": "match-no-block-response-header"}, false, false, "", "")

		err = stream.CloseSend()
		require.NoError(t, err)
		_, _ = stream.Recv() // to flush the spans

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)
		checkForAppsecEvent(t, finished, map[string]int{"custom-001": 1, "headers-004": 1})
	})

	t.Run("blocking-event-on-request-headers", func(t *testing.T) {
		client, mt, cleanup := setup()
		defer cleanup()

		ctx := context.Background()
		stream, err := client.Process(ctx)
		require.NoError(t, err)

		sendProcessingRequestHeaders(t, stream, map[string]string{"User-Agent": "dd-test-scanner-log-block"}, "GET", "/", false)

		res, err := stream.Recv()
		require.IsType(t, &envoyextproc.ProcessingResponse_ImmediateResponse{}, res.GetResponse())
		require.Equal(t, uint32(0), res.GetImmediateResponse().GetGrpcStatus().Status)
		require.Equal(t, envoytypes.StatusCode(403), res.GetImmediateResponse().GetStatus().Code)
		requireSetHeader(t, res.GetImmediateResponse().GetHeaders().SetHeaders, "Content-Type", "application/json")
		require.NoError(t, err)

		err = stream.CloseSend()
		require.NoError(t, err)
		_, _ = stream.Recv() // to flush the spans

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)
		checkForAppsecEvent(t, finished, map[string]int{"custom-001": 1, "ua0-600-56x": 1})

		// Check for tags
		span := finished[0]
		require.Equal(t, "true", span.Tag("appsec.event"))
		require.Equal(t, "true", span.Tag("appsec.blocked"))
	})

	t.Run("blocking-event-on-request-on-query", func(t *testing.T) {
		client, mt, cleanup := setup()
		defer cleanup()

		ctx := context.Background()
		stream, err := client.Process(ctx)
		require.NoError(t, err)

		sendProcessingRequestHeaders(t, stream, map[string]string{"User-Agent": "Mistake Not..."}, "GET", "/hello?match=match-request-query", false)

		res, err := stream.Recv()
		require.IsType(t, &envoyextproc.ProcessingResponse_ImmediateResponse{}, res.GetResponse())
		require.Equal(t, uint32(0), res.GetImmediateResponse().GetGrpcStatus().Status)
		require.Equal(t, envoytypes.StatusCode(418), res.GetImmediateResponse().GetStatus().Code)
		requireSetHeader(t, res.GetImmediateResponse().GetHeaders().SetHeaders, "Content-Type", "application/json")
		require.NoError(t, err)

		err = stream.CloseSend()
		require.NoError(t, err)
		_, _ = stream.Recv() // to flush the spans

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)
		checkForAppsecEvent(t, finished, map[string]int{"query-002": 1})

		// Check for tags
		span := finished[0]
		require.Equal(t, "true", span.Tag("appsec.event"))
		require.Equal(t, "true", span.Tag("appsec.blocked"))
	})

	t.Run("blocking-event-on-request-on-cookies", func(t *testing.T) {
		client, mt, cleanup := setup()
		defer cleanup()

		ctx := context.Background()
		stream, err := client.Process(ctx)
		require.NoError(t, err)

		sendProcessingRequestHeaders(t, stream, map[string]string{"Cookie": "foo=jdfoSDGFkivRG_234"}, "OPTIONS", "/", false)

		res, err := stream.Recv()
		require.IsType(t, &envoyextproc.ProcessingResponse_ImmediateResponse{}, res.GetResponse())
		require.Equal(t, uint32(0), res.GetImmediateResponse().GetGrpcStatus().Status)
		require.Equal(t, envoytypes.StatusCode(418), res.GetImmediateResponse().GetStatus().Code)
		requireSetHeader(t, res.GetImmediateResponse().GetHeaders().SetHeaders, "Content-Type", "application/json")
		require.NoError(t, err)

		err = stream.CloseSend()
		require.NoError(t, err)
		_, _ = stream.Recv() // to flush the spans

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)
		checkForAppsecEvent(t, finished, map[string]int{"tst-037-008": 1})

		// Check for tags
		span := finished[0]
		require.Equal(t, "true", span.Tag("appsec.event"))
		require.Equal(t, "true", span.Tag("appsec.blocked"))
	})

	t.Run("client-ip", func(t *testing.T) {
		client, mt, cleanup := setup()
		defer cleanup()

		ctx := context.Background()
		stream, err := client.Process(ctx)
		require.NoError(t, err)

		end2EndStreamRequest(t, stream, "/", "OPTION",
			map[string]string{"User-Agent": "Mistake not...", "X-Forwarded-For": "18.18.18.18"},
			map[string]string{"User-Agent": "match-response-header"},
			true, false, "", "")

		err = stream.CloseSend()
		require.NoError(t, err)
		_, _ = stream.Recv() // to flush the spans

		// The ext_proc response can unblock the client immediately before the
		// server goroutine finishes the span.
		require.Eventually(t, func() bool {
			return len(mt.FinishedSpans()) == 1
		}, time.Second, time.Millisecond)
		finished := mt.FinishedSpans()

		// Check for tags
		span := finished[0]
		require.Equal(t, "18.18.18.18", span.Tag("http.client_ip"))

		// Appsec
		require.Equal(t, 1.0, span.Tag("_dd.appsec.enabled"))
	})

	t.Run("blocking-client-ip", func(t *testing.T) {
		client, mt, cleanup := setup()
		defer cleanup()

		ctx := context.Background()
		stream, err := client.Process(ctx)
		require.NoError(t, err)

		sendProcessingRequestHeaders(t, stream, map[string]string{"User-Agent": "Mistake not...", "X-Forwarded-For": "111.222.111.222"}, "GET", "/", false)

		// Handle the immediate response
		res, err := stream.Recv()
		require.IsType(t, &envoyextproc.ProcessingResponse_ImmediateResponse{}, res.GetResponse())
		require.Equal(t, uint32(0), res.GetImmediateResponse().GetGrpcStatus().Status)
		require.Equal(t, envoytypes.StatusCode(403), res.GetImmediateResponse().GetStatus().Code)
		requireSetHeader(t, res.GetImmediateResponse().GetHeaders().SetHeaders, "Content-Type", "application/json")
		require.NoError(t, err)

		err = stream.CloseSend()
		require.NoError(t, err)
		_, _ = stream.Recv() // to flush the spans

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)
		checkForAppsecEvent(t, finished, map[string]int{"custom-001": 1, "blk-001-001": 1})

		// Check for tags
		span := finished[0]
		require.Equal(t, "111.222.111.222", span.Tag("http.client_ip"))
		require.Equal(t, 1.0, span.Tag("_dd.appsec.enabled"))
		require.Equal(t, "true", span.Tag("appsec.event"))
		require.Equal(t, "true", span.Tag("appsec.blocked"))
	})

	// The address 111.222.111.222 is denylisted by the shared test rules, and
	// "blocking-client-ip" above reaches it through a client-supplied
	// X-Forwarded-For. The subtests below drive the same denylist through the
	// identity the load balancer reports, which is the thing a client cannot
	// forge, and cover the cases where the two disagree.
	t.Run("blocking-client-ip-from-source-ip", func(t *testing.T) {
		client, mt, cleanup := setup()
		defer cleanup()

		stream, err := client.Process(context.Background())
		require.NoError(t, err)

		sendProcessingRequestHeadersWithSourceIP(t, stream, map[string]string{"User-Agent": "Mistake not..."}, "GET", "/", "111.222.111.222")

		span := requireBlockedStream(t, stream, mt)
		checkForAppsecEvent(t, []*mocktracer.Span{span}, map[string]int{"custom-001": 1, "blk-001-001": 1})
		require.Equal(t, "111.222.111.222", span.Tag("http.client_ip"))
		require.Equal(t, "true", span.Tag("appsec.blocked"))
	})

	t.Run("source-ip-wins-over-forged-x-forwarded-for", func(t *testing.T) {
		// This is the vulnerability being fixed. The client controls
		// X-Forwarded-For, so before this change it decided the identity the
		// denylist was evaluated against; a forged public entry preceding the
		// genuine one won. The reported peer must win instead, which means the
		// forged denylisted value no longer decides anything.
		client, mt, cleanup := setup()
		defer cleanup()

		stream, err := client.Process(context.Background())
		require.NoError(t, err)

		sendProcessingRequestHeadersWithSourceIP(t, stream,
			map[string]string{"User-Agent": "Mistake not...", "X-Forwarded-For": "111.222.111.222, 18.18.18.18, 8.233.57.190"},
			"GET", "/", "18.18.18.18")

		span := requireUnblockedStream(t, stream, mt)
		require.Equal(t, "18.18.18.18", span.Tag("http.client_ip"))
		require.Nil(t, span.Tag("appsec.blocked"))
	})

	t.Run("source-ip-blocks-despite-benign-x-forwarded-for", func(t *testing.T) {
		client, mt, cleanup := setup()
		defer cleanup()

		stream, err := client.Process(context.Background())
		require.NoError(t, err)

		sendProcessingRequestHeadersWithSourceIP(t, stream,
			map[string]string{"User-Agent": "Mistake not...", "X-Forwarded-For": "18.18.18.18"},
			"GET", "/", "111.222.111.222")

		span := requireBlockedStream(t, stream, mt)
		require.Equal(t, "111.222.111.222", span.Tag("http.client_ip"))
		require.Equal(t, "true", span.Tag("appsec.blocked"))
	})

	t.Run("gclb-x-forwarded-for-resolves-without-any-attribute", func(t *testing.T) {
		// Zero configuration: no forwarded attribute at all, just the header
		// shape Google Cloud produces. The forged leading entry is denylisted
		// and must not be the one identity is taken from.
		client, mt, cleanup := setup()
		defer cleanup()

		stream, err := client.Process(context.Background())
		require.NoError(t, err)

		sendProcessingRequestHeaders(t, stream,
			map[string]string{"User-Agent": "Mistake not...", "X-Forwarded-For": "111.222.111.222, 82.67.164.163, 8.233.57.190"},
			"GET", "/", false)

		span := requireUnblockedStream(t, stream, mt)
		require.Equal(t, "82.67.164.163", span.Tag("http.client_ip"))
		require.Nil(t, span.Tag("appsec.blocked"))
	})

	t.Run("gclb-x-forwarded-for-still-blocks-the-observed-client", func(t *testing.T) {
		client, mt, cleanup := setup()
		defer cleanup()

		stream, err := client.Process(context.Background())
		require.NoError(t, err)

		sendProcessingRequestHeaders(t, stream,
			map[string]string{"User-Agent": "Mistake not...", "X-Forwarded-For": "18.18.18.18, 111.222.111.222, 8.233.57.190"},
			"GET", "/", false)

		span := requireBlockedStream(t, stream, mt)
		require.Equal(t, "111.222.111.222", span.Tag("http.client_ip"))
		require.Equal(t, "true", span.Tag("appsec.blocked"))
	})

	t.Run("source-ip-does-not-hide-headers-from-the-waf", func(t *testing.T) {
		// Resolving identity outside the headers must not stop the WAF from
		// inspecting them: an attack payload still has to be detected while the
		// reported peer drives the client IP.
		client, mt, cleanup := setup()
		defer cleanup()

		stream, err := client.Process(context.Background())
		require.NoError(t, err)

		sendProcessingRequestHeadersWithSourceIP(t, stream,
			map[string]string{"User-Agent": "dd-test-scanner-log", "X-Forwarded-For": "111.222.111.222, 18.18.18.18, 8.233.57.190"},
			"GET", "/", "18.18.18.18")

		span := requireUnblockedStream(t, stream, mt)
		checkForAppsecEvent(t, []*mocktracer.Span{span}, map[string]int{"ua0-600-55x": 1})
		require.Equal(t, "18.18.18.18", span.Tag("http.client_ip"))
		require.Equal(t, "111.222.111.222, 18.18.18.18, 8.233.57.190", span.Tag("http.request.headers.x-forwarded-for"),
			"the WAF and the trace must still see the header exactly as it was received")
	})

	t.Run("downgraded-to-envoy-keeps-header-based-resolution", func(t *testing.T) {
		// A deployment that identifies itself as plain Envoy keeps the previous
		// behaviour exactly, X-Forwarded-For included: the GCLB positional rule
		// is not portable and must not run there.
		client, mt, cleanup := setup()
		defer cleanup()

		ctx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs(datadogEnvoyIntegrationHeader, "1"))
		stream, err := client.Process(ctx)
		require.NoError(t, err)

		sendProcessingRequestHeadersWithSourceIP(t, stream,
			map[string]string{"User-Agent": "Mistake not...", "X-Forwarded-For": "111.222.111.222, 18.18.18.18, 8.233.57.190"},
			"GET", "/", "18.18.18.18")

		span := requireBlockedStream(t, stream, mt)
		require.Equal(t, "111.222.111.222", span.Tag("http.client_ip"),
			"the client-supplied X-Forwarded-For must still decide identity outside GCP Service Extensions")
	})

	t.Run("no-monitoring-event-on-request-body-parsing-disabled", func(t *testing.T) {
		client, mt, cleanup := setup()
		defer cleanup()

		ctx := context.Background()
		stream, err := client.Process(ctx)
		require.NoError(t, err)

		end2EndStreamRequest(t, stream, "/", "PUT", map[string]string{"User-Agent": "Chromium", "Content-Type": "application/json"}, map[string]string{}, false, false, `{ "name": "<script>alert(1)</script>" }`, "")

		err = stream.CloseSend()
		require.NoError(t, err)
		_, _ = stream.Recv() // to flush the spans

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)

		// Check that no appsec event was created
		span := finished[0]
		require.NotContains(t, span.Tags(), "appsec.event")
		require.NotContains(t, span.Tags(), "_dd.appsec.json")
	})
}

func TestAppSecBodyParsingEnabled(t *testing.T) {
	t.Setenv("DD_APPSEC_RULES", "../../../internal/appsec/testdata/user_rules.json")
	t.Setenv("DD_APPSEC_WAF_TIMEOUT", "10ms")

	testutils.StartAppSec(t)

	setup := func() (envoyextproc.ExternalProcessorClient, mocktracer.Tracer, func()) {
		bodyParsingSizeLimit := 256
		rig, err := newEnvoyAppsecRig(t, EnvoyIntegration, false, &bodyParsingSizeLimit)
		require.NoError(t, err)

		mt := mocktracer.Start()

		return rig.client, mt, func() {
			rig.Close()
			mt.Stop()
		}
	}

	t.Run("monitoring-event-on-request-body", func(t *testing.T) {
		client, mt, cleanup := setup()
		defer cleanup()

		ctx := context.Background()
		stream, err := client.Process(ctx)
		require.NoError(t, err)

		end2EndStreamRequest(t, stream, "/", "GET", map[string]string{"User-Agent": "Chromium", "Content-Type": "application/json"}, map[string]string{}, false, false, `{ "payload": {"name": "<script>alert(1)</script>" } }`, "")

		err = stream.CloseSend()
		require.NoError(t, err)
		_, _ = stream.Recv() // to flush the spans

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)
		checkForAppsecEvent(t, finished, map[string]int{"custom-001": 1, "crs-941-110": 1})
	})

	t.Run("monitoring-event-on-response-headers-without-body", func(t *testing.T) {
		client, mt, cleanup := setup()
		defer cleanup()

		ctx := context.Background()
		stream, err := client.Process(ctx)
		require.NoError(t, err)

		end2EndStreamRequest(t, stream, "/", "GET", map[string]string{"User-Agent": "Chromium", "Content-Type": "application/json"}, map[string]string{"test": "match-no-block-response-header"}, false, false, "", "")

		err = stream.CloseSend()
		require.NoError(t, err)
		_, _ = stream.Recv() // to flush the spans

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)
		checkForAppsecEvent(t, finished, map[string]int{"custom-001": 1, "headers-004": 1})
	})

	t.Run("monitoring-event-on-response-headers-with-body-sent", func(t *testing.T) {
		client, mt, cleanup := setup()
		defer cleanup()

		ctx := context.Background()
		stream, err := client.Process(ctx)
		require.NoError(t, err)

		end2EndStreamRequest(t, stream, "/", "GET", map[string]string{"User-Agent": "Chromium", "Content-Type": "application/json"}, map[string]string{"test": "match-no-block-response-header"}, false, false, "", "body")

		err = stream.CloseSend()
		require.NoError(t, err)
		_, _ = stream.Recv() // to flush the spans

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)
		checkForAppsecEvent(t, finished, map[string]int{"custom-001": 1, "headers-004": 1})
	})

	t.Run("monitoring-event-on-response-headers-with-body-not-sent", func(t *testing.T) {
		client, mt, cleanup := setup()
		defer cleanup()

		ctx := context.Background()
		stream, err := client.Process(ctx)
		require.NoError(t, err)

		sendProcessingRequestHeaders(t, stream, map[string]string{"User-Agent": "Chromium", "Content-Type": "application/json"}, "GET", "/", false)
		_, err = stream.Recv()
		require.NoError(t, err)

		// Send a processing response headers with the information that it would be followed by a body, but don't send the body
		// It is mimicking a scenario where the response headers are sent and a body is present, but response body processing is disabled in the Envoy configuration
		sendProcessingResponseHeaders(t, stream, map[string]string{"test": "match-no-block-response-header", "Content-Type": "application/json"}, "200", true)
		_, err = stream.Recv()
		require.NoError(t, err)

		err = stream.CloseSend()
		require.NoError(t, err)
		_, _ = stream.Recv() // to flush the spans

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)
		checkForAppsecEvent(t, finished, map[string]int{"custom-001": 1, "headers-004": 1})
	})

	t.Run("blocking-event-on-request-body", func(t *testing.T) {
		client, mt, cleanup := setup()
		defer cleanup()

		ctx := context.Background()
		stream, err := client.Process(ctx)
		require.NoError(t, err)

		sendProcessingRequestHeaders(t, stream, map[string]string{"User-Agent": "Chromium", "Content-Type": "application/json"}, "GET", "/", true)
		res, err := stream.Recv()
		require.NoError(t, err)

		msgCount := sendProcessingRequestBodyStreamed(t, stream, []byte(`{ "name": "$globals" }`), 4)
		for i := 0; i < msgCount-1; i++ {
			res, err = stream.Recv()
			require.NoError(t, err)
		}

		res, err = stream.Recv()
		require.IsType(t, &envoyextproc.ProcessingResponse_ImmediateResponse{}, res.GetResponse())
		require.Equal(t, uint32(0), res.GetImmediateResponse().GetGrpcStatus().Status)
		require.Equal(t, envoytypes.StatusCode(403), res.GetImmediateResponse().GetStatus().Code)
		requireSetHeader(t, res.GetImmediateResponse().GetHeaders().SetHeaders, "Content-Type", "application/json")
		require.NoError(t, err)

		err = stream.CloseSend()
		require.NoError(t, err)
		_, _ = stream.Recv() // to flush the spans

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)
		checkForAppsecEvent(t, finished, map[string]int{"custom-001": 1, "crs-933-130-block": 1})

		// Check for tags
		span := finished[0]
		require.Equal(t, "true", span.Tag("appsec.event"))
		require.Equal(t, "true", span.Tag("appsec.blocked"))
	})

	t.Run("blocking-event-on-response-headers-without-body", func(t *testing.T) {
		client, mt, cleanup := setup()
		defer cleanup()

		ctx := context.Background()
		stream, err := client.Process(ctx)
		require.NoError(t, err)

		end2EndStreamRequest(t, stream, "/", "OPTION", map[string]string{"User-Agent": "Chrome"}, map[string]string{"test": "match-response-header"}, true, false, "", "")

		// Handle the immediate response
		res, err := stream.Recv()
		require.IsType(t, &envoyextproc.ProcessingResponse_ImmediateResponse{}, res.GetResponse())
		require.Equal(t, uint32(0), res.GetImmediateResponse().GetGrpcStatus().Status)
		require.Equal(t, envoytypes.StatusCode(418), res.GetImmediateResponse().GetStatus().Code) // 418 because of the rule file
		var blockBody map[string]any
		require.NoError(t, json.Unmarshal(res.GetImmediateResponse().GetBody(), &blockBody))
		require.Len(t, res.GetImmediateResponse().GetHeaders().SetHeaders, 2)
		requireSetHeader(t, res.GetImmediateResponse().GetHeaders().SetHeaders, "Content-Type", "application/json")
		require.NoError(t, err)

		err = stream.CloseSend()
		require.NoError(t, err)
		_, _ = stream.Recv() // to flush the spans

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)
		checkForAppsecEvent(t, finished, map[string]int{"headers-003": 1})

		// Check for tags
		span := finished[0]
		require.Equal(t, 1.0, span.Tag("_dd.appsec.enabled"))
		require.Equal(t, "true", span.Tag("appsec.event"))
		require.Equal(t, "true", span.Tag("appsec.blocked"))
	})

	t.Run("blocking-event-on-response-headers-with-body-sent", func(t *testing.T) {
		client, mt, cleanup := setup()
		defer cleanup()

		ctx := context.Background()
		stream, err := client.Process(ctx)
		require.NoError(t, err)

		sendProcessingRequestHeaders(t, stream, map[string]string{"User-Agent": "Chrome"}, "OPTION", "/", true)
		res, err := stream.Recv()
		require.NoError(t, err)

		msgCount := sendProcessingRequestBodyStreamed(t, stream, []byte(`{ "name": "$globals" }`), 100)
		for i := 0; i < msgCount; i++ {
			res, err = stream.Recv()
			require.NoError(t, err)
		}

		sendProcessingResponseHeaders(t, stream, map[string]string{"test": "match-response-header", "Content-type": "application/json"}, "200", true)
		res, err = stream.Recv()
		require.NoError(t, err)

		msgCount = sendProcessingResponseBodyStreamed(t, stream, []byte("body"), 100)
		for i := 0; i < msgCount-1; i++ {
			res, err = stream.Recv()
			require.NoError(t, err)
		}

		// Handle the immediate response
		res, err = stream.Recv()
		require.IsType(t, &envoyextproc.ProcessingResponse_ImmediateResponse{}, res.GetResponse())
		require.Equal(t, uint32(0), res.GetImmediateResponse().GetGrpcStatus().Status)
		require.Equal(t, envoytypes.StatusCode(418), res.GetImmediateResponse().GetStatus().Code) // 418 because of the rule file
		var blockBody map[string]any
		require.NoError(t, json.Unmarshal(res.GetImmediateResponse().GetBody(), &blockBody))
		require.Len(t, res.GetImmediateResponse().GetHeaders().SetHeaders, 2)
		requireSetHeader(t, res.GetImmediateResponse().GetHeaders().SetHeaders, "Content-Type", "application/json")
		require.NoError(t, err)

		err = stream.CloseSend()
		require.NoError(t, err)
		_, _ = stream.Recv() // to flush the spans

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)
		checkForAppsecEvent(t, finished, map[string]int{"headers-003": 1})

		// Check for tags
		span := finished[0]
		require.Equal(t, 1.0, span.Tag("_dd.appsec.enabled"))
		require.Equal(t, "true", span.Tag("appsec.event"))
		require.Equal(t, "true", span.Tag("appsec.blocked"))
	})

	t.Run("blocking-event-on-response-headers-with-truncated-body", func(t *testing.T) {
		bodySize := 2
		rig, err := newEnvoyAppsecRig(t, EnvoyIntegration, false, &bodySize)
		require.NoError(t, err)
		defer rig.Close()
		mt := mocktracer.Start()
		defer mt.Stop()

		stream, err := rig.client.Process(context.Background())
		require.NoError(t, err)
		sendProcessingRequestHeaders(t, stream, map[string]string{"User-Agent": "Chrome"}, "OPTION", "/", false)
		_, err = stream.Recv()
		require.NoError(t, err)

		sendProcessingResponseHeaders(t, stream, map[string]string{"test": "match-response-header", "Content-Type": "application/json"}, "200", true)
		_, err = stream.Recv()
		require.NoError(t, err)

		require.NoError(t, stream.Send(&envoyextproc.ProcessingRequest{
			Request: &envoyextproc.ProcessingRequest_ResponseBody{
				ResponseBody: &envoyextproc.HttpBody{Body: []byte("body")},
			},
		}))

		response, err := stream.Recv()
		require.NoError(t, err)
		require.IsType(t, &envoyextproc.ProcessingResponse_ImmediateResponse{}, response.GetResponse())
		require.Equal(t, envoytypes.StatusCode(418), response.GetImmediateResponse().GetStatus().Code)
		var blockBody map[string]any
		require.NoError(t, json.Unmarshal(response.GetImmediateResponse().GetBody(), &blockBody))
		require.NoError(t, stream.CloseSend())
		_, _ = stream.Recv()
		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)
		checkForAppsecEvent(t, finished, map[string]int{"headers-003": 1})
		require.Equal(t, "true", finished[0].Tag("appsec.blocked"))
	})

	t.Run("no-monitoring-event-on-request-body-bad-content-type", func(t *testing.T) {
		client, mt, cleanup := setup()
		defer cleanup()

		ctx := context.Background()
		stream, err := client.Process(ctx)
		require.NoError(t, err)

		end2EndStreamRequest(t, stream, "/", "PUT", map[string]string{"User-Agent": "Chromium", "Content-Type": "text/html"}, map[string]string{}, false, false, `{ "name": "<script>alert(1)</script>" }`, "")

		err = stream.CloseSend()
		require.NoError(t, err)
		_, _ = stream.Recv() // to flush the spans

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)

		span := finished[0]
		require.NotContains(t, span.Tags(), "appsec.event")
		require.NotContains(t, span.Tags(), "_dd.appsec.json")
	})

	t.Run("blocking-event-on-request-body-truncated", func(t *testing.T) {
		client, mt, cleanup := setup()
		defer cleanup()

		ctx := context.Background()
		stream, err := client.Process(ctx)
		require.NoError(t, err)

		sendProcessingRequestHeaders(t, stream, map[string]string{"User-Agent": "Chromium", "Content-Type": "application/json"}, "GET", "/", true)
		res, err := stream.Recv()
		require.NoError(t, err)

		largeText := make([]byte, 300)
		for i := range largeText {
			largeText[i] = 'x'
		}
		requestBody := fmt.Sprintf(`{ "name": "$globals", "text": "%s" }`, largeText)

		// Should block at the first chunk
		_ = sendProcessingRequestBodyStreamed(t, stream, []byte(requestBody), 300)

		res, err = stream.Recv()
		require.IsType(t, &envoyextproc.ProcessingResponse_ImmediateResponse{}, res.GetResponse())
		require.Equal(t, uint32(0), res.GetImmediateResponse().GetGrpcStatus().Status)
		require.Equal(t, envoytypes.StatusCode(403), res.GetImmediateResponse().GetStatus().Code)
		requireSetHeader(t, res.GetImmediateResponse().GetHeaders().SetHeaders, "Content-Type", "application/json")
		require.NoError(t, err)

		err = stream.CloseSend()
		require.NoError(t, err)
		_, _ = stream.Recv() // to flush the spans

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)
		checkForAppsecEvent(t, finished, map[string]int{"custom-001": 1, "crs-933-130-block": 1})

		// Check for tags
		span := finished[0]
		require.Equal(t, "true", span.Tag("appsec.event"))
		require.Equal(t, "true", span.Tag("appsec.blocked"))
	})

	t.Run("no-blocking-event-on-request-body-attack-truncated", func(t *testing.T) {
		client, mt, cleanup := setup()
		defer cleanup()

		ctx := context.Background()
		stream, err := client.Process(ctx)
		require.NoError(t, err)

		largeText := make([]byte, 300)
		for i := range largeText {
			largeText[i] = 'x'
		}
		requestBody := fmt.Sprintf(`{ "text": "%s", "name": "$globals" }`, largeText)

		end2EndStreamRequest(t, stream, "/", "PUT", map[string]string{"User-Agent": "Chromium", "Content-Type": "application/json"}, map[string]string{}, false, false, requestBody, "")

		err = stream.CloseSend()
		require.NoError(t, err)
		_, _ = stream.Recv() // to flush the spans

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)

		// Check for tags
		span := finished[0]
		require.NotContains(t, span.Tags(), "appsec.event")
		require.NotContains(t, span.Tags(), "_dd.appsec.json")
	})

	// This test is failing because the external processor is waiting for a body to run the waf on the response headers
	// This scenario only happen if the Envoy configuration doesn't allow the mode override, and so Envoy never sends the body
	/*t.Run("blocking-event-on-response-headers-with-body-not-sent", func(t *testing.T) {
		client, mt, cleanup := setup()
		defer cleanup()

		ctx := context.Background()
		stream, err := client.Process(ctx)
		require.NoError(t, err)

		sendProcessingRequestHeaders(t, stream, map[string]string{"User-Agent": "Chromium", "Content-Type": "application/json"}, "GET", "/", false)
		_, err = stream.Recv()
		require.NoError(t, err)

		// Send a processing response headers with the information that it would be followed by a body, but don't send the body
		// It is mimicking a scenario where the response headers are sent and a body is present, but response body processing is disabled in the Envoy configuration
		sendProcessingResponseHeaders(t, stream, map[string]string{"test": "match-response-header", "Content-Type": "application/json"}, "200", true)

		// Res should be an immediate response with the blocking event
		res, err := stream.Recv()
		require.IsType(t, &envoyextproc.ProcessingResponse_ImmediateResponse{}, res.GetResponse())
		require.Equal(t, uint32(0), res.GetImmediateResponse().GetGrpcStatus().Status)
		require.Equal(t, envoytypes.StatusCode(403), res.GetImmediateResponse().GetStatus().Code)
		requireSetHeader(t, res.GetImmediateResponse().GetHeaders().SetHeaders, "Content-Type", "application/json")
		require.NoError(t, err)

		err = stream.CloseSend()
		require.NoError(t, err)
		_, _ = stream.Recv() // to flush the spans

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)
		checkForAppsecEvent(t, finished, map[string]int{"custom-001": 1, "headers-003": 1})

		// Check for tags
		span := finished[0]
		require.Equal(t, "true", span.Tag("appsec.event"))
		require.Equal(t, "true", span.Tag("appsec.blocked"))
	})*/
}

func TestAppSecAPISecurityBodyParsingEnabled(t *testing.T) {
	t.Setenv("DD_APPSEC_WAF_TIMEOUT", "10ms")
	t.Setenv("_DD_APPSEC_PROXY_ENVIRONMENT", "true") // Enable API Security proxy sampler

	testutils.StartAppSec(t)

	setup := func() (envoyextproc.ExternalProcessorClient, mocktracer.Tracer, func()) {
		bodyParsingSizeLimit := 256
		rig, err := newEnvoyAppsecRig(t, EnvoyIntegration, false, &bodyParsingSizeLimit)
		require.NoError(t, err)

		mt := mocktracer.Start()

		return rig.client, mt, func() {
			rig.Close()
			mt.Stop()
		}
	}

	t.Run("only-headers-schema-returned", func(t *testing.T) {
		client, mt, cleanup := setup()
		defer cleanup()

		ctx := context.Background()
		stream, err := client.Process(ctx)
		require.NoError(t, err)

		end2EndStreamRequest(t, stream, "/", "GET", map[string]string{"User-Agent": "Chromium"}, map[string]string{"Content-Type": "text/html"}, false, false, "", "")

		err = stream.CloseSend()
		require.NoError(t, err)
		_, _ = stream.Recv() // to flush the spans

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)

		// Check for api security schema
		span := finished[0]
		require.Equal(t, `[{"host":[[[8]],{"len":1}],"user-agent":[[[8]],{"len":1}]}]`, span.Tag("_dd.appsec.s.req.headers"))
		require.Nil(t, span.Tag("_dd.appsec.s.req.body"))
		require.Equal(t, `[{"content-type":[[[8]],{"len":1}]}]`, span.Tag("_dd.appsec.s.res.headers"))
		require.Nil(t, span.Tag("_dd.appsec.s.res.body"))
	})

	t.Run("headers-and-req-body-schema-returned", func(t *testing.T) {
		client, mt, cleanup := setup()
		defer cleanup()

		ctx := context.Background()
		stream, err := client.Process(ctx)
		require.NoError(t, err)

		end2EndStreamRequest(t, stream, "/", "GET", map[string]string{"User-Agent": "Chromium", "Content-Type": "application/json"}, map[string]string{"Content-Type": "text/html"}, false, false, `{"hello_request_body":"world"}`, "")

		err = stream.CloseSend()
		require.NoError(t, err)
		_, _ = stream.Recv() // to flush the spans

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)

		// Check for api security schema
		span := finished[0]
		require.Equal(t, `[{"content-type":[[[8]],{"len":1}],"host":[[[8]],{"len":1}],"user-agent":[[[8]],{"len":1}]}]`, span.Tag("_dd.appsec.s.req.headers"))
		require.Equal(t, `[{"hello_request_body":[8]}]`, span.Tag("_dd.appsec.s.req.body"))
		require.Equal(t, `[{"content-type":[[[8]],{"len":1}]}]`, span.Tag("_dd.appsec.s.res.headers"))
		require.Nil(t, span.Tag("_dd.appsec.s.res.body"))
	})

	t.Run("headers-and-res-body-schema-returned", func(t *testing.T) {
		client, mt, cleanup := setup()
		defer cleanup()

		ctx := context.Background()
		stream, err := client.Process(ctx)
		require.NoError(t, err)

		end2EndStreamRequest(t, stream, "/", "GET", map[string]string{"User-Agent": "Chromium"}, map[string]string{"Content-Type": "application/json"}, false, false, "", `{"hello_response_body": "world"}`)

		err = stream.CloseSend()
		require.NoError(t, err)
		_, _ = stream.Recv() // to flush the spans

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)

		// Check for api security schema
		span := finished[0]
		require.Equal(t, `[{"host":[[[8]],{"len":1}],"user-agent":[[[8]],{"len":1}]}]`, span.Tag("_dd.appsec.s.req.headers"))
		require.Nil(t, span.Tag("_dd.appsec.s.req.body"))
		require.Equal(t, `[{"content-type":[[[8]],{"len":1}]}]`, span.Tag("_dd.appsec.s.res.headers"))
		require.Equal(t, `[{"hello_response_body":[8]}]`, span.Tag("_dd.appsec.s.res.body"))
	})

	t.Run("all-schema-returned", func(t *testing.T) {
		client, mt, cleanup := setup()
		defer cleanup()

		ctx := context.Background()
		stream, err := client.Process(ctx)
		require.NoError(t, err)

		end2EndStreamRequest(t, stream, "/", "GET", map[string]string{"User-Agent": "Chromium", "Content-Type": "application/json"}, map[string]string{"Content-Type": "application/json"}, false, false, `{"hello_request_body":"world"}`, `{"hello_response_body": "world"}`)

		err = stream.CloseSend()
		require.NoError(t, err)
		_, _ = stream.Recv() // to flush the spans

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)

		// Check for api security schema
		span := finished[0]
		require.Equal(t, `[{"content-type":[[[8]],{"len":1}],"host":[[[8]],{"len":1}],"user-agent":[[[8]],{"len":1}]}]`, span.Tag("_dd.appsec.s.req.headers"))
		require.Equal(t, `[{"hello_request_body":[8]}]`, span.Tag("_dd.appsec.s.req.body"))
		require.Equal(t, `[{"content-type":[[[8]],{"len":1}]}]`, span.Tag("_dd.appsec.s.res.headers"))
		require.Equal(t, `[{"hello_response_body":[8]}]`, span.Tag("_dd.appsec.s.res.body"))
	})
}

func TestAppSecBodyParsingActivation(t *testing.T) {
	t.Setenv("DD_APPSEC_RULES", "../../../internal/appsec/testdata/user_rules.json")
	t.Setenv("DD_APPSEC_WAF_TIMEOUT", "10ms")

	testutils.StartAppSec(t)

	setup := func(integration Integration, bodyParsingSizeLimit *int) (envoyextproc.ExternalProcessorClient, mocktracer.Tracer, func()) {
		rig, err := newEnvoyAppsecRig(t, integration, false, bodyParsingSizeLimit)
		require.NoError(t, err)

		mt := mocktracer.Start()

		return rig.client, mt, func() {
			rig.Close()
			mt.Stop()
		}
	}

	// Body parsing disabled by default on GCP Service Extension
	t.Run("default-gcp-se-no-monitoring-event-on-request-body-parsing", func(t *testing.T) {
		client, mt, cleanup := setup(GCPServiceExtensionIntegration, nil)
		defer cleanup()

		ctx := context.Background()
		stream, err := client.Process(ctx)
		require.NoError(t, err)

		end2EndStreamRequest(t, stream, "/", "PUT", map[string]string{"User-Agent": "Chromium", "Content-Type": "application/json"}, map[string]string{}, false, false, `{ "name": "<script>alert(1)</script>" }`, "")

		err = stream.CloseSend()
		require.NoError(t, err)
		_, _ = stream.Recv() // to flush the spans

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)

		// Check that no appsec event was created
		span := finished[0]
		require.NotContains(t, span.Tags(), "appsec.event")
		require.NotContains(t, span.Tags(), "_dd.appsec.json")
	})

	t.Run("value_set_zero-gcp-se-no-monitoring-event-on-request-body-parsing", func(t *testing.T) {
		bodySize := 0
		client, mt, cleanup := setup(GCPServiceExtensionIntegration, &bodySize)
		defer cleanup()

		ctx := context.Background()
		stream, err := client.Process(ctx)
		require.NoError(t, err)

		end2EndStreamRequest(t, stream, "/", "PUT", map[string]string{"User-Agent": "Chromium", "Content-Type": "application/json"}, map[string]string{}, false, false, `{ "name": "<script>alert(1)</script>" }`, "")

		err = stream.CloseSend()
		require.NoError(t, err)
		_, _ = stream.Recv() // to flush the spans

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)

		// Check that no appsec event was created
		span := finished[0]
		require.NotContains(t, span.Tags(), "appsec.event")
		require.NotContains(t, span.Tags(), "_dd.appsec.json")
	})

	t.Run("value_set_256-gcp-se-monitoring-event-on-request-body-parsing", func(t *testing.T) {
		bodySize := 256
		client, mt, cleanup := setup(GCPServiceExtensionIntegration, &bodySize)
		defer cleanup()

		ctx := context.Background()
		stream, err := client.Process(ctx)
		require.NoError(t, err)

		end2EndStreamRequest(t, stream, "/", "PUT", map[string]string{"User-Agent": "Chromium", "Content-Type": "application/json"}, map[string]string{}, false, false, `{ "name": "<script>alert(1)</script>" }`, "")

		err = stream.CloseSend()
		require.NoError(t, err)
		_, _ = stream.Recv() // to flush the spans

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)

		// Check that no appsec event was created
		span := finished[0]
		require.Contains(t, span.Tags(), "appsec.event")
		require.Contains(t, span.Tags(), "_dd.appsec.json")
	})

	t.Run("default-code-envoy-monitoring-event-on-request-body-parsing", func(t *testing.T) {
		client, mt, cleanup := setup(EnvoyIntegration, nil)
		defer cleanup()

		ctx := context.Background()
		stream, err := client.Process(ctx)
		require.NoError(t, err)

		end2EndStreamRequest(t, stream, "/", "PUT", map[string]string{"User-Agent": "Chromium", "Content-Type": "application/json"}, map[string]string{}, false, false, `{ "name": "<script>alert(1)</script>" }`, "")

		err = stream.CloseSend()
		require.NoError(t, err)
		_, _ = stream.Recv() // to flush the spans

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)

		// Check that no appsec event was created
		span := finished[0]
		require.Contains(t, span.Tags(), "appsec.event")
		require.Contains(t, span.Tags(), "_dd.appsec.json")
	})

	t.Run("default-metadata-envoy-monitoring-event-on-request-body-parsing", func(t *testing.T) {
		client, mt, cleanup := setup(GCPServiceExtensionIntegration, nil)
		defer cleanup()

		// Set the metadata for an envoy request
		md := metadata.New(map[string]string{
			"x-datadog-envoy-integration": "1",
		})
		ctx := metadata.NewOutgoingContext(context.Background(), md)

		stream, err := client.Process(ctx)
		require.NoError(t, err)

		end2EndStreamRequest(t, stream, "/", "PUT", map[string]string{"User-Agent": "Chromium", "Content-Type": "application/json"}, map[string]string{}, false, false, `{ "name": "<script>alert(1)</script>" }`, "")

		err = stream.CloseSend()
		require.NoError(t, err)
		_, _ = stream.Recv() // to flush the spans

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)

		// Check that no appsec event was created
		span := finished[0]
		require.Contains(t, span.Tags(), "appsec.event")
		require.Contains(t, span.Tags(), "_dd.appsec.json")
	})

	t.Run("value_set_zero-headers-envoy-no-monitoring-event-on-request-body-parsing", func(t *testing.T) {
		bodySize := 0
		client, mt, cleanup := setup(GCPServiceExtensionIntegration, &bodySize)
		defer cleanup()

		// Set the metadata for an envoy request
		md := metadata.New(map[string]string{
			"x-datadog-envoy-integration": "1",
		})
		ctx := metadata.NewOutgoingContext(context.Background(), md)

		stream, err := client.Process(ctx)
		require.NoError(t, err)

		end2EndStreamRequest(t, stream, "/", "PUT", map[string]string{"User-Agent": "Chromium", "Content-Type": "application/json"}, map[string]string{}, false, false, `{ "name": "<script>alert(1)</script>" }`, "")

		err = stream.CloseSend()
		require.NoError(t, err)
		_, _ = stream.Recv() // to flush the spans

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)

		// Check that no appsec event was created
		span := finished[0]
		require.NotContains(t, span.Tags(), "appsec.event")
		require.NotContains(t, span.Tags(), "_dd.appsec.json")
	})
}

func TestResponseBodyEndOfStreamIsAcknowledged(t *testing.T) {
	t.Setenv("DD_APPSEC_RULES", "../../../internal/appsec/testdata/user_rules.json")
	t.Setenv("DD_APPSEC_WAF_TIMEOUT", "10ms")
	testutils.StartAppSec(t)

	// Given
	bodySize := 256
	rig, err := newEnvoyAppsecRig(t, GCPServiceExtensionIntegration, false, &bodySize)
	require.NoError(t, err)
	defer rig.Close()
	mt := mocktracer.Start()
	defer mt.Stop()

	stream, err := rig.client.Process(context.Background())
	require.NoError(t, err)
	sendProcessingRequestHeaders(t, stream, nil, "GET", "/", false)
	_, err = stream.Recv()
	require.NoError(t, err)
	sendProcessingResponseHeaders(t, stream, map[string]string{"Content-Type": "application/json"}, "200", true)
	_, err = stream.Recv()
	require.NoError(t, err)

	// When
	err = stream.Send(&envoyextproc.ProcessingRequest{
		Request: &envoyextproc.ProcessingRequest_ResponseBody{
			ResponseBody: &envoyextproc.HttpBody{Body: []byte("{}"), EndOfStream: true},
		},
	})
	require.NoError(t, err)

	// Then
	response, err := stream.Recv()
	require.NoError(t, err)
	require.IsType(t, &envoyextproc.ProcessingResponse_ResponseBody{}, response.GetResponse())
	require.Equal(t, envoyextproc.CommonResponse_CONTINUE, response.GetResponseBody().GetResponse().GetStatus())

	response, err = stream.Recv()
	require.Nil(t, response)
	require.ErrorIs(t, err, io.EOF)
	require.Len(t, mt.FinishedSpans(), 1)
}

func TestResponseBodyTruncationIsAcknowledgedUntilEndOfStream(t *testing.T) {
	t.Setenv("DD_APPSEC_RULES", "../../../internal/appsec/testdata/user_rules.json")
	t.Setenv("DD_APPSEC_WAF_TIMEOUT", "10ms")
	testutils.StartAppSec(t)

	// Given
	bodySize := 2
	rig, err := newEnvoyAppsecRig(t, GCPServiceExtensionIntegration, false, &bodySize)
	require.NoError(t, err)
	defer rig.Close()
	mt := mocktracer.Start()
	defer mt.Stop()

	stream, err := rig.client.Process(context.Background())
	require.NoError(t, err)
	sendProcessingRequestHeaders(t, stream, nil, "GET", "/", false)
	_, err = stream.Recv()
	require.NoError(t, err)
	sendProcessingResponseHeaders(t, stream, map[string]string{"Content-Type": "application/json"}, "200", true)
	_, err = stream.Recv()
	require.NoError(t, err)

	assertContinue := func(body []byte, endOfStream bool) {
		t.Helper()
		require.NoError(t, stream.Send(&envoyextproc.ProcessingRequest{
			Request: &envoyextproc.ProcessingRequest_ResponseBody{
				ResponseBody: &envoyextproc.HttpBody{Body: body, EndOfStream: endOfStream},
			},
		}))
		response, recvErr := stream.Recv()
		require.NoError(t, recvErr)
		require.IsType(t, &envoyextproc.ProcessingResponse_ResponseBody{}, response.GetResponse())
		require.Equal(t, envoyextproc.CommonResponse_CONTINUE, response.GetResponseBody().GetResponse().GetStatus())
	}

	// When / Then
	assertContinue([]byte("too large"), false)
	assertContinue([]byte("ignored"), false)
	assertContinue(nil, true)

	response, err := stream.Recv()
	require.Nil(t, response)
	require.ErrorIs(t, err, io.EOF)
	require.Len(t, mt.FinishedSpans(), 1)
}

// Self-managed Envoy accepts a clean stream close as "processing is done, carry on", so
// there is no reason to keep acknowledging the tail of an oversized body: doing so would
// hold every remaining chunk for one callout round trip.
func TestResponseBodyTruncationClosesStreamEarlyOnSelfManagedEnvoy(t *testing.T) {
	t.Setenv("DD_APPSEC_RULES", "../../../internal/appsec/testdata/user_rules.json")
	t.Setenv("DD_APPSEC_WAF_TIMEOUT", "10ms")
	testutils.StartAppSec(t)

	// Given
	bodySize := 2
	rig, err := newEnvoyAppsecRig(t, EnvoyIntegration, false, &bodySize)
	require.NoError(t, err)
	defer rig.Close()
	mt := mocktracer.Start()
	defer mt.Stop()

	// A regression here leaves the stream open waiting for an end-of-stream chunk that this
	// test never sends, so bound the stream to fail instead of hanging.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	stream, err := rig.client.Process(ctx)
	require.NoError(t, err)
	sendProcessingRequestHeaders(t, stream, nil, "GET", "/", false)
	_, err = stream.Recv()
	require.NoError(t, err)
	sendProcessingResponseHeaders(t, stream, map[string]string{"Content-Type": "application/json"}, "200", true)
	_, err = stream.Recv()
	require.NoError(t, err)

	// When: a single chunk overflows the parsing limit, so analysis completes before EOS
	err = stream.Send(&envoyextproc.ProcessingRequest{
		Request: &envoyextproc.ProcessingRequest_ResponseBody{
			ResponseBody: &envoyextproc.HttpBody{Body: []byte("too large")},
		},
	})
	require.NoError(t, err)

	// Then: that message is still acknowledged, but the stream ends right after it
	response, err := stream.Recv()
	require.NoError(t, err)
	require.IsType(t, &envoyextproc.ProcessingResponse_ResponseBody{}, response.GetResponse())
	require.Equal(t, envoyextproc.CommonResponse_CONTINUE, response.GetResponseBody().GetResponse().GetStatus())

	response, err = stream.Recv()
	require.Nil(t, response)
	require.ErrorIs(t, err, io.EOF, "the stream must close right after the truncation acknowledgement")
	require.Len(t, mt.FinishedSpans(), 1)
}

// The published callout container reports GCPServiceExtensionIntegration for every TCP
// deployment, so a self-managed Envoy is only distinguishable from the per-request
// integration header. Resolving the acknowledgement policy from the static config value
// would keep draining here.
func TestResponseBodyTruncationClosesStreamEarlyWhenEnvoyIsIdentifiedByHeader(t *testing.T) {
	t.Setenv("DD_APPSEC_RULES", "../../../internal/appsec/testdata/user_rules.json")
	t.Setenv("DD_APPSEC_WAF_TIMEOUT", "10ms")
	testutils.StartAppSec(t)

	// Given a processor configured exactly as the container configures it over TCP
	bodySize := 2
	rig, err := newEnvoyAppsecRig(t, GCPServiceExtensionIntegration, false, &bodySize)
	require.NoError(t, err)
	defer rig.Close()
	mt := mocktracer.Start()
	defer mt.Stop()

	// ...but where the request identifies the gateway as self-managed Envoy
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ctx = metadata.NewOutgoingContext(ctx, metadata.Pairs(datadogEnvoyIntegrationHeader, "1"))

	stream, err := rig.client.Process(ctx)
	require.NoError(t, err)
	sendProcessingRequestHeaders(t, stream, nil, "GET", "/", false)
	_, err = stream.Recv()
	require.NoError(t, err)
	sendProcessingResponseHeaders(t, stream, map[string]string{"Content-Type": "application/json"}, "200", true)
	_, err = stream.Recv()
	require.NoError(t, err)

	// When a single chunk overflows the parsing limit
	err = stream.Send(&envoyextproc.ProcessingRequest{
		Request: &envoyextproc.ProcessingRequest_ResponseBody{
			ResponseBody: &envoyextproc.HttpBody{Body: []byte("too large")},
		},
	})
	require.NoError(t, err)

	// Then the stream closes early despite the GCP-defaulted Integration
	response, err := stream.Recv()
	require.NoError(t, err)
	require.Equal(t, envoyextproc.CommonResponse_CONTINUE, response.GetResponseBody().GetResponse().GetStatus())

	response, err = stream.Recv()
	require.Nil(t, response)
	require.ErrorIs(t, err, io.EOF, "the header-identified Envoy must get the early close")
	require.Len(t, mt.FinishedSpans(), 1)
}

func TestGeneratedSpan(t *testing.T) {
	setup := func() (envoyextproc.ExternalProcessorClient, mocktracer.Tracer, func()) {
		rig, err := newEnvoyAppsecRig(t, EnvoyIntegration, false, nil)
		require.NoError(t, err)

		mt := mocktracer.Start()

		return rig.client, mt, func() {
			rig.Close()
			mt.Stop()
		}
	}

	t.Run("request-span", func(t *testing.T) {
		client, mt, cleanup := setup()
		defer cleanup()

		ctx := context.Background()
		stream, err := client.Process(ctx)
		require.NoError(t, err)

		end2EndStreamRequest(t, stream, "/../../../resource-span/.?id=test", "GET", map[string]string{"user-agent": "Mistake Not...", "test-key": "test-value"}, map[string]string{"response-test-key": "response-test-value"}, false, false, "", "body")

		err = stream.CloseSend()
		require.NoError(t, err)
		_, _ = stream.Recv() // to flush the spans

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)

		// Check for tags
		span := finished[0]
		require.Equal(t, "http.request", span.OperationName())
		require.Equal(t, "https://datadoghq.com/../../../resource-span/.?id=test", span.Tag("http.url"))
		require.Equal(t, "GET", span.Tag("http.method"))
		require.Equal(t, "datadoghq.com", span.Tag("http.host"))
		require.Equal(t, "GET /resource-span", span.Tag("resource.name"))
		require.Equal(t, "server", span.Tag("span.kind"))
		require.Equal(t, "Mistake Not...", span.Tag("http.useragent"))
		require.Equal(t, "envoy", span.Tag("component"))
	})

	t.Run("request-span-resource", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			appsec   bool
			renaming string // DD_TRACE_RESOURCE_RENAMING_ENABLED, unset when empty
			path     string
			resource string
			endpoint string
		}{
			{
				name:     "appsec started, renaming unset",
				appsec:   true,
				path:     "/api/users/12345/orders/550e8400-e29b-41d4-a716-446655440000?id=test",
				resource: "GET /api/users/{param:int}/orders/{param:hex_id}",
				endpoint: "/api/users/{param:int}/orders/{param:hex_id}",
			},
			{
				name:     "appsec started, renaming disabled",
				appsec:   true,
				renaming: "false",
				path:     "/api/users/12345/orders/550e8400-e29b-41d4-a716-446655440000?id=test",
				resource: "GET /api/users/12345/orders/550e8400-e29b-41d4-a716-446655440000",
			},
			{
				name:     "renaming enabled, dot segments",
				renaming: "true",
				path:     "/catalog/./items/12345",
				resource: "GET /catalog/items/{param:int}",
				endpoint: "/catalog/items/{param:int}",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// Registered before t.Setenv so it runs after the environment is restored.
				t.Cleanup(httptrace.ResetCfg)
				t.Setenv("DD_APPSEC_ENABLED", "")
				t.Setenv("DD_TRACE_RESOURCE_RENAMING_ENABLED", tc.renaming)
				if tc.renaming == "" {
					require.NoError(t, os.Unsetenv("DD_TRACE_RESOURCE_RENAMING_ENABLED"))
				}
				httptrace.ResetCfg()
				if tc.appsec {
					testutils.StartAppSec(t)
				}

				client, mt, cleanup := setup()
				defer cleanup()

				stream, err := client.Process(context.Background())
				require.NoError(t, err)

				end2EndStreamRequest(t, stream, tc.path, "GET", map[string]string{"user-agent": "test-agent"}, map[string]string{"response-test-key": "response-test-value"}, false, false, "", "body")

				err = stream.CloseSend()
				require.NoError(t, err)
				_, _ = stream.Recv() // to flush the spans

				finished := mt.FinishedSpans()
				require.Len(t, finished, 1)

				span := finished[0]
				require.Equal(t, tc.resource, span.Tag("resource.name"))
				if tc.endpoint == "" {
					require.Nil(t, span.Tag("http.endpoint"))
				} else {
					require.Equal(t, tc.endpoint, span.Tag("http.endpoint"))
				}
			})
		}
	})

	t.Run("span-with-injected-context", func(t *testing.T) {
		client, mt, cleanup := setup()
		defer cleanup()

		ctx := context.Background()

		// add metadata to the context
		ctx = metadata.AppendToOutgoingContext(ctx,
			"x-datadog-trace-id", "12345",
			"x-datadog-parent-id", "67890",
		)

		stream, err := client.Process(ctx)
		require.NoError(t, err)

		end2EndStreamRequest(t, stream, "/../../../resource-span/.?id=test", "GET", map[string]string{"user-agent": "Mistake Not...", "test-key": "test-value"}, map[string]string{"response-test-key": "response-test-value"}, false, false, "", "body")

		err = stream.CloseSend()
		require.NoError(t, err)
		_, _ = stream.Recv() // to flush the spans

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)

		// Check for tags
		span := finished[0]
		require.Equal(t, "http.request", span.OperationName())
		require.Equal(t, "https://datadoghq.com/../../../resource-span/.?id=test", span.Tag("http.url"))
		require.Equal(t, "GET", span.Tag("http.method"))
		require.Equal(t, "datadoghq.com", span.Tag("http.host"))
		require.Equal(t, "GET /resource-span", span.Tag("resource.name"))
		require.Equal(t, "server", span.Tag("span.kind"))
		require.Equal(t, "Mistake Not...", span.Tag("http.useragent"))
		require.Equal(t, "envoy", span.Tag("component"))

		// Check for trace context
		require.Equal(t, "00000000000000000000000000003039", span.Context().TraceID())
		require.Equal(t, uint64(67890), span.ParentID())
	})
}

func TestMalformedEnvoyProcessing(t *testing.T) {
	testutils.StartAppSec(t)
	if !instr.AppSecEnabled() {
		t.Skip("appsec disabled")
	}

	setup := func() (envoyextproc.ExternalProcessorClient, mocktracer.Tracer, func()) {
		rig, err := newEnvoyAppsecRig(t, EnvoyIntegration, false, nil)
		require.NoError(t, err)

		mt := mocktracer.Start()

		return rig.client, mt, func() {
			rig.Close()
			mt.Stop()
		}
	}

	t.Run("response-received-without-request", func(t *testing.T) {
		client, mt, cleanup := setup()
		defer cleanup()

		ctx := context.Background()
		stream, err := client.Process(ctx)
		require.NoError(t, err)

		sendProcessingResponseHeaders(t, stream, map[string]string{}, "400", false)

		_, err = stream.Recv()
		require.Error(t, err)
		_, _ = stream.Recv()

		// No span created, the request is invalid.
		// span couldn't be created without request data
		finished := mt.FinishedSpans()
		require.Len(t, finished, 0)
	})

	t.Run("unknown-url-escape-sequence-one", func(t *testing.T) {
		client, mt, cleanup := setup()
		defer cleanup()

		ctx := context.Background()
		stream, err := client.Process(ctx)
		require.NoError(t, err)

		end2EndStreamRequest(t, stream, "/%u002e/resource", "GET", nil, nil, false, false, "", "")

		_, err = stream.Recv()
		require.Error(t, err)
		_, _ = stream.Recv()

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)
	})

	t.Run("unknown-url-escape-sequence-six", func(t *testing.T) {
		client, mt, cleanup := setup()
		defer cleanup()

		ctx := context.Background()
		stream, err := client.Process(ctx)
		require.NoError(t, err)

		sendProcessingRequestHeaders(t, stream, nil, "GET", "/%u002e/%ZZ/%tt/%uuuu/%uwu/%%", false)

		_, err = stream.Recv()
		require.Error(t, err)
		_, _ = stream.Recv()

		finished := mt.FinishedSpans()
		require.Len(t, finished, 0)
	})
}

func TestAppSecComponentName(t *testing.T) {
	testutils.StartAppSec(t)
	if !instr.AppSecEnabled() {
		t.Skip("appsec disabled")
	}

	setup := func(integration Integration) (envoyextproc.ExternalProcessorClient, mocktracer.Tracer, func()) {
		rig, err := newEnvoyAppsecRig(t, integration, false, nil)
		require.NoError(t, err)

		mt := mocktracer.Start()

		return rig.client, mt, func() {
			rig.Close()
			mt.Stop()
		}
	}

	t.Run("gcp-se-component-enabled-via-code-config", func(t *testing.T) {
		client, mt, cleanup := setup(GCPServiceExtensionIntegration)
		defer cleanup()

		ctx := context.Background()
		stream, err := client.Process(ctx)
		require.NoError(t, err)

		end2EndStreamRequest(t, stream, "/", "GET", map[string]string{}, map[string]string{}, false, false, "", "")

		err = stream.CloseSend()
		require.NoError(t, err)
		_, _ = stream.Recv() // to flush the spans

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)

		// Check for component tag
		span := finished[0]
		require.Equal(t, "gcp-service-extension", span.Tag("component"))
	})

	t.Run("invalid-integration-default-gcp-se-component-via-code-config", func(t *testing.T) {
		client, mt, cleanup := setup(9999)
		defer cleanup()

		ctx := context.Background()
		stream, err := client.Process(ctx)
		require.NoError(t, err)

		end2EndStreamRequest(t, stream, "/", "GET", map[string]string{}, map[string]string{}, false, false, "", "")

		err = stream.CloseSend()
		require.NoError(t, err)
		_, _ = stream.Recv() // to flush the spans

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)

		// Check for component tag
		span := finished[0]
		require.Equal(t, "gcp-service-extension", span.Tag("component"))
	})

	t.Run("envoy-enabled-via-code-config", func(t *testing.T) {
		client, mt, cleanup := setup(EnvoyIntegration)
		defer cleanup()

		ctx := context.Background()
		stream, err := client.Process(ctx)
		require.NoError(t, err)

		end2EndStreamRequest(t, stream, "/", "GET", map[string]string{}, map[string]string{}, false, false, "", "")

		err = stream.CloseSend()
		require.NoError(t, err)
		_, _ = stream.Recv() // to flush the spans

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)

		// Check for component tag
		span := finished[0]
		require.Equal(t, "envoy", span.Tag("component"))
	})

	t.Run("envoy-enabled-via-injected-header", func(t *testing.T) {
		client, mt, cleanup := setup(GCPServiceExtensionIntegration)
		defer cleanup()

		md := metadata.New(map[string]string{
			"x-datadog-envoy-integration": "1",
		})
		ctx := metadata.NewOutgoingContext(context.Background(), md)

		stream, err := client.Process(ctx)
		require.NoError(t, err)

		end2EndStreamRequest(t, stream, "/", "GET", map[string]string{}, map[string]string{}, false, false, "", "")

		err = stream.CloseSend()
		require.NoError(t, err)
		_, _ = stream.Recv() // to flush the spans

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)

		// Check for component tag
		span := finished[0]
		require.Equal(t, "envoy", span.Tag("component"))
	})

	t.Run("istio-enabled-via-injected-header", func(t *testing.T) {
		client, mt, cleanup := setup(GCPServiceExtensionIntegration)
		defer cleanup()

		md := metadata.New(map[string]string{
			"x-datadog-istio-integration": "1",
		})
		ctx := metadata.NewOutgoingContext(context.Background(), md)

		stream, err := client.Process(ctx)
		require.NoError(t, err)

		end2EndStreamRequest(t, stream, "/", "GET", map[string]string{}, map[string]string{}, false, false, "", "")

		err = stream.CloseSend()
		require.NoError(t, err)
		_, _ = stream.Recv() // to flush the spans

		finished := mt.FinishedSpans()
		require.Len(t, finished, 1)

		// Check for component tag
		span := finished[0]
		require.Equal(t, "istio", span.Tag("component"))
	})
}

func newEnvoyAppsecRig(t *testing.T, integration Integration, blockingUnavailable bool, bodyParsingSizeLimit *int) (*envoyAppsecRig, error) {
	t.Helper()

	server := grpc.NewServer()
	fixtureServer := new(envoyFixtureServer)

	if blockingUnavailable {
		_ = os.Setenv("_DD_APPSEC_BLOCKING_UNAVAILABLE", "true")
	}

	var appsecSrv envoyextproc.ExternalProcessorServer
	appsecSrv = AppsecEnvoyExternalProcessorServer(fixtureServer, AppsecEnvoyConfig{
		Integration:            integration,
		TrustGCLBXForwardedFor: integration == GCPServiceExtensionIntegration,
		BlockingUnavailable:    blockingUnavailable,
		BodyParsingSizeLimit:   bodyParsingSizeLimit,
	})

	envoyextproc.RegisterExternalProcessorServer(server, appsecSrv)

	li, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	_, port, _ := net.SplitHostPort(li.Addr().String())
	// start our test fixtureServer.
	go func() {
		if server.Serve(li) != nil {
			t.Errorf("error serving: %s", err)
		}
	}()

	opts := []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}
	conn, err := grpc.NewClient(li.Addr().String(), opts...)
	if err != nil {
		return nil, fmt.Errorf("error dialing: %s", err)
	}
	return &envoyAppsecRig{
		fixtureServer: fixtureServer,
		listener:      li,
		port:          port,
		server:        server,
		conn:          conn,
		client:        envoyextproc.NewExternalProcessorClient(conn),
	}, err
}

// rig contains all servers and connections we'd need for a grpc integration test
type envoyAppsecRig struct {
	fixtureServer *envoyFixtureServer
	server        *grpc.Server
	port          string
	listener      net.Listener
	conn          *grpc.ClientConn
	client        envoyextproc.ExternalProcessorClient
}

func (r *envoyAppsecRig) Close() {
	r.server.Stop()
	_ = r.conn.Close()
}

type envoyFixtureServer struct {
	envoyextproc.ExternalProcessorServer
}

// Helper functions

func sendProcessingRequestHeaders(t *testing.T, stream envoyextproc.ExternalProcessor_ProcessClient, headers map[string]string, method string, path string, hasBody bool) {
	t.Helper()

	err := stream.Send(&envoyextproc.ProcessingRequest{
		Request: &envoyextproc.ProcessingRequest_RequestHeaders{
			RequestHeaders: &envoyextproc.HttpHeaders{
				Headers:     makeRequestHeaders(t, headers, method, path),
				EndOfStream: !hasBody,
			},
		},
	})
	require.NoError(t, err)
}

// sendProcessingRequestBodyStreamed sends the request body in chunks to simulate streaming
// Returns the total number of message chunks sent.
func sendProcessingRequestBodyStreamed(t *testing.T, stream envoyextproc.ExternalProcessor_ProcessClient, body []byte, chunkSize int) int {
	t.Helper()
	messagesCount := 0

	for i := 0; i < len(body); i += chunkSize {
		end := i + chunkSize
		if end > len(body) {
			end = len(body)
		}

		err := stream.Send(&envoyextproc.ProcessingRequest{
			Request: &envoyextproc.ProcessingRequest_RequestBody{
				RequestBody: &envoyextproc.HttpBody{
					Body: body[i:end],
				},
			},
		})
		require.NoError(t, err)
		messagesCount++
	}

	// Send a chunk of 0 bytes with EndOfStream set to true to indicate the end of the body
	err := stream.Send(&envoyextproc.ProcessingRequest{
		Request: &envoyextproc.ProcessingRequest_RequestBody{
			RequestBody: &envoyextproc.HttpBody{
				Body:        []byte{},
				EndOfStream: true,
			},
		},
	})
	require.NoError(t, err)
	messagesCount++

	return messagesCount
}

func sendProcessingRequestTrailers(t *testing.T, stream envoyextproc.ExternalProcessor_ProcessClient, trailers map[string]string) {
	t.Helper()

	trailerHeaders := &v3.HeaderMap{}
	for k, v := range trailers {
		trailerHeaders.Headers = append(trailerHeaders.Headers, &v3.HeaderValue{Key: k, RawValue: []byte(v)})
	}

	err := stream.Send(&envoyextproc.ProcessingRequest{
		Request: &envoyextproc.ProcessingRequest_RequestTrailers{
			RequestTrailers: &envoyextproc.HttpTrailers{
				Trailers: trailerHeaders,
			},
		},
	})
	require.NoError(t, err)
}

func sendProcessingResponseHeaders(t *testing.T, stream envoyextproc.ExternalProcessor_ProcessClient, headers map[string]string, status string, hasBody bool) {
	t.Helper()
	err := stream.Send(&envoyextproc.ProcessingRequest{
		Request: &envoyextproc.ProcessingRequest_ResponseHeaders{
			ResponseHeaders: &envoyextproc.HttpHeaders{
				Headers:     makeResponseHeaders(t, headers, status),
				EndOfStream: !hasBody,
			},
		},
	})
	require.NoError(t, err)
}

// sendProcessingResponseBodyStreamed sends the response body in chunks to the stream.
// Returns the total number of message chunks sent.
func sendProcessingResponseBodyStreamed(t *testing.T, stream envoyextproc.ExternalProcessor_ProcessClient, body []byte, chunkSize int) int {
	t.Helper()
	messagesCount := 0

	for i := 0; i < len(body); i += chunkSize {
		end := i + chunkSize
		if end > len(body) {
			end = len(body)
		}

		err := stream.Send(&envoyextproc.ProcessingRequest{
			Request: &envoyextproc.ProcessingRequest_ResponseBody{
				ResponseBody: &envoyextproc.HttpBody{
					Body: body[i:end],
				},
			},
		})
		require.NoError(t, err)
		messagesCount++
	}

	// Send a chunk of 0 bytes with EndOfStream set to true to indicate the end of the body
	err := stream.Send(&envoyextproc.ProcessingRequest{
		Request: &envoyextproc.ProcessingRequest_ResponseBody{
			ResponseBody: &envoyextproc.HttpBody{
				Body:        []byte{},
				EndOfStream: true,
			},
		},
	})
	require.NoError(t, err)
	messagesCount++

	return messagesCount
}

func end2EndStreamRequest(t *testing.T, stream envoyextproc.ExternalProcessor_ProcessClient, path string, method string, requestHeaders map[string]string, responseHeaders map[string]string, blockOnResponseHeaders bool, blockOnResponseBody bool, requestBody string, responseBody string) {
	t.Helper()

	// First part: request
	// 1- Send the headers
	sendProcessingRequestHeaders(t, stream, requestHeaders, method, path, len(requestBody) != 0)

	res, err := stream.Recv()
	require.NoError(t, err)
	require.IsType(t, &envoyextproc.ProcessingResponse_RequestHeaders{}, res.GetResponse())
	require.Equal(t, envoyextproc.CommonResponse_CONTINUE, res.GetRequestHeaders().GetResponse().GetStatus())

	if res.GetModeOverride().GetRequestBodyMode() == envoyextprocfilter.ProcessingMode_STREAMED {
		// 2- Send the body
		msgRequestBodySent := sendProcessingRequestBodyStreamed(t, stream, []byte(requestBody), 1)

		for i := 0; i < msgRequestBodySent; i++ {
			res, err = stream.Recv()
			require.NoError(t, err)
			require.Equal(t, envoyextproc.CommonResponse_CONTINUE, res.GetRequestBody().GetResponse().GetStatus())
		}
	}

	// 3- Send the trailers
	sendProcessingRequestTrailers(t, stream, map[string]string{"key": "value"})

	res, err = stream.Recv()
	require.NoError(t, err)
	require.NotNil(t, res.GetRequestTrailers())

	// Second part: response
	// 1- Send the response headers
	sendProcessingResponseHeaders(t, stream, responseHeaders, "200", len(responseBody) != 0)

	if blockOnResponseHeaders {
		// Should have received an immediate response for blocking
		// Let the test handle the response
		return
	}

	res, err = stream.Recv()
	if err == io.EOF {
		// Stream closed, the processor don't analyze more
		return
	}

	require.NoError(t, err)
	require.IsType(t, &envoyextproc.ProcessingResponse_ResponseHeaders{}, res.GetResponse())

	// At this stage, the processor should have required the body (streamed mode override)
	require.Equal(t, res.GetModeOverride().GetResponseBodyMode(), envoyextprocfilter.ProcessingMode_STREAMED)
	require.Equal(t, envoyextproc.CommonResponse_CONTINUE, res.GetResponseHeaders().GetResponse().GetStatus())

	// 2- Send the response body
	msgResponseBodySent := sendProcessingResponseBodyStreamed(t, stream, []byte(responseBody), 1)

	responsesToRead := msgResponseBodySent
	if blockOnResponseBody {
		// Leave the blocking response for the caller to assert.
		responsesToRead--
	}
	for i := 0; i < responsesToRead; i++ {
		res, err = stream.Recv()
		require.NoError(t, err)
		require.Equal(t, envoyextproc.CommonResponse_CONTINUE, res.GetResponseBody().GetResponse().GetStatus())
	}

	if blockOnResponseBody {
		return
	}

	// The stream should now be closed
	tt, err := stream.Recv()
	require.Nil(t, tt)
	require.Equal(t, io.EOF, err)
}

func checkForAppsecEvent(t *testing.T, finished []*mocktracer.Span, expectedRuleIDs map[string]int) {
	t.Helper()

	// The request should have the attack attempts
	event := finished[len(finished)-1].Tag("_dd.appsec.json")
	require.NotNil(t, event, "the _dd.appsec.json tag was not found")

	jsonText := event.(string)
	type trigger struct {
		Rule struct {
			ID string `json:"id"`
		} `json:"rule"`
	}
	var parsed struct {
		Triggers []trigger `json:"triggers"`
	}
	err := json.Unmarshal([]byte(jsonText), &parsed)
	require.NoError(t, err)

	histogram := map[string]uint8{}
	for _, tr := range parsed.Triggers {
		histogram[tr.Rule.ID]++
	}

	for ruleID, count := range expectedRuleIDs {
		require.Equal(t, count, int(histogram[ruleID]), "rule %s has been triggered %d times but expected %d", ruleID, histogram[ruleID], count)
	}

	require.Len(t, parsed.Triggers, len(expectedRuleIDs), "unexpected number of rules triggered")
}

// Construct request headers
func makeRequestHeaders(t *testing.T, headers map[string]string, method string, path string) *v3.HeaderMap {
	t.Helper()

	h := &v3.HeaderMap{}
	for k, v := range headers {
		h.Headers = append(h.Headers, &v3.HeaderValue{Key: k, RawValue: []byte(v)})
	}

	h.Headers = append(h.Headers,
		&v3.HeaderValue{Key: ":method", RawValue: []byte(method)},
		&v3.HeaderValue{Key: ":path", RawValue: []byte(path)},
		&v3.HeaderValue{Key: ":scheme", RawValue: []byte("https")},
		&v3.HeaderValue{Key: ":authority", RawValue: []byte("datadoghq.com")},
	)

	return h
}

func makeResponseHeaders(t *testing.T, headers map[string]string, status string) *v3.HeaderMap {
	t.Helper()

	h := &v3.HeaderMap{}
	for k, v := range headers {
		h.Headers = append(h.Headers, &v3.HeaderValue{Key: k, RawValue: []byte(v)})
	}

	h.Headers = append(h.Headers, &v3.HeaderValue{Key: ":status", RawValue: []byte(status)})

	return h
}

// sendProcessingRequestHeadersWithSourceIP sends request headers together with
// the ext_proc attributes through which a load balancer publishes the address of
// the TCP peer it observed, as GCP does when configured with
// forwardAttributes: [source.ip].
func sendProcessingRequestHeadersWithSourceIP(t *testing.T, stream envoyextproc.ExternalProcessor_ProcessClient, headers map[string]string, method string, path string, sourceIP string) {
	t.Helper()

	err := stream.Send(&envoyextproc.ProcessingRequest{
		Attributes: testSourceIPAttributes(structpb.NewStringValue(sourceIP)),
		Request: &envoyextproc.ProcessingRequest_RequestHeaders{
			RequestHeaders: &envoyextproc.HttpHeaders{
				Headers:     makeRequestHeaders(t, headers, method, path),
				EndOfStream: true,
			},
		},
	})
	require.NoError(t, err)
}

// requireBlockedStream asserts the request was blocked and returns its span.
func requireBlockedStream(t *testing.T, stream envoyextproc.ExternalProcessor_ProcessClient, mt mocktracer.Tracer) *mocktracer.Span {
	t.Helper()

	res, err := stream.Recv()
	require.NoError(t, err)
	require.IsType(t, &envoyextproc.ProcessingResponse_ImmediateResponse{}, res.GetResponse(),
		"the request was allowed through but this scenario expects it to be blocked")
	require.Equal(t, envoytypes.StatusCode(403), res.GetImmediateResponse().GetStatus().Code)

	return flushSingleSpan(t, stream, mt)
}

// requireUnblockedStream drives a request that was allowed through to completion
// so that its span is flushed, and returns that span.
func requireUnblockedStream(t *testing.T, stream envoyextproc.ExternalProcessor_ProcessClient, mt mocktracer.Tracer) *mocktracer.Span {
	t.Helper()

	res, err := stream.Recv()
	require.NoError(t, err)
	require.IsType(t, &envoyextproc.ProcessingResponse_RequestHeaders{}, res.GetResponse(),
		"the request was blocked but this scenario expects it to be allowed through")

	sendProcessingResponseHeaders(t, stream, nil, "200", false)
	if _, err := stream.Recv(); err != nil && !errors.Is(err, io.EOF) {
		// io.EOF just means the processor is done with this stream, which is the
		// normal outcome when there is no body left to analyze.
		require.NoError(t, err)
	}

	return flushSingleSpan(t, stream, mt)
}

func flushSingleSpan(t *testing.T, stream envoyextproc.ExternalProcessor_ProcessClient, mt mocktracer.Tracer) *mocktracer.Span {
	t.Helper()

	require.NoError(t, stream.CloseSend())
	_, _ = stream.Recv() // to flush the spans

	finished := mt.FinishedSpans()
	require.Len(t, finished, 1)
	return finished[0]
}
