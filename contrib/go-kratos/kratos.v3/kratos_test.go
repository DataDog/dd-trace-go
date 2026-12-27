// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package kratos

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/baggage"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/x/llmobstest"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/x/tracertest"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/httptrace"

	kratoserrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/middleware/circuitbreaker"
	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-kratos/kratos/v3/selector"
	"github.com/go-kratos/kratos/v3/transport"
	kratosgrpc "github.com/go-kratos/kratos/v3/transport/grpc"
	kratoshttp "github.com/go-kratos/kratos/v3/transport/http"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type manualMatcher struct {
	MiddlewareMatcher
	selected []middleware.Middleware
}

func (m manualMatcher) Match(string) []middleware.Middleware { return m.selected }

func TestAutomaticMiddlewareKeepsManualOptions(t *testing.T) {
	for _, kind := range []transport.Kind{transport.KindHTTP, transport.KindGRPC} {
		t.Run(string(kind), func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()
			tr := &testTransport{kind: kind, operation: "/svc/Method", header: testHeader{}}
			ctx := context.Background()
			next := func(context.Context, any) (any, error) { return nil, nil }
			client := WrapClientMiddleware([]middleware.Middleware{Client(WithService("manual-client"))})
			_, err := middleware.Chain(client...)(next)(transport.NewClientContext(ctx, tr), nil)
			require.NoError(t, err)
			server := WrapServerMatcher(manualMatcher{selected: []middleware.Middleware{Server(WithService("manual-server"))}})
			_, err = middleware.Chain(server.Match(tr.Operation())...)(next)(transport.NewServerContext(ctx, tr), nil)
			require.NoError(t, err)

			require.Len(t, mt.FinishedSpans(), 2)
			clientSpan := findSpan(t, mt, "kratos.client.request", ext.SpanKindClient)
			serverSpan := findSpan(t, mt, "kratos.server.request", ext.SpanKindServer)
			assert.Equal(t, "manual-client", clientSpan.Tag(ext.ServiceName))
			assert.Equal(t, "manual-server", serverSpan.Tag(ext.ServiceName))
			assert.Equal(t, clientSpan.SpanID(), serverSpan.ParentID())
		})
	}
}

func TestServerHTTP(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	parent := tracer.StartSpan("upstream")
	header := testHeader{}
	require.NoError(t, tracer.Inject(parent.Context(), headerCarrier{Header: header}))
	parent.Finish()

	req, err := http.NewRequest(http.MethodPost, "http://example.com/v1/greeters/alice", nil)
	require.NoError(t, err)
	req.Header.Set("X-Request-ID", "test-request-id")
	req.Header.Set("User-Agent", "kratos-test-client/1.0")
	req.Header.Set("X-Datadog-Endpoint-Scan", "scan-uuid")
	req.Header.Set("X-Datadog-Security-Test", " test-uuid ")
	tr := &testTransport{
		kind:         transport.KindHTTP,
		operation:    "/helloworld.v1.Greeter/SayHello",
		header:       header,
		request:      req,
		pathTemplate: "/v1/greeters/{name}",
	}
	ctx := transport.NewServerContext(context.Background(), tr)

	var activeSpanID uint64
	next := func(ctx context.Context, req any) (any, error) {
		span, ok := tracer.SpanFromContext(ctx)
		require.True(t, ok)
		activeSpanID = span.Context().SpanID()
		return req, nil
	}
	reply, err := Server(WithHeaderTags([]string{"x-request-id"}))(next)(ctx, "reply")
	require.NoError(t, err)
	assert.Equal(t, "reply", reply)

	span := findSpan(t, mt, "kratos.server.request", ext.SpanKindServer)
	assert.Equal(t, activeSpanID, span.SpanID())
	assert.Equal(t, parent.Context().SpanID(), span.ParentID())
	assert.Equal(t, parent.Context().TraceID(), span.Context().TraceID())
	assert.Empty(t, span.Tag(ext.ServiceName))
	assert.Nil(t, span.Tag(ext.KeyServiceSource))
	assert.Equal(t, "/helloworld.v1.Greeter/SayHello", span.Tag(ext.ResourceName))
	assert.Equal(t, ext.SpanTypeWeb, span.Tag(ext.SpanType))
	assert.Equal(t, ext.SpanKindServer, span.Tag(ext.SpanKind))
	assert.Equal(t, "go-kratos/kratos.v3", span.Tag(ext.Component))
	assert.Equal(t, string(instrumentation.PackageGoKratosV3), span.Integration())
	assert.Equal(t, "kratos", span.Tag(ext.RPCSystem))
	assert.Equal(t, "helloworld.v1.Greeter", span.Tag(ext.RPCService))
	assert.Equal(t, "SayHello", span.Tag(ext.RPCMethod))
	assert.Equal(t, http.MethodPost, span.Tag(ext.HTTPMethod))
	assert.Equal(t, "http://example.com/v1/greeters/alice", span.Tag(ext.HTTPURL))
	assert.Equal(t, "example.com", span.Tag("http.host"))
	assert.Equal(t, "kratos-test-client/1.0", span.Tag(ext.HTTPUserAgent))
	assert.Equal(t, "/v1/greeters/{name}", span.Tag(ext.HTTPRoute))
	assert.Equal(t, "test-request-id", span.Tag("http.request.headers.x-request-id"))
	assert.Equal(t, "scan-uuid", span.Tag("http.request.headers.x-datadog-endpoint-scan"))
	assert.Equal(t, "test-uuid", span.Tag("http.request.headers.x-datadog-security-test"))
}

func TestComponentUsesString(t *testing.T) {
	cfg := new(config)
	serverDefaults(cfg)
	prepareSpanConfig(cfg, ext.SpanKindServer)
	componentTag, ok := cfg.spanConfig.Tags[ext.Component].(string)
	require.True(t, ok, "real tracer component attribution requires a string")
	require.Equal(t, string(component), componentTag)
}

func TestOTelHTTP(t *testing.T) {
	for _, kind := range []string{ext.SpanKindServer, ext.SpanKindClient} {
		t.Run(kind, func(t *testing.T) {
			t.Cleanup(func() {
				tracer.Start(tracer.WithAgentAddr("127.0.0.1:0"))
				tracer.Stop()
			})
			t.Setenv("DD_TRACE_OTEL_SEMANTICS_ENABLED", "true")
			tracer.Start(tracer.WithAgentAddr("127.0.0.1:0"))
			defer tracer.Stop()
			mt := mocktracer.Start()
			defer mt.Stop()
			req := httptest.NewRequest(http.MethodGet, "http://example.com/test", nil)
			tr := &testTransport{kind: transport.KindHTTP, operation: "/example.Service/Test", header: testHeader{}, request: req, pathTemplate: "/test"}
			ctx := context.Background()
			mw := Client()
			if kind == ext.SpanKindServer {
				ctx = transport.NewServerContext(ctx, tr)
				mw = Server()
			} else {
				ctx = transport.NewClientContext(ctx, tr)
			}
			_, err := mw(func(context.Context, any) (any, error) {
				tr.reply = testHeader{}
				return nil, kratoserrors.New(500, "INTERNAL", "failure")
			})(ctx, nil)
			require.Error(t, err)
			span := findSpan(t, mt, operationNameForSpanKind(kind), kind)
			assert.Equal(t, "GET", span.Tag(ext.HTTPRequestMethod))
			assert.Equal(t, "500", span.Tag(ext.HTTPResponseStatusCode))
			assert.Equal(t, "500", span.Tag(ext.ErrorType))
			assert.Equal(t, "example.com", span.Tag(ext.ServerAddress))
			assert.NotNil(t, span.Tag(ext.ErrorMsg))
			assert.Nil(t, span.Tag(ext.HTTPMethod))
			assert.Nil(t, span.Tag(ext.HTTPCode))
		})
	}
}

func TestOTelClientErrorStatuses(t *testing.T) {
	t.Cleanup(func() {
		tracer.Start(tracer.WithAgentAddr("127.0.0.1:0"))
		tracer.Stop()
	})
	t.Setenv("DD_TRACE_OTEL_SEMANTICS_ENABLED", "true")
	tracer.Start(tracer.WithAgentAddr("127.0.0.1:0"))
	defer tracer.Stop()
	for _, tc := range []struct {
		name     string
		statuses string
		opts     []Option
		code     int
		want     bool
	}{
		{name: "below_range", code: 99, want: true},
		{name: "informational", code: 100},
		{name: "success", code: 200},
		{name: "redirect", code: 399},
		{name: "client_error", code: 400, want: true},
		{name: "server_error", code: 500, want: true},
		{name: "above_range", code: 600, want: true},
		{name: "environment_override", statuses: "400-499", code: 600},
		{name: "option_override", statuses: "500-699", opts: []Option{WithStatusCheck(func(int) bool { return false })}, code: 600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envClientErrorStatuses, tc.statuses)
			var cfg config
			clientDefaults(&cfg)
			applyOptions(&cfg, tc.opts)
			require.True(t, cfg.otelEnabled)
			assert.Equal(t, tc.want, cfg.isStatusError(tc.code))
		})
	}
}

func TestServerHTTPClientIP(t *testing.T) {
	t.Cleanup(httptrace.ResetCfg)
	t.Setenv("DD_TRACE_CLIENT_IP_ENABLED", "true")
	httptrace.ResetCfg()

	mt := mocktracer.Start()
	defer mt.Stop()

	req, err := http.NewRequest(http.MethodGet, "http://example.com/test", nil)
	require.NoError(t, err)
	req.RemoteAddr = "10.0.0.1:1234"
	req.Header.Set("X-Forwarded-For", "203.0.113.10")
	tr := &testTransport{
		kind:      transport.KindHTTP,
		operation: "/example.v1.Service/Test",
		header:    testHeader{},
		request:   req,
	}
	ctx := transport.NewServerContext(context.Background(), tr)

	_, err = Server()(func(context.Context, any) (any, error) { return nil, nil })(ctx, nil)
	require.NoError(t, err)

	span := findSpan(t, mt, "kratos.server.request", ext.SpanKindServer)
	assert.Equal(t, "203.0.113.10", span.Tag(ext.HTTPClientIP))
	assert.Equal(t, "10.0.0.1", span.Tag(ext.NetworkClientIP))
}

func TestServerHTTPInferredProxy(t *testing.T) {
	t.Cleanup(httptrace.ResetCfg)
	t.Setenv("DD_TRACE_INFERRED_PROXY_SERVICES_ENABLED", "true")
	httptrace.ResetCfg()

	mt := mocktracer.Start()
	defer mt.Stop()

	req, err := http.NewRequest(http.MethodGet, "http://example.com/test", nil)
	require.NoError(t, err)
	req.Header.Set(httptrace.ProxyHeaderSystem, "aws-apigateway")
	req.Header.Set(httptrace.ProxyHeaderStartTimeMs, strconv.FormatInt(time.Now().Add(-time.Second).UnixMilli(), 10))
	req.Header.Set(httptrace.ProxyHeaderPath, "/test")
	req.Header.Set(httptrace.ProxyHeaderHTTPMethod, http.MethodGet)
	req.Header.Set(httptrace.ProxyHeaderDomain, "api.example.com")
	req.Header.Set(httptrace.ProxyHeaderStage, "prod")
	tr := &testTransport{
		kind:      transport.KindHTTP,
		operation: "/example.v1.Service/Test",
		header:    testHeader{},
		request:   req,
	}
	ctx := transport.NewServerContext(context.Background(), tr)

	_, err = Server()(func(context.Context, any) (any, error) { return nil, nil })(ctx, nil)
	require.NoError(t, err)

	serverSpan := findSpan(t, mt, "kratos.server.request", ext.SpanKindServer)
	var inferredSpan *mocktracer.Span
	for _, span := range mt.FinishedSpans() {
		if span.OperationName() == "aws.apigateway" {
			inferredSpan = span
			break
		}
	}
	require.NotNil(t, inferredSpan)
	assert.Equal(t, inferredSpan.SpanID(), serverSpan.ParentID())
	assert.Equal(t, float64(1), inferredSpan.Tag("_dd.inferred_span"))
	assert.Nil(t, inferredSpan.Tag(ext.HTTPCode))
}

func TestFinishInferredHTTPSpan(t *testing.T) {
	for _, tc := range []struct {
		name         string
		err          error
		noDebugStack bool
		statusCode   string
		isError      bool
	}{
		{name: "client_error", err: kratoserrors.NotFound("NOT_FOUND", "not found"), statusCode: "404"},
		{name: "server_error", err: kratoserrors.InternalServer("INTERNAL", "failed"), noDebugStack: true, statusCode: "500", isError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()

			span := tracer.StartSpan("aws.apigateway")
			finishInferredHTTPSpan(span, tc.err, &config{isStatusError: isServerError, noDebugStack: tc.noDebugStack}, 0)

			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)
			assert.Equal(t, tc.statusCode, spans[0].Tag(ext.HTTPCode))
			if tc.isError {
				assert.Equal(t, tc.err.Error(), spans[0].Tag(ext.ErrorMsg))
				assert.Empty(t, spans[0].Tag(ext.ErrorStack))
			} else {
				assert.Nil(t, spans[0].Tag(ext.ErrorMsg))
			}
		})
	}
}

func TestClientGRPCCallerBaggage(t *testing.T) {
	t.Setenv("DD_TRACE_PROPAGATION_STYLE", "datadog,baggage")
	_, _, err := tracertest.Bootstrap(t, tracer.WithLogStartup(false), llmobstest.New(t).TracerOption(),
		tracer.WithLLMObsEnabled(true), tracer.WithLLMObsMLApp("test-app"))
	require.NoError(t, err)
	parent, err := tracer.Extract(tracer.TextMapCarrier{
		tracer.DefaultTraceIDHeader: "123", tracer.DefaultParentIDHeader: "456",
		"baggage": "llmobs.parent_id=555,llmobs.trace_id=6928d1a700000000abcdef0123456789",
	})
	require.NoError(t, err)
	header := testHeader{"baggage": {"header=value"}}
	tr := &testTransport{kind: transport.KindGRPC, header: header}
	ctx := transport.NewClientContext(t.Context(), tr)
	ctx = metadata.AppendToOutgoingContext(ctx, "baggage", "tenant=acme;p=1", "baggage", "region=west")
	wire := testHeader{}
	_, err = Client(WithSpanOptions(tracer.ChildOf(parent)))(func(out context.Context, _ any) (any, error) {
		md, _ := metadata.FromOutgoingContext(out)
		assert.Empty(t, md.Get("baggage"))
		wire = maps.Clone(header)
		require.Len(t, header.Values("baggage"), 1)
		return nil, nil
	})(ctx, nil)
	require.NoError(t, err)
	assert.Equal(t, "header=value", header.Get("baggage"))
	assert.Contains(t, wire.Get("baggage"), "llmobs.parent_id=555")
	received, err := tracer.Extract(headerCarrier{Header: wire})
	require.NoError(t, err)
	items := map[string]string{}
	received.ForeachBaggageItem(func(k, v string) bool {
		items[k] = v
		return true
	})
	assert.Equal(t, "acme;p=1", items["tenant"])
	assert.Equal(t, "west", items["region"])
	assert.Equal(t, "value", items["header"])
	md, _ := metadata.FromOutgoingContext(ctx)
	assert.Equal(t, []string{"tenant=acme;p=1", "region=west"}, md.Get("baggage"))
}

func TestClientGRPCRequestBaggage(t *testing.T) {
	t.Setenv("DD_TRACE_PROPAGATION_STYLE", "datadog,baggage")
	mt := mocktracer.Start()
	defer mt.Stop()
	for _, tc := range []struct{ name, outgoing string }{
		{"conflict", "tenant=old"},
		{"empty", "tenant="},
		{"blank", "tenant=  "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			header := testHeader{"baggage": {"tenant=new;p=1", "region=west"}}
			tr := &testTransport{kind: transport.KindGRPC, header: header}
			ctx := transport.NewClientContext(t.Context(), tr)
			ctx = metadata.AppendToOutgoingContext(ctx, "baggage", tc.outgoing+",other=keep")
			_, err := Client()(func(out context.Context, _ any) (any, error) {
				md, _ := metadata.FromOutgoingContext(out)
				assert.Empty(t, md.Get("baggage"))
				assert.ElementsMatch(t, []string{"tenant=new;p=1", "region=west", "other=keep"}, strings.Split(header.Get("baggage"), ","))
				return nil, nil
			})(ctx, nil)
			require.NoError(t, err)
			assert.Equal(t, []string{"tenant=new;p=1", "region=west"}, header.Values("baggage"))
		})
	}
}

func TestClientGRPCRetryBaggage(t *testing.T) {
	t.Setenv("DD_TRACE_PROPAGATION_STYLE", "datadog,baggage")
	mt := mocktracer.Start()
	defer mt.Stop()
	header := testHeader{"baggage": {"other=keep"}}
	tr := &testTransport{kind: transport.KindGRPC, header: header}
	ctx := transport.NewClientContext(t.Context(), tr)
	var sent testHeader
	client := Client()(func(context.Context, any) (any, error) {
		first := sent == nil
		sent = maps.Clone(header)
		if first {
			header.Add("baggage", "downstream=keep")
		}
		return nil, nil
	})
	for _, tenant := range []string{"first", "second", "third"} {
		attempt := metadata.AppendToOutgoingContext(ctx, "baggage", "tenant="+tenant+";p=1")
		_, err := client(attempt, nil)
		require.NoError(t, err)
		wire := sent.Get("baggage")
		assert.Equal(t, []string{"other=keep", "downstream=keep"}, header.Values("baggage"))
		if tenant != "first" {
			assert.Contains(t, wire, "downstream=keep")
		}
		assert.Equal(t, 1, strings.Count(wire, "tenant="))
		assert.Contains(t, wire, "other=keep")
		received, err := tracer.Extract(headerCarrier{Header: sent})
		require.NoError(t, err)
		items := map[string]string{}
		received.ForeachBaggageItem(func(k, v string) bool {
			items[k] = v
			return true
		})
		assert.Equal(t, tenant+";p=1", items["tenant"])
	}
	_, err := client(ctx, nil)
	require.NoError(t, err)
	assert.Equal(t, "other=keep,downstream=keep", sent.Get("baggage"))
}

func TestClientGRPCBaggageScope(t *testing.T) {
	t.Setenv("DD_TRACE_PROPAGATION_STYLE", "datadog,baggage")
	mt := mocktracer.Start()
	defer mt.Stop()
	header := testHeader{}
	ctx := transport.NewClientContext(t.Context(), &testTransport{kind: transport.KindGRPC, header: header})
	attempt := metadata.AppendToOutgoingContext(ctx, "baggage", "tenant=valid")
	_, err := Client()(func(out context.Context, _ any) (any, error) {
		md, _ := metadata.FromOutgoingContext(out)
		assert.Equal(t, []string{"tenant=valid"}, md.Get("baggage"))
		assert.Empty(t, header.Values("baggage"))
		return nil, nil
	})(attempt, nil)
	require.NoError(t, err)
	header.Set("baggage", "tenant= ")
	_, err = Client()(func(context.Context, any) (any, error) {
		assert.Equal(t, "tenant=valid", header.Get("baggage"))
		header.Set("baggage", "tenant=downstream")
		return nil, nil
	})(attempt, nil)
	require.NoError(t, err)
	assert.Equal(t, "tenant=downstream", header.Get("baggage"))
}

func TestClientGRPCLegacyBaggageRetry(t *testing.T) {
	t.Setenv("DD_TRACE_PROPAGATION_STYLE", "datadog,baggage")
	mt := mocktracer.Start()
	defer mt.Stop()
	header := testHeader{
		"ot-baggage-region": {"west", "north"},
		"ot-baggage-plan":   {"basic"},
		"baggage":           {"other=keep"},
	}
	ctx := transport.NewClientContext(t.Context(), &testTransport{kind: transport.KindGRPC, header: header})
	for _, tenant := range []string{"first", "second", ""} {
		attempt := ctx
		if tenant != "" {
			attempt = baggage.Set(attempt, "tenant", tenant)
			attempt = baggage.Set(attempt, "region", "east")
			attempt = baggage.Set(attempt, "plan", "pro")
		}
		_, err := Client()(func(out context.Context, _ any) (any, error) {
			md, _ := metadata.FromOutgoingContext(out)
			assert.Empty(t, header.Values("ot-baggage-tenant"))
			if tenant == "" {
				assert.Empty(t, md.Get("ot-baggage-tenant"))
				assert.NotContains(t, header.Get("baggage"), "tenant=")
			} else {
				assert.Equal(t, []string{tenant}, md.Get("ot-baggage-tenant"))
				call := out.Value(component).(*callState)
				staged := call.KratosGRPCHeaders()
				call.KratosGRPCSpan().SetBaggageItem("tenant", "changed")
				assert.Equal(t, tenant, call.KratosGRPCBaggage()["tenant"])
				assert.Equal(t, []string{tenant}, staged.Get("ot-baggage-tenant"))
				assert.Equal(t, []string{"east"}, staged.Get("ot-baggage-region"))
				assert.Contains(t, strings.Join(staged.Get("baggage"), ","), "tenant="+tenant)
				assert.Equal(t, "east", header.Get("ot-baggage-region"))
				assert.Equal(t, "pro", header.Get("ot-baggage-plan"))
			}
			return nil, nil
		})(attempt, nil)
		require.NoError(t, err)
		assert.Empty(t, header.Values("ot-baggage-tenant"))
		assert.Equal(t, []string{"west", "north"}, header.Values("ot-baggage-region"))
		assert.Equal(t, "basic", header.Get("ot-baggage-plan"))
		assert.Equal(t, "other=keep", header.Get("baggage"))
	}
}

func TestClientGRPCOpaqueBaggage(t *testing.T) {
	t.Setenv("DD_TRACE_PROPAGATION_STYLE", "datadog,baggage")
	mt := mocktracer.Start()
	defer mt.Stop()
	for _, existing := range []bool{false, true} {
		t.Run("outgoing="+strconv.FormatBool(existing), func(t *testing.T) {
			header := testHeader{}
			tr := &testTransport{kind: transport.KindGRPC, header: header}
			ctx := transport.NewClientContext(t.Context(), tr)
			if existing {
				ctx = metadata.AppendToOutgoingContext(ctx, "custom", "value")
			}
			ctx = baggage.Set(ctx, "tenant%41", "v")
			ctx = baggage.Set(ctx, "normal_key", "ok")
			_, err := Client()(func(out context.Context, _ any) (any, error) {
				md, _ := metadata.FromOutgoingContext(out)
				require.Len(t, md.Get("baggage"), 1)
				assert.Contains(t, md.Get("baggage")[0], "tenant%41=v")
				assert.Empty(t, md.Get("ot-baggage-tenant%2541"))
				assert.Equal(t, []string{"ok"}, md.Get("ot-baggage-normal_key"))
				return nil, nil
			})(ctx, nil)
			require.NoError(t, err)
			assert.NotContains(t, header, "ot-baggage-tenant%2541")
			assert.Empty(t, header.Values("ot-baggage-normal_key"))
			assert.Empty(t, header.Values("baggage"))
		})
	}
}

func TestClientGRPC(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	parent, ctx := tracer.StartSpanFromContext(context.Background(), "parent")
	ctx = metadata.AppendToOutgoingContext(ctx, tracer.DefaultTraceIDHeader, "123", "traceparent", "stale", "custom", "value")
	header := testHeader{}
	tr := &testTransport{
		kind:      transport.KindGRPC,
		endpoint:  "dns:///payments.internal:8443",
		operation: "/helloworld.v1.Greeter/SayHello",
		header:    header,
	}
	ctx = transport.NewClientContext(ctx, tr)

	next := func(ctx context.Context, req any) (any, error) {
		span, ok := tracer.SpanFromContext(ctx)
		require.True(t, ok)
		assert.Equal(t, strconv.FormatUint(span.Context().TraceIDLower(), 10), header.Get(tracer.DefaultTraceIDHeader))
		md, ok := metadata.FromOutgoingContext(ctx)
		require.True(t, ok)
		assert.Empty(t, md.Get(tracer.DefaultTraceIDHeader))
		assert.NotEmpty(t, header.Get("traceparent"))
		assert.Empty(t, md.Get("traceparent"))
		assert.Equal(t, []string{"value"}, md.Get("custom"))
		return req, nil
	}
	reply, err := Client()(next)(ctx, "reply")
	require.NoError(t, err)
	original, _ := metadata.FromOutgoingContext(ctx)
	assert.Equal(t, []string{"stale"}, original.Get("traceparent"))
	assert.Equal(t, "reply", reply)
	parent.Finish()

	span := findSpan(t, mt, "kratos.client.request", ext.SpanKindClient)
	assert.Equal(t, parent.Context().SpanID(), span.ParentID())
	assert.Equal(t, ext.AppTypeRPC, span.Tag(ext.SpanType))
	assert.Equal(t, ext.SpanKindClient, span.Tag(ext.SpanKind))
	assert.Equal(t, "kratos", span.Tag(ext.RPCSystem))
	assert.Equal(t, "/helloworld.v1.Greeter/SayHello", span.Tag(ext.GRPCFullMethod))
	assert.Equal(t, "helloworld.v1.Greeter", span.Tag(ext.RPCService))
	assert.Equal(t, "SayHello", span.Tag(ext.RPCMethod))
	assert.Equal(t, "OK", span.Tag("grpc.code"))
	assert.Equal(t, "payments.internal", span.Tag(ext.PeerHostname))
	assert.Equal(t, "payments.internal", span.Tag(ext.TargetHost))
	assert.Equal(t, "8443", span.Tag(ext.TargetPort))
}

type opaqueHeader struct{ transport.Header }

type opaqueTransport struct{ *testTransport }

func (tr opaqueTransport) RequestHeader() transport.Header { return opaqueHeader{tr.header} }

func TestClientHTTPOpaqueRequest(t *testing.T) {
	t.Setenv("DD_TRACE_PROPAGATION_STYLE", "datadog,baggage")
	mt := mocktracer.Start()
	defer mt.Stop()
	req := httptest.NewRequest(http.MethodGet, "http://example.com", nil)
	tr := opaqueTransport{&testTransport{kind: transport.KindHTTP, request: req, header: testHeader(req.Header)}}
	ctx := transport.NewClientContext(t.Context(), tr)
	_, err := Client()(func(ctx context.Context, _ any) (any, error) {
		current, ok := transport.FromClientContext(ctx)
		require.True(t, ok)
		traceID := current.RequestHeader().Get(tracer.DefaultTraceIDHeader)
		require.NotEmpty(t, traceID)
		assert.Equal(t, traceID, req.Header.Get(tracer.DefaultTraceIDHeader))
		assert.Equal(t, "first", req.Header.Get("ot-baggage-tenant"))
		return nil, nil
	})(baggage.Set(ctx, "tenant", "first"), nil)
	require.NoError(t, err)
	assert.Empty(t, req.Header.Values("ot-baggage-tenant"))
}

func TestClientHTTPSeparateOpaqueHeader(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()
	req := httptest.NewRequest(http.MethodGet, "http://example.com", nil)
	req.Header.Set("X-Origin", "wire")
	header := testHeader{"X-Route": {"payments", "backup"}, "X-Origin": {"caller"}, tracer.DefaultTraceIDHeader: {"stale"}}
	tr := opaqueTransport{&testTransport{kind: transport.KindHTTP, request: req, header: header}}
	ctx := transport.NewClientContext(t.Context(), tr)
	_, err := Client()(func(ctx context.Context, _ any) (any, error) {
		current, ok := transport.FromClientContext(ctx)
		require.True(t, ok)
		h := current.RequestHeader()
		assert.Equal(t, "payments", h.Get("X-Route"))
		assert.Equal(t, header["X-Route"], h.Values("X-Route"))
		assert.Contains(t, h.Keys(), "X-Route")
		assert.Empty(t, req.Header.Values("X-Route"))
		assert.Equal(t, "caller", h.Get("x-origin"))
		assert.Equal(t, "wire", req.Header.Get("X-Origin"))
		h.Set("Authorization", "updated")
		h.Add("X-Extra", "one")
		h.Add("X-Extra", "two")
		assert.Equal(t, "updated", req.Header.Get("Authorization"))
		assert.Equal(t, []string{"one", "two"}, req.Header.Values("X-Extra"))
		h.Add("X-Route", "later")
		assert.Equal(t, []string{"payments", "backup", "later"}, h.Values("X-Route"))
		assert.Equal(t, []string{"later"}, req.Header.Values("X-Route"))
		h.Set("X-Origin", "new")
		assert.Equal(t, "new", h.Get("X-Origin"))
		assert.Equal(t, "new", req.Header.Get("X-Origin"))
		assert.Equal(t, "caller", header.Get("X-Origin"))
		require.NotEmpty(t, req.Header.Get(tracer.DefaultTraceIDHeader))
		assert.Equal(t, req.Header.Get(tracer.DefaultTraceIDHeader), h.Get(tracer.DefaultTraceIDHeader))
		return nil, nil
	})(ctx, nil)
	require.NoError(t, err)
}

func TestClientHTTPRetrySeparateOpaqueHeader(t *testing.T) {
	t.Setenv("DD_TRACE_PROPAGATION_STYLE", "datadog")
	mt := mocktracer.Start()
	defer mt.Stop()
	parent, ctx := tracer.StartSpanFromContext(t.Context(), "parent")
	defer parent.Finish()
	parent.SetTag(ext.ManualKeep, true)
	req := httptest.NewRequest(http.MethodGet, "http://example.com", nil)
	header := testHeader{tracer.DefaultTraceIDHeader: {"stale"}, tracer.DefaultPriorityHeader: {"0"}}
	tr := opaqueTransport{&testTransport{kind: transport.KindHTTP, request: req, header: header}}
	ctx = transport.NewClientContext(ctx, tr)
	handler := Client()(func(ctx context.Context, _ any) (any, error) {
		current, ok := transport.FromClientContext(ctx)
		require.True(t, ok)
		for _, key := range []string{tracer.DefaultTraceIDHeader, tracer.DefaultPriorityHeader} {
			require.NotEmpty(t, req.Header.Get(key))
			assert.Equal(t, req.Header.Values(key), current.RequestHeader().Values(key))
		}
		return nil, nil
	})
	for range 2 {
		_, err := handler(ctx, nil)
		require.NoError(t, err)
	}
}

func TestClientHTTPRetryOpaqueHeader(t *testing.T) {
	t.Setenv("DD_TRACE_PROPAGATION_STYLE", "datadog,baggage")
	mt := mocktracer.Start()
	defer mt.Stop()
	tr := opaqueTransport{&testTransport{kind: transport.KindHTTP, header: testHeader{}}}
	ctx := transport.NewClientContext(t.Context(), tr)
	handler := Client()(func(ctx context.Context, first any) (any, error) {
		current, ok := transport.FromClientContext(ctx)
		require.True(t, ok)
		h := current.RequestHeader()
		if first == true {
			assert.Equal(t, "first", h.Get("ot-baggage-tenant"))
		} else {
			assert.Empty(t, h.Values("ot-baggage-tenant"))
			assert.Empty(t, h.Values("baggage"))
		}
		return nil, nil
	})
	_, err := handler(baggage.Set(ctx, "tenant", "first"), true)
	require.NoError(t, err)
	_, err = handler(ctx, false)
	require.NoError(t, err)
}

func TestClientHTTPBaggageReplacement(t *testing.T) {
	t.Setenv("DD_TRACE_PROPAGATION_STYLE", "datadog,baggage")
	mt := mocktracer.Start()
	defer mt.Stop()
	req := httptest.NewRequest(http.MethodGet, "http://example.com", nil)
	req.Header["baggage"] = []string{"caller=original"}
	tr := &testTransport{kind: transport.KindHTTP, request: req}
	ctx := transport.NewClientContext(t.Context(), tr)
	_, err := Client()(func(context.Context, any) (any, error) {
		require.Contains(t, req.Header.Get("Baggage"), "tenant=first")
		req.Header.Set("Baggage", "tenant=downstream")
		return nil, nil
	})(baggage.Set(ctx, "tenant", "first"), nil)
	require.NoError(t, err)
	assert.Equal(t, "tenant=downstream", req.Header.Get("Baggage"))
	assert.NotContains(t, req.Header, "baggage")
	// The canonical value can already match the injection, with only
	// an alternate spelling removed. A replacement must still win.
	req.Header["Baggage"] = []string{"tenant=first"}
	req.Header["baggage"] = []string{"tenant=stale"}
	_, err = Client()(func(context.Context, any) (any, error) {
		require.Equal(t, "tenant=first", req.Header.Get("Baggage"))
		require.NotContains(t, req.Header, "baggage")
		req.Header.Set("Baggage", "tenant=second")
		return nil, nil
	})(baggage.Set(ctx, "tenant", "first"), nil)
	require.NoError(t, err)
	assert.Equal(t, "tenant=second", req.Header.Get("Baggage"))
	assert.NotContains(t, req.Header, "baggage")
}

func TestClientHTTPRetryBaggage(t *testing.T) {
	t.Setenv("DD_TRACE_PROPAGATION_STYLE", "datadog,baggage")
	mt := mocktracer.Start()
	defer mt.Stop()
	for _, separate := range []bool{false, true} {
		t.Run("separate="+strconv.FormatBool(separate), func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://example.com", nil)
			tr := &testTransport{kind: transport.KindHTTP, request: req}
			var wire interface {
				Set(string, string)
				Add(string, string)
				Values(string) []string
				Get(string) string
			} = req.Header
			if separate {
				tr.header = testHeader{}
				wire = tr.header
			}
			wire.Set("ot-baggage-region", "west")
			wire.Add("ot-baggage-region", "north")
			wire.Set("baggage", "other=keep")
			ctx := transport.NewClientContext(t.Context(), tr)
			handler := Client()(func(_ context.Context, first any) (any, error) {
				if first == true {
					assert.Equal(t, "first", wire.Get("ot-baggage-tenant"))
					assert.Equal(t, "east", wire.Get("ot-baggage-region"))
					assert.Contains(t, wire.Get("baggage"), "tenant=first")
					wire.Add("ot-baggage-region", "south")
				} else {
					assert.Empty(t, wire.Values("ot-baggage-tenant"))
					assert.NotContains(t, wire.Get("baggage"), "tenant=")
				}
				return nil, nil
			})
			first := baggage.Set(baggage.Set(ctx, "tenant", "first"), "region", "east")
			_, err := handler(first, true)
			require.NoError(t, err)
			assert.Equal(t, []string{"west", "north", "south"}, wire.Values("ot-baggage-region"))
			assert.Equal(t, "other=keep", wire.Get("baggage"))
			_, err = handler(ctx, false)
			require.NoError(t, err)
		})
	}
}

type customResponseTransport struct{ *testTransport }

func (*customResponseTransport) Response() http.ResponseWriter { return nil }

func TestClientHTTPMetadataAndBaggageWithSeparateCarrier(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	req, err := http.NewRequest(http.MethodGet, "http://payments.internal:8443/test", nil)
	require.NoError(t, err)
	header := testHeader{}
	tr := &testTransport{
		kind:      transport.KindHTTP,
		operation: "/example.v1.Service/Test",
		header:    header,
		request:   req,
	}
	ctx := baggage.Set(context.Background(), "user.id", "1234")
	var custom kratoshttp.ResponseTransporter = &customResponseTransport{tr}
	ctx = transport.NewClientContext(ctx, custom)

	_, err = Client()(func(context.Context, any) (any, error) {
		assert.Equal(t, "user.id=1234", header.Get("baggage"))
		return nil, nil
	})(ctx, nil)
	require.NoError(t, err)

	span := findSpan(t, mt, "kratos.client.request", ext.SpanKindClient)
	assert.Equal(t, "payments.internal", span.Tag(ext.NetworkDestinationName))
	assert.Equal(t, float64(8443), span.Tag(ext.NetworkDestinationPort))
	assert.Empty(t, header.Values("baggage"))
	assert.NotEmpty(t, header.Get(tracer.DefaultTraceIDHeader))
	assert.Empty(t, req.Header)
}

type failingTransport struct{ err error }

func (rt failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, rt.err
}

func TestHTTPClientTransportErrorPrivacy(t *testing.T) {
	t.Setenv(envClientQueryStringEnabled, "false")
	mt := mocktracer.Start()
	defer mt.Stop()
	cause := errors.New("dial failed")
	client, err := kratoshttp.NewClient(t.Context(),
		kratoshttp.WithEndpoint("http://example.com"),
		kratoshttp.WithTransport(failingTransport{err: cause}),
		kratoshttp.WithMiddleware(Client()),
	)
	require.NoError(t, err)
	defer client.Close()
	err = client.Invoke(t.Context(), http.MethodGet, "/items?token=secret#private", nil, nil)
	require.ErrorIs(t, err, cause)
	var requestErr *url.Error
	require.ErrorAs(t, err, &requestErr)
	assert.Contains(t, requestErr.URL, "token=secret")
	span := findSpan(t, mt, "kratos.client.request", ext.SpanKindClient)
	assert.Nil(t, span.Tag(ext.HTTPCode))
	assert.Equal(t, `Get "http://example.com/items": dial failed`, span.Tag(ext.ErrorMsg))
}

type panickingCause struct{}

func (panickingCause) Error() string { panic("unexpected formatting") }

func TestHTTPClientPanickingCause(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()
	client, err := kratoshttp.NewClient(t.Context(),
		kratoshttp.WithEndpoint("http://example.com"),
		kratoshttp.WithTransport(failingTransport{err: panickingCause{}}),
		kratoshttp.WithMiddleware(Client()),
	)
	require.NoError(t, err)
	defer client.Close()
	err = client.Invoke(t.Context(), http.MethodGet, "/items?token=secret", nil, nil)
	require.ErrorIs(t, err, panickingCause{})
	span := findSpan(t, mt, "kratos.client.request", ext.SpanKindClient)
	assert.Equal(t, `Get "http://example.com/items": HTTP transport error`, span.Tag(ext.ErrorMsg))
}

type redactedError struct{ cause error }

func (e redactedError) Error() string { return "request rejected" }
func (e redactedError) Unwrap() error { return e.cause }

func TestHTTPClientRedactedTransportError(t *testing.T) {
	requestErr := &url.Error{
		Op: "Get", URL: "http://example.com/items?token=secret",
		Err: errors.New("failed to parse Location header https://user:password@example.com/?key=private"),
	}
	for _, tc := range []struct {
		name   string
		err    error
		prefix string
	}{
		{"redacted", redactedError{requestErr}, "request rejected"},
		{"wrapped", fmt.Errorf("sending request: %w", requestErr), "sending request: Get"},
		{"repeated URL", fmt.Errorf("sending %s: %w", requestErr.URL, requestErr), "sending http://example.com/items: Get"},
		{"request URI", fmt.Errorf("sending /items?token=secret: %w", requestErr), "sending /items: Get"},
		{"original URI after redirect", fmt.Errorf("sending /start?token=original-secret: %w", requestErr), "sending /start: Get"},
		{"redirect", requestErr, "Get"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()
			req := httptest.NewRequest(http.MethodGet, "http://example.com/start?token=original-secret", nil)
			tr := &testTransport{kind: transport.KindHTTP, header: testHeader{}, request: req}
			_, err := Client()(func(context.Context, any) (any, error) {
				return nil, tc.err
			})(transport.NewClientContext(t.Context(), tr), nil)
			require.ErrorIs(t, err, requestErr)
			assert.Equal(t, "token=original-secret", req.URL.RawQuery)
			assert.Contains(t, requestErr.Err.Error(), "password")
			span := findSpan(t, mt, "kratos.client.request", ext.SpanKindClient)
			msg := span.Tag(ext.ErrorMsg)
			assert.Contains(t, msg, tc.prefix)
			for _, secret := range []string{"secret", "password", "private"} {
				assert.NotContains(t, msg, secret)
			}
		})
	}
}

type unavailableTransport struct{ headers http.Header }

func (rt unavailableTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusServiceUnavailable,
		Header:     rt.headers,
		Body:       http.NoBody,
		Request:    req,
	}, nil
}

func TestHTTPRetryWithNilOrSharedHeaders(t *testing.T) {
	for _, tc := range []struct {
		name    string
		headers http.Header
	}{
		{"nil", nil},
		{"shared", http.Header{"Retry-After": {"10"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()
			retry := func(next middleware.Handler) middleware.Handler {
				return func(ctx context.Context, req any) (any, error) {
					if reply, err := next(ctx, req); err == nil {
						return reply, nil
					}
					return next(ctx, req)
				}
			}
			client, err := kratoshttp.NewClient(context.Background(),
				kratoshttp.WithEndpoint("http://example.com"),
				kratoshttp.WithTransport(unavailableTransport{headers: tc.headers}),
				kratoshttp.WithMiddleware(retry, Client(WithStatusCheck(func(int) bool { return false }))),
			)
			require.NoError(t, err)
			defer client.Close()
			err = client.Invoke(context.Background(), http.MethodGet, "/test", nil, nil)
			require.Error(t, err)
			spans := mt.FinishedSpans()
			require.Len(t, spans, 2)
			for _, span := range spans {
				assert.Equal(t, "503", span.Tag(ext.HTTPCode))
				assert.Nil(t, span.Tag(ext.ErrorMsg))
			}
		})
	}
}

type openBreaker struct{}

func (openBreaker) Allow() error { return errors.New("open") }
func (openBreaker) MarkSuccess() {}
func (openBreaker) MarkFailed()  {}

func TestHTTPClientLocalKratosError(t *testing.T) {
	for _, endpoint := range []string{"http://example.com", "discovery:///svc"} {
		t.Run(endpoint, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()
			local := kratoserrors.InternalServer("LOCAL", "middleware stopped the request")
			stop := func(middleware.Handler) middleware.Handler {
				return func(context.Context, any) (any, error) { return nil, local }
			}
			client, err := kratoshttp.NewClient(t.Context(),
				kratoshttp.WithEndpoint(endpoint),
				kratoshttp.WithTransport(unavailableTransport{}),
				kratoshttp.WithMiddleware(Client(), stop),
			)
			require.NoError(t, err)
			defer client.Close()
			err = client.Invoke(t.Context(), http.MethodGet, "/test", nil, nil)
			require.Same(t, local, err)
			span := findSpan(t, mt, "kratos.client.request", ext.SpanKindClient)
			assert.Nil(t, span.Tag(ext.HTTPCode))
			assert.Nil(t, span.Tag("kratos.status_code"))
			assert.Equal(t, local.Error(), span.Tag(ext.ErrorMsg))
		})
	}
}

type responseClientTransport struct {
	*testTransport
	response     *http.Response
	copyResponse bool
}

func (tr *responseClientTransport) Response() *http.Response {
	if tr.copyResponse && tr.response != nil {
		resp := *tr.response
		return &resp
	}
	return tr.response
}

func TestHTTPClientHeaderlessResponse(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()
	tr := &responseClientTransport{testTransport: &testTransport{
		kind: transport.KindHTTP, header: testHeader{}, reply: testHeader{},
	}}
	ctx := transport.NewClientContext(t.Context(), tr)
	var decoded error
	handler := Client(WithStatusCheck(func(int) bool { return false }))(func(ctx context.Context, status any) (any, error) {
		clear(tr.reply)
		if code := status.(int); code != 0 {
			if tr.copyResponse && code == 503 {
				tr.reply = testHeader{}
			}
			tr.response = &http.Response{StatusCode: code, Header: http.Header(tr.reply), Body: http.NoBody}
			decoded = kratoshttp.DefaultErrorDecoder(ctx, tr.response)
		}
		return nil, decoded
	})
	for i, code := range []int{503, 0, 503, 0, 404, 0, 503, 503, 0} {
		tr.copyResponse = i >= 3
		tr.reply.Set("Retry-After", "1")
		_, err := handler(ctx, code)
		require.Error(t, err)
	}
	spans := mt.FinishedSpans()
	require.Len(t, spans, 9)
	assert.Equal(t, "404", spans[4].Tag(ext.HTTPCode))
	assert.Nil(t, spans[4].Tag(ext.ErrorMsg))
	for _, i := range []int{0, 2, 6, 7} {
		assert.Equal(t, "503", spans[i].Tag(ext.HTTPCode))
		assert.Nil(t, spans[i].Tag(ext.ErrorMsg))
	}
	for _, i := range []int{1, 3, 5, 8} {
		assert.Nil(t, spans[i].Tag(ext.HTTPCode))
		assert.NotNil(t, spans[i].Tag(ext.ErrorMsg))
	}
}

type readerBody struct {
	*strings.Reader
	padding []byte
}

func (readerBody) Close() error { return nil }

func TestHTTPClientResetRetainedHeaders(t *testing.T) {
	for _, tc := range []struct {
		name                string
		populated, received bool
	}{
		{"local_after_populated", true, false},
		{"local_after_empty", false, false},
		{"reply_after_populated", true, true},
		{"reply_after_empty", false, true},
		{"json_body", false, true},
		{"json_reused_headers", false, true},
		{"json_nil_headers", false, true},
		{"json_buffer", false, true},
		{"json_buffer_same_length", false, true},
		{"json_buffer_unknown", false, true},
		{"json_buffer_same_length_request", false, true},
		{"json_buffer_unknown_request", false, true},
		{"json_pointer", false, true},
		{"json_noncomparable", false, true},
		{"reset_buffer", true, false},
		{"retained_length", false, false},
		{"preallocated_buffer", false, false},
		{"body_cleanup", false, false},
		{"combined_cleanup", false, false},
		{"pointer_cleanup", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()
			tr := &responseClientTransport{
				testTransport: &testTransport{kind: transport.KindHTTP, header: testHeader{}, reply: testHeader{}},
				copyResponse:  true,
			}
			if tc.populated {
				tr.reply.Set("Retry-After", "1")
			}
			tr.response = &http.Response{StatusCode: 503, Header: http.Header(tr.reply), Body: http.NoBody}
			if strings.HasPrefix(tc.name, "json_") {
				tr.response.Body = io.NopCloser(strings.NewReader("{}"))
			}
			const data = `{"code":503,"reason":"BUSY","message":"retry"}`
			if strings.HasPrefix(tc.name, "json_buffer_same_length") || tc.name == "retained_length" {
				tr.response.Body = io.NopCloser(bytes.NewBufferString(data))
				tr.response.ContentLength = int64(len(data))
				require.Error(t, kratoshttp.DefaultErrorDecoder(t.Context(), tr.response))
			}
			if tc.name == "json_nil_headers" {
				tr.response.Header = nil
			}
			ctx := transport.NewClientContext(t.Context(), tr)
			local := kratoserrors.ServiceUnavailable("LOCAL", "request not sent")
			handler := Client(WithStatusCheck(func(int) bool { return false }))(func(ctx context.Context, _ any) (any, error) {
				tr.reply = testHeader{}
				if tc.received {
					h := http.Header(tr.reply)
					if tc.name == "json_reused_headers" || tc.name == "json_nil_headers" {
						h = tr.response.Header
					}
					tr.response = &http.Response{StatusCode: 503, Header: h, Body: http.NoBody}
					if strings.HasPrefix(tc.name, "json_") {
						switch {
						case strings.HasPrefix(tc.name, "json_buffer"):
							tr.response.Body = io.NopCloser(bytes.NewBufferString(data))
							if strings.Contains(tc.name, "unknown") {
								tr.response.ContentLength = -1
							} else {
								tr.response.ContentLength = int64(len(data))
							}
							if strings.HasSuffix(tc.name, "_request") {
								tr.response.Request = httptest.NewRequest(http.MethodGet, "http://example.com", nil)
							}
						case tc.name == "json_pointer":
							tr.response.Body = &readerBody{Reader: strings.NewReader(data)}
						case tc.name == "json_noncomparable":
							tr.response.Body = readerBody{Reader: strings.NewReader(data)}
						default:
							tr.response.Body = io.NopCloser(strings.NewReader(data))
						}
					}
					return nil, kratoshttp.DefaultErrorDecoder(ctx, tr.response)
				}
				if tc.name == "body_cleanup" || tc.name == "combined_cleanup" {
					tr.response.Body = io.NopCloser(strings.NewReader(""))
				} else if tc.name == "pointer_cleanup" {
					tr.response.Body = &struct{ io.ReadCloser }{http.NoBody}
				} else if tc.name == "reset_buffer" || tc.name == "preallocated_buffer" || tc.name == "retained_length" {
					buf := bytes.NewBuffer(make([]byte, 0, 128))
					if tc.name == "reset_buffer" {
						buf.WriteString("stale response")
						buf.Reset()
					}
					tr.response.Body = io.NopCloser(buf)
				}
				if tc.name != "body_cleanup" {
					tr.response.Header = http.Header(tr.reply)
				}
				return nil, local
			})
			_, err := handler(ctx, nil)
			span := findSpan(t, mt, "kratos.client.request", ext.SpanKindClient)
			require.Error(t, err)
			if tc.name == "json_buffer_unknown" || tc.name == "json_buffer_same_length" {
				// With no fresh request or length change, a drained buffer
				// is indistinguishable from retry cleanup. Keep the error.
				assert.Nil(t, span.Tag(ext.HTTPCode))
				assert.Equal(t, err.Error(), span.Tag(ext.ErrorMsg))
				return
			}
			if tc.received {
				assert.Equal(t, "503", span.Tag(ext.HTTPCode))
				assert.Nil(t, span.Tag(ext.ErrorMsg))
				return
			}
			require.Same(t, local, err)
			assert.Nil(t, span.Tag(ext.HTTPCode))
			assert.Equal(t, local.Error(), span.Tag(ext.ErrorMsg))
		})
	}
}

func TestHTTPClientPreallocatedReply(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()
	tr := &testTransport{kind: transport.KindHTTP, header: testHeader{}, reply: testHeader{}}
	ctx := transport.NewClientContext(t.Context(), tr)
	want := kratoserrors.ServiceUnavailable("BUSY", "retry later")
	handler := Client(WithStatusCheck(func(int) bool { return false }))(func(_ context.Context, change any) (any, error) {
		switch change {
		case "add":
			tr.reply.Set("Content-Type", "application/json")
			tr.reply.Set("Retry-After", "1")
		case "remove":
			delete(tr.reply, "Retry-After")
		case "clear":
			clear(tr.reply)
		}
		return nil, want
	})
	for _, change := range []string{"none", "add", "none", "remove", "clear"} {
		_, err := handler(ctx, change)
		require.Same(t, want, err)
	}
	spans := mt.FinishedSpans()
	require.Len(t, spans, 5)
	for _, i := range []int{1, 3} {
		assert.Equal(t, "503", spans[i].Tag(ext.HTTPCode))
		assert.Nil(t, spans[i].Tag(ext.ErrorMsg))
	}
	for _, i := range []int{0, 2, 4} {
		assert.Nil(t, spans[i].Tag(ext.HTTPCode))
		assert.Equal(t, want.Error(), spans[i].Tag(ext.ErrorMsg))
	}
}

type wrappedContext struct{ context.Context }

func (c wrappedContext) Value(key any) any { return c.Context.Value(key) }

func TestHTTPClientErrorSource(t *testing.T) {
	for _, tc := range []struct {
		name    string
		local   bool
		decoded *kratoserrors.Error
	}{
		{name: "open_breaker", local: true},
		{name: "wrapped_context", decoded: kratoserrors.ServiceUnavailable("BUSY", "retry later")},
		{name: "remote_breaker", decoded: kratoserrors.Clone(circuitbreaker.ErrNotAllowed)},
		{name: "custom_discovery", decoded: kratoserrors.ServiceUnavailable("NODE_NOT_FOUND", "no available node")},
		{name: "decoder_url_cause", decoded: kratoserrors.ServiceUnavailable("INVALID_URL", "bad location").WithCause(&url.Error{Op: "parse", Err: errors.New("invalid")})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()
			mw := []middleware.Middleware{Client(WithStatusCheck(func(int) bool { return false }))}
			if tc.name == "wrapped_context" {
				mw = append(mw, func(next middleware.Handler) middleware.Handler {
					return func(ctx context.Context, req any) (any, error) {
						for range 24 {
							ctx = wrappedContext{ctx}
						}
						return next(ctx, req)
					}
				})
			}
			if tc.local {
				mw = append(mw, circuitbreaker.Client(circuitbreaker.WithBreakerFactory(func() circuitbreaker.CircuitBreaker { return openBreaker{} })))
			}
			endpoint := "http://example.com"
			if tc.name == "custom_discovery" {
				endpoint = "discovery:///svc"
			}
			client, err := kratoshttp.NewClient(context.Background(),
				kratoshttp.WithEndpoint(endpoint),
				kratoshttp.WithTransport(unavailableTransport{headers: http.Header{}}),
				kratoshttp.WithMiddleware(mw...),
				kratoshttp.WithErrorDecoder(func(context.Context, *http.Response) error { return tc.decoded }),
			)
			require.NoError(t, err)
			defer client.Close()
			err = client.Invoke(context.Background(), http.MethodGet, "/test", nil, nil)
			span := findSpan(t, mt, "kratos.client.request", ext.SpanKindClient)
			if tc.local {
				require.Same(t, circuitbreaker.ErrNotAllowed, err)
				assert.Nil(t, span.Tag(ext.HTTPCode))
				assert.Equal(t, err.Error(), span.Tag(ext.ErrorMsg))
			} else {
				require.Same(t, tc.decoded, err)
				assert.Equal(t, "503", span.Tag(ext.HTTPCode))
				assert.Nil(t, span.Tag(ext.ErrorMsg))
			}
		})
	}
}

type singleNodeDiscovery struct{ registry.Discovery }

func (singleNodeDiscovery) Watch(context.Context, string) (registry.Watcher, error) {
	return &singleNodeWatcher{}, nil
}

type singleNodeWatcher struct{ sent bool }

func (w *singleNodeWatcher) Next() ([]*registry.ServiceInstance, error) {
	if w.sent {
		return nil, context.Canceled
	}
	w.sent = true
	return []*registry.ServiceInstance{{Endpoints: []string{"http://127.0.0.1:9001"}}}, nil
}

func (*singleNodeWatcher) Stop() error { return nil }

func TestHTTPDiscoveryTransportRetries(t *testing.T) {
	for _, headers := range []http.Header{nil, {"Retry-After": {"1"}}} {
		t.Run("headers="+strconv.FormatBool(headers != nil), func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()
			var attempt int
			retry := func(next middleware.Handler) middleware.Handler {
				return func(ctx context.Context, req any) (any, error) {
					for attempt = 1; attempt <= 3; attempt++ {
						_, err := next(ctx, req)
						require.Error(t, err)
					}
					return nil, nil
				}
			}
			rejectSecond := func(next middleware.Handler) middleware.Handler {
				return func(ctx context.Context, req any) (any, error) {
					if attempt == 2 {
						// A middleware can inspect the client transport without sending.
						_, ok := transport.FromClientContext(ctx)
						require.True(t, ok)
						return nil, kratoserrors.ServiceUnavailable("NODE_NOT_FOUND", "wrapped lookup failure")
					}
					return next(ctx, req)
				}
			}
			client, err := kratoshttp.NewClient(t.Context(),
				kratoshttp.WithEndpoint("discovery:///svc"),
				kratoshttp.WithTransport(unavailableTransport{headers: headers}),
				kratoshttp.WithErrorDecoder(func(context.Context, *http.Response) error {
					return kratoserrors.ServiceUnavailable("NODE_NOT_FOUND", selector.ErrNoAvailable.Error())
				}),
				kratoshttp.WithMiddleware(retry, Client(WithStatusCheck(func(int) bool { return false })), rejectSecond),
			)
			require.NoError(t, err)
			defer client.Close()
			require.NoError(t, client.Invoke(t.Context(), http.MethodGet, "/test", nil, nil))
			spans := mt.FinishedSpans()
			require.Len(t, spans, 3)
			for _, i := range []int{0, 2} {
				assert.Equal(t, "503", spans[i].Tag(ext.HTTPCode))
				assert.Nil(t, spans[i].Tag(ext.ErrorMsg))
			}
			assert.Nil(t, spans[1].Tag(ext.HTTPCode))
			assert.Contains(t, spans[1].Tag(ext.ErrorMsg), "wrapped lookup failure")
		})
	}
}

func TestHTTPDiscoveryCustomTransport(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()
	aux, err := kratoshttp.NewClient(t.Context(),
		kratoshttp.WithEndpoint("http://example.com"),
		kratoshttp.WithTransport(unavailableTransport{}),
		kratoshttp.WithErrorDecoder(func(context.Context, *http.Response) error { return nil }),
	)
	require.NoError(t, err)
	defer aux.Close()
	probe := func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			r, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://example.com/health", nil)
			require.NoError(t, err)
			response, err := aux.Do(r)
			require.NoError(t, err)
			require.NoError(t, response.Body.Close())
			return next(ctx, req)
		}
	}
	var attempt int
	var shared *selector.Peer
	retry := func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			shared, _ = selector.FromPeerContext(ctx)
			require.NotNil(t, shared)
			for attempt = 1; attempt <= 3; attempt++ {
				_, err := next(ctx, req)
				require.Equal(t, "NODE_NOT_FOUND", kratoserrors.Reason(err))
			}
			return nil, nil
		}
	}
	client, err := kratoshttp.NewClient(context.Background(),
		kratoshttp.WithEndpoint("discovery:///svc"),
		kratoshttp.WithDiscovery(singleNodeDiscovery{}), kratoshttp.WithBlock(),
		kratoshttp.WithNodeFilter(func(ctx context.Context, nodes []selector.Node) []selector.Node {
			peer, ok := selector.FromPeerContext(ctx)
			require.True(t, ok)
			assert.Same(t, shared, peer)
			if attempt > 1 {
				require.NotNil(t, peer.Node)
			}
			if attempt == 2 && peer.Node.Address() == nodes[0].Address() {
				return nil
			}
			return nodes
		}),
		kratoshttp.WithTransport(unavailableTransport{}),
		kratoshttp.WithErrorDecoder(func(context.Context, *http.Response) error {
			return kratoserrors.ServiceUnavailable("NODE_NOT_FOUND", "no available node")
		}),
		kratoshttp.WithMiddleware(retry, Client(WithStatusCheck(func(int) bool { return false })), probe),
	)
	require.NoError(t, err)
	defer client.Close()
	require.NoError(t, client.Invoke(context.Background(), http.MethodGet, "/test", nil, nil))
	spans := mt.FinishedSpans()
	require.Len(t, spans, 3)
	for _, i := range []int{0, 2} {
		assert.Equal(t, "503", spans[i].Tag(ext.HTTPCode))
		assert.Nil(t, spans[i].Tag(ext.ErrorMsg))
	}
	assert.Nil(t, spans[1].Tag(ext.HTTPCode))
	assert.NotEmpty(t, spans[1].Tag(ext.ErrorMsg))
}

func TestHTTPDiscoveryFailure(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()
	tr := &testTransport{kind: transport.KindHTTP, endpoint: "discovery:///svc", header: testHeader{}}
	ctx := transport.NewClientContext(context.Background(), tr)
	want := kratoserrors.ServiceUnavailable("NODE_NOT_FOUND", "no available node")
	_, err := Client()(func(context.Context, any) (any, error) { return nil, want })(ctx, nil)
	require.ErrorIs(t, err, want)
	span := findSpan(t, mt, "kratos.client.request", ext.SpanKindClient)
	assert.Equal(t, want.Error(), span.Tag(ext.ErrorMsg))
	assert.Nil(t, span.Tag(ext.HTTPCode))
}

func TestHTTPRetryResponseHeaders(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	tr := &testTransport{kind: transport.KindHTTP, endpoint: "discovery:///svc", header: testHeader{}}
	ctx := transport.NewClientContext(context.Background(), tr)
	discovery := kratoserrors.ServiceUnavailable("NODE_NOT_FOUND", "no available node")
	handler := Client(WithStatusCheck(func(int) bool { return false }))(func(ctx context.Context, received any) (any, error) {
		if received == true {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
			require.NoError(t, err)
			resp, err := srv.Client().Do(req)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			tr.reply = testHeader(resp.Header)
		}
		// Same error as discovery, but only the network attempts got a response.
		return nil, discovery
	})
	for _, received := range []bool{true, false, true} {
		_, err := handler(ctx, received)
		require.Error(t, err)
	}
	spans := mt.FinishedSpans()
	require.Len(t, spans, 3)
	for _, i := range []int{0, 2} {
		assert.Equal(t, "503", spans[i].Tag(ext.HTTPCode))
		assert.Nil(t, spans[i].Tag(ext.ErrorMsg))
	}
	assert.Nil(t, spans[1].Tag(ext.HTTPCode))
	assert.Equal(t, discovery.Error(), spans[1].Tag(ext.ErrorMsg))
}

func TestServerPropagatesExtractedBaggage(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	header := testHeader{}
	header.Set("baggage", "user.id=1234")
	req, err := http.NewRequest(http.MethodGet, "http://example.com/test", nil)
	require.NoError(t, err)
	tr := &testTransport{
		kind:      transport.KindHTTP,
		operation: "/example.v1.Service/Test",
		header:    header,
		request:   req,
	}
	ctx := transport.NewServerContext(context.Background(), tr)

	_, err = Server()(func(ctx context.Context, _ any) (any, error) {
		value, ok := baggage.Get(ctx, "user.id")
		require.True(t, ok)
		assert.Equal(t, "1234", value)
		return nil, nil
	})(ctx, nil)
	require.NoError(t, err)

	span := findSpan(t, mt, "kratos.server.request", ext.SpanKindServer)
	assert.Equal(t, "1234", span.Tag("baggage.user.id"))
}

func TestServerSpanOptionOverridesBaggageTag(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	header := testHeader{}
	header.Set("baggage", "user.id=untrusted")
	req, err := http.NewRequest(http.MethodGet, "http://example.com/test", nil)
	require.NoError(t, err)
	tr := &testTransport{
		kind:      transport.KindHTTP,
		operation: "/example.v1.Service/Test",
		header:    header,
		request:   req,
	}
	ctx := transport.NewServerContext(context.Background(), tr)

	_, err = Server(WithSpanOptions(tracer.Tag("baggage.user.id", "redacted")))(func(ctx context.Context, _ any) (any, error) {
		value, ok := baggage.Get(ctx, "user.id")
		require.True(t, ok)
		assert.Equal(t, "untrusted", value)
		return nil, nil
	})(ctx, nil)
	require.NoError(t, err)

	span := findSpan(t, mt, "kratos.server.request", ext.SpanKindServer)
	assert.Equal(t, "redacted", span.Tag("baggage.user.id"))
}

func TestHTTPTransportEndToEnd(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	server := kratoshttp.NewServer(kratoshttp.Middleware(Server(WithService("kratos-server"))))
	server.Route("/").GET("/hello/{name}", func(ctx kratoshttp.Context) error {
		kratoshttp.SetOperation(ctx, "/helloworld.v1.Greeter/SayHello")
		handler := ctx.Middleware(func(ctx context.Context, _ any) (any, error) {
			if _, ok := tracer.SpanFromContext(ctx); !ok {
				return nil, errors.New("active span missing from handler context")
			}
			if user, _ := baggage.Get(ctx, "user.id"); user != "1234" {
				return nil, errors.New("missing propagated baggage")
			}
			return map[string]string{"message": "hello"}, nil
		})
		reply, err := handler(ctx, nil)
		if err != nil {
			return err
		}
		return ctx.JSON(http.StatusOK, reply)
	})
	httpServer := httptest.NewServer(server)
	defer httpServer.Close()

	client, err := kratoshttp.NewClient(
		context.Background(),
		kratoshttp.WithEndpoint(httpServer.URL),
		kratoshttp.WithMiddleware(func(next middleware.Handler) middleware.Handler {
			return func(ctx context.Context, req any) (any, error) {
				tr, ok := transport.FromClientContext(ctx)
				require.True(t, ok)
				request := tr.(kratoshttp.Transporter).Request()
				request.Header = request.Header.Clone()
				return next(ctx, req)
			}
		}, Client(WithService("kratos-client"))),
	)
	require.NoError(t, err)
	defer client.Close()

	var reply map[string]string
	err = client.Invoke(
		baggage.Set(context.Background(), "user.id", "1234"),
		http.MethodGet,
		"/hello/alice",
		nil,
		&reply,
		kratoshttp.Operation("/helloworld.v1.Greeter/SayHello"),
		kratoshttp.PathTemplate("/hello/{name}"),
	)
	require.NoError(t, err)
	assert.Equal(t, "hello", reply["message"])

	clientSpan := findSpan(t, mt, "kratos.client.request", ext.SpanKindClient)
	serverSpan := findSpan(t, mt, "kratos.server.request", ext.SpanKindServer)
	assert.Equal(t, clientSpan.TraceID(), serverSpan.TraceID())
	assert.Equal(t, clientSpan.SpanID(), serverSpan.ParentID())
	assert.Equal(t, "kratos-client", clientSpan.Tag(ext.ServiceName))
	assert.Equal(t, "kratos-server", serverSpan.Tag(ext.ServiceName))
	// Kratos middleware does not expose a successful response status. Avoid
	// reporting an incorrect 200 for valid responses such as 201 or 204.
	assert.Nil(t, clientSpan.Tag(ext.HTTPCode))
	assert.Nil(t, serverSpan.Tag(ext.HTTPCode))
}

func TestHTTPQueryStringDisabled(t *testing.T) {
	tests := []struct {
		name     string
		envName  string
		spanKind string
	}{
		{name: "server_global_opt_out", envName: envQueryStringDisabled, spanKind: ext.SpanKindServer},
		{name: "client_opt_out", envName: envClientQueryStringEnabled, spanKind: ext.SpanKindClient},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(tc.envName, "false")
			if tc.envName == envQueryStringDisabled {
				t.Setenv(tc.envName, "true")
			}
			mt := mocktracer.Start()
			defer mt.Stop()

			req, err := http.NewRequest(http.MethodGet, "http://example.com/search?q=alice&token=secret", nil)
			require.NoError(t, err)
			tr := &testTransport{kind: transport.KindHTTP, operation: "/example.v1.Search/Find", header: testHeader{}, request: req}
			ctx := context.Background()
			mw := Client()
			if tc.spanKind == ext.SpanKindServer {
				ctx = transport.NewServerContext(ctx, tr)
				mw = Server()
			} else {
				ctx = transport.NewClientContext(ctx, tr)
			}

			_, err = mw(func(context.Context, any) (any, error) { return nil, nil })(ctx, nil)
			require.NoError(t, err)

			span := findSpan(t, mt, operationNameForSpanKind(tc.spanKind), tc.spanKind)
			assert.Equal(t, "http://example.com/search", span.Tag(ext.HTTPURL))
		})
	}
}

func TestClientQueryStringIndependentOfServer(t *testing.T) {
	t.Setenv(envQueryStringDisabled, "true")
	for _, tc := range []struct {
		name          string
		clientSetting string
		want          bool
	}{
		{name: "default", clientSetting: "", want: true},
		{name: "enabled", clientSetting: "true", want: true},
		{name: "disabled", clientSetting: "false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envClientQueryStringEnabled, tc.clientSetting)
			var client, server config
			clientDefaults(&client)
			serverDefaults(&server)
			assert.Equal(t, tc.want, client.queryString)
			assert.False(t, server.queryString)
		})
	}
}

func TestGRPCTransportEndToEnd(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := kratosgrpc.NewServer(
		kratosgrpc.Listener(listener),
		kratosgrpc.Middleware(Server(WithService("kratos-grpc-server"))),
	)
	serverDone := make(chan error, 1)
	go func() {
		serverDone <- server.Start(context.Background())
	}()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		require.NoError(t, server.Stop(ctx))
		require.NoError(t, <-serverDone)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := kratosgrpc.NewClient(
		ctx,
		kratosgrpc.WithEndpoint(listener.Addr().String()),
		kratosgrpc.WithMiddleware(Client(WithService("kratos-grpc-client"))),
	)
	require.NoError(t, err)
	defer conn.Close()

	_, err = grpc_health_v1.NewHealthClient(conn).Check(ctx, &grpc_health_v1.HealthCheckRequest{})
	require.NoError(t, err)

	clientSpan := findSpan(t, mt, "kratos.client.request", ext.SpanKindClient)
	serverSpan := findSpan(t, mt, "kratos.server.request", ext.SpanKindServer)
	assert.Equal(t, clientSpan.TraceID(), serverSpan.TraceID())
	assert.Equal(t, clientSpan.SpanID(), serverSpan.ParentID())
	assert.Equal(t, "kratos-grpc-client", clientSpan.Tag(ext.ServiceName))
	assert.Equal(t, "kratos-grpc-server", serverSpan.Tag(ext.ServiceName))
	assert.Equal(t, "OK", clientSpan.Tag("grpc.code"))
	assert.Equal(t, "OK", serverSpan.Tag("grpc.code"))
}

func TestErrorAndOptions(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	req, err := http.NewRequest(http.MethodGet, "http://example.com/v1/fail", nil)
	require.NoError(t, err)
	tr := &testTransport{
		kind:      transport.KindHTTP,
		operation: "/example.v1.Service/Fail",
		header:    testHeader{},
		request:   req,
	}
	ctx := transport.NewClientContext(context.Background(), tr)
	wantErr := kratoserrors.BadRequest("INVALID_REQUEST", "invalid request")
	next := func(context.Context, any) (any, error) {
		tr.reply = testHeader{}
		return nil, wantErr
	}
	_, err = Client(
		WithService("kratos-client-test"),
		WithSpanOptions(
			tracer.Tag("custom.tag", "custom-value"),
			tracer.ResourceName("custom-resource"),
		),
		NoDebugStack(),
	)(next)(ctx, nil)
	require.ErrorIs(t, err, wantErr)

	span := findSpan(t, mt, "kratos.client.request", ext.SpanKindClient)
	assert.Equal(t, "kratos-client-test", span.Tag(ext.ServiceName))
	assert.Equal(t, instrumentation.ServiceSourceWithServiceOption, span.Tag(ext.KeyServiceSource))
	assert.Equal(t, "custom-value", span.Tag("custom.tag"))
	assert.Equal(t, "custom-resource", span.Tag(ext.ResourceName))
	assert.Equal(t, float64(http.StatusBadRequest), span.Tag("kratos.status_code"))
	assert.Equal(t, "INVALID_REQUEST", span.Tag("kratos.error_reason"))
	assert.Equal(t, "400", span.Tag(ext.HTTPCode))
	assert.Equal(t, wantErr.Error(), span.Tag(ext.ErrorMsg))
	assert.Empty(t, span.Tag(ext.ErrorStack))
}

func TestGRPCInterceptorErrorPolicy(t *testing.T) {
	for _, kind := range []string{ext.SpanKindClient, ext.SpanKindServer} {
		t.Run(kind, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()
			tr := &testTransport{kind: transport.KindGRPC, operation: "/svc/Method", header: testHeader{}}
			ctx := transport.NewClientContext(context.Background(), tr)
			mw := Client()
			if kind == ext.SpanKindServer {
				ctx = transport.NewServerContext(context.Background(), tr)
				mw = Server()
			}
			want := context.DeadlineExceeded
			_, err := mw(func(ctx context.Context, _ any) (any, error) {
				call := ctx.Value(component).(*callState)
				require.Equal(t, kind+":"+tr.Operation(), call.KratosGRPCMethod())
				call.SetGRPCErrorPolicy(func(err error, code codes.Code) bool {
					assert.Equal(t, want, err)
					return code != codes.DeadlineExceeded
				}, false)
				return nil, want
			})(ctx, nil)
			require.ErrorIs(t, err, want)
			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)
			assert.Equal(t, "DeadlineExceeded", spans[0].Tag("grpc.code"))
			assert.Nil(t, spans[0].Tag(ext.ErrorMsg))
		})
	}
}

func TestGRPCExplicitStatusWithContextCause(t *testing.T) {
	for _, cause := range []error{context.DeadlineExceeded, context.Canceled, io.EOF} {
		t.Run(cause.Error(), func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()
			tr := &testTransport{kind: transport.KindGRPC, operation: "/svc/Method", header: testHeader{}}
			want := kratoserrors.ServiceUnavailable("DOWN", "unavailable").WithCause(cause)
			var seen codes.Code
			_, err := Server()(func(ctx context.Context, _ any) (any, error) {
				ctx.Value(component).(*callState).SetGRPCErrorPolicy(func(err error, code codes.Code) bool {
					assert.Same(t, want, err)
					seen = code
					return code != codes.Unavailable
				}, false)
				return nil, want
			})(transport.NewServerContext(t.Context(), tr), nil)
			require.Same(t, want, err)
			assert.Equal(t, codes.Unavailable, seen)
			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)
			assert.Equal(t, "Unavailable", spans[0].Tag("grpc.code"))
			assert.Nil(t, spans[0].Tag(ext.ErrorMsg))
		})
	}
}

func TestGRPCInterceptorNoDebugStack(t *testing.T) {
	tracer.Start(tracer.WithAgentAddr("127.0.0.1:0"), tracer.WithDebugStack(true))
	defer tracer.Stop()
	for _, kind := range []string{ext.SpanKindClient, ext.SpanKindServer} {
		for _, suppress := range []string{"neither", "kratos", "interceptor", "both"} {
			t.Run(kind+"/"+suppress, func(t *testing.T) {
				span := tracer.StartSpan("kratos.request")
				call := new(callState)
				call.SetGRPCErrorPolicy(func(error, codes.Code) bool { return true }, suppress == "interceptor" || suppress == "both")
				cfg := &config{noDebugStack: suppress == "kratos" || suppress == "both"}
				finishSpan(span, &testTransport{kind: transport.KindGRPC}, context.DeadlineExceeded, kind, cfg, 0, call)
				tags := span.AsMap()
				assert.NotEmpty(t, tags[ext.ErrorMsg])
				if suppress == "neither" {
					assert.NotEmpty(t, tags["error.handling_stack"])
				} else {
					assert.Empty(t, tags[ext.ErrorStack])
					assert.Empty(t, tags["error.handling_stack"])
				}
			})
		}
	}
}

func TestGRPCError(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	tr := &testTransport{
		kind:      transport.KindGRPC,
		operation: "/example.v1.Service/Find",
		header:    testHeader{},
	}
	ctx := transport.NewClientContext(context.Background(), tr)
	wantErr := kratoserrors.NotFound("NOT_FOUND", "resource not found")
	next := func(context.Context, any) (any, error) {
		return nil, wantErr
	}
	_, err := Client()(next)(ctx, nil)
	require.ErrorIs(t, err, wantErr)

	span := findSpan(t, mt, "kratos.client.request", ext.SpanKindClient)
	assert.Equal(t, "NotFound", span.Tag("grpc.code"))
	assert.Equal(t, float64(http.StatusNotFound), span.Tag("kratos.status_code"))
	assert.Nil(t, span.Tag(ext.HTTPCode))
}

func TestGRPCEOFIsNotSpanError(t *testing.T) {
	for _, tc := range []struct {
		name          string
		spanKind      string
		operationName string
	}{
		{name: "server", spanKind: ext.SpanKindServer, operationName: "kratos.server.request"},
		{name: "client", spanKind: ext.SpanKindClient, operationName: "kratos.client.request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()

			tr := &testTransport{
				kind:      transport.KindGRPC,
				operation: "/example.v1.Service/Find",
				header:    testHeader{},
			}
			ctx := context.Background()
			mw := Client()
			if tc.spanKind == ext.SpanKindServer {
				ctx = transport.NewServerContext(ctx, tr)
				mw = Server()
			} else {
				ctx = transport.NewClientContext(ctx, tr)
			}

			_, err := mw(func(context.Context, any) (any, error) { return nil, io.EOF })(ctx, nil)
			require.ErrorIs(t, err, io.EOF)

			span := findSpan(t, mt, tc.operationName, tc.spanKind)
			assert.Equal(t, codes.OK.String(), span.Tag("grpc.code"))
			assert.Nil(t, span.Tag(ext.ErrorMsg))
		})
	}
}

func TestGRPCCanceledIsNotSpanError(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	tr := &testTransport{
		kind:      transport.KindGRPC,
		operation: "/example.v1.Service/Find",
		header:    testHeader{},
	}
	ctx := transport.NewClientContext(context.Background(), tr)
	wantErr := status.Error(codes.Canceled, "request canceled")

	_, err := Client()(func(context.Context, any) (any, error) {
		return nil, wantErr
	})(ctx, nil)
	require.ErrorIs(t, err, wantErr)

	span := findSpan(t, mt, "kratos.client.request", ext.SpanKindClient)
	assert.Equal(t, codes.Canceled.String(), span.Tag("grpc.code"))
	assert.Nil(t, span.Tag(ext.ErrorMsg))
}

func TestRawContextCanceledIsNotSpanError(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	tr := &testTransport{
		kind:      transport.KindGRPC,
		operation: "/example.v1.Service/Find",
		header:    testHeader{},
	}
	ctx := transport.NewClientContext(context.Background(), tr)

	_, err := Client()(func(context.Context, any) (any, error) {
		return nil, context.Canceled
	})(ctx, nil)
	require.ErrorIs(t, err, context.Canceled)

	span := findSpan(t, mt, "kratos.client.request", ext.SpanKindClient)
	assert.Equal(t, codes.Canceled.String(), span.Tag("grpc.code"))
	assert.Nil(t, span.Tag(ext.ErrorMsg))
}

func TestHTTPServerClientErrorIsNotSpanError(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	req, err := http.NewRequest(http.MethodGet, "http://example.com/missing", nil)
	require.NoError(t, err)
	tr := &testTransport{
		kind:      transport.KindHTTP,
		operation: "/example.v1.Service/Find",
		header:    testHeader{},
		request:   req,
	}
	ctx := transport.NewServerContext(context.Background(), tr)
	wantErr := kratoserrors.NotFound("NOT_FOUND", "resource not found")

	_, err = Server()(func(context.Context, any) (any, error) {
		return nil, wantErr
	})(ctx, nil)
	require.ErrorIs(t, err, wantErr)

	span := findSpan(t, mt, "kratos.server.request", ext.SpanKindServer)
	assert.Equal(t, "404", span.Tag(ext.HTTPCode))
	assert.Equal(t, float64(http.StatusNotFound), span.Tag("kratos.status_code"))
	assert.Equal(t, "NOT_FOUND", span.Tag("kratos.error_reason"))
	assert.Nil(t, span.Tag(ext.ErrorMsg))
}

func TestHTTPConfiguredErrorStatuses(t *testing.T) {
	tests := []struct {
		name       string
		spanKind   string
		envName    string
		envValue   string
		statusCode int
		opts       []Option
		wantError  bool
	}{
		{name: "server_custom_404", spanKind: ext.SpanKindServer, envName: envServerErrorStatuses, envValue: "400-499", statusCode: http.StatusNotFound, wantError: true},
		{name: "server_option_404", spanKind: ext.SpanKindServer, envName: envServerErrorStatuses, envValue: "", statusCode: http.StatusNotFound, opts: []Option{WithStatusCheck(func(int) bool { return true })}, wantError: true},
		{name: "server_nil_option_404", spanKind: ext.SpanKindServer, envName: envServerErrorStatuses, envValue: "", statusCode: http.StatusNotFound, opts: []Option{WithStatusCheck(nil)}},
		{name: "client_default_503", spanKind: ext.SpanKindClient, envName: envClientErrorStatuses, envValue: "", statusCode: http.StatusServiceUnavailable},
		{name: "client_custom_503", spanKind: ext.SpanKindClient, envName: envClientErrorStatuses, envValue: "500-599", statusCode: http.StatusServiceUnavailable, wantError: true},
		{name: "client_nil_option_503", spanKind: ext.SpanKindClient, envName: envClientErrorStatuses, envValue: "", statusCode: http.StatusServiceUnavailable, opts: []Option{WithStatusCheck(nil)}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(tc.envName, tc.envValue)
			mt := mocktracer.Start()
			defer mt.Stop()

			req, err := http.NewRequest(http.MethodGet, "http://example.com/test", nil)
			require.NoError(t, err)
			tr := &testTransport{kind: transport.KindHTTP, operation: "/example.v1.Service/Test", header: testHeader{}, request: req}
			ctx := context.Background()
			mw := Client(tc.opts...)
			if tc.spanKind == ext.SpanKindServer {
				ctx = transport.NewServerContext(ctx, tr)
				mw = Server(tc.opts...)
			} else {
				ctx = transport.NewClientContext(ctx, tr)
			}
			wantErr := kratoserrors.New(tc.statusCode, "TEST_ERROR", "test error")

			_, err = mw(func(context.Context, any) (any, error) {
				tr.reply = testHeader{}
				return nil, wantErr
			})(ctx, nil)
			require.ErrorIs(t, err, wantErr)

			span := findSpan(t, mt, operationNameForSpanKind(tc.spanKind), tc.spanKind)
			assert.Equal(t, strconv.Itoa(tc.statusCode), span.Tag(ext.HTTPCode))
			if tc.wantError {
				assert.Equal(t, wantErr.Error(), span.Tag(ext.ErrorMsg))
			} else {
				assert.Nil(t, span.Tag(ext.ErrorMsg))
			}
		})
	}
}

func TestNamingSchema(t *testing.T) {
	t.Cleanup(tracer.Stop)

	tests := []struct {
		name       string
		kind       transport.Kind
		spanKind   string
		middleware middleware.Middleware
		wantV0     string
		wantV1     string
	}{
		{name: "http_server", kind: transport.KindHTTP, spanKind: ext.SpanKindServer, middleware: Server(), wantV0: "kratos.server.request", wantV1: "kratos.server.request"},
		{name: "http_client", kind: transport.KindHTTP, spanKind: ext.SpanKindClient, middleware: Client(), wantV0: "kratos.client.request", wantV1: "kratos.client.request"},
		{name: "grpc_server", kind: transport.KindGRPC, spanKind: ext.SpanKindServer, middleware: Server(), wantV0: "kratos.server.request", wantV1: "kratos.server.request"},
		{name: "grpc_client", kind: transport.KindGRPC, spanKind: ext.SpanKindClient, middleware: Client(), wantV0: "kratos.client.request", wantV1: "kratos.client.request"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, schema := range []struct {
				name string
				want string
			}{
				{name: "v0", want: tc.wantV0},
				{name: "v1", want: tc.wantV1},
			} {
				t.Run(schema.name, func(t *testing.T) {
					t.Setenv("DD_TRACE_SPAN_ATTRIBUTE_SCHEMA", schema.name)
					tracer.Start(tracer.WithAgentAddr("127.0.0.1:0"))

					mt := mocktracer.Start()
					defer mt.Stop()
					req, err := http.NewRequest(http.MethodGet, "http://example.com/test", nil)
					require.NoError(t, err)
					tr := &testTransport{kind: tc.kind, operation: "/example.v1.Service/Test", header: testHeader{}, request: req}
					ctx := context.Background()
					if tc.spanKind == ext.SpanKindServer {
						ctx = transport.NewServerContext(ctx, tr)
					} else {
						ctx = transport.NewClientContext(ctx, tr)
					}
					_, err = tc.middleware(func(context.Context, any) (any, error) { return nil, nil })(ctx, nil)
					require.NoError(t, err)
					findSpan(t, mt, schema.want, tc.spanKind)
				})
			}
		})
	}
}

func TestDefaultServiceNameUsesDDService(t *testing.T) {
	// Applications commonly construct middleware before starting the tracer.
	// Keep these instances across the configuration reload to verify that the
	// default service name is resolved lazily when a span starts.
	middlewares := map[string]struct {
		kind       transport.Kind
		spanKind   string
		middleware middleware.Middleware
	}{
		"server": {kind: transport.KindHTTP, spanKind: ext.SpanKindServer, middleware: Server()},
		"client": {kind: transport.KindHTTP, spanKind: ext.SpanKindClient, middleware: Client()},
	}

	t.Cleanup(tracer.Stop)
	t.Setenv("DD_SERVICE", "checkout-api")
	t.Setenv("DD_TRACE_SPAN_ATTRIBUTE_SCHEMA", "v0")
	tracer.Start(tracer.WithAgentAddr("127.0.0.1:0"))

	mt := mocktracer.Start()
	defer mt.Stop()

	for name, tc := range middlewares {
		t.Run(name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, "http://example.com/test", nil)
			require.NoError(t, err)
			tr := &testTransport{kind: tc.kind, operation: "/example.v1.Service/Test", header: testHeader{}, request: req}
			ctx := context.Background()
			if tc.spanKind == ext.SpanKindServer {
				ctx = transport.NewServerContext(ctx, tr)
			} else {
				ctx = transport.NewClientContext(ctx, tr)
			}
			_, err = tc.middleware(func(context.Context, any) (any, error) { return nil, nil })(ctx, nil)
			require.NoError(t, err)

			span := findSpan(t, mt, operationNameForSpanKind(tc.spanKind), tc.spanKind)
			assert.Equal(t, "checkout-api", span.Tag(ext.ServiceName))
		})
	}
}

func TestCachedServiceName(t *testing.T) {
	tracer.Stop()
	var calls atomic.Int32
	serviceName := newCachedServiceName(func() string {
		calls.Add(1)
		return "checkout-api"
	})
	assert.Equal(t, "checkout-api", serviceName.String())
	assert.EqualValues(t, 2, calls.Load(), "service name must not be cached before tracer initialization")

	tracer.Start(tracer.WithAgentAddr("127.0.0.1:0"))
	t.Cleanup(tracer.Stop)
	const goroutines = 100
	results := make(chan string, goroutines)
	var wg sync.WaitGroup
	for range goroutines {
		wg.Go(func() {
			results <- serviceName.String()
		})
	}
	wg.Wait()
	close(results)
	for result := range results {
		assert.Equal(t, "checkout-api", result)
	}
	assert.EqualValues(t, 3, calls.Load(), "service name must be cached once after tracer initialization")

	serviceName = newCachedServiceName(func() string {
		calls.Add(1)
		return "payments-api"
	})
	assert.Equal(t, "payments-api", serviceName.String())
	assert.EqualValues(t, 4, calls.Load(), "service name must be cached after tracer initialization")
}

func TestWithoutTransportContext(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	next := func(_ context.Context, req any) (any, error) {
		return req, nil
	}
	for name, mw := range map[string]middleware.Middleware{
		"server": Server(),
		"client": Client(),
	} {
		t.Run(name, func(t *testing.T) {
			reply, err := mw(next)(context.Background(), name)
			require.NoError(t, err)
			assert.Equal(t, name, reply)
		})
	}
	assert.Empty(t, mt.FinishedSpans())
}

func TestSplitOperation(t *testing.T) {
	for _, tc := range []struct {
		operation string
		service   string
		method    string
	}{
		{operation: "/helloworld.v1.Greeter/SayHello", service: "helloworld.v1.Greeter", method: "SayHello"},
		{operation: "health", service: "health"},
		{},
	} {
		t.Run(tc.operation, func(t *testing.T) {
			service, method := splitOperation(tc.operation)
			assert.Equal(t, tc.service, service)
			assert.Equal(t, tc.method, method)
		})
	}
}

func TestResourceName(t *testing.T) {
	req, err := http.NewRequest(http.MethodGet, "http://example.com/users/alice", nil)
	require.NoError(t, err)

	for _, tc := range []struct {
		name string
		tr   *testTransport
		want string
	}{
		{name: "operation", tr: &testTransport{operation: "/example.v1.Service/Get"}, want: "/example.v1.Service/Get"},
		{name: "http_method_and_template", tr: &testTransport{kind: transport.KindHTTP, request: req, pathTemplate: "/users/{name}"}, want: "GET /users/{name}"},
		{name: "http_without_template", tr: &testTransport{kind: transport.KindHTTP, request: req}, want: "unknown"},
		{name: "grpc_without_operation", tr: &testTransport{kind: transport.KindGRPC}, want: "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, resourceName(tc.tr))
		})
	}
}

func TestEndpointHostPort(t *testing.T) {
	for _, tc := range []struct {
		endpoint string
		host     string
		port     string
	}{
		{endpoint: "localhost:50051", host: "localhost", port: "50051"},
		{endpoint: "dns:///payments.internal:8443", host: "payments.internal", port: "8443"},
		{endpoint: "dns:payments.internal:8443", host: "payments.internal", port: "8443"},
		{endpoint: "dns:/payments.internal:8443", host: "payments.internal", port: "8443"},
		{endpoint: "passthrough:payments.internal:8443", host: "payments.internal", port: "8443"},
		{endpoint: "dns://payments.internal:8443", host: "payments.internal", port: "8443"},
		{endpoint: "dns://resolver.example/payments.internal:8443", host: "payments.internal", port: "8443"},
		{endpoint: "dns://resolver.example/[2001:db8::1]:8443", host: "2001:db8::1", port: "8443"},
		{endpoint: "dns:///payments.internal", host: "payments.internal"},
		{endpoint: "dns:///%zz"},
		{endpoint: "unix:///tmp/kratos.sock"},
		{endpoint: "unix:/tmp/kratos.sock"},
		{endpoint: "unix-abstract:/kratos.sock"},
		{},
	} {
		t.Run(tc.endpoint, func(t *testing.T) {
			host, port := endpointHostPort(tc.endpoint)
			assert.Equal(t, tc.host, host)
			assert.Equal(t, tc.port, port)
		})
	}
}

func TestHeaderCarrierStopsOnError(t *testing.T) {
	wantErr := errors.New("stop iteration")
	carrier := headerCarrier{Header: testHeader{"x-test": {"first", "second"}}}
	var values []string

	err := carrier.ForeachKey(func(_ string, value string) error {
		values = append(values, value)
		if value == "second" {
			return wantErr
		}
		return nil
	})

	require.ErrorIs(t, err, wantErr)
	assert.Equal(t, []string{"first", "second"}, values)
}

func BenchmarkHTTPServerMiddleware(b *testing.B) {
	tracer.Start(tracer.WithLogger(discardLogger{}))
	defer tracer.Stop()

	req, err := http.NewRequest(http.MethodGet, "http://example.com/v1/greeters/alice", nil)
	require.NoError(b, err)
	tr := &testTransport{
		kind:         transport.KindHTTP,
		operation:    "/helloworld.v1.Greeter/SayHello",
		header:       testHeader{},
		request:      req,
		pathTemplate: "/v1/greeters/{name}",
	}
	ctx := transport.NewServerContext(context.Background(), tr)
	baseline := func(_ context.Context, req any) (any, error) {
		return req, nil
	}
	instrumented := Server()(baseline)

	b.Run("baseline", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := baseline(ctx, nil); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("instrumented", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := instrumented(ctx, nil); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkHTTPServerPanicNoStack(b *testing.B) {
	tracer.Start(tracer.WithLogger(discardLogger{}), tracer.WithDebugStack(false))
	defer tracer.Stop()
	req, err := http.NewRequest(http.MethodGet, "http://example.com/panic", nil)
	require.NoError(b, err)
	ctx := transport.NewServerContext(context.Background(), &testTransport{
		kind: transport.KindHTTP, header: testHeader{}, request: req, pathTemplate: "/panic",
	})
	handler := Server()(func(context.Context, any) (any, error) { panic("boom") })
	b.ReportAllocs()
	for b.Loop() {
		func() {
			defer func() { _ = recover() }()
			_, _ = handler(ctx, nil)
		}()
	}
}

type discardLogger struct{}

func (discardLogger) Log(string) {}

func findSpan(t *testing.T, mt mocktracer.Tracer, operation, spanKind string) *mocktracer.Span {
	t.Helper()
	for _, span := range mt.FinishedSpans() {
		if span.OperationName() == operation && span.Tag(ext.SpanKind) == spanKind {
			return span
		}
	}
	require.FailNow(t, "span not found", "operation: %s, span.kind: %s", operation, spanKind)
	return nil
}

func operationNameForSpanKind(spanKind string) string {
	if spanKind == ext.SpanKindClient {
		return "kratos.client.request"
	}
	return "kratos.server.request"
}

type testHeader map[string][]string

func (h testHeader) Get(key string) string {
	values := h.Values(key)
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

func (h testHeader) Set(key, value string) {
	h[key] = []string{value}
}

func (h testHeader) Add(key, value string) {
	h[key] = append(h[key], value)
}

func (h testHeader) Keys() []string {
	keys := make([]string, 0, len(h))
	for key := range h {
		keys = append(keys, key)
	}
	return keys
}

func (h testHeader) Values(key string) []string {
	return h[key]
}

type testTransport struct {
	kind         transport.Kind
	endpoint     string
	operation    string
	header       testHeader
	reply        testHeader
	request      *http.Request
	pathTemplate string
}

var _ kratoshttp.Transporter = (*testTransport)(nil)

func (tr *testTransport) Kind() transport.Kind            { return tr.kind }
func (tr *testTransport) Endpoint() string                { return tr.endpoint }
func (tr *testTransport) Operation() string               { return tr.operation }
func (tr *testTransport) RequestHeader() transport.Header { return tr.header }
func (tr *testTransport) ReplyHeader() transport.Header   { return tr.reply }
func (tr *testTransport) Request() *http.Request          { return tr.request }
func (tr *testTransport) PathTemplate() string            { return tr.pathTemplate }
