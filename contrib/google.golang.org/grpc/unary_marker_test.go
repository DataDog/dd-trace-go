// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package grpc

import (
	"context"
	"errors"
	"maps"
	"strconv"
	"strings"
	"testing"

	"github.com/DataDog/dd-trace-go/contrib/google.golang.org/grpc/v2/internal/grpcutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/x/llmobstest"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/x/tracertest"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"
)

type testKratosCall struct {
	key          string
	check        func(error, codes.Code) bool
	noDebugStack bool
}

func (c *testKratosCall) KratosGRPCMethod() string { return c.key }
func (c *testKratosCall) SetGRPCErrorPolicy(check func(error, codes.Code) bool, noDebugStack bool) {
	c.check, c.noDebugStack = check, noDebugStack
}

func TestUnaryMarkerSampling(t *testing.T) {
	const method = "/example.Service/Call"
	for _, kind := range []string{ext.SpanKindClient, ext.SpanKindServer} {
		for _, tc := range []struct {
			tag      string
			priority int
		}{
			{ext.ManualDrop, ext.PriorityUserReject},
			{ext.ManualKeep, ext.PriorityUserKeep},
		} {
			t.Run(kind+"/"+tc.tag, func(t *testing.T) {
				mt := mocktracer.Start()
				defer mt.Stop()
				span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
				call := &testKratosCall{key: kind + ":" + method}
				ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, call)
				opts := []Option{WithCustomTag(tc.tag, true), WithCustomTag("source", "interceptor")}
				if kind == ext.SpanKindClient {
					span.SetBaggageItem("tenant", "original")
					ctx = metadata.NewOutgoingContext(ctx, metadata.Pairs("baggage", "tenant=original", tracer.DefaultPriorityHeader, "0"))
					ctx = metadata.AppendToOutgoingContext(ctx, "baggage", "added=later")
					err := UnaryClientInterceptor(opts...)(ctx, method, nil, nil, nil, func(ctx context.Context, _ string, _, _ any, _ *grpc.ClientConn, _ ...grpc.CallOption) error {
						md, _ := metadata.FromOutgoingContext(ctx)
						assert.Equal(t, []string{"tenant=original", "added=later"}, md.Get("baggage"))
						assert.Equal(t, []string{strconv.Itoa(tc.priority)}, md.Get(tracer.DefaultPriorityHeader))
						return nil
					})
					require.NoError(t, err)
				} else {
					_, err := UnaryServerInterceptor(opts...)(ctx, nil, &grpc.UnaryServerInfo{FullMethod: method}, func(context.Context, any) (any, error) {
						return nil, nil
					})
					require.NoError(t, err)
				}
				priority, ok := span.Context().SamplingPriority()
				assert.True(t, ok)
				assert.Equal(t, tc.priority, priority)
				span.Finish()
				spans := mt.FinishedSpans()
				require.Len(t, spans, 1)
				assert.Equal(t, "interceptor", spans[0].Tag("source"))
			})
		}
	}
}

func TestUnaryMarkerCustomPriorityHeader(t *testing.T) {
	const method = "/example.Service/Call"
	const header = "x-custom-priority"
	t.Setenv("DD_TRACE_PROPAGATION_STYLE_INJECT", "datadog,baggage")
	p := tracer.NewPropagator(&tracer.PropagatorConfig{PriorityHeader: header})
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	for _, alreadyDropped := range []bool{false, true} {
		span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
		defer span.Finish()
		span.SetBaggageItem("tenant", "original")
		ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, &testKratosCall{key: ext.SpanKindClient + ":" + method})
		ctx = metadata.NewOutgoingContext(ctx, metadata.Pairs(header, "1", "baggage", "tenant=original,extra=later", "user-key", "value"))
		if alreadyDropped {
			// Another interceptor changed the span after Kratos injected its headers.
			span.SetTag(ext.ManualDrop, true)
		}
		intercept := UnaryClientInterceptor(WithCustomTag(ext.ManualDrop, true))
		err := intercept(ctx, method, nil, nil, nil, func(ctx context.Context, _ string, _, _ any, _ *grpc.ClientConn, _ ...grpc.CallOption) error {
			md, _ := metadata.FromOutgoingContext(ctx)
			assert.Equal(t, []string{"-1"}, md.Get(header))
			assert.Equal(t, []string{"tenant=original,extra=later"}, md.Get("baggage"))
			assert.Equal(t, []string{"value"}, md.Get("user-key"))
			return nil
		})
		require.NoError(t, err)
	}
}

func TestUnaryMarkerSamplingPreservesOutgoingContext(t *testing.T) {
	const method = "/example.Service/Call"
	const priority = "ot-baggage-priority"
	p := tracer.NewPropagator(&tracer.PropagatorConfig{
		PriorityHeader: priority, BaggagePrefix: "custom-", ParentHeader: "custom-parent",
		InjectStyle: "datadog,tracecontext,b3,b3 single header,baggage",
	})
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	for _, tc := range []struct {
		tag, initial, want, sampled string
	}{
		{ext.ManualKeep, ext.ManualDrop, "2", "1"},
		{ext.ManualDrop, ext.ManualKeep, "-1", "0"},
	} {
		t.Run(tc.tag, func(t *testing.T) {
			span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
			defer span.Finish()
			span.SetTag(tc.initial, true)
			span.SetBaggageItem("tenant", "original")
			child, _ := tracer.StartSpanFromContext(ctx, "interceptor")
			defer child.Finish()
			out := metadata.MD{}
			require.NoError(t, tracer.Inject(child.Context(), grpcutil.MDCarrier(out)))
			// A previous interceptor appended a new parent. Both refreshed
			// W3C fields must describe the same outgoing span.
			parent := out.Get("traceparent")[0]
			out.Set("traceparent", "00-11111111111111111111111111111111-2222222222222222-00", parent)
			out.Set("custom-tenant", "later")
			out.Set("tracestate", "vendor=current-value, dd=s:0;p:0000000000000001;o:current;t.dm:-0;t.other:keep", "ot=rv:123456789abcde;th:0;future:keep,other=ok")
			ctx = metadata.NewOutgoingContext(ctx, out)
			ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, &testKratosCall{key: ext.SpanKindClient + ":" + method})
			intercept := UnaryClientInterceptor(WithCustomTag(tc.tag, true))
			err := intercept(ctx, method, nil, nil, nil, func(ctx context.Context, _ string, _, _ any, _ *grpc.ClientConn, _ ...grpc.CallOption) error {
				md, _ := metadata.FromOutgoingContext(ctx)
				for _, key := range []string{"custom-tenant", "custom-parent", "x-b3-traceid", "x-b3-spanid", tracer.DefaultTraceIDHeader} {
					assert.Equal(t, out.Get(key), md.Get(key), key)
				}
				assert.Equal(t, []string{tc.want}, md.Get(priority))
				assert.Equal(t, []string{tc.sampled}, md.Get("x-b3-sampled"))
				for _, key := range []string{"traceparent", "b3"} {
					values := out.Get(key)
					original := values[len(values)-1]
					assert.Equal(t, []string{original[:len(original)-1] + tc.sampled}, md.Get(key), key)
				}
				assert.Contains(t, md.Get("tracestate")[0], "dd=s:"+tc.want+";p:"+strings.Split(parent, "-")[2])
				state := strings.Join(md.Get("tracestate"), ",")
				assert.Contains(t, state, ";o:current;t.other:keep")
				assert.Contains(t, state, ",vendor=current-value,ot=rv:123456789abcde;future:keep,other=ok")
				assert.NotContains(t, state, "th:0")
				assert.NotContains(t, state, "t.dm:-0")
				assert.Equal(t, tc.tag == ext.ManualKeep, strings.Contains(state, "t.dm:-4"))
				return nil
			})
			require.NoError(t, err)
		})
	}
}

func TestInjectSpanLLMObsCallerBaggage(t *testing.T) {
	t.Setenv("DD_TRACE_PROPAGATION_STYLE", "datadog,baggage")
	_, _, err := tracertest.Bootstrap(t, tracer.WithLogStartup(false), llmobstest.New(t).TracerOption(),
		tracer.WithLLMObsEnabled(true), tracer.WithLLMObsMLApp("test-app"))
	require.NoError(t, err)
	parent, err := tracer.Extract(tracer.TextMapCarrier{
		tracer.DefaultTraceIDHeader: "123", tracer.DefaultParentIDHeader: "456",
		"baggage": "llmobs.parent_id=555,llmobs.trace_id=6928d1a700000000abcdef0123456789",
	})
	require.NoError(t, err)
	span, ctx := tracer.StartSpanFromContext(t.Context(), "client", tracer.ChildOf(parent))
	defer span.Finish()
	ctx = metadata.AppendToOutgoingContext(ctx, "baggage", "empty=,tenant=acme;p=1", "baggage", "blank=   ,region=west")
	md, _ := metadata.FromOutgoingContext(injectSpanIntoContext(ctx))
	require.Len(t, md.Get("baggage"), 1)
	header := md.Get("baggage")[0]
	assert.Contains(t, header, "llmobs.parent_id=555")
	assert.NotContains(t, header, "empty=")
	assert.NotContains(t, header, "blank=")
	assert.Equal(t, 1, strings.Count(header, "tenant=acme;p=1"))
	assert.Contains(t, header, "region=west")
	extracted, err := tracer.Extract(grpcutil.MDCarrier(md))
	require.NoError(t, err)
	items := map[string]string{}
	extracted.ForeachBaggageItem(func(k, v string) bool {
		items[k] = v
		return true
	})
	assert.Equal(t, "acme;p=1", items["tenant"])
	assert.Equal(t, "west", items["region"])
}

func TestInjectSpanRetainsCallerBaggage(t *testing.T) {
	t.Setenv("DD_TRACE_PROPAGATION_STYLE_INJECT", "tracecontext,baggage")
	mt := mocktracer.Start()
	defer mt.Stop()
	span, ctx := tracer.StartSpanFromContext(t.Context(), "client")
	defer span.Finish()
	span.SetBaggageItem("span", "value")
	ctx = metadata.AppendToOutgoingContext(ctx, "baggage", "caller=first", "baggage", "other=second", "traceparent", "old")
	md, _ := metadata.FromOutgoingContext(injectSpanIntoContext(ctx))
	assert.Equal(t, []string{"span=value,caller=first,other=second"}, md.Get("baggage"))
	require.Len(t, md.Get("traceparent"), 1)
	assert.NotEqual(t, "old", md.Get("traceparent")[0])
}

func TestUnaryMarkerSamplingBudget(t *testing.T) {
	const method = "/example.Service/Call"
	const tags = "_dd.p.tid=1111222233334444,_dd.p.test=1234567890"
	const decision = ",_dd.p.dm=-4"
	for _, limit := range []int{len(tags), len(tags) + len(decision) - 1, len(tags) + len(decision)} {
		t.Run(strconv.Itoa(limit), func(t *testing.T) {
			p := tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog", ExtractStyle: "datadog", MaxTagsHeaderLen: limit})
			require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
			defer tracer.Stop()
			span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
			defer span.Finish()
			ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, &testKratosCall{key: ext.SpanKindClient + ":" + method})
			ctx = metadata.AppendToOutgoingContext(ctx, tracer.DefaultTraceIDHeader, "123", tracer.DefaultParentIDHeader, "456",
				tracer.DefaultPriorityHeader, "0", "x-datadog-tags", tags)
			cfg := new(config)
			WithCustomTag(ext.ManualKeep, true).apply(cfg)
			ctx, _ = cfg.matchKratos(ctx, ext.SpanKindClient, method)
			md, _ := metadata.FromOutgoingContext(ctx)
			want := tags
			if limit == len(tags)+len(decision) {
				want += decision
			}
			assert.Equal(t, []string{want}, md.Get("x-datadog-tags"))
			assert.Equal(t, []string{"2"}, md.Get(tracer.DefaultPriorityHeader))
			parent, err := tracer.Extract(grpcutil.MDCarrier(md))
			require.NoError(t, err)
			assert.Equal(t, "1111222233334444000000000000007b", parent.TraceID())
		})
	}
}

func TestSamplingTracestateThresholdOnly(t *testing.T) {
	out := metadata.Pairs("tracestate", "vendor=keep, ot=th:8")
	assert.Equal(t, "dd=s:-1,vendor=keep", samplingTracestate(out, nil, "dd=s:-1"))
}

func TestUnaryMarkerRuleHandoff(t *testing.T) {
	const method = "/example.Service/Call"
	tenant := func(value string, rate float64) tracer.Rule {
		return tracer.Rule{Tags: map[string]string{"tenant": value}, Rate: rate}
	}
	keep := tracer.Rule{Rate: 1}
	for _, tc := range []struct {
		name  string
		rules []tracer.Rule
		opt   Option
		want  int
	}{
		{"limiter", []tracer.Rule{keep}, WithCustomTag("unrelated", "value"), ext.PriorityUserKeep},
		{"discard", []tracer.Rule{tenant("discard", 0), keep}, WithCustomTag("tenant", "discard"), ext.PriorityUserReject},
		{"appsec", []tracer.Rule{{ServiceGlob: "payments", Rate: 0}, keep}, WithService("payments"), ext.PriorityUserKeep},
		{"appsec-b3", []tracer.Rule{{Rate: 0}}, WithService("payments"), ext.PriorityUserKeep},
		{"response", []tracer.Rule{{Tags: map[string]string{"grpc.code": "Unavailable"}, Rate: 1}}, WithCustomTag("unrelated", "value"), ext.PriorityUserKeep},
		{"service", []tracer.Rule{{ServiceGlob: "payments", Rate: 0}, keep}, WithService("payments"), ext.PriorityUserReject},
		{"no-match", []tracer.Rule{tenant("early", 1), tenant("late", 0)}, WithCustomTag("tenant", "unknown"), ext.PriorityUserKeep},
		{"mechanism", []tracer.Rule{tenant("customer", 1), keep}, WithCustomTag("tenant", "customer"), ext.PriorityUserKeep},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "limiter" || tc.name == "discard" {
				t.Setenv("DD_TRACE_RATE_LIMIT", "2")
			}
			rules := tracer.TraceSamplingRules(tc.rules...)
			if tc.name == "mechanism" {
				rules[0].Provenance = tracer.Customer
			}
			style := "datadog,tracecontext"
			if tc.name == "appsec-b3" {
				style = "b3"
			}
			p := tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: style, MaxTagsHeaderLen: 512})
			require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithService("app"), tracer.WithSamplingRules(rules), tracer.WithPropagator(p)))
			defer tracer.Stop()
			span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.client.request", tracer.Tag("tenant", "early"))
			ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, &testKratosCall{key: ext.SpanKindClient + ":" + method})
			md := metadata.MD{}
			require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(md)}))
			if tc.name == "appsec-b3" {
				require.Equal(t, []string{"0"}, md.Get("x-b3-sampled"))
			} else if tc.name != "response" {
				require.Equal(t, []string{"2"}, md.Get(tracer.DefaultPriorityHeader))
			}
			cfg := new(config)
			tc.opt.apply(cfg)
			if tc.name == "appsec" || tc.name == "appsec-b3" {
				WithCustomTag(ext.ManualKeep, 5).apply(cfg)
			}
			ctx, owner := cfg.matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
			require.Same(t, span, owner)
			got, _ := metadata.FromOutgoingContext(ctx)
			if tc.name == "response" {
				span.SetTag("grpc.code", "Unavailable")
			} else if tc.name == "appsec-b3" {
				assert.Equal(t, []string{"1"}, got.Get("x-b3-sampled"))
			} else {
				assert.Equal(t, []string{strconv.Itoa(tc.want)}, got.Get(tracer.DefaultPriorityHeader))
			}
			if tc.name == "appsec" {
				assert.Contains(t, strings.Join(got.Get("x-datadog-tags"), ","), "_dd.p.dm=-5")
			}
			if tc.name == "mechanism" {
				assert.Contains(t, strings.Join(got.Get("tracestate"), ","), "t.dm:-11")
				assert.Contains(t, strings.Join(got.Get("x-datadog-tags"), ","), "_dd.p.dm=-11")
			}
			span.SetTag("tenant", "late")
			span.Finish()
			assert.Equal(t, float64(tc.want), span.AsMap()["_sampling_priority_v1"])
			if tc.name == "discard" {
				next := tracer.StartSpan("next")
				defer next.Finish()
				wire := metadata.MD{}
				require.NoError(t, tracer.Inject(next.Context(), grpcutil.MDCarrier(wire)))
				assert.Equal(t, []string{"2"}, wire.Get(tracer.DefaultPriorityHeader))
			}
		})
	}
}

type w3cOnlyWriter struct{ tracer.TextMapWriter }

func (w w3cOnlyWriter) Set(k, v string) {
	if !strings.HasPrefix(k, "x-datadog-") {
		w.TextMapWriter.Set(k, v)
	}
}

type decimalPropagator struct {
	tracer.Propagator
	mode string
}

func (p decimalPropagator) Inject(sc *tracer.SpanContext, carrier any) error {
	w := carrier.(tracer.TextMapWriter)
	traceKey := "custom-id"
	switch p.mode {
	case "w3c", "filtered", "duplicate", "flag", "stripped", "copy", "empty", "diagnostic", "numeric", "log", "log-flag", "parent-request":
		if p.mode == "filtered" {
			carrier = w3cOnlyWriter{w}
		}
		if err := p.Propagator.Inject(sc, carrier); err != nil {
			return err
		}
		if p.mode == "duplicate" {
			w.Set("x-static", "same")
			w.Set("x-static", "same")
		}
		if p.mode == "stripped" || p.mode == "copy" || p.mode == "empty" || p.mode == "diagnostic" {
			w.Set("operation", strconv.FormatUint(sc.TraceIDLower(), 10))
			w.Set("operation-parent", strconv.FormatUint(sc.SpanID(), 10))
			priority, _ := sc.SamplingPriority()
			if p.mode == "diagnostic" {
				w.Set("sample", strconv.Itoa(priority))
			} else if p.mode == "stripped" {
				w.Set("sample", strconv.FormatBool(priority > 0))
			} else if priority > 0 {
				sc.ForeachBaggageItem(func(k, v string) bool {
					w.Set("ot-baggage-"+k, v)
					return true
				})
			}
			return nil
		}
		w.Set("x-request-id", strconv.FormatUint(sc.TraceIDLower(), 10))
		if p.mode == "log-flag" || p.mode == "parent-request" {
			parent := "log-parent"
			if p.mode == "parent-request" {
				parent = "x-parent-request-id"
			}
			w.Set(parent, strconv.FormatUint(sc.SpanID(), 10))
			priority, _ := sc.SamplingPriority()
			w.Set("x-sampled", strconv.FormatBool(priority > 0))
			return nil
		}
		w.Set("x-correlation-id", strconv.FormatUint(sc.SpanID(), 10))
		if p.mode == "log" {
			priority, _ := sc.SamplingPriority()
			w.Set("log-priority", strconv.Itoa(priority))
		} else if p.mode == "numeric" {
			priority, _ := sc.SamplingPriority()
			w.Set("diagnostic", strconv.Itoa(priority))
		} else if p.mode == "flag" {
			priority, _ := sc.SamplingPriority()
			w.Set("x-sampled", strconv.FormatBool(priority > 0))
		}
		return nil
	}
	if p.mode == "span-mirrors" || p.mode == "partial-logs" || p.mode == "late-priority" {
		w.Set("request-id", strconv.FormatUint(sc.TraceIDLower(), 10))
		w.Set("correlation-id", strconv.FormatUint(sc.SpanID(), 10))
		priority, _ := sc.SamplingPriority()
		if p.mode == "span-mirrors" {
			w.Set("custom-priority", strconv.Itoa(priority))
		}
		w.Set("span-id", strconv.FormatUint(sc.SpanID(), 10))
		parent := "span-copy"
		if p.mode == "partial-logs" {
			parent = "diagnostic-parent"
		}
		w.Set(parent, strconv.FormatUint(sc.SpanID(), 10))
		if p.mode != "span-mirrors" {
			w.Set("custom-priority", strconv.Itoa(priority))
		}
		return p.Propagator.Inject(sc, carrier)
	}
	if p.mode == "prefix" || p.mode == "priority-first" || p.mode == "separated" {
		w.Set("x-request-id", strconv.FormatUint(sc.TraceIDLower(), 10))
		w.Set("x-correlation-id", strconv.FormatUint(sc.SpanID(), 10))
	}
	if p.mode == "priority-first" {
		priority, _ := sc.SamplingPriority()
		w.Set("custom-priority", strconv.Itoa(priority))
	}
	if p.mode == "pairs" {
		w.Set("first-id", strconv.FormatUint(sc.TraceIDLower(), 10))
		w.Set("first-parent", strconv.FormatUint(sc.SpanID(), 10))
	}
	if p.mode == "correlations" {
		traceKey = tracer.DefaultTraceIDHeader
	} else if p.mode == "dual" {
		w.Set(tracer.DefaultTraceIDHeader, strconv.FormatUint(sc.TraceIDLower(), 10))
	}
	w.Set(traceKey, strconv.FormatUint(sc.TraceIDLower(), 10))
	w.Set("custom-parent", strconv.FormatUint(sc.SpanID(), 10))
	switch p.mode {
	case "priority-first":
		return nil
	case "separated":
		w.Set("tenant", "example")
	case "interleaved":
		w.Set("x-request-id", strconv.FormatUint(sc.TraceIDLower(), 10))
		w.Set("x-correlation-id", strconv.FormatUint(sc.SpanID(), 10))
	}
	if p.mode == "correlations" {
		w.Set("x-request-id", strconv.FormatUint(sc.SpanID(), 10))
		w.Set("x-correlation-id", strconv.FormatUint(sc.SpanID(), 10))
	}
	priority, _ := sc.SamplingPriority()
	if p.mode == "boolean" {
		w.Set("custom-priority", strconv.FormatBool(priority > 0))
		return p.Propagator.Inject(sc, carrier)
	}
	if p.mode == "mirror" {
		w.Set("log-parent", strconv.FormatUint(sc.SpanID(), 10))
		w.Set("custom-priority", strconv.Itoa(priority))
		return p.Propagator.Inject(sc, carrier)
	}
	if p.mode == "overwrite" {
		if priority > 0 {
			sc.ForeachBaggageItem(func(_, v string) bool {
				w.Set("custom-keep", v)
				return true
			})
			w.Set("custom-keep", "yes")
		}
		return p.Propagator.Inject(sc, carrier)
	}
	w.Set("custom-priority", strconv.Itoa(priority))
	if p.mode == "standalone-w3c" || p.mode == "prefix" || p.mode == "pairs" || p.mode == "interleaved" || p.mode == "separated" {
		return p.Propagator.Inject(sc, carrier)
	}
	return nil
}

func TestUnaryMarkerW3CWithoutDatadog(t *testing.T) {
	for _, style := range []string{"datadog,tracecontext", "tracecontext", "filtered", "duplicate", "flag", "filtered-keep", "stripped", "copy", "empty", "diagnostic", "numeric", "log", "log-flag", "parent-request"} {
		t.Run(style, func(t *testing.T) {
			testW3CWithoutDatadog(t, style)
		})
	}
}

func testW3CWithoutDatadog(t *testing.T, style string) {
	t.Setenv("DD_TRACE_128_BIT_TRACEID_GENERATION_ENABLED", "true")
	mode := "w3c"
	keepOnly := style == "filtered-keep"
	switch style {
	case "filtered", "filtered-keep":
		mode, style = "filtered", "datadog,tracecontext"
	case "duplicate", "flag", "stripped", "copy", "empty", "diagnostic", "numeric", "log", "log-flag", "parent-request":
		mode, style = style, "tracecontext"
	}
	p := decimalPropagator{tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: style, MaxTagsHeaderLen: 512}), mode}
	if keepOnly {
		p.Propagator = keepOnlyPropagator{p.Propagator}
	}
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
	defer span.Finish()
	if mode == "copy" {
		span.SetBaggageItem("tenant", "acme")
	} else if mode == "empty" {
		span.SetBaggageItem("tenant", "")
	}
	span.SetTag(ext.ManualDrop, true)
	md := metadata.MD{}
	require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(md)}))
	if mode == "duplicate" {
		require.Len(t, md.Get("x-static"), 2)
		md.Set("x-static", "same") // Kratos uses replacement semantics.
	} else if mode == "filtered" {
		require.Empty(t, md.Get(tracer.DefaultTraceIDHeader))
	} else if style != "tracecontext" {
		require.Contains(t, strings.Join(md.Get("x-datadog-tags"), ","), "_dd.p.tid=")
	}
	const method = "/example.Service/Call"
	call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, ext.PriorityUserReject, md.Copy()}
	ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, call)
	for k := range md {
		if strings.HasPrefix(k, "x-datadog-") {
			delete(md, k)
		}
	}
	require.Len(t, md.Get("traceparent"), 1)
	parent := md.Get("traceparent")[0]
	require.True(t, strings.HasSuffix(parent, "-00"))
	id := "x-request-id"
	if mode == "log" {
		md.Delete("log-priority")
	}
	if mode == "stripped" || mode == "copy" || mode == "empty" || mode == "diagnostic" {
		id = "operation"
		md.Delete("sample")
	}
	md.Set(id, "456")
	span.SetTag(ext.ManualKeep, true)
	ctx, _ = new(config).matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
	out, _ := metadata.FromOutgoingContext(ctx)
	assert.Equal(t, []string{strings.TrimSuffix(parent, "00") + "01"}, out.Get("traceparent"))
	assert.Equal(t, []string{"456"}, out.Get(id))
	if mode == "flag" || mode == "log-flag" || mode == "parent-request" {
		assert.Equal(t, []string{"true"}, out.Get("x-sampled"))
	}
	if keepOnly {
		assert.Equal(t, []string{"yes"}, out.Get("x-keep"))
	}
	assert.NotContains(t, out, tracer.DefaultPriorityHeader)
	assert.NotContains(t, out, "x-datadog-tags")
}

func TestUnaryMarkerReplacementTrace(t *testing.T) {
	const method = "/example.Service/Call"
	for _, style := range []string{"tracecontext", "datadog", "b3", "b3 single header", "repeated", "wrapped", "standalone", "correlations", "dual"} {
		t.Run(style, func(t *testing.T) {
			inject := style
			custom := style == "standalone" || style == "correlations" || style == "dual"
			if style == "repeated" || custom {
				inject = "datadog"
				t.Setenv("DD_TRACE_128_BIT_TRACEID_GENERATION_ENABLED", "false")
			}
			p := tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: inject, TraceHeader: "custom-trace"})
			if style == "wrapped" {
				p = writerOnlyPropagator{tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog", MaxTagsHeaderLen: 512})}
			} else if custom {
				p = decimalPropagator{p, style}
			}
			rules := tracer.TraceSamplingRules(tracer.Rule{Tags: map[string]string{"tenant": "drop"}, Rate: 0}, tracer.Rule{Rate: 1})
			require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithSamplingRules(rules), tracer.WithPropagator(p)))
			defer tracer.Stop()
			span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.client.request")
			defer span.Finish()
			ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, &testKratosCall{key: ext.SpanKindClient + ":" + method})
			staged := metadata.MD{}
			require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(staged)}))
			other := tracer.StartSpan("replacement")
			defer other.Finish()
			md := metadata.MD{}
			require.NoError(t, tracer.Inject(other.Context(), grpcutil.MDCarrier(md)))
			require.NotEmpty(t, md)
			if style == "repeated" {
				md = metadata.Join(staged, md)
			} else if style == "dual" {
				md.Delete(tracer.DefaultTraceIDHeader)
			} else if style == "correlations" {
				md.Set("x-request-id", staged.Get("x-request-id")...)
				md.Set("x-correlation-id", staged.Get("x-correlation-id")...)
			}
			cfg := new(config)
			WithCustomTag("tenant", "drop").apply(cfg)
			ctx, _ = cfg.matchKratos(metadata.NewOutgoingContext(ctx, md.Copy()), ext.SpanKindClient, method)
			got, _ := metadata.FromOutgoingContext(ctx)
			assert.Equal(t, md, got)
		})
	}
}

func TestUnaryMarkerPaddedB3(t *testing.T) {
	const method = "/example.Service/Call"
	t.Setenv("DD_TRACE_128_BIT_TRACEID_GENERATION_ENABLED", "false")
	for _, tc := range []struct{ style, key string }{
		{"b3", "x-b3-traceid"},
		{"b3 single header", "b3"},
	} {
		t.Run(tc.style, func(t *testing.T) {
			p := tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: tc.style, ExtractStyle: tc.style})
			rules := tracer.TraceSamplingRules(tracer.Rule{ServiceGlob: "payments", Rate: 0}, tracer.Rule{Rate: 1})
			require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithSamplingRules(rules), tracer.WithPropagator(p)))
			defer tracer.Stop()
			span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.client.request")
			defer span.Finish()
			ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, &testKratosCall{key: ext.SpanKindClient + ":" + method})
			md := metadata.MD{}
			require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(md)}))
			md.Set(tc.key, "0000000000000000"+md.Get(tc.key)[0])
			cfg := new(config)
			WithService("payments").apply(cfg)
			ctx, _ = cfg.matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
			got, _ := metadata.FromOutgoingContext(ctx)
			peer, err := tracer.Extract(grpcutil.MDCarrier(got))
			require.NoError(t, err)
			assert.Equal(t, span.Context().TraceID(), peer.TraceID())
			priority, ok := peer.SamplingPriority()
			require.True(t, ok)
			assert.LessOrEqual(t, priority, 0)
		})
	}
}

func TestSamplingTracestateRuleProbability(t *testing.T) {
	const probability = "rv:123456789abcde;th:8"
	for _, priority := range []string{"2", "-1"} {
		out := metadata.Pairs("tracestate", "dd=s:1,ot=future:keep;th:2;rv:00000000000000,vendor=ok")
		got := samplingTracestate(out, nil, "dd=s:"+priority+",ot="+probability)
		assert.Equal(t, 1, strings.Count(got, "ot="))
		assert.Contains(t, got, probability)
		assert.Contains(t, got, "future:keep")
		assert.NotContains(t, got, "th:2")
		assert.NotContains(t, got, "rv:00000000000000")
	}
}

func TestUnaryMarkerRuleSampling(t *testing.T) {
	const method = "/example.Service/Call"
	for _, tc := range []struct {
		name string
		rate float64
		want int
	}{
		{"drop", 0, ext.PriorityUserReject},
		{"keep", 1, ext.PriorityUserKeep},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rules := tracer.TraceSamplingRules(
				tracer.Rule{Tags: map[string]string{"tenant": "special"}, Rate: tc.rate},
				tracer.Rule{Rate: 1 - tc.rate},
			)
			p := tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog,tracecontext"})
			require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithSamplingRules(rules), tracer.WithPropagator(p)))
			defer tracer.Stop()
			for _, mode := range []string{"handoff", "locked", "intervening", "standalone", "disabled", "uintptr", "named"} {
				span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.client.request")
				ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, &testKratosCall{key: ext.SpanKindClient + ":" + method})
				md := metadata.MD{}
				if mode == "locked" {
					require.NoError(t, tracer.Inject(span.Context(), grpcutil.MDCarrier{}))
				}
				require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(md)}))
				initial, _ := span.Context().SamplingPriority()
				require.NotEqual(t, tc.want, initial)
				if mode == "standalone" {
					span.SetTag("tenant", "special")
					span.Finish()
					assert.Equal(t, float64(initial), span.AsMap()["_sampling_priority_v1"])
					continue
				}
				if mode == "intervening" {
					require.NoError(t, tracer.Inject(span.Context(), grpcutil.MDCarrier{}))
				}
				want := tc.want
				if mode != "handoff" {
					want = initial
				}
				cfg := new(config)
				type namedInt int
				disabled := map[string]any{"disabled": false, "uintptr": uintptr(5), "named": namedInt(5)}
				if tag, ok := disabled[mode]; ok {
					span.SetTag("tenant", "special")
					WithCustomTag(ext.ManualKeep, tag).apply(cfg)
				} else {
					WithCustomTag("tenant", "special").apply(cfg)
				}
				ctx, owner := cfg.matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
				require.Same(t, span, owner)
				got, _ := metadata.FromOutgoingContext(ctx)
				assert.Equal(t, []string{strconv.Itoa(want)}, got.Get(tracer.DefaultPriorityHeader))
				assert.Contains(t, strings.Join(got.Get("tracestate"), ","), "dd=s:"+strconv.Itoa(want))
				assert.Equal(t, want > 0, strings.Contains(strings.Join(got.Get("tracestate"), ","), "th:0"), mode)
				priority, _ := span.Context().SamplingPriority()
				assert.Equal(t, want, priority)
				span.Finish()
				assert.Equal(t, float64(want), span.AsMap()["_sampling_priority_v1"])
			}
		})
	}
}

func TestUnaryMarkerPointerSampling(t *testing.T) {
	const method = "/example.Service/Call"
	p := tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog"})
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	for _, tc := range []struct{ tag, want string }{
		{ext.ManualKeep, "2"}, {ext.ManualDrop, "-1"},
	} {
		t.Run(tc.tag, func(t *testing.T) {
			span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
			defer span.Finish()
			ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, &testKratosCall{key: ext.SpanKindClient + ":" + method})
			ctx = metadata.AppendToOutgoingContext(ctx, tracer.DefaultPriorityHeader, "1")
			enabled := true
			cfg := new(config)
			WithCustomTag(tc.tag, &enabled).apply(cfg)
			ctx, _ = cfg.matchKratos(ctx, ext.SpanKindClient, method)
			got, _ := metadata.FromOutgoingContext(ctx)
			assert.Equal(t, []string{tc.want}, got.Get(tracer.DefaultPriorityHeader))
		})
	}
}

func TestUnaryMarkerDisabledSampling(t *testing.T) {
	const method = "/example.Service/Call"
	p := tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "tracecontext", ExtractStyle: "tracecontext"})
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	for _, tag := range []string{ext.ManualKeep, ext.ManualDrop} {
		t.Run(tag, func(t *testing.T) {
			span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
			defer span.Finish()
			span.SetTag(ext.ManualKeep, true)
			ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, &testKratosCall{key: ext.SpanKindClient + ":" + method})
			md := metadata.Pairs("traceparent", "00-11111111111111111111111111111111-2222222222222222-01", "tracestate", "dd=s:2,ot=rv:123456789abcde;th:8")
			cfg := new(config)
			WithCustomTag(tag, false).apply(cfg)
			ctx, owner := cfg.matchKratos(metadata.NewOutgoingContext(ctx, md.Copy()), ext.SpanKindClient, method)
			require.Same(t, span, owner)
			got, _ := metadata.FromOutgoingContext(ctx)
			assert.Equal(t, md, got)
		})
	}
}

func TestSamplingTracestateSource(t *testing.T) {
	const prefix = "dd=s:1;p:2222222222222222;t.large:"
	const source = ";t.ts:02"
	state := prefix + strings.Repeat("x", 250-len(prefix)-len(source)) + source
	out := metadata.Pairs("traceparent", "00-11111111111111111111111111111111-2222222222222222-01", "tracestate", state)
	got := samplingTracestate(out, nil, "dd=s:2;p:1111222233334444;t.dm:-4")
	assert.Contains(t, got, source)
	assert.Contains(t, got, ";t.dm:-4")
	assert.LessOrEqual(t, len(got), 256)

	const tid = "_dd.p.tid=1111222233334444"
	assert.Equal(t, []string{tid + ",_dd.p.ts=02"}, samplingTags([]string{tid + ",_dd.p.test=abc", "_dd.p.ts=02"}, nil, 42))
}

func TestSamplingTracestateRandomness(t *testing.T) {
	const rv = "rv:123456789abcde"
	before := metadata.Pairs("tracestate", "dd=s:1,ot="+rv+";th:8")
	out := metadata.Pairs("tracestate", "vendor=keep,ot="+rv+";th:8;future:keep")
	assert.Equal(t, "dd=s:2,vendor=keep,ot=future:keep", samplingTracestate(out, before, "dd=s:2"))
	assert.Equal(t, "dd=s:2,vendor=keep,ot="+rv+";future:keep", samplingTracestate(out, before, "dd=s:2,ot="+rv))
	assert.Equal(t, "dd=s:1,vendor=keep,ot="+rv+";th:8;future:keep", samplingTracestate(out, before, "dd=s:1,ot="+rv+";th:8"))
}

func TestSamplingTracestateLimits(t *testing.T) {
	const fresh = "dd=s:2;p:1111222233334444;t.dm:-4,vendor=original"
	out := metadata.Pairs("traceparent", "00-11111111111111111111111111111111-2222222222222222-00")
	const prefix = "dd=s:1;p:2222222222222222;t.large:"
	for _, size := range []int{248, 250} {
		out.Set("tracestate", prefix+strings.Repeat("x", size-len(prefix)))
		state := samplingTracestate(out, nil, fresh)
		assert.Contains(t, state, ";t.dm:-4")
		assert.Equal(t, size == 248, strings.Contains(state, ";t.large:"))
		assert.LessOrEqual(t, len(state), 256)
	}
	for _, size := range []int{1, 490} {
		out.Set("tracestate", "dd=s:0;t.large:"+strings.Repeat("x", 240)+",vendor=current")
		for i := range 32 {
			out.Append("tracestate", "v"+strconv.Itoa(i)+"="+strings.Repeat("x", size))
		}
		state := samplingTracestate(out, nil, fresh)
		assert.True(t, strings.HasPrefix(state, "dd=s:2;p:2222222222222222;t.dm:-4,vendor=current,v0="))
		assert.NotContains(t, state, "vendor=original")
		assert.LessOrEqual(t, len(state), 4096)
		assert.LessOrEqual(t, strings.Count(state, ","), 31)
	}
}

func TestSamplingTagsLatestValue(t *testing.T) {
	const tid = "_dd.p.tid=1111222233334444"
	for _, limit := range []int{48, 512} {
		got := samplingTags([]string{"_dd.p.test=old", tid + ",_dd.p.test=new"}, nil, limit)
		assert.Equal(t, []string{tid + ",_dd.p.test=new"}, got)
	}
}

func TestUnaryMarkerMultipleTagHeaders(t *testing.T) {
	const method = "/example.Service/Call"
	const limit = 48
	const identity = "_dd.p.tid=1111222233334444"
	const large = "_dd.p.test=123456789012345678901234"
	p := tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog", ExtractStyle: "datadog", MaxTagsHeaderLen: limit})
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	for _, tc := range []struct {
		first, second, decision string
	}{
		{large, identity, ext.ManualKeep},
		{identity, large, ext.ManualKeep},
		{large, identity, ext.ManualDrop},
	} {
		t.Run(tc.decision+"/"+tc.first, func(t *testing.T) {
			// A 64-bit trace has no tags left to inject after a manual drop.
			incoming, err := tracer.Extract(tracer.TextMapCarrier{tracer.DefaultTraceIDHeader: "42", tracer.DefaultParentIDHeader: "9"})
			require.NoError(t, err)
			span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request", tracer.ChildOf(incoming))
			defer span.Finish()
			span.SetTag(ext.ManualKeep, true)
			ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, &testKratosCall{key: ext.SpanKindClient + ":" + method})
			ctx = metadata.AppendToOutgoingContext(ctx, tracer.DefaultTraceIDHeader, "123", tracer.DefaultParentIDHeader, "456",
				"x-datadog-tags", tc.first, "x-datadog-tags", tc.second, "x-datadog-tags", "_dd.p.k=1")
			cfg := new(config)
			WithCustomTag(tc.decision, true).apply(cfg)
			ctx, _ = cfg.matchKratos(ctx, ext.SpanKindClient, method)
			md, _ := metadata.FromOutgoingContext(ctx)
			values := md.Get("x-datadog-tags")
			require.Len(t, values, 1)
			assert.LessOrEqual(t, len(values[0]), limit)
			assert.Contains(t, values[0], "_dd.p.k=1")
			assert.NotContains(t, values[0], "_dd.p.test=")
			parent, err := tracer.Extract(grpcutil.MDCarrier(md))
			require.NoError(t, err)
			assert.Equal(t, "1111222233334444000000000000007b", parent.TraceID())
		})
	}
}

func TestUnaryMarkerTraceIdentity(t *testing.T) {
	p := tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog", ExtractStyle: "datadog", MaxTagsHeaderLen: 512})
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	for _, tag := range []string{ext.ManualKeep, ext.ManualDrop} {
		t.Run(tag, func(t *testing.T) {
			span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
			defer span.Finish()
			const method = "/example.Service/Call"
			ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, &testKratosCall{key: ext.SpanKindClient + ":" + method})
			md := metadata.Pairs(tracer.DefaultTraceIDHeader, "123", tracer.DefaultParentIDHeader, "456",
				tracer.DefaultPriorityHeader, "1", "x-datadog-tags", "_dd.p.tid=1111222233334444,_dd.p.dm=-0,_dd.p.test=keep")
			ctx = metadata.NewOutgoingContext(ctx, md)
			cfg := new(config)
			WithCustomTag(tag, true).apply(cfg)
			ctx, _ = cfg.matchKratos(ctx, ext.SpanKindClient, method)
			out, _ := metadata.FromOutgoingContext(ctx)
			parent, err := tracer.Extract(grpcutil.MDCarrier(out))
			require.NoError(t, err)
			assert.Equal(t, "1111222233334444000000000000007b", parent.TraceID())
			tags := strings.Join(out.Get("x-datadog-tags"), ",")
			assert.Contains(t, tags, "_dd.p.test=keep")
			if tag == ext.ManualKeep {
				assert.Contains(t, tags, "_dd.p.dm=-4")
			} else {
				assert.NotContains(t, tags, "_dd.p.dm=")
			}
		})
	}
}

type customSamplingPropagator struct{ tracer.Propagator }

func (customSamplingPropagator) Inject(sc *tracer.SpanContext, carrier any) error {
	w := carrier.(tracer.TextMapWriter)
	priority, _ := sc.SamplingPriority()
	w.Set("custom-decision", "sample="+strconv.FormatBool(priority > 0))
	w.Set("ot-baggage-priority", strconv.Itoa(priority))
	w.Set("x-priority", strconv.Itoa(priority))
	marker := "yes"
	sc.ForeachBaggageItem(func(k, v string) bool {
		if k == "tenant" && priority <= 0 {
			return true
		}
		if k == "tenant" {
			v = strings.ReplaceAll(v, " ", "%20")
		}
		if k == "route" {
			w.Set("decision-"+v, strconv.Itoa(priority))
			if priority > 0 {
				w.Set("keep-"+v, "yes")
				w.Set("route-alias-"+v, v)
			}
			return true
		}
		if k == "priority" || k == "keep" {
			if k == "keep" {
				marker = "acme%20corp"
			}
			w.Set(tracer.DefaultBaggageHeader, k+"="+v)
			return true
		}
		w.Set(tracer.DefaultBaggageHeaderPrefix+k, v)
		return true
	})
	if priority > 0 {
		w.Set("ot-baggage-keep", marker)
	}
	w.Set("custom-parent", strconv.FormatUint(sc.SpanID(), 10))
	return nil
}

func TestUnaryMarkerCustomPropagator(t *testing.T) {
	p := customSamplingPropagator{tracer.NewPropagator(nil)}
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	const method = "/example.Service/Call"
	span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
	defer span.Finish()
	span.SetTag(ext.ManualDrop, true)
	ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, &testKratosCall{key: ext.SpanKindClient + ":" + method})
	ctx = metadata.AppendToOutgoingContext(ctx, "custom-decision", "sample=false", "custom-parent", "456")
	cfg := new(config)
	WithCustomTag(ext.ManualKeep, true).apply(cfg)
	ctx, _ = cfg.matchKratos(ctx, ext.SpanKindClient, method)
	md, _ := metadata.FromOutgoingContext(ctx)
	assert.Equal(t, []string{"sample=true"}, md.Get("custom-decision"))
	assert.Equal(t, []string{"2"}, md.Get("ot-baggage-priority"))
	assert.Equal(t, []string{"456"}, md.Get("custom-parent"))
}

func TestUnaryMarkerServiceStats(t *testing.T) {
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithService("app"), tracer.WithStatsComputation(true)))
	defer tracer.Stop()
	parent, ctx := tracer.StartSpanFromContext(t.Context(), "parent")
	defer parent.Finish()
	const method = "/example.Service/Call"
	ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, &testKratosCall{key: ext.SpanKindClient + ":" + method})
	for _, service := range []string{"payments", "app"} {
		t.Run(service, func(t *testing.T) {
			span, child := tracer.StartSpanFromContext(ctx, "kratos.client.request")
			cfg := new(config)
			WithService(service).apply(cfg)
			_, owner := cfg.matchKratos(child, ext.SpanKindClient, method)
			require.Same(t, span, owner)
			span.Finish()
			tags := span.AsMap()
			assert.Equal(t, service, tags[ext.ServiceName])
			assert.Equal(t, service != "app", tags["_dd.top_level"] == 1.0 || tags["_dd.measured"] == 1.0)
		})
	}
}

func TestUnaryMarkerServiceVersion(t *testing.T) {
	const method = "/example.Service/Call"
	const version = "1.2.3"
	for _, tc := range []struct {
		name, from, to, global string
		option                 tracer.StartOption
	}{
		{"leaving", "app", "payments", "", tracer.WithServiceVersion(version)},
		{"entering", "payments", "app", "", tracer.WithServiceVersion(version)},
		{"pointer", "app", "app", "", tracer.WithServiceVersion(version)},
		{"universal", "app", "payments", "", tracer.WithUniversalVersion(version)},
		{"global-same", "app", "payments", version, tracer.WithServiceVersion(version)},
		{"global-different", "app", "payments", "other", tracer.WithServiceVersion(version)},
		{"global-nil", "app", "payments", "", tracer.WithServiceVersion(version)},
		{"empty-service", "payments", "", "", tracer.WithServiceVersion(version)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := []tracer.StartOption{tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithService("app"), tc.option}
			if tc.global != "" {
				opts = append(opts, tracer.WithGlobalTag(ext.Version, tc.global))
			} else if tc.name == "global-nil" {
				opts = append(opts, tracer.WithGlobalTag(ext.Version, nil))
			}
			require.NoError(t, tracer.Start(opts...))
			defer tracer.Stop()
			standalone := tracer.StartSpan("grpc.request", instrumentation.ServiceNameWithSource(tc.to, instrumentation.ServiceSourceWithServiceOption))
			standalone.Finish()
			for _, kind := range []string{ext.SpanKindClient, ext.SpanKindServer} {
				span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request", tracer.ServiceName(tc.from))
				ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, &testKratosCall{key: kind + ":" + method})
				cfg := new(config)
				WithService(tc.to).apply(cfg)
				if tc.name == "pointer" {
					WithService("payments").apply(cfg)
					WithCustomTag(ext.ServiceName, &tc.to).apply(cfg)
				}
				_, owner := cfg.matchKratos(ctx, kind, method)
				require.Same(t, span, owner)
				span.Finish()
				assert.Equal(t, standalone.AsMap()[ext.Version], span.AsMap()[ext.Version], kind)
				assert.Equal(t, standalone.AsMap()[ext.ServiceName], span.AsMap()[ext.ServiceName], kind)
				if tc.name == "global-nil" {
					assert.NotEqual(t, version, span.AsMap()[ext.Version])
				}
			}
		})
	}
}

func TestUnaryMarkerServiceMapping(t *testing.T) {
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithServiceMapping("payments", "payments-mapped")))
	defer tracer.Stop()
	standalone := tracer.StartSpan("grpc.request", instrumentation.ServiceNameWithSource("payments", instrumentation.ServiceSourceWithServiceOption))
	standalone.Finish()
	want := standalone.AsMap()
	require.Equal(t, "payments-mapped", want[ext.ServiceName])
	require.Equal(t, ext.ServiceSourceMapping, want[ext.KeyServiceSource])
	const method = "/example.Service/Call"
	for _, tc := range []struct {
		name string
		opt  Option
	}{
		{"option", WithService("payments")},
		{"tag", WithCustomTag(ext.ServiceName, "payments")},
		{"pointer", WithCustomTag(ext.ServiceName, new("payments"))},
	} {
		for _, kind := range []string{ext.SpanKindClient, ext.SpanKindServer} {
			t.Run(tc.name+"/"+kind, func(t *testing.T) {
				span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
				ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, &testKratosCall{key: kind + ":" + method})
				cfg := new(config)
				tc.opt.apply(cfg)
				_, owner := cfg.matchKratos(ctx, kind, method)
				require.Same(t, span, owner)
				span.Finish()
				assert.Equal(t, want[ext.ServiceName], span.AsMap()[ext.ServiceName])
				assert.Equal(t, want[ext.KeyServiceSource], span.AsMap()[ext.KeyServiceSource])
			})
		}
	}
}

func TestUnaryMarkerTags(t *testing.T) {
	const method = "/example.Service/Call"
	for _, kind := range []string{ext.SpanKindClient, ext.SpanKindServer} {
		t.Run(kind, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()
			span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
			ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, &testKratosCall{key: kind + ":" + method})
			if kind == ext.SpanKindClient {
				err := UnaryClientInterceptor(WithService("payments"), WithAnalytics(true))(ctx, method, nil, nil, nil, func(context.Context, string, any, any, *grpc.ClientConn, ...grpc.CallOption) error {
					return nil
				})
				require.NoError(t, err)
			} else {
				ctx = metadata.NewIncomingContext(ctx, metadata.Pairs("region", "west", "authorization", "secret"))
				intercept := UnaryServerInterceptor(WithService("payments"), WithAnalyticsRate(0.25), WithRequestTags(), WithMetadataTags())
				_, err := intercept(ctx, wrapperspb.String("hello"), &grpc.UnaryServerInfo{FullMethod: method}, func(context.Context, any) (any, error) {
					return nil, nil
				})
				require.NoError(t, err)
			}
			span.Finish()
			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)
			assert.Equal(t, "payments", spans[0].Tag(ext.ServiceName))
			assert.Equal(t, instrumentation.ServiceSourceWithServiceOption, spans[0].Tag(ext.KeyServiceSource))
			if kind == ext.SpanKindClient {
				assert.Equal(t, 1.0, spans[0].Tag(ext.EventSampleRate))
			} else {
				assert.Equal(t, 0.25, spans[0].Tag(ext.EventSampleRate))
				assert.Equal(t, `"hello"`, spans[0].Tag(tagRequest))
				assert.Equal(t, "west", spans[0].Tag(tagMetadataPrefix+"region.0"))
				assert.Nil(t, spans[0].Tag(tagMetadataPrefix+"authorization.0"))
			}
		})
	}
}

type injectedCall struct {
	*testKratosCall
	priority int
	headers  metadata.MD
}

func (c injectedCall) KratosGRPCPriority() int        { return c.priority }
func (c injectedCall) KratosGRPCHeaders() metadata.MD { return c.headers }

type baggageCall struct {
	injectedCall
	items map[string]string
}

func (c baggageCall) KratosGRPCBaggage() map[string]string { return c.items }

func TestUnaryMarkerCustomMiddlewareSampling(t *testing.T) {
	const method = "/example.Service/Call"
	p := customSamplingPropagator{tracer.NewPropagator(nil)}
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
	defer span.Finish()
	span.SetTag(ext.ManualDrop, true)
	span.SetBaggageItem("priority", "2")
	span.SetBaggageItem("route", "blue")
	span.SetBaggageItem("tenant", "span")
	md := metadata.MD{}
	require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(md)}))
	require.Equal(t, []string{"-1"}, md.Get("decision-blue"))
	call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, ext.PriorityUserReject, md.Copy()}
	ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, baggageCall{call, map[string]string{"route": "blue", "tenant": "span", "priority": "2"}})
	md.Set("custom-parent", "456")
	md.Set("ot-baggage-tenant", "outgoing")
	span.SetBaggageItem("route", "green")
	span.SetTag(ext.ManualKeep, true)
	ctx, _ = new(config).matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
	out, _ := metadata.FromOutgoingContext(ctx)
	assert.Equal(t, []string{"sample=true"}, out.Get("custom-decision"))
	assert.Equal(t, []string{"2"}, out.Get("ot-baggage-priority"))
	assert.Equal(t, []string{"yes"}, out.Get("ot-baggage-keep"))
	assert.Equal(t, []string{"outgoing"}, out.Get("ot-baggage-tenant"))
	assert.Equal(t, []string{"2"}, out.Get("x-priority"))
	assert.Equal(t, []string{"2"}, out.Get("decision-blue"))
	assert.Empty(t, out.Get("decision-green"))
	assert.Equal(t, []string{"priority=2"}, out.Get("baggage"))
	assert.Equal(t, []string{"456"}, out.Get("custom-parent"))
}

type manualOnlyPropagator struct{ tracer.Propagator }

func (p manualOnlyPropagator) Inject(sc *tracer.SpanContext, carrier any) error {
	switch priority, _ := sc.SamplingPriority(); priority {
	case ext.PriorityAutoReject, ext.PriorityAutoKeep:
		carrier.(tracer.TextMapWriter).Set("decision-green", "caller")
		return errors.New("unsupported automatic priority")
	}
	return p.Propagator.Inject(sc, carrier)
}

func TestUnaryMarkerManualReplay(t *testing.T) {
	const method = "/example.Service/Call"
	p := manualOnlyPropagator{customSamplingPropagator{tracer.NewPropagator(nil)}}
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
	defer span.Finish()
	span.SetTag(ext.ManualDrop, true)
	span.SetBaggageItem("route", "blue")
	md := metadata.MD{}
	require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(md)}))
	call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, ext.PriorityUserReject, md.Copy()}
	ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, baggageCall{call, map[string]string{"route": "blue"}})
	span.SetBaggageItem("route", "green")
	md.Set("baggage", "route=green")
	cfg := new(config)
	WithCustomTag(ext.ManualKeep, true).apply(cfg)
	for _, old := range []string{"-1", "caller"} {
		md.Set("decision-green", old)
		span.SetTag(ext.ManualDrop, true)
		got, _ := cfg.matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
		out, _ := metadata.FromOutgoingContext(got)
		want := "2"
		if old == "caller" {
			want = old
		}
		assert.Equal(t, []string{want}, out.Get("decision-green"))
	}
}

type aliasPropagator struct{ tracer.Propagator }

func (p aliasPropagator) Inject(sc *tracer.SpanContext, carrier any) error {
	if err := p.Propagator.Inject(sc, carrier); err != nil {
		return err
	}
	w := carrier.(tracer.TextMapWriter)
	w.Set("request-id", strconv.FormatUint(sc.TraceIDLower(), 10))
	w.Set("correlation-id", strconv.FormatUint(sc.SpanID(), 10))
	w.Set("x-tenant-dd-probe", "yes")
	w.Set("x-dd-probe-tenant", "yes")
	if priority, _ := sc.SamplingPriority(); priority > 0 {
		sc.ForeachBaggageItem(func(k, v string) bool {
			switch k {
			case "route":
				w.Set("x-route", v)
				if v == "checkout" {
					w.Set("route-alias", v)
				}
				w.Set("x-keep-route", v)
				if v == "blue" {
					w.Set("x-keep", "yes")
					w.Set("x-sampled", "yes")
				}
				w.Set("x-"+strings.ReplaceAll(v, " ", "-")+"-keep", "yes")
				w.Set("keep-"+strings.ReplaceAll(v, " ", "-"), "yes")
			case "tenant":
				w.Set("x-tenant", v)
				w.Set("x-keep-tenant", v)
				w.Set("x-fixed", v[:min(3, len(v))])
				w.Set("x-last", v[max(0, len(v)-3):])
				if len(v) <= 3 {
					w.Set("x-bounded", v)
				}
				w.Set("ot-baggage-tenant", v)
				w.Set("ot-baggage-tenant", v)
			}
			return true
		})
	}
	return nil
}

func TestUnaryMarkerAliasCleanup(t *testing.T) {
	const method = "/example.Service/Call"
	p := aliasPropagator{tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "tracecontext,baggage"})}
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	for _, tc := range []struct{ route, tenant string }{{"blue", "yes"}, {"team green", "yes"}, {"blue", "abc"}, {"checkout", "dd-"}, {"checkout", "yes"}} {
		t.Run(tc.route+"/"+tc.tenant, func(t *testing.T) {
			span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
			defer span.Finish()
			span.SetTag(ext.ManualKeep, true)
			staged := metadata.MD{}
			require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(staged)}))
			call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, ext.PriorityUserKeep, staged}
			ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, baggageCall{call, nil})
			span.SetBaggageItem("route", tc.route)
			span.SetBaggageItem("tenant", tc.tenant)
			md := metadata.MD{}
			require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(md)}))
			md.Set("ot-baggage-tenant", tc.tenant)
			md.Append("x-bounded", tc.tenant)
			span.SetTag(ext.ManualDrop, true)
			ctx, _ = new(config).matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
			out, _ := metadata.FromOutgoingContext(ctx)
			assert.Empty(t, out.Get("x-keep"))
			assert.Empty(t, out.Get("x-sampled"))
			assert.Empty(t, out.Get("x-"+strings.ReplaceAll(tc.route, " ", "-")+"-keep"))
			assert.Equal(t, []string{tc.tenant}, out.Get("x-keep-tenant"))
			assert.Empty(t, out.Get("keep-"+strings.ReplaceAll(tc.route, " ", "-")))
			assert.Empty(t, out.Get("x-keep-route"))
			for _, key := range []string{"x-route", "x-tenant", "x-fixed", "x-last", "x-bounded", "route-alias", "ot-baggage-tenant", "baggage"} {
				assert.Equal(t, md.Get(key), out.Get(key), key)
			}
			assert.True(t, strings.HasSuffix(out.Get("traceparent")[0], "-00"))
		})
	}
}

type routePropagator struct {
	tracer.Propagator
	mode string
}

func (p routePropagator) Inject(sc *tracer.SpanContext, carrier any) error {
	if err := p.Propagator.Inject(sc, carrier); err != nil {
		return err
	}
	w := carrier.(tracer.TextMapWriter)
	priority, _ := sc.SamplingPriority()
	sc.ForeachBaggageItem(func(k, v string) bool {
		if k != "route" {
			return true
		}
		if p.mode == "stable" {
			w.Set("x-route", v)
		}
		if priority > 0 {
			if p.mode == "self" {
				w.Set("keep-route", v)
			} else {
				w.Set("x-keep-route", v)
			}
			if p.mode == "independent" {
				w.Set("keep-blue", "yes")
			}
		}
		return true
	})
	return nil
}

func TestUnaryMarkerRouteOwnership(t *testing.T) {
	for _, mode := range []string{"stable", "independent", "self"} {
		t.Run(mode, func(t *testing.T) {
			p := routePropagator{tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "tracecontext"}), mode}
			require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
			defer tracer.Stop()
			span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
			defer span.Finish()
			route, key := "blue", "x-keep-route"
			if mode == "self" {
				route, key = "route", "keep-route"
			}
			span.SetBaggageItem("route", route)
			span.SetTag(ext.ManualKeep, true)
			md := metadata.MD{}
			require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(md)}))
			require.Equal(t, []string{route}, md.Get(key))
			const method = "/example.Service/Call"
			call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, ext.PriorityUserKeep, md.Copy()}
			ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, call)
			span.SetTag(ext.ManualDrop, true)
			got, _ := new(config).matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
			out, _ := metadata.FromOutgoingContext(got)
			assert.NotContains(t, out, "keep-blue")
			assert.True(t, strings.HasSuffix(out.Get("traceparent")[0], "-00"))
			if mode == "stable" {
				assert.Equal(t, []string{route}, out.Get("x-route"))
				assert.NotContains(t, out, key)
			} else {
				assert.Equal(t, []string{route}, out.Get(key))
			}
		})
	}
}

type mixedAliasPropagator struct{ tracer.Propagator }

func (p mixedAliasPropagator) Inject(sc *tracer.SpanContext, carrier any) error {
	if err := p.Propagator.Inject(sc, carrier); err != nil {
		return err
	}
	w := carrier.(tracer.TextMapWriter)
	w.Set("x-b", "a")
	if priority, _ := sc.SamplingPriority(); priority > 0 {
		w.Set("present", "")
		sc.ForeachBaggageItem(func(k, v string) bool {
			switch k {
			case "route":
				w.Set("x-route", v)
				w.Set("x-keep-route", v)
				if v == "blue" {
					w.Set("encoded-marker", "c%20d")
				}
			case "tenant":
				w.Set("encoded-alias", strings.ReplaceAll(v, " ", "%20"))
			case "short":
				if v == "a" {
					w.Set("x-a", v)
				}
			case "empty":
				if _, err := strconv.Atoi(v); err != nil {
					v = ""
				}
				w.Set("numeric-alias", v)
			}
			return true
		})
	}
	return nil
}

func TestUnaryMarkerAmbiguousAliases(t *testing.T) {
	p := mixedAliasPropagator{tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "tracecontext"})}
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
	defer span.Finish()
	span.SetTag(ext.ManualKeep, true)
	items := map[string]string{"route": "blue", "tenant": "a b", "literal": "a%20b", "payload": "c d", "short": "a", "empty": ""}
	for k, v := range items {
		span.SetBaggageItem(k, v)
	}
	md := metadata.MD{}
	require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(md)}))
	const method = "/example.Service/Call"
	call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, ext.PriorityUserKeep, md.Copy()}
	ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, baggageCall{call, items})
	md.Delete("x-b")
	require.Equal(t, []string{"c%20d"}, md.Get("encoded-marker"))
	require.Equal(t, []string{""}, md.Get("present"))
	span.SetTag(ext.ManualDrop, true)
	got, _ := new(config).matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
	out, _ := metadata.FromOutgoingContext(got)
	assert.NotContains(t, out, "present")
	assert.NotContains(t, out, "encoded-marker")
	assert.Equal(t, []string{"a"}, out.Get("x-a"))
	assert.Equal(t, []string{"blue"}, out.Get("x-keep-route"))
	assert.Equal(t, []string{"blue"}, out.Get("x-route"))
	assert.Equal(t, []string{""}, out.Get("numeric-alias"))
	assert.Equal(t, []string{"a%20b"}, out.Get("encoded-alias"))
}

func TestUnaryMarkerEmptyAlias(t *testing.T) {
	p := aliasPropagator{tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "tracecontext"})}
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
	defer span.Finish()
	span.SetBaggageItem("tenant", "")
	span.SetBaggageItem("route", "")
	span.SetTag(ext.ManualKeep, true)
	md := metadata.MD{}
	require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(md)}))
	require.Equal(t, []string{""}, md.Get("x-tenant"))
	require.Equal(t, []string{""}, md.Get("x-keep-route"))
	const method = "/example.Service/Call"
	call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, ext.PriorityUserKeep, md.Copy()}
	ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, call)
	span.SetTag(ext.ManualDrop, true)
	ctx, _ = new(config).matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
	out, _ := metadata.FromOutgoingContext(ctx)
	assert.Equal(t, []string{""}, out.Get("x-tenant"))
	assert.Equal(t, []string{""}, out.Get("x-keep-tenant"))
	assert.Equal(t, []string{""}, out.Get("x-route"))
	assert.NotContains(t, out, "x-keep-route")
	assert.True(t, strings.HasSuffix(out.Get("traceparent")[0], "-00"))
}

func TestUnaryMarkerAlternateCorrelations(t *testing.T) {
	const method = "/example.Service/Call"
	p := aliasPropagator{tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "tracecontext,baggage"})}
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
	defer span.Finish()
	span.SetBaggageItem("tenant", "abc")
	span.SetBaggageItem("route", "checkout")
	span.SetTag(ext.ManualKeep, true)
	md := metadata.MD{}
	require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(md)}))
	require.Equal(t, []string{"checkout"}, md.Get("x-keep-route"))
	md.Set("ot-baggage-tenant", "abc")
	call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, ext.PriorityUserKeep, md.Copy()}
	ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, call)
	md.Set("request-id", "456")
	span.SetTag(ext.ManualDrop, true)
	ctx, _ = new(config).matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
	out, _ := metadata.FromOutgoingContext(ctx)
	assert.True(t, strings.HasSuffix(out.Get("traceparent")[0], "-00"))
	assert.Equal(t, []string{"456"}, out.Get("request-id"))
	assert.Equal(t, []string{"abc"}, out.Get("ot-baggage-tenant"))
	assert.Empty(t, out.Get("x-keep-route"))
	assert.Equal(t, []string{"checkout"}, out.Get("route-alias"))
	assert.Equal(t, md.Get("baggage"), out.Get("baggage"))
}

type countingPropagator struct {
	tracer.Propagator
	calls int
}

func (p *countingPropagator) Inject(sc *tracer.SpanContext, carrier any) error {
	p.calls++
	sc.ForeachBaggageItem(func(k, v string) bool {
		if strings.HasPrefix(k, "item") {
			carrier.(tracer.TextMapWriter).Set("alias-"+k, v)
		}
		return true
	})
	return p.Propagator.Inject(sc, carrier)
}

func TestUnaryMarkerBatchedCleanup(t *testing.T) {
	p := &countingPropagator{Propagator: customSamplingPropagator{tracer.NewPropagator(nil)}}
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	span := tracer.StartSpan("kratos.request")
	defer span.Finish()
	c := samplingCarrier{items: map[string]string{}, outgoing: metadata.MD{}, missing: metadata.MD{}}
	for i := range 64 {
		name, value := "item"+strconv.Itoa(i), "value"+strconv.Itoa(i)
		c.items[name] = value
		c.outgoing.Set("alias-"+name, value)
	}
	c.reinjected = c.outgoing.Copy()
	c.includeReinjectedMarkers()
	c.preserveAliases(span)
	assert.Empty(t, c.missing)
	assert.LessOrEqual(t, p.calls, 5)

	// The selector and the marker value both collide with baggage.
	c.items = map[string]string{"route": "blue-dd-probe", "tenant": "yes", "copy": "yes"}
	c.outgoing = metadata.Pairs("keep-blue-dd-probe", "yes", "route-alias-blue-dd-probe", "blue-dd-probe")
	c.reinjected = c.outgoing.Copy()
	c.includeReinjectedMarkers()
	c.preserveAliases(span)
	assert.Equal(t, metadata.Pairs("keep-blue-dd-probe", "yes"), c.missing)

	c.items = map[string]string{"route": "dd-probe-blue"}
	c.outgoing = metadata.Pairs("route-alias-dd-probe-blue", "dd-probe-blue")
	c.reinjected = c.outgoing.Copy()
	c.missing = metadata.MD{}
	c.includeReinjectedMarkers()
	c.preserveAliases(span)
	assert.Empty(t, c.missing)
}

func TestUnaryMarkerSelectorValueMarker(t *testing.T) {
	const method = "/example.Service/Call"
	p := customSamplingPropagator{tracer.NewPropagator(nil)}
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
	defer span.Finish()
	span.SetBaggageItem("route", "blue")
	span.SetTag(ext.ManualDrop, true)
	staged := metadata.MD{}
	require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(staged)}))
	call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, ext.PriorityUserReject, staged}
	ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, baggageCall{call, map[string]string{"route": "blue"}})
	span.SetBaggageItem("route", "yes")
	span.SetTag(ext.ManualKeep, true)
	md := metadata.Pairs("baggage", "route=yes")
	require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(md)}))
	require.Equal(t, []string{"yes"}, md.Get("keep-yes"))
	cfg := new(config)
	WithCustomTag(ext.ManualDrop, true).apply(cfg)
	ctx, _ = cfg.matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
	out, _ := metadata.FromOutgoingContext(ctx)
	assert.Equal(t, []string{"-1"}, out.Get("x-priority"))
	assert.Empty(t, out.Get("keep-yes"))
	assert.Equal(t, []string{"yes"}, out.Get("route-alias-yes"))
}

func TestUnaryMarkerIntermediateDecision(t *testing.T) {
	const method = "/example.Service/Call"
	p := customSamplingPropagator{tracer.NewPropagator(nil)}
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	for _, tc := range []struct {
		name, intermediate, final, want string
	}{
		{"keep", ext.ManualDrop, ext.ManualKeep, "2"},
		{"drop", ext.ManualKeep, ext.ManualDrop, "-1"},
		{"caller", ext.ManualKeep, ext.ManualDrop, "-1"},
		{"repeated", ext.ManualKeep, ext.ManualDrop, "-1"},
		{"collision", ext.ManualKeep, ext.ManualDrop, "-1"},
		{"two-collisions", ext.ManualKeep, ext.ManualDrop, "-1"},
		{"mixed", ext.ManualKeep, ext.ManualDrop, "-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
			defer span.Finish()
			span.SetBaggageItem("route", "blue")
			md := metadata.MD{}
			require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(md)}))
			require.Equal(t, []string{"1"}, md.Get("x-priority"))
			call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, ext.PriorityAutoKeep, md.Copy()}
			ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, baggageCall{call, map[string]string{"route": "blue"}})
			span.SetBaggageItem("route", "green")
			span.SetTag(tc.intermediate, true)
			reinjected := metadata.MD{}
			require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(reinjected)}))
			maps.Copy(md, reinjected)
			md.Set("baggage", "route=green")
			switch tc.name {
			case "caller":
				md.Set("keep-green", "caller")
			case "repeated":
				md.Append("keep-green", "yes")
			case "collision", "two-collisions":
				span.SetBaggageItem("green", "yes")
				md.Set("baggage", "route=green,green=yes")
				if tc.name == "collision" {
					md.Delete("route-alias-green")
				}
			case "mixed":
				md.Append("keep-green", "caller")
			}
			span.SetTag(tc.final, true)
			ctx, _ = new(config).matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
			out, _ := metadata.FromOutgoingContext(ctx)
			assert.Equal(t, []string{tc.want}, out.Get("x-priority"))
			assert.Equal(t, []string{tc.want}, out.Get("decision-green"))
			assert.Empty(t, out.Get("keep-blue"))
			assert.Equal(t, []string{"blue"}, out.Get("route-alias-blue"))
			switch tc.name {
			case "keep":
				assert.Equal(t, []string{"yes"}, out.Get("keep-green"))
			case "drop", "repeated", "collision":
				assert.Empty(t, out.Get("keep-green"))
			case "two-collisions":
				assert.Empty(t, out.Get("keep-green"))
				assert.Equal(t, []string{"green"}, out.Get("route-alias-green"))
			case "mixed":
				assert.Equal(t, []string{"yes", "caller"}, out.Get("keep-green"))
			case "caller":
				assert.Equal(t, []string{"caller"}, out.Get("keep-green"))
			}
		})
	}
}

func TestUnaryMarkerUpdatedRoute(t *testing.T) {
	const method = "/example.Service/Call"
	p := customSamplingPropagator{tracer.NewPropagator(nil)}
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	for _, tc := range []struct {
		name, key string
		values    []string
		want      string
	}{
		{"legacy", "ot-baggage-route", []string{"green"}, "green"},
		{"reinjected", "baggage", []string{"route=green"}, "green"},
		{"repeated", "baggage", []string{"route=green"}, "green"},
		{"mixed", "baggage", []string{"route=green"}, "green"},
		{"interceptor_drop", "baggage", []string{"route=green"}, "green"},
		{"properties", "baggage", []string{"other=abc,route=green;prop"}, "green"},
		{"property-only", "baggage", []string{"route=green,flag=;prop"}, "green"},
		{"appended", "baggage", []string{"route=blue", "route=green"}, "green"},
		{"overridden", "baggage", []string{"route=green", "route=blue"}, "blue"},
		{"members", "baggage", []string{"route=blue,route=green"}, "green"},
		{"item-limit", "baggage", []string{"route=blue," + strings.Repeat("a=b,", 63) + "route=green"}, "blue"},
		{"byte-limit", "baggage", []string{"route=blue,pad=" + strings.Repeat("x", 8177) + ",route=green"}, "blue"},
		{"invalid", "baggage", []string{"route=green,missing-value"}, "blue"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
			defer span.Finish()
			span.SetTag(ext.ManualDrop, true)
			span.SetBaggageItem("route", "blue")
			md := metadata.MD{}
			require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(md)}))
			call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, ext.PriorityUserReject, md.Copy()}
			ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, baggageCall{call, map[string]string{"route": "blue"}})
			span.SetBaggageItem("route", "green")
			md.Set(tc.key, tc.values...)
			switch tc.name {
			case "reinjected":
				md.Set("decision-green", "-1")
			case "repeated":
				md.Set("decision-green", "-1", "-1")
			case "mixed":
				md.Set("decision-green", "-1", "caller")
			}
			span.SetTag(ext.ManualKeep, true)
			cfg := new(config)
			want := "2"
			if tc.name == "interceptor_drop" {
				require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(md)}))
				require.Equal(t, []string{"2"}, md.Get("decision-green"))
				WithCustomTag(ext.ManualDrop, true).apply(cfg)
				want = "-1"
			}
			ctx, _ = cfg.matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
			out, _ := metadata.FromOutgoingContext(ctx)
			if tc.name == "mixed" {
				assert.Equal(t, []string{"-1", "caller"}, out.Get("decision-green"))
			} else {
				assert.Equal(t, []string{want}, out.Get("decision-"+tc.want))
			}
			assert.Equal(t, []string{want}, out.Get("x-priority"))
			for _, route := range []string{"blue", "green"} {
				if route != tc.want {
					assert.Empty(t, out.Get("decision-"+route))
				}
			}
			assert.Equal(t, tc.values, out.Get(tc.key))
		})
	}
}

// Like a third-party adapter, expose only the public carrier interface.
type writerOnlyPropagator struct{ tracer.Propagator }

func (p writerOnlyPropagator) Inject(sc *tracer.SpanContext, carrier any) error {
	return p.Propagator.Inject(sc, struct{ tracer.TextMapWriter }{carrier.(tracer.TextMapWriter)})
}

func TestUnaryMarkerCustomBaggageRefresh(t *testing.T) {
	const method = "/example.Service/Call"
	for _, mode := range []string{"byte-limit", "item-limit", "wrapped", "wrapped-encoded"} {
		t.Run(mode, func(t *testing.T) {
			p := tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog", BaggagePrefix: "custom-"})
			if strings.HasPrefix(mode, "wrapped") {
				p = writerOnlyPropagator{p}
			}
			require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
			defer tracer.Stop()
			span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
			defer span.Finish()
			span.SetTag(ext.ManualDrop, true)
			if mode == "item-limit" {
				for i := range 100 {
					span.SetBaggageItem("item"+strconv.Itoa(i), "original")
				}
			} else {
				span.SetBaggageItem("tenant", "original")
			}
			md := metadata.MD{}
			require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(md)}))
			call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, ext.PriorityUserReject, md.Copy()}
			ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, call)
			switch mode {
			case "byte-limit":
				span.SetBaggageItem("tenant", strings.Repeat("x", 8193))
			case "wrapped":
				md.Set("custom-tenant", "caller")
				span.SetBaggageItem("tenant", "updated")
			case "wrapped-encoded":
				md.Set("custom-tenant", "caller")
				span.SetBaggageItem("tenant", "updated + value")
			}
			span.SetTag(ext.ManualKeep, true)
			ctx, _ = new(config).matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
			out, _ := metadata.FromOutgoingContext(ctx)
			assert.Equal(t, []string{"2"}, out.Get(tracer.DefaultPriorityHeader))
			count := 0
			for k, values := range md {
				if strings.HasPrefix(k, "custom-") {
					count++
					require.Equal(t, values, out.Get(k), k)
				}
			}
			for k := range out {
				if strings.HasPrefix(k, "custom-") {
					assert.Contains(t, md, k)
				}
			}
			if mode == "item-limit" {
				assert.Equal(t, 64, count)
			} else {
				assert.Equal(t, 1, count)
			}
		})
	}
}

func TestUnaryMarkerWriterOnlySampling(t *testing.T) {
	const method = "/example.Service/Call"
	for _, tc := range []struct {
		mode, prefix string
	}{
		{"same-value", "ot-baggage-"},
		{"capped", "ot-baggage-"},
		{"extended-prefix", "ot-baggage-custom-"},
		{"case-variants", "ot-baggage-"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			p := writerOnlyPropagator{tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog", BaggagePrefix: tc.prefix})}
			require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
			defer tracer.Stop()
			span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
			defer span.Finish()
			span.SetTag(ext.ManualDrop, true)
			span.SetBaggageItem("tenant", "original")
			if tc.mode == "same-value" {
				span.SetBaggageItem("priority", "2")
			}
			md := metadata.MD{}
			require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(md)}))
			call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, ext.PriorityUserReject, md.Copy()}
			ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, call)
			key := tc.prefix + "tenant"
			require.Equal(t, []string{"original"}, md.Get(key))
			if tc.mode == "capped" {
				span.SetBaggageItem("tenant", strings.Repeat("x", 8193))
			} else {
				md.Set(key, "caller")
				span.SetBaggageItem("tenant", "updated")
				if tc.mode == "case-variants" {
					span.SetBaggageItem("Tenant", "other")
				}
			}
			span.SetTag(ext.ManualKeep, true)
			ctx, _ = new(config).matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
			out, _ := metadata.FromOutgoingContext(ctx)
			assert.Equal(t, []string{"2"}, out.Get(tracer.DefaultPriorityHeader))
			assert.Equal(t, md.Get(key), out.Get(key))
		})
	}
}

func TestUnaryMarkerCustomDrop(t *testing.T) {
	const method = "/example.Service/Call"
	p := customSamplingPropagator{tracer.NewPropagator(nil)}
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	for _, mode := range []string{"middleware", "interceptor", "replaced", "encoded"} {
		t.Run(mode, func(t *testing.T) {
			span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
			defer span.Finish()
			span.SetTag(ext.ManualKeep, true)
			want := "caller"
			if mode == "encoded" {
				span.SetBaggageItem("tenant", "acme corp")
				want = "acme%20corp"
			} else {
				span.SetBaggageItem("tenant", want)
			}
			md := metadata.MD{}
			require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(md)}))
			require.Equal(t, []string{"yes"}, md.Get("ot-baggage-keep"))
			call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, ext.PriorityUserKeep, md.Copy()}
			ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, call)
			cfg := new(config)
			if mode == "interceptor" {
				WithCustomTag(ext.ManualDrop, true).apply(cfg)
			} else {
				span.SetTag(ext.ManualDrop, true)
			}
			if mode == "replaced" {
				md.Set("ot-baggage-keep", "caller")
			}
			ctx, _ = cfg.matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
			out, _ := metadata.FromOutgoingContext(ctx)
			assert.Equal(t, []string{"sample=false"}, out.Get("custom-decision"))
			assert.Equal(t, []string{"-1"}, out.Get("ot-baggage-priority"))
			if mode == "replaced" {
				assert.Equal(t, []string{"caller"}, out.Get("ot-baggage-keep"))
			} else {
				assert.NotContains(t, out, "ot-baggage-keep")
			}
			assert.Equal(t, []string{"yes"}, call.headers.Get("ot-baggage-keep"))
			assert.Equal(t, []string{want}, out.Get("ot-baggage-tenant"))
		})
	}
}

type delegatedMarker struct{ tracer.Propagator }

func (p delegatedMarker) Inject(sc *tracer.SpanContext, carrier any) error {
	if priority, _ := sc.SamplingPriority(); priority > 0 {
		carrier.(tracer.TextMapWriter).Set("ot-baggage-keep", "acme%20corp")
		carrier.(tracer.TextMapWriter).Set("x-keep", "yes")
		carrier.(tracer.TextMapWriter).Set("x-keep", "yes")
		sc.ForeachBaggageItem(func(k, v string) bool {
			if k == "tenant" {
				carrier.(tracer.TextMapWriter).Set("x-tenant-context", v)
				for _, prefix := range []string{"ot-baggage-", "custom-"} {
					carrier.(tracer.TextMapWriter).Set(prefix+k, strings.ReplaceAll(v, " ", "%20"))
				}
			}
			return true
		})
	}
	return p.Propagator.Inject(sc, carrier)
}

func TestUnaryMarkerRepeatedFields(t *testing.T) {
	const method = "/example.Service/Call"
	p := delegatedMarker{tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "baggage"})}
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
	defer span.Finish()
	span.SetTag(ext.ManualKeep, true)
	span.SetBaggageItem("tenant", "team blue")
	md := metadata.MD{}
	require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(md)}))
	// Kratos replaces duplicate writes, whereas MDCarrier appends.
	md.Set("x-keep", "yes")
	call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, ext.PriorityUserKeep, md.Copy()}
	ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, call)
	md.Append("x-tenant-context", "team blue")
	span.SetTag(ext.ManualDrop, true)
	ctx, _ = new(config).matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
	out, _ := metadata.FromOutgoingContext(ctx)
	assert.Equal(t, []string{"team blue", "team blue"}, out.Get("x-tenant-context"))
	assert.Empty(t, out.Get("x-keep"))
}

func TestUnaryMarkerLateCallerBaggage(t *testing.T) {
	const method = "/example.Service/Call"
	p := delegatedMarker{tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "baggage"})}
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
	defer span.Finish()
	span.SetTag(ext.ManualKeep, true)
	md := metadata.MD{}
	require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(md)}))
	call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, ext.PriorityUserKeep, md.Copy()}
	ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, baggageCall{call, nil})
	span.SetBaggageItem("tenant", "team blue")
	md.Set("baggage", "tenant=team%20blue")
	md.Set("custom-tenant", "team%20blue")
	md.Set("x-tenant-context", "team blue")
	span.SetTag(ext.ManualDrop, true)
	ctx, _ = new(config).matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
	out, _ := metadata.FromOutgoingContext(ctx)
	assert.Equal(t, md.Get("custom-tenant"), out.Get("custom-tenant"))
	assert.Equal(t, md.Get("x-tenant-context"), out.Get("x-tenant-context"))
	assert.Empty(t, out.Get("ot-baggage-keep"))
}

func TestUnaryMarkerEncodedMarker(t *testing.T) {
	for _, mode := range []string{"custom", "delegated"} {
		t.Run(mode, func(t *testing.T) {
			testEncodedMarker(t, mode)
		})
	}
}

func testEncodedMarker(t *testing.T, mode string) {
	const method = "/example.Service/Call"
	var p tracer.Propagator = customSamplingPropagator{tracer.NewPropagator(nil)}
	if mode == "delegated" {
		p = delegatedMarker{tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "baggage"})}
	}
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	for _, decision := range []string{ext.ManualDrop, ext.ManualKeep} {
		t.Run(decision, func(t *testing.T) {
			span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
			defer span.Finish()
			span.SetBaggageItem("keep", "acme corp")
			if mode == "delegated" {
				span.SetBaggageItem("tenant", "team blue")
			}
			if decision == ext.ManualKeep {
				span.SetTag(ext.ManualDrop, true)
			} else {
				span.SetTag(ext.ManualKeep, true)
			}
			md := metadata.MD{}
			require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(md)}))
			priority, _ := span.Context().SamplingPriority()
			call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, priority, md.Copy()}
			ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, call)
			md.Set("ot-baggage-tenant", "caller")
			md.Set("custom-tenant", "caller")
			span.SetTag(decision, true)
			ctx, _ = new(config).matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
			out, _ := metadata.FromOutgoingContext(ctx)
			assert.Equal(t, []string{"caller"}, out.Get("ot-baggage-tenant"))
			assert.Equal(t, []string{"caller"}, out.Get("custom-tenant"))
			require.NotEmpty(t, call.headers.Get("baggage"))
			assert.Equal(t, call.headers.Get("baggage"), out.Get("baggage"))
			if decision == ext.ManualKeep {
				assert.Equal(t, []string{"acme%20corp"}, out.Get("ot-baggage-keep"))
			} else {
				assert.Empty(t, out.Get("ot-baggage-keep"))
			}
		})
	}
}

type requestIDPropagator struct{ writerOnlyPropagator }

func (p requestIDPropagator) Inject(sc *tracer.SpanContext, carrier any) error {
	carrier.(tracer.TextMapWriter).Set("x-request-id", strconv.FormatUint(sc.TraceIDLower(), 10))
	return p.writerOnlyPropagator.Inject(sc, carrier)
}

type renamingWriter struct {
	tracer.TextMapWriter
	renameTags bool
}

func (w renamingWriter) Set(k, v string) {
	if k == tracer.DefaultTraceIDHeader {
		k = "custom-id"
	} else if w.renameTags && k == "x-datadog-tags" {
		k = "custom-tags"
	}
	w.TextMapWriter.Set(k, v)
}

type renamingPropagator struct {
	tracer.Propagator
	renameTags bool
}

func (p renamingPropagator) Inject(sc *tracer.SpanContext, carrier any) error {
	return p.Propagator.Inject(sc, renamingWriter{carrier.(tracer.TextMapWriter), p.renameTags})
}

func TestUnaryMarkerLiveDecisionMaker(t *testing.T) {
	const method = "/example.Service/Call"
	t.Setenv("DD_TRACE_128_BIT_TRACEID_GENERATION_ENABLED", "false")
	p := renamingPropagator{tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog", MaxTagsHeaderLen: 512}), true}
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	for _, initial := range []string{ext.ManualKeep, ext.ManualDrop} {
		t.Run(initial, func(t *testing.T) {
			span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
			defer span.Finish()
			span.SetTag(initial, true)
			staged := metadata.MD{}
			require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(staged)}))
			priority, _ := span.Context().SamplingPriority()
			call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, priority, staged}
			ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, baggageCall{call, nil})
			span.SetBaggageItem("route", "green")
			span.SetTag(ext.ManualKeep, true)
			md := metadata.MD{}
			require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(md)}))
			require.Equal(t, []string{"_dd.p.dm=-4"}, md.Get("custom-tags"))
			md.Set("baggage", "route=green")
			cfg := new(config)
			WithCustomTag(ext.ManualKeep, 5).apply(cfg)
			ctx, _ = cfg.matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
			out, _ := metadata.FromOutgoingContext(ctx)
			assert.Equal(t, []string{"_dd.p.dm=-5"}, out.Get("custom-tags"))
		})
	}
}

type keepOnlyWriter struct{ tracer.TextMapWriter }

func (w keepOnlyWriter) Set(k, v string) {
	if k == tracer.DefaultPriorityHeader {
		if v == "1" || v == "2" {
			w.TextMapWriter.Set("x-keep", "yes")
		}
		return
	}
	w.TextMapWriter.Set(k, v)
}

type keepOnlyPropagator struct{ tracer.Propagator }

func (p keepOnlyPropagator) Inject(sc *tracer.SpanContext, carrier any) error {
	return p.Propagator.Inject(sc, keepOnlyWriter{carrier.(tracer.TextMapWriter)})
}

type mappedHeader struct {
	tracer.Propagator
	from, to string
}

type mappedWriter struct {
	tracer.TextMapWriter
	from, to string
}

func (w mappedWriter) Set(k, v string) {
	if k == w.from {
		k = w.to
		if k == "" {
			return
		}
	}
	w.TextMapWriter.Set(k, v)
}

func (p mappedHeader) Inject(sc *tracer.SpanContext, carrier any) error {
	return p.Propagator.Inject(sc, mappedWriter{carrier.(tracer.TextMapWriter), p.from, p.to})
}

type probePropagator struct {
	tracer.Propagator
	dynamic bool
}

func (p probePropagator) Inject(sc *tracer.SpanContext, carrier any) error {
	if err := p.Propagator.Inject(sc, carrier); err != nil {
		return err
	}
	if priority, _ := sc.SamplingPriority(); priority <= 0 {
		return nil
	}
	w := carrier.(tracer.TextMapWriter)
	var err error
	sc.ForeachBaggageItem(func(k, v string) bool {
		if p.dynamic && k == "route" {
			w.Set("signal-"+v, "yes")
		}
		if !p.dynamic && k == "tenant" {
			w.Set("tenant-alias", v)
			if v != "yes" {
				err = errors.New("unsupported tenant")
			}
		}
		return true
	})
	return err
}

type mirroredParent struct {
	tracer.TextMapWriter
}

func (w mirroredParent) Set(k, v string) {
	if k == tracer.DefaultParentIDHeader {
		w.TextMapWriter.Set("parent-copy", v)
	}
	w.TextMapWriter.Set(k, v)
}

type multiWriterPropagator struct {
	tracer.Propagator
	first     tracer.Propagator
	canonical bool
}

func (p multiWriterPropagator) Inject(sc *tracer.SpanContext, carrier any) error {
	w := carrier.(tracer.TextMapWriter)
	if err := p.first.Inject(sc, mappedWriter{w, tracer.DefaultTraceIDHeader, "first-id"}); err != nil {
		return err
	}
	if p.canonical {
		return p.Propagator.Inject(sc, carrier)
	}
	return p.Propagator.Inject(sc, mappedWriter{mirroredParent{w}, tracer.DefaultTraceIDHeader, "request-id"})
}

func TestUnaryMarkerSharedParent(t *testing.T) {
	for _, parent := range []string{tracer.DefaultParentIDHeader, "first-parent", "canonical"} {
		t.Run(parent, func(t *testing.T) {
			testDelegatedParents(t, parent)
		})
	}
}

func testDelegatedParents(t *testing.T, parent string) {
	second := "request-id"
	if parent == "canonical" {
		second, parent = tracer.DefaultTraceIDHeader, tracer.DefaultParentIDHeader
	}
	p := multiWriterPropagator{
		canonical:  second == tracer.DefaultTraceIDHeader,
		first:      tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog", ParentHeader: parent}),
		Propagator: tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog,tracecontext"}),
	}
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	root, ctx := tracer.StartSpanFromContext(t.Context(), "parent")
	defer root.Finish()
	span, ctx := tracer.StartSpanFromContext(ctx, "kratos.request")
	defer span.Finish()
	span.SetTag(ext.ManualDrop, true)
	staged := metadata.MD{}
	require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(staged)}))
	for k, values := range staged {
		staged.Set(k, values[len(values)-1])
	}
	const method = "/example.Service/Call"
	call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, ext.PriorityUserReject, staged}
	ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, call)
	span.SetTag(ext.ManualKeep, true)
	for _, key := range []string{"first-id", second} {
		md := staged.Copy()
		md.Set(key, "456")
		got, _ := new(config).matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
		out, _ := metadata.FromOutgoingContext(got)
		assert.Equal(t, md, out, key)
	}
}

type mirrorPropagator struct {
	tracer.Propagator
	mode string
}

type requestMirror struct {
	tracer.TextMapWriter
	mode string
}

func (w requestMirror) Set(k, v string) {
	if k == tracer.DefaultTraceIDHeader && w.mode == "copy-only" {
		w.TextMapWriter.Set(k, v)
		w.TextMapWriter.Set("trace-copy", v)
		return
	}
	if (k == tracer.DefaultTraceIDHeader && w.mode == "stripped-primary") || (k == "x-request-id" && w.mode == "configured-request") {
		w.TextMapWriter.Set("renamed-id", v)
		w.TextMapWriter.Set("x-request-id", v)
		w.TextMapWriter.Set("audit-copy", v)
		return
	}
	if k == tracer.DefaultTraceIDHeader && w.mode == "audit" {
		w.TextMapWriter.Set("renamed-id", v)
		w.TextMapWriter.Set("audit-copy", v)
		return
	}
	if k == tracer.DefaultTraceIDHeader && w.mode == "logging" {
		w.TextMapWriter.Set("audit-copy", v)
		w.TextMapWriter.Set("renamed-id", v)
		return
	}
	if k == tracer.DefaultTraceIDHeader && w.mode == "request" {
		w.TextMapWriter.Set(k, v)
		w.TextMapWriter.Set("x-request-id", v)
		return
	}
	if k == tracer.DefaultTraceIDHeader {
		if w.mode == "alias" {
			w.TextMapWriter.Set("alias-id", v)
		}
		w.TextMapWriter.Set("x-request-id", v)
		if w.mode == "renamed" {
			k = "renamed-id"
		}
	}
	w.TextMapWriter.Set(k, v)
}

func (p mirrorPropagator) Inject(sc *tracer.SpanContext, carrier any) error {
	if p.mode != "parent" {
		return p.Propagator.Inject(sc, requestMirror{carrier.(tracer.TextMapWriter), p.mode})
	}
	return p.Propagator.Inject(sc, mirroredParent{carrier.(tracer.TextMapWriter)})
}

func TestUnaryMarkerRootMirrors(t *testing.T) {
	for _, mode := range []string{"request", "parent", "renamed", "alias", "logging", "audit", "stripped", "stripped-alias", "duplicate", "request-copy", "stripped-primary", "copy-only", "configured-request"} {
		t.Run(mode, func(t *testing.T) { testRootMirror(t, mode) })
	}
}

func testRootMirror(t *testing.T, mode string) {
	p := mirrorPropagator{tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog,tracecontext"}), mode}
	var writer tracer.Propagator = p
	switch mode {
	case "duplicate":
		writer = mappedHeader{p, tracer.DefaultTraceIDHeader, "X-Request-ID"}
	case "stripped-alias":
		writer = mappedHeader{p, tracer.DefaultTraceIDHeader, "other-id"}
	case "request-copy":
		writer = mappedHeader{p, tracer.DefaultTraceIDHeader, "audit-copy"}
	case "configured-request":
		writer = mirrorPropagator{tracer.NewPropagator(&tracer.PropagatorConfig{
			InjectStyle: "datadog,tracecontext", TraceHeader: "x-request-id",
		}), mode}
	}
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(writer)))
	defer tracer.Stop()
	span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
	defer span.Finish()
	span.SetTag(ext.ManualDrop, true)
	staged := metadata.MD{}
	require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(staged)}))
	const method = "/example.Service/Call"
	call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, ext.PriorityUserReject, staged}
	ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, call)
	child, _ := tracer.StartSpanFromContext(ctx, "child")
	defer child.Finish()
	childMD := metadata.MD{}
	require.NoError(t, tracer.Inject(child.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(childMD)}))
	if mode == "parent" {
		require.NotEqual(t, staged.Get("parent-copy"), childMD.Get("parent-copy"))
	}
	request := staged.Copy()
	request.Set("x-request-id", "456")
	if mode == "audit" || mode == "logging" {
		request = staged.Copy()
		request.Set("audit-copy", "456")
	}
	if mode == "stripped" {
		request.Delete(tracer.DefaultTraceIDHeader)
	}
	if mode == "stripped-primary" || mode == "configured-request" {
		require.NotEmpty(t, staged.Get("renamed-id"))
		require.NotEmpty(t, staged.Get("audit-copy"))
		request.Delete("renamed-id")
	}
	if mode == "copy-only" {
		request = staged.Copy()
		request.Delete(tracer.DefaultTraceIDHeader)
		request.Set("trace-copy", "456")
	}
	span.SetTag(ext.ManualKeep, true)
	if mode == "duplicate" || mode == "stripped-alias" || mode == "request-copy" || mode == "copy-only" || mode == "configured-request" {
		request.Delete("other-id")
		got, _ := new(config).matchKratos(metadata.NewOutgoingContext(ctx, request), ext.SpanKindClient, method)
		out, _ := metadata.FromOutgoingContext(got)
		assert.Equal(t, request, out)
		return
	}
	if mode == "logging" || mode == "audit" {
		md := staged.Copy()
		md.Set("renamed-id", "456")
		got, _ := new(config).matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
		out, _ := metadata.FromOutgoingContext(got)
		assert.Equal(t, md, out)
	}
	if mode == "alias" {
		md := staged.Copy()
		md.Delete(tracer.DefaultTraceIDHeader)
		md.Set("alias-id", "456")
		got, _ := new(config).matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
		out, _ := metadata.FromOutgoingContext(got)
		assert.Equal(t, md, out)
	}
	for _, md := range []metadata.MD{request, childMD} {
		got, _ := new(config).matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
		out, _ := metadata.FromOutgoingContext(got)
		assert.Equal(t, []string{"2"}, out.Get(tracer.DefaultPriorityHeader))
		assert.True(t, strings.HasSuffix(out.Get("traceparent")[0], "-01"))
		assert.Equal(t, md.Get("parent-copy"), out.Get("parent-copy"))
		assert.Equal(t, md.Get("x-request-id"), out.Get("x-request-id"))
		assert.Equal(t, md.Get("audit-copy"), out.Get("audit-copy"))
	}
}

type composedDecisions struct {
	tracer.Propagator
	trace, parent, priority string
	standalone              bool
}

func (p composedDecisions) Inject(sc *tracer.SpanContext, carrier any) error {
	w := carrier.(tracer.TextMapWriter)
	id, parent := strconv.FormatUint(sc.TraceIDLower(), 10), strconv.FormatUint(sc.SpanID(), 10)
	priority, _ := sc.SamplingPriority()
	if !p.standalone {
		w.Set("custom-id", id)
		w.Set("custom-parent", parent)
		w.Set("custom-priority", strconv.Itoa(priority))
	}
	w.Set(p.trace, id)
	w.Set(p.parent, parent)
	if p.priority == "audit-priority" {
		w.Set(p.priority, "-1")
	} else if p.priority == "x-request-sampled" {
		w.Set(p.priority, strconv.FormatBool(priority > 0))
	} else if p.priority != "" {
		w.Set(p.priority, strconv.Itoa(priority))
	}
	if p.Propagator == nil {
		return nil
	}
	return p.Propagator.Inject(sc, carrier)
}

type priorityAdapter struct {
	tracer.Propagator
	key    string
	buffer bool
}

func (p priorityAdapter) Inject(sc *tracer.SpanContext, carrier any) error {
	w := carrier.(tracer.TextMapWriter)
	if p.buffer {
		fields := tracer.TextMapCarrier{}
		if err := p.Propagator.Inject(sc, fields); err != nil {
			return err
		}
		for key, value := range fields {
			w.Set(key, value)
		}
		return nil
	}
	if err := p.Propagator.Inject(sc, carrier); err != nil {
		return err
	}
	w.Set(p.key, "constant")
	return nil
}

type repeatedPriority struct{ tracer.Propagator }

func (p repeatedPriority) Inject(sc *tracer.SpanContext, carrier any) error {
	if err := p.Propagator.Inject(sc, carrier); err != nil {
		return err
	}
	w := carrier.(tracer.TextMapWriter)
	priority, _ := sc.SamplingPriority()
	if priority < 0 {
		w.Set(tracer.DefaultPriorityHeader, "2")
	}
	w.Set(tracer.DefaultPriorityHeader, strconv.Itoa(priority))
	return nil
}

func TestUnaryMarkerRepeatedPriority(t *testing.T) {
	p := repeatedPriority{tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog,tracecontext"})}
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
	defer span.Finish()
	span.SetTag(ext.ManualDrop, true)
	staged := metadata.MD{}
	require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(staged)}))
	require.Equal(t, []string{"-1", "2", "-1"}, staged.Get(tracer.DefaultPriorityHeader))
	staged.Set(tracer.DefaultPriorityHeader, "-1")
	const method = "/example.Service/Call"
	call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, ext.PriorityUserReject, staged}
	ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, call)
	span.SetTag(ext.ManualKeep, true)
	got, _ := new(config).matchKratos(metadata.NewOutgoingContext(ctx, staged.Copy()), ext.SpanKindClient, method)
	out, _ := metadata.FromOutgoingContext(got)
	assert.Equal(t, []string{"2"}, out.Get(tracer.DefaultPriorityHeader))
	assert.True(t, strings.HasSuffix(out.Get("traceparent")[0], "-01"))
}

func TestUnaryMarkerRepeatedPriorityUnchanged(t *testing.T) {
	p := repeatedPriority{tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "tracecontext"})}
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
	defer span.Finish()
	span.SetTag(ext.ManualDrop, true)
	staged := metadata.MD{}
	require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(staged)}))
	require.Equal(t, []string{"2", "-1"}, staged.Get(tracer.DefaultPriorityHeader))
	staged.Set(tracer.DefaultPriorityHeader, "-1")
	const method = "/example.Service/Call"
	call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, ext.PriorityUserReject, staged}
	ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, call)
	md := staged.Copy()
	md.Set("traceparent", strings.TrimSuffix(md.Get("traceparent")[0], "-00")+"-01")
	cfg := new(config)
	WithCustomTag("foo", "bar").apply(cfg)
	got, _ := cfg.matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
	out, _ := metadata.FromOutgoingContext(got)
	assert.Equal(t, md, out)
}

type filteredPriority struct {
	tracer.Propagator
	custom  composedDecisions
	forward bool
}

func (p filteredPriority) Inject(sc *tracer.SpanContext, carrier any) error {
	w := carrier.(tracer.TextMapWriter)
	if !p.forward {
		w = w3cOnlyWriter{w}
	}
	if err := p.Propagator.Inject(sc, w); err != nil {
		return err
	}
	return p.custom.Inject(sc, carrier)
}

type priorityFirst struct {
	tracer.Propagator
	ids composedDecisions
	key string
}

func (p priorityFirst) Inject(sc *tracer.SpanContext, carrier any) error {
	w := carrier.(tracer.TextMapWriter)
	if err := p.Propagator.Inject(sc, w3cOnlyWriter{w}); err != nil {
		return err
	}
	priority, _ := sc.SamplingPriority()
	w.Set(p.key, strconv.Itoa(priority))
	return p.ids.Inject(sc, carrier)
}

// orderedHeaders models a buffering adapter that forwards selected fields
// in a fixed order, independently of the order used by the delegate.
type orderedHeaders struct {
	tracer.Propagator
	keys []string
}

func (p orderedHeaders) Inject(sc *tracer.SpanContext, carrier any) error {
	fields := tracer.TextMapCarrier{}
	if err := p.Propagator.Inject(sc, fields); err != nil {
		return err
	}
	w := carrier.(tracer.TextMapWriter)
	for _, key := range p.keys {
		if value, ok := fields[key]; ok {
			w.Set(key, value)
		}
	}
	return nil
}

type keepOnlyAudit struct {
	tracer.Propagator
	baggage     bool
	provisional bool
	literal     string
	autoKeeps   *int
	allowTenant func(string) (bool, error)
}

func (p keepOnlyAudit) Inject(sc *tracer.SpanContext, carrier any) error {
	fields := tracer.TextMapCarrier{}
	if err := p.Propagator.Inject(sc, fields); err != nil {
		return err
	}
	w := carrier.(tracer.TextMapWriter)
	if p.autoKeeps != nil && fields["audit-priority"] == "1" {
		*p.autoKeeps++
	}
	if fields["audit-priority"] == "2" {
		value := "2"
		if p.literal != "" {
			value = p.literal
		}
		if p.baggage || p.allowTenant != nil {
			var tenant string
			sc.ForeachBaggageItem(func(k, v string) bool {
				if k == "tenant" {
					tenant = v
					return false
				}
				return true
			})
			if p.allowTenant != nil {
				if ok, err := p.allowTenant(tenant); !ok || err != nil {
					return err
				}
			}
			if p.baggage {
				value = tenant
			}
		}
		if p.provisional {
			w.Set("audit-priority", "2")
		}
		w.Set("audit-priority", value)
	}
	w.Set("traceparent", fields["traceparent"])
	return nil
}

func TestUnaryMarkerConditionalAudit(t *testing.T) {
	dd := tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog,tracecontext", PriorityHeader: "audit-priority"})
	for _, tc := range []struct {
		name, initial            string
		replaceParent, transport bool
	}{
		{"audit-keep", ext.ManualKeep, false, false},
		{"audit-drop", ext.ManualDrop, false, false},
		{"audit-replaced-keep", ext.ManualKeep, true, false},
		{"audit-replaced-drop", ext.ManualDrop, true, false},
		{"transport-keep", ext.ManualKeep, false, true},
		{"transport-drop", ext.ManualDrop, false, true},
		{"renamed-audit-keep", ext.ManualKeep, true, true},
		{"renamed-audit-drop", ext.ManualDrop, true, true},
		{"other-audit-keep", ext.ManualKeep, true, false},
		{"other-audit-drop", ext.ManualDrop, true, false},
		{"other-audit-reordered", ext.ManualKeep, true, false},
		{"colliding-owner", ext.ManualKeep, true, false},
		{"other-audit-collision", ext.ManualDrop, true, false},
		{"conditional-note", ext.ManualDrop, true, true},
		{"custom-keep", ext.ManualDrop, true, true},
		{"custom-mode", ext.ManualDrop, true, true},
		{"baggage-keep", ext.ManualKeep, true, true},
		{"baggage-drop", ext.ManualDrop, true, true},
		{"baggage-replaced", ext.ManualKeep, true, true},
		{"baggage-inserted", ext.ManualDrop, true, true},
		{"baggage-updated", ext.ManualKeep, true, true},
		{"baggage-added", ext.ManualDrop, true, true},
		{"baggage-wire-keep", ext.ManualKeep, true, true},
		{"baggage-wire-filtered", ext.ManualKeep, true, true},
		{"baggage-wire-rejected", ext.ManualKeep, true, true},
		{"baggage-wire-drop", ext.ManualDrop, true, true},
		{"baggage-provisional", ext.ManualKeep, true, true},
		{"baggage-rejected", ext.ManualKeep, true, true},
		{"baggage-missing", ext.ManualDrop, true, true},
		{"baggage-yes-missing", ext.ManualKeep, true, true},
		{"baggage-stripped-yes-missing", ext.ManualKeep, true, true},
		{"literal-rejected", ext.ManualKeep, true, true},
		{"literal-word-rejected", ext.ManualKeep, true, true},
		{"literal-yes-rejected", ext.ManualKeep, true, true},
		{"literal-yes-missing", ext.ManualDrop, true, true},
		{"literal-padded-rejected", ext.ManualKeep, true, true},
		{"literal-flag-rejected", ext.ManualKeep, true, true},
		{"literal-flag-control", ext.ManualKeep, true, true},
		{"literal-missing", ext.ManualDrop, true, true},
		{"literal-keep", ext.ManualDrop, true, true},
		{"removed-owner", ext.ManualKeep, true, false},
		{"removed-alias-keep", ext.ManualKeep, true, false},
		{"removed-alias-drop", ext.ManualDrop, true, false},
		{"reordered-keep", ext.ManualKeep, true, false},
		{"reordered-drop", ext.ManualDrop, true, false},
		{"opaque-keep", ext.ManualKeep, true, true},
		{"opaque-drop", ext.ManualDrop, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initial, key := tc.initial, "audit-priority"
			baggage := strings.HasPrefix(tc.name, "baggage-")
			literal := strings.HasPrefix(tc.name, "literal-")
			adapter := keepOnlyAudit{Propagator: dd, baggage: baggage}
			updated := tc.name == "baggage-updated" || tc.name == "baggage-added"
			wireOnly := strings.HasPrefix(tc.name, "baggage-wire-")
			adapter.provisional = tc.name == "baggage-provisional"
			if updated {
				adapter.autoKeeps = new(int)
			}
			marker := "2"
			switch tc.name {
			case "literal-word-rejected":
				marker = "keep"
			case "literal-yes-rejected", "literal-yes-missing":
				marker = "yes"
			case "literal-padded-rejected":
				marker = "02"
			case "literal-flag-rejected", "literal-flag-control":
				marker = "1"
			}
			if literal {
				adapter.literal = marker
			} else if strings.HasSuffix(tc.name, "yes-missing") {
				marker = "yes"
			} else if baggage {
				marker = "blue"
			}
			if tc.name == "baggage-wire-filtered" || tc.name == "baggage-wire-rejected" {
				adapter.allowTenant = func(tenant string) (bool, error) {
					if tenant == "blue" || tenant == "green" {
						return true, nil
					}
					if tc.name == "baggage-wire-rejected" {
						return false, errors.New("unsupported tenant")
					}
					return false, nil
				}
			} else if strings.HasPrefix(tc.name, "literal-flag-") {
				adapter.allowTenant = func(tenant string) (bool, error) {
					if tenant == "1" || tenant == "3" {
						return true, nil
					}
					return false, errors.New("unsupported tenant")
				}
			} else if strings.HasSuffix(tc.name, "-rejected") || strings.HasSuffix(tc.name, "-missing") {
				adapter.allowTenant = func(tenant string) (bool, error) {
					if tenant != marker && strings.HasSuffix(tc.name, "-rejected") {
						return false, errors.New("unsupported tenant")
					}
					return tenant == marker, nil
				}
			}
			writer := composedDecisions{adapter, "audit-id", "audit-parent", "", true}
			if tc.transport {
				key = "transport-priority"
				if strings.HasPrefix(tc.name, "opaque-") {
					key = "transport-mode"
				}
				if tc.name == "conditional-note" {
					key = "audit-note"
				}
				if tc.name == "custom-keep" || baggage || literal {
					key = "audit-keep"
				}
				if tc.name == "custom-mode" {
					key = "audit-mode"
				}
				writer.Propagator = mappedHeader{adapter, "audit-priority", key}
				if !tc.replaceParent {
					writer.trace, writer.parent = "custom-id", "custom-parent"
				}
			}
			other := strings.HasPrefix(tc.name, "other-audit-")
			if other {
				writer = composedDecisions{writer, "audit-log-id", "audit-log-parent", "", true}
			}
			var injector tracer.Propagator = writer
			removed := strings.HasPrefix(tc.name, "removed-alias-")
			if removed {
				injector = composedDecisions{writer, "x-audit-id", "x-audit-parent", "", true}
				order := []string{"x-audit-id", "x-audit-parent", key, writer.trace, writer.parent, "traceparent"}
				if initial == ext.ManualDrop {
					injector = composedDecisions{injector, "audit-log-id", "audit-log-parent", "", true}
					order = []string{writer.trace, writer.parent, "x-audit-id", "x-audit-parent", "audit-log-id", "audit-log-parent", key, "traceparent"}
				}
				injector = orderedHeaders{injector, order}
			}
			if tc.name == "colliding-owner" || tc.name == "other-audit-collision" || tc.name == "removed-owner" {
				if other {
					writer.trace, writer.parent = "x-audit-id", "x-audit-parent"
					injector = writer
				} else {
					injector = composedDecisions{writer, "x-audit-id", "x-audit-parent", "", true}
				}
				injector = orderedHeaders{injector, []string{"audit-id", "audit-parent", key, "x-audit-id", "x-audit-parent", "traceparent"}}
				if tc.name == "removed-owner" {
					writer.trace, writer.parent = "x-audit-id", "x-audit-parent"
				}
			}
			if tc.name == "other-audit-reordered" {
				injector = orderedHeaders{writer, []string{"audit-id", "audit-parent", writer.trace, writer.parent, key, "traceparent"}}
			}
			if strings.HasPrefix(tc.name, "reordered-") {
				injector = orderedHeaders{
					composedDecisions{writer, "audit-log-id", "audit-log-parent", "", true},
					[]string{writer.trace, writer.parent, "audit-log-id", "audit-log-parent", key, "traceparent"},
				}
			}
			require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(injector)))
			defer tracer.Stop()
			span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
			defer span.Finish()
			span.SetTag(initial, true)
			if tc.name == "literal-flag-control" {
				span.SetBaggageItem("tenant", "3")
			} else if baggage || literal {
				span.SetBaggageItem("tenant", marker)
			}
			staged := metadata.MD{}
			require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(staged)}))
			if adapter.provisional {
				staged.Set(key, marker) // Kratos retains the last write.
			}
			priority, _ := span.Context().SamplingPriority()
			const method = "/example.Service/Call"
			call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, priority, staged}
			ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, call)
			md := staged.Copy()
			md.Set(writer.trace, "456")
			if tc.name == "baggage-stripped-yes-missing" {
				md.Delete(key)
			}
			replacement := tc.name == "baggage-replaced" || tc.name == "baggage-inserted" || adapter.provisional
			if updated || wireOnly || adapter.provisional {
				ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, baggageCall{call, map[string]string{"tenant": marker}})
				if !wireOnly {
					span.SetBaggageItem("tenant", "green")
				}
				md.Set("baggage", "tenant=green")
				md.Set(key, "green")
			}
			if replacement {
				md.Set(key, "2")
			}
			if removed {
				md.Delete("x-audit-id")
				md.Delete("x-audit-parent")
			} else if tc.name == "removed-owner" {
				md.Delete("audit-id")
				md.Delete("audit-parent")
			}
			if tc.replaceParent {
				md.Set(writer.parent, "123")
			}
			if initial == ext.ManualKeep {
				require.Equal(t, []string{marker}, staged.Get(key))
				span.SetTag(ext.ManualDrop, true)
			} else {
				require.Empty(t, staged.Get(key))
				span.SetTag(ext.ManualKeep, true)
			}
			got, _ := new(config).matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
			out, _ := metadata.FromOutgoingContext(got)
			if updated {
				// Each replay batch includes exactly one auto-keep probe.
				assert.Equal(t, 1, *adapter.autoKeeps)
			}
			if updated || wireOnly {
				assert.Equal(t, []string{"green"}, out.Get(key))
				assert.Equal(t, []string{"tenant=green"}, out.Get("baggage"))
			}
			logging := other || (baggage && !replacement) || tc.name == "conditional-note" || tc.name == "removed-owner"
			if !logging && (tc.transport || tc.replaceParent) {
				assert.Equal(t, md, out)
				return
			}
			assert.Equal(t, []string{"456"}, out.Get(writer.trace))
			if other {
				assert.Equal(t, staged.Get("audit-id"), out.Get("audit-id"))
				assert.Equal(t, []string{"123"}, out.Get(writer.parent))
			}
			if initial == ext.ManualKeep {
				assert.True(t, strings.HasSuffix(out.Get("traceparent")[0], "-00"))
				if !baggage {
					assert.Empty(t, out.Get(key))
				}
			} else {
				assert.True(t, strings.HasSuffix(out.Get("traceparent")[0], "-01"))
				if !baggage {
					assert.Equal(t, []string{"2"}, out.Get(key))
				}
			}
		})
	}
}

func TestUnaryMarkerForwardedInvalidKey(t *testing.T) {
	const method = "/example.Service/Call"
	p := customSamplingPropagator{tracer.NewPropagator(nil)}
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
	defer span.Finish()
	span.SetTag(ext.ManualDrop, true)
	span.SetBaggageItem("route", "blue/green")
	md := metadata.MD{}
	require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(md)}))
	call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, ext.PriorityUserReject, md.Copy()}
	ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, call)
	span.SetTag(ext.ManualKeep, true)
	got, _ := new(config).matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
	out, _ := metadata.FromOutgoingContext(got)
	assert.Equal(t, []string{"2"}, out.Get("x-priority"))
	for _, key := range []string{"decision-blue/green", "keep-blue/green", "route-alias-blue/green"} {
		assert.NotContains(t, out, key)
	}
}

func TestUnaryMarkerRepeatedRefresh(t *testing.T) {
	const method = "/example.Service/Call"
	for _, mode := range []string{"literal", "caller", "baggage", "w3c"} {
		t.Run(mode, func(t *testing.T) {
			dd := tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog,tracecontext", ExtractStyle: "tracecontext", PriorityHeader: "audit-priority"})
			var p tracer.Propagator = keepOnlyAudit{Propagator: dd, provisional: true, literal: "keep", baggage: mode == "baggage"}
			if mode == "w3c" {
				p = tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "tracecontext,tracecontext", ExtractStyle: "tracecontext"})
			}
			require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
			defer tracer.Stop()
			span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
			defer span.Finish()
			span.SetTag(ext.ManualKeep, true)
			if mode == "baggage" {
				span.SetBaggageItem("tenant", "blue")
			}
			md := metadata.MD{}
			require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(md)}))
			// Reproduce the last-write behavior of the Kratos carrier.
			for key, values := range md {
				md.Set(key, values[len(values)-1])
			}
			call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, ext.PriorityUserKeep, md.Copy()}
			ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, call)
			if mode == "caller" {
				md.Append("audit-priority", "caller")
			}
			span.SetTag(ext.ManualDrop, true)
			got, _ := new(config).matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
			out, _ := metadata.FromOutgoingContext(got)
			switch mode {
			case "literal":
				assert.Empty(t, out.Get("audit-priority"))
			case "caller", "baggage":
				assert.Equal(t, md.Get("audit-priority"), out.Get("audit-priority"))
			case "w3c":
				assert.Len(t, out.Get("tracestate"), 1)
			}
			require.Len(t, out.Get("traceparent"), 1)
			assert.True(t, strings.HasSuffix(out.Get("traceparent")[0], "-00"))
			extracted, err := dd.Extract(grpcutil.MDCarrier(out))
			require.NoError(t, err)
			assert.Equal(t, span.Context().SpanID(), extracted.SpanID())
		})
	}
}

type forwardedAudit struct {
	tracer.Propagator
	mode string
}

func (p forwardedAudit) Inject(sc *tracer.SpanContext, carrier any) error {
	fields := tracer.TextMapCarrier{}
	if err := p.Propagator.Inject(sc, fields); err != nil {
		return err
	}
	w := carrier.(tracer.TextMapWriter)
	w.Set("traceparent", fields["traceparent"])
	priority, err := strconv.Atoi(fields[tracer.DefaultPriorityHeader])
	if err != nil {
		return err
	}
	if strings.HasPrefix(p.mode, "independent") || p.mode == "opposite-unrelated" {
		w.Set("tracestate", "dd=s:"+strconv.Itoa(priority))
	}
	if strings.HasPrefix(p.mode, "append") {
		w.Set(tracer.DefaultPriorityHeader, strconv.Itoa(priority))
		if p.mode != "append-single" || priority != ext.PriorityAutoKeep {
			w.Set("custom-decision", "first-"+strconv.Itoa(priority))
		}
		w.Set("custom-decision", "last-"+strconv.Itoa(priority))
		return nil
	}
	if priority <= 0 {
		return nil
	}
	var tenant, region string
	sc.ForeachBaggageItem(func(k, v string) bool {
		switch k {
		case "tenant":
			tenant = v
		case "region":
			region = v
		}
		return true
	})
	if p.mode == "fallback-blue" || p.mode == "fallback-keep" {
		switch {
		case tenant == "" && region == "blue":
			w.Set("audit-keep", strings.ToUpper(strings.TrimPrefix(p.mode, "fallback-")))
		case tenant == "yeſ":
			w.Set("audit-keep", "YES")
		}
		return nil
	}
	if tenant == "" {
		tenant = region
	}
	switch p.mode {
	case "literal", "collision", "literal-filtered", "literal-two", "literal-bit":
		if p.mode == "literal-filtered" && tenant != "blue" && tenant != "green" ||
			p.mode == "literal-two" && tenant != "blue" && tenant != "2" ||
			p.mode == "literal-bit" && (priority != ext.PriorityUserKeep || tenant != "blue" && tenant != "1") {
			return nil
		}
		if tenant != "blue" {
			tenant = "2"
			switch p.mode {
			case "literal-bit":
				tenant = "1"
			case "collision":
				tenant = "green"
			}
		}
	case "empty-copy":
		if tenant != "blue" && tenant != "" {
			return nil
		}
	case "opposite-word", "opposite-service", "opposite-staged", "opposite-b3", "opposite-b3multi", "opposite-unrelated", "independent", "independent-vendor":
		if tenant != "blue" {
			tenant = "keep"
		}
	case "region-empty", "region-word":
		if tenant != "blue" && tenant != "green" {
			return nil
		}
		if tenant == "green" {
			tenant = ""
			if p.mode == "region-word" {
				tenant = "keep"
			}
		}
	case "repeated-state", "reversed-state":
		if priority == ext.PriorityAutoKeep && tenant != "blue" {
			tenant = "yes"
		}
	case "lower-rejected", "prefix-rejected", "literal-fold", "literal-upper-fold":
		if tenant != "blue" && tenant != "İ" && tenant != "yeſ" && tenant != "green" {
			if p.mode == "literal-fold" || p.mode == "literal-upper-fold" {
				return nil
			}
			return errors.New("unsupported tenant")
		}
		switch p.mode {
		case "lower-rejected":
			tenant = strings.ToLower(tenant)
		case "prefix-rejected":
			tenant = "team-" + tenant
		case "literal-fold", "literal-upper-fold":
			if tenant != "blue" {
				tenant = "yes"
				if p.mode == "literal-upper-fold" {
					tenant = "YES"
				}
			}
		}
	case "upper", "upper-filtered", "upper-fold":
		if p.mode != "upper" && tenant != "blue" && tenant != "yes" && tenant != "yeſ" {
			return nil
		}
		tenant = strings.ToUpper(tenant)
	case "presence", "presence-filtered", "opposite":
		if p.mode == "presence-filtered" && tenant != "blue" && tenant != "green" {
			return nil
		}
		if tenant != "blue" {
			tenant = ""
		}
	case "presence-unchanged":
		if priority == ext.PriorityAutoKeep {
			tenant = ""
		}
	case "priority-keep", "auto-yes", "bad-state", "bad-orphan", "vendor-only", "invalid-hint", "conflicting-hint", "superseded":
		if priority == ext.PriorityUserKeep && tenant != "blue" {
			tenant = "yes"
		}
	case "priority-copy", "manual-green", "orphan-priority", "last-state":
		if priority == ext.PriorityUserKeep && tenant != "blue" {
			tenant = "green"
		}
	case "manual", "intermediate", "stale-state":
		if p.mode == "stale-state" {
			w.Set("tracestate", "dd=s:"+strconv.Itoa(priority))
		}
		if priority == ext.PriorityUserKeep {
			tenant = "manual-" + tenant
		}
	}
	w.Set("audit-keep", tenant)
	return nil
}

var forwardedLabels = [...]string{"keep", "KEEP", "Keep", "%6Beep", "k%65ep", "ke%65p", "kee%70", "%6b%65%65%70", "keep"}

type forwardedAliases struct {
	tracer.Propagator
	isolated map[string]int
}

func (p forwardedAliases) Inject(sc *tracer.SpanContext, carrier any) error {
	fields := tracer.TextMapCarrier{}
	if err := p.Propagator.Inject(sc, fields); err != nil {
		return err
	}
	priority := fields[tracer.DefaultPriorityHeader]
	if priority != "1" && priority != "2" {
		return nil
	}
	var tenant, region, city string
	sc.ForeachBaggageItem(func(k, v string) bool {
		switch k {
		case "tenant":
			tenant = v
		case "region":
			region = v
		case "city":
			city = v
		}
		return true
	})
	if tenant != "green" {
		return nil
	}
	if region == "" {
		sc.ForeachBaggageItem(func(k, v string) bool {
			if strings.HasPrefix(k, "slot") {
				if v != k {
					p.isolated[priority+":"+k]++
				}
				carrier.(tracer.TextMapWriter).Set("audit-"+k, v)
			}
			return true
		})
		return nil
	}
	if city != "" {
		w := carrier.(tracer.TextMapWriter)
		w.Set("region-bin", region)
		if region == "I" {
			w.Set("marker-bin", "İ")
		} else {
			w.Set("marker-bin", region)
			if priority == "1" {
				p.isolated["region"]++
			}
		}
		if priority == "1" && city != "İ" {
			p.isolated["city"]++
		}
		return nil
	}
	if region != "keep" {
		p.isolated[priority]++
	}
	// The adapter reads back an intermediate field before emitting literals.
	carrier.(tracer.TextMapWriter).Set("selector", tenant)
	if carrier.(interface{ Get(string) string }).Get("selector") != "green" {
		return nil
	}
	for i, label := range forwardedLabels {
		carrier.(tracer.TextMapWriter).Set("audit-"+strconv.Itoa(i), label)
	}
	return nil
}

func TestUnaryMarkerForwardedAliases(t *testing.T) {
	p := forwardedAliases{tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog"}), make(map[string]int)}
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	span := tracer.StartSpan("kratos.request")
	defer span.Finish()
	span.SetTag(ext.ManualDrop, true)
	snapshot := samplingSnapshot{items: map[string]string{"tenant": "blue"}}
	out := metadata.Pairs("baggage", "tenant=green,region=keep")
	rewritten := make(map[string]string)
	for i, label := range forwardedLabels {
		key := "audit-" + strconv.Itoa(i)
		rewritten[key] = label
		out.Set(key, label)
	}
	assert.True(t, snapshot.forwardedDecision(span, nil, out, rewritten))
	assert.Equal(t, map[string]int{"1": 1, "2": 1}, p.isolated)
}

func TestUnaryMarkerForwardedDistinctLabels(t *testing.T) {
	p := forwardedAliases{tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog"}), make(map[string]int)}
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	span := tracer.StartSpan("kratos.request")
	defer span.Finish()
	span.SetTag(ext.ManualDrop, true)
	snapshot := samplingSnapshot{items: map[string]string{"tenant": "blue"}}
	out := metadata.MD{}
	const slots = 9
	items := make([]string, 1, slots+1)
	items[0] = "tenant=green"
	rewritten := make(map[string]string)
	want := make(map[string]int)
	for i := range slots {
		slot := "slot" + strconv.Itoa(i)
		items = append(items, slot+"="+slot)
		rewritten["audit-"+slot] = slot
		out.Set("audit-"+slot, slot)
		want["1:"+slot], want["2:"+slot] = 1, 1
	}
	out.Set("baggage", strings.Join(items, ","))
	assert.False(t, snapshot.forwardedDecision(span, nil, out, rewritten))
	assert.Equal(t, want, p.isolated)

	// The adapter writes all nine keys, but the probe only collects one.
	priority := ext.PriorityAutoKeep
	result := injectSnapshot(span, outgoingItems(span, out, snapshot.items, true), &priority, "audit-slot3")
	assert.Equal(t, metadata.Pairs("audit-slot3", "slot3"), result)
}

func TestUnaryMarkerForwardedBinaryLabels(t *testing.T) {
	p := forwardedAliases{tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog"}), make(map[string]int)}
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	span := tracer.StartSpan("kratos.request")
	defer span.Finish()
	span.SetTag(ext.ManualKeep, true)
	snapshot := samplingSnapshot{items: map[string]string{"tenant": "blue"}}
	out := metadata.Pairs("baggage", "tenant=green,region=I,city=%C4%B0",
		"traceparent", "00-00000000000000000000000000000001-0000000000000002-01", "tracestate", "dd=s:1",
		"region-bin", "I", "marker-bin", "İ")
	rewritten := map[string]string{"region-bin": "I", "marker-bin": "İ"}
	assert.True(t, snapshot.forwardedDecision(span, nil, out, rewritten))
	assert.Equal(t, map[string]int{"region": 1, "city": 1}, p.isolated)
}

func TestUnaryMarkerForwardedLabelSelection(t *testing.T) {
	labels := probeLabels{foldLabel("keep"): {"region"}, foldLabel("%6Beep"): {"tenant"}}
	plain, ok := labels.match("KEEP")
	require.True(t, ok)
	encoded, ok := labels.match("ke%65p")
	require.True(t, ok)
	assert.Equal(t, plain, encoded)
	both, ok := labels.match("%6Beep")
	require.True(t, ok)
	assert.ElementsMatch(t, []string{foldLabel("keep"), foldLabel("%6Beep")}, both[:])
}

func TestUnaryMarkerForwardedTraceID(t *testing.T) {
	p := forwardedAudit{tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog,tracecontext"}), "auto-yes"}
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	span := tracer.StartSpan("kratos.request")
	defer span.Finish()
	span.SetTag(ext.ManualDrop, true)
	const traceID = "1234567890abcdef0000000000000001"
	for format, before := range map[string]metadata.MD{
		"w3c": metadata.Pairs("traceparent", "00-"+traceID+"-0000000000000002-01"),
		"b3":  metadata.Pairs("b3", traceID+"-0000000000000002-1"),
	} {
		t.Run(format, func(t *testing.T) {
			snapshot := samplingSnapshot{items: map[string]string{"tenant": "blue"}}
			out := metadata.Pairs(tracer.DefaultTraceIDHeader, "1", tracer.DefaultParentIDHeader, "2",
				tracer.DefaultPriorityHeader, "1", "x-datadog-tags", "_dd.p.tid=1234567890abcdef",
				"baggage", "tenant=yes", "audit-keep", "yes")
			rewritten := map[string]string{"audit-keep": "yes"}
			assert.False(t, snapshot.forwardedDecision(span, before, out, rewritten))
			out.Set("x-datadog-tags", "_dd.p.tid=1234567890abcdee")
			assert.True(t, snapshot.forwardedDecision(span, before, out, rewritten))
		})
	}
}

func TestUnaryMarkerForwardedAudit(t *testing.T) {
	const method = "/example.Service/Call"
	for _, mode := range []string{
		"literal", "collision", "added", "legacy", "cleared", "upper", "priority-copy", "manual", "intermediate",
		"priority-keep", "presence", "append", "append-twice", "append-priorities", "append-single",
		"literal-filtered", "presence-unchanged", "auto-yes", "manual-green",
		"lower-rejected", "prefix-rejected", "literal-fold", "upper-fold", "literal-upper-fold",
		"upper-fold-added", "literal-upper-fold-added", "fallback-blue-added", "fallback-keep-added",
		"literal-two", "upper-filtered", "presence-filtered", "orphan-priority", "last-state", "stale-state",
		"literal-bit", "empty-copy", "bad-state", "bad-orphan", "opposite", "opposite-word",
		"vendor-only", "repeated-state", "reversed-state", "region-empty", "region-word", "independent",
		"independent-vendor", "invalid-hint", "conflicting-hint", "superseded", "opposite-service", "opposite-staged",
		"append-incomplete", "append-mixed", "append-reversed", "opposite-b3", "opposite-b3multi", "opposite-unrelated",
	} {
		t.Run(mode, func(t *testing.T) {
			mode, added := strings.CutSuffix(mode, "-added")
			p := forwardedAudit{tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog,tracecontext"}), mode}
			writer := composedDecisions{p, "audit-id", "audit-parent", "", true}
			opts := []tracer.StartOption{tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(writer)}
			cfg := new(config)
			service := mode == "opposite-service" || mode == "opposite-staged" || strings.HasPrefix(mode, "opposite-b3")
			if service {
				opts = append(opts, tracer.WithSamplingRules(tracer.TraceSamplingRules(tracer.Rule{ServiceGlob: "payments", Rate: 1})))
				WithService("payments").apply(cfg)
			}
			require.NoError(t, tracer.Start(opts...))
			defer tracer.Stop()
			span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
			defer span.Finish()
			opposite := strings.HasPrefix(mode, "opposite")
			independent := strings.HasPrefix(mode, "independent")
			if independent {
				span.SetTag(ext.ManualDrop, true)
			} else if mode != "manual" && mode != "intermediate" && mode != "stale-state" && !opposite {
				span.SetTag(ext.ManualKeep, true)
			}
			selector := "tenant"
			if added || mode == "added" || mode == "legacy" {
				selector = "region"
			}
			items := map[string]string{selector: "blue"}
			if mode == "fallback-keep" {
				items["auxiliary"] = "keep"
			}
			for key, value := range items {
				span.SetBaggageItem(key, value)
			}
			staged := metadata.MD{}
			require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(staged)}))
			priority, _ := span.Context().SamplingPriority()
			if mode == "opposite-staged" {
				// The adapter staged a drop despite the local automatic keep.
				staged.Set("traceparent", strings.TrimSuffix(staged.Get("traceparent")[0], "-01")+"-00")
				staged.Set("tracestate", "dd=s:-1")
			}
			parent := staged.Get("traceparent")[0]
			if strings.HasPrefix(mode, "opposite-b3") {
				staged.Delete("traceparent")
				parts := strings.Split(parent, "-")
				if mode == "opposite-b3" {
					staged.Set("b3", parts[1]+"-"+parts[2]+"-0")
				} else {
					staged.Set("x-b3-traceid", parts[1])
					staged.Set("x-b3-spanid", parts[2])
					staged.Set("x-b3-sampled", "0")
				}
			}
			call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, priority, staged}
			ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, baggageCall{call, items})
			md := staged.Copy()
			md.Set("baggage", "tenant=green")
			if strings.HasPrefix(mode, "append") {
				span.SetBaggageItem("tenant", "green")
				require.Equal(t, []string{"first-2", "last-2"}, md.Get("custom-decision"))
				staged.Set("custom-decision", "last-2")
				switch mode {
				case "append-twice":
					md.Append("custom-decision", "first-2", "last-2")
				case "append-priorities":
					md.Set("custom-decision", "first-1", "last-1", "first-2", "last-2")
				case "append-single":
					md.Set("custom-decision", "last-1", "first-2", "last-2")
				case "append-incomplete":
					md.Append("custom-decision", "first-1")
				case "append-mixed":
					md.Append("custom-decision", "caller")
				case "append-reversed":
					md.Set("custom-decision", "last-2", "first-2")
				}
			} else {
				initial := "blue"
				if mode == "prefix-rejected" {
					initial = "team-blue"
				}
				if mode == "upper" || mode == "upper-filtered" || mode == "upper-fold" || mode == "fallback-blue" {
					initial = "BLUE"
				}
				if mode == "fallback-keep" {
					initial = "KEEP"
				}
				if independent {
					require.Empty(t, staged.Get("audit-keep"))
				} else {
					require.Equal(t, []string{initial}, staged.Get("audit-keep"))
				}
				md.Set("audit-id", "456")
				md.Set("audit-parent", "123")
				md.Set("audit-keep", "green")
				switch mode {
				case "independent", "independent-vendor":
					require.Equal(t, []string{"dd=s:-1"}, md.Get("tracestate"))
					if mode == "independent-vendor" {
						md.Set("tracestate", "vendor=abc,dd=s:-1")
					}
					md.Set("audit-keep", "keep")
				case "region-empty", "region-word":
					marker := ""
					if mode == "region-word" {
						marker = "keep"
					}
					md.Set("ot-baggage-region", marker)
					md.Set("audit-keep", marker)
				case "opposite-unrelated":
					md.Set(tracer.DefaultTraceIDHeader, "987")
					md.Set(tracer.DefaultParentIDHeader, "654")
					md.Set(tracer.DefaultPriorityHeader, "-1")
					md.Set("tracestate", "dd=s:1")
					md.Set("audit-keep", "keep")
				case "lower-rejected":
					md.Set("baggage", "tenant=%C4%B0")
					md.Set("audit-keep", "i")
				case "prefix-rejected":
					md.Set("audit-keep", "team-green")
				case "literal-fold":
					md.Set("baggage", "tenant=ye%C5%BF")
					md.Set("audit-keep", "yes")
				case "opposite-b3", "opposite-b3multi":
					md.Set("traceparent", strings.TrimSuffix(parent, "-01")+"-00")
					md.Set("tracestate", "dd=s:-1")
					md.Set("audit-keep", "keep")
				case "opposite-staged":
					md.Set("audit-keep", "keep")
				case "opposite", "opposite-word", "opposite-service":
					md.Set("traceparent", strings.TrimSuffix(md.Get("traceparent")[0], "-01")+"-00")
					md.Set("tracestate", "dd=s:-1")
					md.Set("audit-keep", "")
					if mode != "opposite" {
						md.Set("audit-keep", "keep")
					}
				case "empty-copy":
					md.Delete("baggage")
					md.Set("ot-baggage-tenant", "")
					md.Set("audit-keep", "")
				case "literal-bit":
					md.Set("baggage", "tenant=1")
					md.Set("audit-keep", "1")
				case "literal-two":
					md.Set("baggage", "tenant=2")
					md.Set("audit-keep", "2")
				case "upper-filtered":
					md.Set("baggage", "tenant=yes")
					md.Set("audit-keep", "YES")
				case "upper-fold", "literal-upper-fold", "fallback-blue", "fallback-keep":
					md.Set("baggage", "tenant=ye%C5%BF")
					md.Set("audit-keep", "YES")
				case "orphan-priority", "last-state":
					if mode == "orphan-priority" {
						md.Set(tracer.DefaultPriorityHeader, "1")
						md.Set("tracestate", "dd=s:2")
					} else {
						md.Set("tracestate", "dd=s:1", "dd=s:2")
					}
					extractor := tracer.NewPropagator(&tracer.PropagatorConfig{ExtractStyle: "datadog,tracecontext"})
					extracted, err := extractor.Extract(grpcutil.MDCarrier(md))
					require.NoError(t, err)
					actual, ok := extracted.SamplingPriority()
					require.True(t, ok)
					require.Equal(t, ext.PriorityUserKeep, actual)
				case "literal", "literal-filtered":
					md.Set("audit-keep", "2")
				case "priority-keep", "auto-yes", "bad-state", "bad-orphan", "vendor-only", "repeated-state", "reversed-state", "invalid-hint", "conflicting-hint", "superseded":
					md.Set("baggage", "tenant=yes")
					md.Set("audit-keep", "yes")
					switch mode {
					case "vendor-only":
						md.Set(tracer.DefaultPriorityHeader, "1")
						md.Set("tracestate", "vendor=abc")
					case "superseded":
						md.Set("tracestate", "dd=s:0;s:1;s:0")
					case "invalid-hint", "conflicting-hint":
						md.Set(tracer.DefaultPriorityHeader, "1")
						md.Set("tracestate", "dd=s:invalid")
						if mode == "conflicting-hint" {
							md.Set("tracestate", "dd=s:-1")
						}
					case "repeated-state", "reversed-state":
						state := "dd=s:1;s:2"
						if mode == "reversed-state" {
							state = "dd=s:2;s:1"
						}
						md.Set("tracestate", state)
						sc, err := w3cPriority().Extract(grpcutil.MDCarrier(md))
						require.NoError(t, err)
						extracted, ok := sc.SamplingPriority()
						require.True(t, ok)
						require.Equal(t, ext.PriorityUserKeep, extracted)
					case "bad-state":
						md.Set("tracestate", "dd=s:invalid")
					case "bad-orphan":
						md.Set(tracer.DefaultPriorityHeader, "invalid")
						md.Set("tracestate", "dd=s:1")
					case "auto-yes":
						md.Set(tracer.DefaultPriorityHeader, "1")
					}
				case "manual-green":
					md.Set("tracestate", "vendor=abc,dd=s:2")
				case "presence-unchanged":
					md.Set("baggage", "tenant=blue")
					md.Set("audit-keep", "")
				case "presence", "presence-filtered":
					md.Set("audit-keep", "")
				case "upper":
					md.Set("audit-keep", "GREEN")
				case "intermediate", "stale-state":
					require.Equal(t, ext.PriorityAutoKeep, priority)
					md.Set("audit-keep", "manual-green")
				case "legacy":
					md.Delete("baggage")
					md.Set("ot-baggage-tenant", "green")
				case "cleared":
					md.Delete("baggage")
					md.Set("audit-keep", "")
				}
			}
			if independent {
				span.SetTag(ext.ManualKeep, true)
			} else if mode == "manual" || opposite {
				require.Equal(t, ext.PriorityAutoKeep, priority)
				if !service {
					span.SetTag(ext.ManualKeep, true)
				}
			} else {
				span.SetTag(ext.ManualDrop, true)
			}
			got, _ := cfg.matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
			out, _ := metadata.FromOutgoingContext(got)
			assert.Equal(t, md.Get("baggage"), out.Get("baggage"))
			switch mode {
			case "literal", "collision", "presence", "priority-keep", "literal-filtered", "manual-green", "presence-unchanged", "literal-fold", "literal-upper-fold",
				"fallback-blue", "fallback-keep",
				"literal-two", "presence-filtered", "orphan-priority", "last-state", "literal-bit", "bad-state", "region-empty", "region-word", "independent",
				"independent-vendor", "invalid-hint", "conflicting-hint", "superseded", "opposite-staged", "opposite-unrelated", "opposite-b3", "opposite-b3multi":
				assert.Equal(t, md, out)
			case "opposite", "opposite-word", "opposite-service":
				assert.True(t, strings.HasSuffix(out.Get("traceparent")[0], "-01"))
			case "added", "legacy", "cleared", "upper", "priority-copy", "intermediate", "auto-yes", "upper-filtered", "stale-state", "empty-copy", "bad-orphan",
				"vendor-only", "repeated-state", "reversed-state", "lower-rejected", "prefix-rejected", "upper-fold":
				assert.Equal(t, md.Get("audit-keep"), out.Get("audit-keep"))
				assert.Equal(t, md.Get("ot-baggage-tenant"), out.Get("ot-baggage-tenant"))
				assert.True(t, strings.HasSuffix(out.Get("traceparent")[0], "-00"))
			case "manual":
				assert.Equal(t, []string{"manual-green"}, out.Get("audit-keep"))
			case "append", "append-twice", "append-priorities", "append-single":
				assert.Equal(t, []string{"-1"}, out.Get(tracer.DefaultPriorityHeader))
				assert.Equal(t, []string{"last--1"}, out.Get("custom-decision"))
			case "append-mixed", "append-reversed", "append-incomplete":
				assert.Equal(t, []string{"-1"}, out.Get(tracer.DefaultPriorityHeader))
				assert.Equal(t, md.Get("custom-decision"), out.Get("custom-decision"))
			}
		})
	}
}

type primaryAliases struct {
	tracer.Propagator
	boolean bool
}

func (p primaryAliases) Inject(sc *tracer.SpanContext, carrier any) error {
	w := carrier.(tracer.TextMapWriter)
	priority, _ := sc.SamplingPriority()
	w.Set("custom-id", strconv.FormatUint(sc.TraceIDLower(), 10))
	w.Set("custom-parent", strconv.FormatUint(sc.SpanID(), 10))
	w.Set("transport-mode", strconv.Itoa(priority))
	if p.boolean {
		w.Set("transport-enabled", strconv.FormatBool(priority > 0))
	} else {
		w.Set("transport-mode-copy", strconv.Itoa(priority))
	}
	return p.Propagator.Inject(sc, carrier)
}

func TestUnaryMarkerDecisionOwnership(t *testing.T) {
	for _, tc := range []struct {
		name, trace, parent, priority      string
		standalone, replaceParent, refresh bool
	}{
		{"logging", "x-request-id", "x-parent-request-id", "log-priority", true, false, true},
		{"diagnostic", "x-request-id", "x-correlation-id", "x-request-sampled", true, false, true},
		{"stripped", "x-request-id", "x-correlation-id", "x-request-priority", true, false, true},
		{"numeric-log", "request-id", "correlation-id", "request-priority", true, false, true},
		{"stripped-request", "request-id", "x-parent-request-id", "request-priority", true, false, false},
		{"stripped-composed", "request-id", "x-parent-request-id", "request-priority", false, false, false},
		{"stripped-both", "request-id", "x-parent-request-id", "request-priority", false, false, false},
		{"stripped-priority-first", "request-id", "x-parent-request-id", "request-priority", false, false, false},
		{"request-alias-removed", "request-id", "x-parent-request-id", "request-priority", false, false, false},
		{"removed-request-owner", "request-id", "x-parent-request-id", "x-request-priority", false, false, true},
		{"later-producer", "operation-id", "operation-parent", "request-priority", false, true, false},
		{"later-producer-reject", "operation-id", "operation-parent", "request-priority", false, true, false},
		{"later-producer-trace", "operation-id", "operation-parent", "request-priority", false, false, false},
		{"stable-request-audit", "audit-id", "audit-parent", "", false, false, true},
		{"stable-request-logging", "operation-id", "span-id", "", false, false, true},
		{"stable-request-logging-both", "operation-id", "span-id", "", false, true, true},
		{"conflicting-request", "operation-id", "span-id", "request-priority", false, true, false},
		{"conflicting-request-reversed", "operation-id", "span-id", "request-sampling-priority", false, true, false},
		{"matching-request", "operation-id", "span-id", "request-priority", false, true, true},
		{"normalized-request", "operation-id", "span-id", "request-priority", false, true, true},
		{"normalized-request-reversed", "operation-id", "span-id", "request-sampling-priority", false, true, true},
		{"removed-request-alias", "operation-id", "span-id", "request-priority", false, true, true},
		{"removed-request-alias-reversed", "operation-id", "span-id", "request-sampling-priority", false, true, true},
		{"conflicting-request-stripped", "operation-id", "span-id", "request-priority", false, true, false},
		{"stripped-correlation", "request-id", "correlation-id", "request-priority", false, true, false},
		{"orphan-priority", "request-id", "correlation-id", "", false, false, true},
		{"configured-orphan", "request-id", "correlation-id", "", false, true, true},
		{"renamed-orphan", "request-id", "correlation-id", "", false, false, true},
		{"custom-default", "request-id", "correlation-id", "request-priority", false, false, false},
		{"delegated-custom", "custom-id", "custom-parent", "", true, false, false},
		{"manual-after-filter", "custom-id", "custom-parent", tracer.DefaultPriorityHeader, true, false, false},
		{"priority-first-custom", "custom-id", "custom-parent", "", true, false, false},
		{"priority-first-request", "request-id", "x-parent-request-id", "", true, true, false},
		{"delegated-default", "custom-id", "custom-parent", "", true, true, false},
		{"opaque-log-suffix", "beta-id", "beta-parent", "transport-mode-log", false, false, false},
		{"companion-log-suffix", "request-id", "x-parent-request-id", "request-priority", false, true, false},
		{"primary-copy", "audit-id", "audit-parent", "", false, false, true},
		{"split-copy", "audit-id", "audit-parent", "", false, false, true},
		{"unsampled-audit-both", "audit-id", "audit-parent", "", false, true, true},
		{"buffered-two-opaque", "audit-id", "audit-parent", "transport-decision", false, false, false},
		{"buffered-changed-flag", "audit-id", "audit-parent", "transport-mode-flag", false, false, false},
		{"buffered-changed-bool", "audit-id", "audit-parent", "transport-enabled", false, false, false},
		{"conditional-root-copy", "audit-id", "audit-copy", "", false, true, true},
		{"conditional-root-hex", "audit-id", "audit-copy", "", false, true, true},
		{"conditional-distinct-copy", "audit-id", "audit-copy", "", false, true, false},
		{"removed-primary-flag", "audit-id", "audit-parent", "", false, false, true},
		{"normalized-primary-flag", "audit-id", "audit-parent", "", false, false, true},
		{"numeric-primary-flag", "audit-id", "audit-parent", "", false, false, true},
		{"logging-correlation", "request-id", "x-parent-request-id", "request-priority", false, false, true},
		{"stable-request-other-source", "operation-id", "span-id", "request-priority", true, false, false},
		{"audit-mirror", "audit-id", "audit-parent", "audit-route-priority", true, false, false},
		{"audit-fields", "audit-id", "audit-parent", "transport-decision", true, false, false},
		{"early-log-suffix", "request-id", "correlation-id", "transport-decision-log", false, false, true},
		{"request-correlation", "request-id", "correlation-id", "request-priority", false, true, false},
		{"bare-x-parent", "analytics-id", "x-parent", "transport-decision-log", false, false, true},
		{"primary-flag", "audit-id", "audit-parent", "", false, false, true},
		{"buffered-primary-flag", "audit-id", "audit-parent", "", false, false, true},
		{"buffered-numeric-flag", "audit-id", "audit-parent", "", false, false, true},
		{"split-flag", "audit-id", "audit-parent", "", false, false, false},
		{"split-flag-both", "audit-id", "audit-parent", "", false, true, false},
		{"request-first-correlation", "request-id", "x-parent-request-id", "request-priority", false, true, false},
		{"early-stripped-parent", "request-id", "x-parent-request-id", "transport-decision-log", false, false, true},
		{"unchanged-request", "operation-id", "span-id", "", false, false, true},
		{"audit-first-priority", "audit-id", "audit-parent", "audit-route-priority", false, false, false},
		{"request-first-log", "request-id", "x-parent-request-id", "request-priority", false, true, false},
		{"request-first-audit", "request-id", "x-parent-request-id", "request-priority", false, true, false},
		{"unrelated-request", "request-id", "correlation-id", "audit-event-priority", false, true, true},
		{"sole-audit-opaque", "audit-id", "audit-parent", "transport-mode", false, true, false},
		{"early-audit", "request-id", "correlation-id", "audit-event-priority", false, true, true},
		{"buffered-transport", "custom-id", "custom-parent", "", true, false, false},
		{"two-opaque", "audit-id", "audit-parent", "transport-decision", false, false, false},
		{"replaced-audit", "audit-id", "audit-parent", "transport-mode", false, true, false},
		{"stable-audit", "audit-id", "audit-parent", "transport-mode", false, false, false},
		{"buffered-trace-alias", "beta-id", "beta-parent", "beta-priority", true, true, false},
		{"buffered-custom", "custom-id", "custom-parent", "", true, false, false},
		{"renamed-buffered", "request-id", "correlation-id", "", false, false, true},
		{"decision-before-request", "request-id", "x-parent-request-id", "transport-decision", true, true, false},
		{"decision-after-audit", "request-id", "x-parent-request-id", "transport-decision", true, true, false},
		{"late-primary", "audit-id", "audit-parent", "", false, false, true},
		{"early-log", "request-id", "correlation-id", "log-priority", false, true, true},
		{"parent-id-suffix", "legacy-id", "upstream-parent-id", "transport-mode-log", false, false, false},
		{"unsampled-audit", "audit-id", "audit-parent", "", false, false, true},
		{"audit-transport-alias", "audit-id", "audit-parent", "", false, false, true},
		{"audit-after-request", "request-id", "correlation-id", "", true, true, true},
		{"changed-audit-priority", "audit-id", "audit-parent", "audit-route-priority", false, true, false},
		{"prefixed-trace", "x-beta-id", "beta-parent", "transport-mode-log", false, false, false},
		{"prefixed-parent", "beta-id", "x-beta-parent", "transport-mode-log", false, false, false},
		{"alternate-parent", "beta-id", "alt-parent", "transport-mode-log", false, false, false},
		{"filtered-request-first", "request-id", "x-parent-request-id", "request-priority", true, false, false},
		{"filtered-request-last", "request-id", "x-parent-request-id", "request-priority", true, false, false},
		{"flush-before-ordinary", "analytics-id", "analytics-parent", "", true, false, true},
		{"both-log-alias", "request-id", "correlation-id", "log-priority", false, true, true},
		{"both-audit-alias", "request-id", "correlation-id", "audit-event-priority", false, true, true},
		{"both-audit-note", "audit-id", "audit-parent", "audit-note", true, true, true},
		{"opaque-request-audit", "request-id", "x-parent-request-id", "transport-decision", true, true, false},
		{"opaque-correlation-audit", "request-id", "correlation-id", "transport-decision", true, true, false},
		{"flush-before-audit", "audit-id", "audit-parent", "", true, false, true},
		{"flush-before-custom", "request-id", "correlation-id", "", false, false, true},
		{"audit-event-alias", "request-id", "correlation-id", "audit-event-priority", false, false, true},
		{"log-suffix-mirror", "trace-id", "span-id", "transport-decision-log", false, false, true},
		{"sole-audit-note", "audit-id", "audit-parent", "audit-note", true, false, true},
		{"opaque-audit-companion", "request-id", "correlation-id", "request-priority", false, false, false},
		{"audit-alias", "request-id", "correlation-id", "audit-decision", false, false, true},
		{"audit-note-alias", "request-id", "correlation-id", "audit-note", false, false, true},
		{"operation-configured", "operation-id", "operation-parent", "", true, false, true},
		{"request-overwrite", "request-id", "x-parent-request-id", "request-priority", true, true, false},
		{"filtered-custom", "request-id", "x-parent-request-id", "request-priority", false, true, false},
		{"request-opaque", "request-id", "x-parent-request-id", "request-priority", false, true, false},
		{"confirmed-audit", "request-id", "correlation-id", "request-priority", false, false, false},
		{"log-alias", "request-id", "correlation-id", "transport-decision-log", false, false, true},
		{"logging-mirror", "trace-id", "span-id", "log-priority", false, false, true},
		{"operation-orphan", "operation-id", "operation-parent", "", true, false, true},
		{"sole-audit", "audit-id", "audit-parent", "audit-route-priority", true, false, false},
		{"delegated-opaque", "custom-id", "custom-parent", "", true, false, false},
		{"delegated-audit", "audit-id", "audit-parent", "", true, false, true},
		{"buffered-audit", "audit-id", "audit-parent", "", true, false, true},
		{"opaque-log-mode", "beta-id", "beta-parent", "transport-log-mode", false, false, false},
		{"opaque-audit", "beta-id", "beta-parent", "audit-decision", false, false, false},
		{"audit-transport", "audit-id", "audit-parent", "transport-log-decision", false, false, true},
		{"audit-routing", "audit-id", "audit-parent", "audit-route-priority", false, false, true},
		{"buffered", "request-id", "correlation-id", "", false, false, true},
		{"buffered-configured", "request-id", "correlation-id", "", false, false, true},
		{"overwritten", "request-id", "correlation-id", "", false, false, true},
		{"audit-route", "beta-id", "beta-parent", "audit-route-priority", false, false, false},
		{"log-note", "audit-id", "audit-parent", "transport-log-note", false, false, true},
		{"sample-decision", "request-id", "correlation-id", "request-priority", false, false, false},
		{"transport-decision", "request-id", "x-parent-request-id", "request-priority", false, true, false},
		{"root-copy", "audit-id", "audit-copy", "log-priority", false, false, true},
		{"sampled-copy", "audit-id", "audit-copy", "audit-sampling-priority", false, true, false},
		{"sampled-copy-id", "audit-id", "audit-copy", "audit-sampling-priority", false, false, false},
		{"audit-suffix", "audit-id", "audit-parent", "audit-decision-log", false, false, true},
		{"audit-decision", "audit-id", "audit-parent", "audit-decision", false, false, true},
		{"transport-log", "beta-id", "beta-parent", "transport-log-decision", false, false, false},
		{"audit-log", "audit-id", "audit-parent", "log-priority", false, false, true},
		{"audit-diagnostic", "audit-id", "audit-parent", "diagnostic", false, false, true},
		{"opaque", "beta-id", "beta-parent", "sample-decision", false, false, false},
		{"no-w3c", "beta-id", "beta-parent", "sample-decision", false, false, false},
		{"operation", "operation", "operation-parent", "sample", false, false, false},
		{"correlation", "request-id", "correlation-id", "request-priority", false, true, false},
		{"audit", "audit-id", "audit-parent", "", false, false, true},
		{"static", "audit-id", "audit-parent", "audit-priority", false, true, true},
		{"prefixed", "X-Request-ID", "x-parent-request-id", "X-Request-Sampling-Priority", false, false, false},
		{"request", "request-id", "x-parent-request-id", "request-priority", false, false, false},
		{"request-both", "request-id", "x-parent-request-id", "request-priority", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := composedDecisions{tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "tracecontext"}), tc.trace, tc.parent, tc.priority, tc.standalone}
			if tc.name == "no-w3c" {
				p.Propagator = nil
			}
			var writer tracer.Propagator = p
			customPriority := "custom-priority"
			requestPriority := "request-sampling-priority"
			if tc.priority == requestPriority {
				requestPriority = "request-priority"
			}
			var orphan string
			switch tc.name {
			case "buffered-trace-alias":
				dd := tracer.NewPropagator(&tracer.PropagatorConfig{
					InjectStyle: "datadog,tracecontext", TraceHeader: "original-id", ParentHeader: tc.parent, PriorityHeader: tc.priority,
				})
				writer = mappedHeader{orderedHeaders{dd, []string{"original-id", tc.parent, tc.priority, "traceparent"}}, "original-id", tc.trace}
			case "buffered-custom":
				dd := tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog,tracecontext", PriorityHeader: customPriority})
				p.Propagator = orderedHeaders{dd, []string{customPriority, "traceparent"}}
				writer = p
			case "renamed-buffered":
				dd := tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog,tracecontext"})
				orphan = "forwarded-priority"
				customPriority = "request-priority"
				p.Propagator = mappedHeader{orderedHeaders{dd, []string{tracer.DefaultPriorityHeader, "traceparent"}}, tracer.DefaultPriorityHeader, orphan}
				writer = mappedHeader{p, "custom-priority", customPriority}
			case "decision-before-request", "decision-after-audit":
				p.Propagator = composedDecisions{p.Propagator, "audit-id", "audit-parent", "", true}
				order := []string{"audit-id", "audit-parent", tc.priority, tc.trace, tc.parent, "traceparent"}
				if tc.name == "decision-after-audit" {
					order = []string{tc.trace, tc.parent, "audit-id", "audit-parent", tc.priority, "traceparent"}
				}
				writer = orderedHeaders{p, order}
			case "late-primary":
				customPriority = "transport-decision"
				writer = mappedHeader{orderedHeaders{p, []string{"custom-id", "custom-parent", tc.trace, tc.parent, "custom-priority", "traceparent"}}, "custom-priority", customPriority}
			case "buffered-transport":
				dd := tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog,tracecontext"})
				p.Propagator = mappedHeader{orderedHeaders{dd, []string{tracer.DefaultPriorityHeader, "traceparent"}}, tracer.DefaultPriorityHeader, "transport-priority"}
				writer = p
			case "sole-audit-opaque":
				writer = mappedHeader{p, "custom-priority", ""}
			case "early-log", "early-audit", "early-log-suffix", "early-stripped-parent":
				customPriority = "request-priority"
				writer = mappedHeader{orderedHeaders{p, []string{"custom-id", "custom-parent", "custom-priority", tc.priority, tc.trace, tc.parent, "traceparent"}}, "custom-priority", customPriority}
			case "opaque-request-audit", "opaque-correlation-audit":
				p.Propagator = composedDecisions{p.Propagator, "audit-id", "audit-parent", "", true}
				writer = p
			case "audit-after-request":
				p.Propagator = composedDecisions{p.Propagator, "audit-id", "audit-parent", "transport-decision", true}
				writer = p
			case "companion-log-suffix":
				writer = mappedHeader{p, "custom-priority", "transport-mode-log"}
			case "stripped-priority-first":
				writer = orderedHeaders{p, []string{"custom-id", "custom-parent", customPriority, tc.priority, tc.trace, tc.parent, "traceparent"}}
			case "later-producer", "later-producer-reject", "later-producer-trace":
				p.Propagator = composedDecisions{p.Propagator, "request-id", "x-parent-request-id", "", true}
				writer = orderedHeaders{p, []string{"custom-id", "custom-parent", customPriority, "request-id", "x-parent-request-id", tc.trace, tc.parent, tc.priority, "traceparent"}}
			case "request-alias-removed", "removed-request-owner":
				p.Propagator = composedDecisions{p.Propagator, "x-request-id", tc.parent, "", true}
				writer = orderedHeaders{p, []string{"custom-id", "custom-parent", customPriority, tc.trace, tc.parent, "x-request-id", tc.parent, tc.priority, "traceparent"}}
			case "removed-request-alias", "removed-request-alias-reversed":
				p.Propagator = composedDecisions{p.Propagator, "x-request-id", "x-parent-request-id", requestPriority, true}
				p.Propagator = composedDecisions{p.Propagator, "request-id", "x-parent-request-id", "", true}
				writer = orderedHeaders{p, []string{"custom-id", "custom-parent", customPriority, "request-id", "x-parent-request-id", "x-request-id", "x-parent-request-id", requestPriority, tc.trace, tc.parent, tc.priority, "traceparent"}}
			case "conflicting-request", "conflicting-request-reversed", "matching-request", "normalized-request", "normalized-request-reversed", "conflicting-request-stripped":
				p.Propagator = composedDecisions{p.Propagator, "request-id", "x-parent-request-id", requestPriority, true}
				writer = orderedHeaders{p, []string{"custom-id", "custom-parent", customPriority, "request-id", "x-parent-request-id", requestPriority, tc.trace, tc.parent, tc.priority, "traceparent"}}
			case "stable-request-audit", "stable-request-logging", "stable-request-logging-both":
				p.Propagator = composedDecisions{p.Propagator, "request-id", "x-parent-request-id", "request-priority", true}
				writer = orderedHeaders{p, []string{"custom-id", "custom-parent", customPriority, "request-id", "x-parent-request-id", tc.trace, tc.parent, "request-priority", "traceparent"}}
			case "conditional-root-copy", "conditional-distinct-copy", "conditional-root-hex":
				dd := tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog,tracecontext", PriorityHeader: "audit-priority"})
				p.Propagator = keepOnlyAudit{Propagator: dd}
				writer = orderedHeaders{p, []string{tc.trace, tc.parent, "custom-id", "custom-parent", customPriority, "audit-priority", "traceparent"}}
			case "stable-request-other-source":
				p.Propagator = composedDecisions{p.Propagator, "custom-id", "custom-parent", "transport-mode-log", true}
				writer = composedDecisions{p, "request-id", "x-parent-request-id", "", true}
				writer = orderedHeaders{writer, []string{tc.trace, tc.parent, tc.priority, "request-id", "x-parent-request-id", "custom-id", "custom-parent", "transport-mode-log", "traceparent"}}
			case "request-first-correlation", "logging-correlation":
				p.Propagator = composedDecisions{p.Propagator, "correlation-id", "x-parent-correlation-id", "", true}
				writer = orderedHeaders{p, []string{"custom-id", "custom-parent", customPriority, "correlation-id", "x-parent-correlation-id", tc.priority, tc.trace, tc.parent, "traceparent"}}
			case "unchanged-request":
				customPriority = "transport-mode-log"
				p.Propagator = composedDecisions{p.Propagator, "request-id", "x-parent-request-id", "request-priority", true}
				writer = orderedHeaders{mappedHeader{p, "custom-priority", customPriority}, []string{"custom-id", "custom-parent", customPriority, "request-id", "x-parent-request-id", "request-priority", tc.trace, tc.parent, "traceparent"}}
			case "request-first-log", "request-first-audit", "audit-first-priority":
				customPriority = "transport-mode"
				if tc.name == "request-first-log" {
					customPriority = "transport-mode-log"
				} else if tc.name == "request-first-audit" {
					customPriority = "audit-route-priority"
				}
				writer = orderedHeaders{mappedHeader{p, "custom-priority", customPriority}, []string{"custom-id", "custom-parent", customPriority, tc.priority, tc.trace, tc.parent, "traceparent"}}
			case "unrelated-request":
				customPriority = "request-priority"
				p.Propagator = composedDecisions{p.Propagator, "x-correlation-id", "x-parent-correlation-id", "x-correlation-priority", true}
				writer = mappedHeader{orderedHeaders{p, []string{"custom-id", "custom-parent", "custom-priority", tc.priority, tc.trace, tc.parent, "x-correlation-id", "x-parent-correlation-id", "x-correlation-priority", "traceparent"}}, "custom-priority", customPriority}
			case "audit-mirror", "audit-fields":
				p.Propagator = composedDecisions{p.Propagator, "trace-id", "span-id", "", true}
				writer = p
				if tc.name == "audit-fields" {
					writer = orderedHeaders{primaryAliases{p, true}, []string{"custom-id", "custom-parent", tc.trace, tc.parent, "transport-enabled", tc.priority, "traceparent"}}
				}
			case "buffered-two-opaque", "buffered-changed-flag", "buffered-changed-bool":
				customPriority = "transport-mode"
				if tc.name == "buffered-changed-bool" {
					p.priority = "x-request-sampled"
					writer = mappedHeader{p, p.priority, tc.priority}
				}
				writer = orderedHeaders{mappedHeader{writer, "custom-priority", customPriority}, []string{"custom-id", "custom-parent", tc.trace, tc.parent, customPriority, tc.priority, "traceparent", "tracestate"}}
			case "split-flag", "split-flag-both":
				p.priority = "x-request-sampled"
				writer = mappedHeader{mappedHeader{p, "custom-priority", "transport-mode"}, p.priority, "transport-enabled"}
			case "primary-copy", "primary-flag", "split-copy", "buffered-primary-flag", "buffered-numeric-flag", "removed-primary-flag", "normalized-primary-flag", "numeric-primary-flag":
				customPriority = "transport-mode"
				p.standalone = true
				writer = primaryAliases{p, strings.HasSuffix(tc.name, "primary-flag")}
				if tc.name == "buffered-numeric-flag" {
					writer = mappedHeader{orderedHeaders{writer, []string{"custom-id", "custom-parent", tc.trace, tc.parent, customPriority, "transport-mode-copy", "traceparent"}}, "transport-mode-copy", "transport-mode-flag"}
				}
				if strings.HasSuffix(tc.name, "-primary-flag") {
					writer = orderedHeaders{writer, []string{"custom-id", "custom-parent", tc.trace, tc.parent, customPriority, "transport-enabled", "traceparent"}}
				}
				if tc.name == "split-copy" {
					writer = orderedHeaders{writer, []string{"custom-id", "custom-parent", customPriority, tc.trace, tc.parent, "transport-mode-copy", "traceparent"}}
				}
			case "unsampled-audit", "unsampled-audit-both", "audit-transport-alias", "two-opaque":
				customPriority = "transport-mode"
				if tc.name == "audit-transport-alias" {
					customPriority = "transport-decision"
				}
				writer = mappedHeader{p, "custom-priority", customPriority}
			case "filtered-request-first", "filtered-request-last":
				dd := tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog,tracecontext", PriorityHeader: tc.priority})
				filtered := mappedHeader{dd, tc.priority, ""}
				p.Propagator = nil
				if tc.name == "filtered-request-first" {
					p.priority = ""
					writer = priorityFirst{filtered, p, tc.priority}
				} else {
					writer = filteredPriority{filtered, p, false}
				}
			case "flush-before-audit", "flush-before-custom", "flush-before-ordinary":
				orphan = "audit-priority"
				if tc.name == "flush-before-ordinary" {
					orphan = tracer.DefaultPriorityHeader
				}
				if tc.name == "flush-before-custom" {
					orphan = tracer.DefaultPriorityHeader
					customPriority = "request-priority"
				}
				dd := tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog,tracecontext", PriorityHeader: orphan})
				filtered := mappedHeader{mappedHeader{dd, tracer.DefaultTraceIDHeader, ""}, tracer.DefaultParentIDHeader, ""}
				p.Propagator = nil
				writer = filteredPriority{priorityAdapter{filtered, orphan, true}, p, true}
				if !tc.standalone {
					writer = mappedHeader{writer, "custom-priority", customPriority}
				}
			case "priority-first-custom", "priority-first-request":
				p.Propagator = nil
				writer = priorityFirst{tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog,tracecontext"}), p, tracer.DefaultPriorityHeader}
			case "manual-after-filter", "filtered-custom":
				p.Propagator = nil
				writer = filteredPriority{tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog,tracecontext"}), p, false}
				if tc.name == "filtered-custom" {
					writer = mappedHeader{writer, "custom-priority", tracer.DefaultPriorityHeader}
				}
			case "request-overwrite":
				dd := tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog,tracecontext", PriorityHeader: tc.priority})
				p.Propagator = nil
				writer = filteredPriority{mappedHeader{mappedHeader{dd, tracer.DefaultTraceIDHeader, ""}, tracer.DefaultParentIDHeader, ""}, p, true}
			case "request-opaque", "request-correlation":
				writer = mappedHeader{p, "custom-priority", "audit-route-priority"}
			case "confirmed-audit", "opaque-audit-companion":
				key := "audit-sampling-priority"
				if tc.name == "opaque-audit-companion" {
					key = "audit-route-priority"
				}
				writer = mappedHeader{mappedHeader{mappedHeader{p, "custom-id", "audit-id"}, "custom-parent", "audit-parent"}, "custom-priority", key}
			case "log-alias", "audit-alias", "audit-note-alias", "audit-event-alias", "both-log-alias", "both-audit-alias":
				customPriority = "request-priority"
				writer = mappedHeader{p, "custom-priority", customPriority}
			case "operation-orphan", "operation-configured", "delegated-default":
				orphan = tracer.DefaultPriorityHeader
				if tc.name == "operation-configured" {
					orphan = "forwarded-priority"
				}
				dd := tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog,tracecontext", PriorityHeader: orphan})
				p.Propagator = mappedHeader{mappedHeader{dd, tracer.DefaultTraceIDHeader, ""}, tracer.DefaultParentIDHeader, ""}
				writer = p
			case "delegated-custom", "delegated-opaque", "delegated-audit", "buffered-audit":
				if tc.name == "delegated-opaque" {
					customPriority = "transport-sample"
				} else if tc.name == "delegated-audit" || tc.name == "buffered-audit" {
					customPriority = "audit-priority"
					orphan = customPriority
				}
				dd := tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog,tracecontext", PriorityHeader: customPriority})
				p.Propagator = mappedHeader{mappedHeader{dd, tracer.DefaultTraceIDHeader, ""}, tracer.DefaultParentIDHeader, ""}
				if tc.name == "buffered-audit" {
					p.Propagator = priorityAdapter{p.Propagator, customPriority, true}
				}
				writer = p
			case "orphan-priority", "configured-orphan", "renamed-orphan", "buffered", "buffered-configured", "overwritten":
				orphan = tracer.DefaultPriorityHeader
				if tc.name == "configured-orphan" || tc.name == "buffered-configured" {
					orphan = "x-orphan-priority"
				}
				dd := tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog,tracecontext", PriorityHeader: orphan})
				p.Propagator = mappedHeader{mappedHeader{dd, tracer.DefaultTraceIDHeader, ""}, tracer.DefaultParentIDHeader, ""}
				if strings.HasPrefix(tc.name, "buffered") || tc.name == "overwritten" {
					p.Propagator = priorityAdapter{p.Propagator, orphan, tc.name != "overwritten"}
				}
				if tc.name == "renamed-orphan" {
					orphan = "x-forwarded-priority"
					p.Propagator = mappedHeader{p.Propagator, tracer.DefaultPriorityHeader, orphan}
				}
				customPriority = "request-priority"
				writer = mappedHeader{p, "custom-priority", customPriority}
			case "custom-default":
				writer = mappedHeader{p, "custom-priority", tracer.DefaultPriorityHeader}
			case "sample-decision", "transport-decision":
				writer = mappedHeader{p, "custom-priority", tc.name}
			}
			require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(writer)))
			defer tracer.Stop()
			span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
			defer span.Finish()
			span.SetTag(ext.ManualDrop, true)
			staged := metadata.MD{}
			require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(staged)}))
			if tc.name == "request-overwrite" {
				require.Equal(t, []string{"-1", "-1"}, staged.Get(tc.priority))
				staged.Set(tc.priority, "-1")
			}
			if tc.name == "overwritten" {
				// Kratos replaces duplicate writes, whereas MDCarrier appends.
				require.Equal(t, []string{"-1", "constant"}, staged.Get(orphan))
				staged.Set(orphan, "constant")
			}
			const method = "/example.Service/Call"
			call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, ext.PriorityUserReject, staged}
			ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, call)
			md := staged.Copy()
			md.Set(tc.trace, "456")
			if tc.name == "early-stripped-parent" || tc.name == "stripped-both" || tc.name == "stripped-priority-first" {
				md.Delete(tc.parent)
			}
			switch tc.name {
			case "later-producer":
				md.Set(tc.priority, "0")
			case "normalized-request", "normalized-request-reversed":
				md.Set(requestPriority, "0")
			case "removed-request-alias", "removed-request-alias-reversed":
				md.Delete("x-request-id")
				md.Set(requestPriority, "2")
			case "conflicting-request", "conflicting-request-reversed", "conflicting-request-stripped":
				md.Set(requestPriority, "2")
				if tc.name == "conflicting-request-stripped" {
					md.Delete(tc.priority)
				}
			case "request-alias-removed", "removed-request-owner":
				md.Delete("x-request-id")
			case "numeric-primary-flag":
				md.Set("transport-enabled", "0")
			case "removed-primary-flag":
				md.Delete("transport-enabled")
			case "normalized-primary-flag":
				md.Set("transport-enabled", "FALSE")
			}
			if tc.name == "buffered-changed-flag" {
				md.Set(tc.priority, "0")
			}
			if tc.name == "buffered-changed-bool" {
				require.Equal(t, []string{"false"}, staged.Get(tc.priority))
				md.Set(tc.priority, "true")
			}
			if strings.HasPrefix(tc.name, "stripped") {
				md.Delete(tc.priority)
			}
			if tc.name == "configured-orphan" {
				md.Delete(customPriority)
			}
			if tc.replaceParent {
				md.Set(tc.parent, "123")
			}
			if tc.name == "conditional-root-copy" {
				md.Set(tc.parent, "456")
			} else if tc.name == "conditional-root-hex" {
				md.Set(tc.trace, "abc")
				md.Set(tc.parent, "ABC")
			}
			span.SetTag(ext.ManualKeep, true)
			got, _ := new(config).matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
			out, _ := metadata.FromOutgoingContext(got)
			if !tc.refresh {
				assert.Equal(t, md, out)
				return
			}
			assert.True(t, strings.HasSuffix(out.Get("traceparent")[0], "-01"))
			assert.Equal(t, md.Get(tc.trace), out.Get(tc.trace))
			if !tc.standalone {
				assert.Equal(t, []string{"2"}, out.Get(customPriority))
			}
			if tc.name == "primary-copy" || tc.name == "split-copy" {
				assert.Equal(t, []string{"2"}, out.Get("transport-mode-copy"))
			}
			if strings.HasSuffix(tc.name, "primary-flag") {
				assert.Equal(t, []string{"true"}, out.Get("transport-enabled"))
			}
			if tc.name == "buffered-numeric-flag" {
				assert.Equal(t, []string{"2"}, out.Get("transport-mode-flag"))
			}
			if tc.name == "unchanged-request" || tc.name == "stable-request-audit" || strings.HasPrefix(tc.name, "stable-request-logging") {
				assert.Equal(t, []string{"2"}, out.Get("request-priority"))
			}
			if tc.name == "matching-request" || strings.HasPrefix(tc.name, "normalized-request") || strings.HasPrefix(tc.name, "removed-request-alias") {
				assert.Equal(t, []string{"2"}, out.Get("request-priority"))
				assert.Equal(t, []string{"2"}, out.Get("request-sampling-priority"))
			}
			if tc.name == "conditional-root-copy" || tc.name == "conditional-root-hex" {
				assert.Equal(t, []string{"2"}, out.Get("audit-priority"))
				assert.Equal(t, md.Get(tc.parent), out.Get(tc.parent))
			}
			if orphan != "" {
				assert.Empty(t, staged.Get(tracer.DefaultTraceIDHeader))
				if tc.name == "overwritten" {
					assert.Equal(t, []string{"constant"}, out.Get(orphan))
				} else {
					assert.Equal(t, []string{"-1"}, staged.Get(orphan))
					assert.Equal(t, []string{"2"}, out.Get(orphan))
				}
			}
		})
	}
}

func TestUnaryMarkerStandaloneMirror(t *testing.T) {
	for _, mode := range []string{"mirror", "boolean", "sampled", "decision", "prefix", "pairs", "stripped-pair", "span-mirrors", "partial-logs", "late-priority",
		"priority-first", "separated", "interleaved", "child-copy", "request-priority", "renamed-prefix"} {
		t.Run(mode, func(t *testing.T) {
			p := decimalPropagator{tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "tracecontext"}), mode}
			var writer tracer.Propagator = p
			key := "custom-id"
			parent := "custom-parent"
			priority := "custom-priority"
			if mode == "renamed-prefix" {
				p.mode = "prefix"
				priority = "request-priority"
				writer = mappedHeader{p, "custom-priority", priority}
			} else if mode == "child-copy" {
				p.mode = "prefix"
				parent = "custom-copy"
				writer = mappedHeader{p, "custom-parent", parent}
			} else if mode == "request-priority" {
				key, parent = "request-id", "x-parent-request-id"
				p.mode = "standalone-w3c"
				writer = mappedHeader{mappedHeader{p, "custom-id", key}, "custom-parent", parent}
			} else if mode == "stripped-pair" {
				p.mode = "pairs"
				writer = p
			} else if mode == "decision" {
				key = "request-id"
				p.mode = "standalone-w3c"
				writer = mappedHeader{mappedHeader{p, "custom-id", key}, "custom-priority", "sample-decision"}
			} else if mode == "sampled" {
				key = "request-id"
				p.mode = "boolean"
				writer = mappedHeader{mappedHeader{p, "custom-id", key}, "custom-priority", "x-sampled"}
			} else if mode == "boolean" {
				key = "request-id"
				writer = mappedHeader{p, "custom-id", key}
			}
			require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(writer)))
			defer tracer.Stop()
			ctx := t.Context()
			mirrors := mode == "span-mirrors" || mode == "partial-logs" || mode == "late-priority"
			if mode != "prefix" && mode != "renamed-prefix" && !mirrors {
				var root *tracer.Span
				root, ctx = tracer.StartSpanFromContext(ctx, "parent")
				defer root.Finish()
			}
			span, ctx := tracer.StartSpanFromContext(ctx, "kratos.request")
			defer span.Finish()
			span.SetTag(ext.ManualDrop, true)
			staged := metadata.MD{}
			require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(staged)}))
			const method = "/example.Service/Call"
			call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, ext.PriorityUserReject, staged}
			ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, call)
			span.SetTag(ext.ManualKeep, true)
			if mirrors {
				md := staged.Copy()
				md.Set("request-id", "456")
				md.Set("correlation-id", "123")
				if mode == "partial-logs" {
					md.Delete("diagnostic-parent")
				}
				got, _ := new(config).matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
				out, _ := metadata.FromOutgoingContext(got)
				assert.Equal(t, md, out)
				return
			}
			if p.mode == "prefix" || mode == "priority-first" || mode == "interleaved" || mode == "separated" {
				md := staged.Copy()
				md.Set("x-request-id", "456")
				md.Set("x-correlation-id", "123")
				got, _ := new(config).matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
				out, _ := metadata.FromOutgoingContext(got)
				assert.Equal(t, []string{"2"}, out.Get(priority))
				if mode != "priority-first" {
					assert.True(t, strings.HasSuffix(out.Get("traceparent")[0], "-01"))
				}
			}
			for _, changeParent := range []bool{true, false} {
				md := staged.Copy()
				if mode == "stripped-pair" {
					md.Delete("first-id")
					md.Delete("first-parent")
				}
				md.Set(key, "456")
				if changeParent {
					md.Set(parent, "123")
				}
				if mode == "mirror" {
					md.Delete("custom-priority")
				}
				got, _ := new(config).matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
				out, _ := metadata.FromOutgoingContext(got)
				assert.Equal(t, md, out)
			}
		})
	}
}

func TestUnaryMarkerDelegatedPair(t *testing.T) {
	const method = "/example.Service/Call"
	p := aliasPropagator{renamingPropagator{tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog,tracecontext"}), false}}
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
	defer span.Finish()
	span.SetTag(ext.ManualDrop, true)
	staged := metadata.MD{}
	require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(staged)}))
	call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, ext.PriorityUserReject, staged}
	ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, call)
	span.SetTag(ext.ManualKeep, true)
	for key, want := range map[string]string{"request-id": "2", "custom-id": "-1"} {
		md := staged.Copy()
		md.Set(key, "456")
		got, _ := new(config).matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
		out, _ := metadata.FromOutgoingContext(got)
		assert.Equal(t, []string{want}, out.Get(tracer.DefaultPriorityHeader), key)
		assert.Equal(t, []string{"456"}, out.Get(key))
	}
}

func TestUnaryMarkerRenamedDatadogWithW3C(t *testing.T) {
	for _, mode := range []string{"renamed", "standalone-w3c", "keep-only", "missing-priority", "legacy-priority", "legacy-keep", "request-id",
		"configured-parent", "standalone-missing", "rejected-probe", "dynamic-keep", "standalone-request", "overwrite"} {
		t.Run(mode, func(t *testing.T) { testCustomIDWithW3C(t, mode) })
	}
}

func testCustomIDWithW3C(t *testing.T, mode string) {
	const method = "/example.Service/Call"
	var p tracer.Propagator = renamingPropagator{tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog,tracecontext", MaxTagsHeaderLen: 512}), false}
	priorityKey := tracer.DefaultPriorityHeader
	idKey := "custom-id"
	if mode == "request-id" || mode == "configured-parent" {
		if mode == "configured-parent" {
			p = renamingPropagator{tracer.NewPropagator(&tracer.PropagatorConfig{
				InjectStyle: "datadog,tracecontext", ParentHeader: "custom-parent",
			}), false}
		}
		idKey = "request-id"
		p = mappedHeader{p, "custom-id", idKey}
	} else if mode == "dynamic-keep" {
		p = probePropagator{mappedHeader{keepOnlyPropagator{p}, "x-keep", ""}, true}
	} else if mode == "rejected-probe" {
		p = probePropagator{decimalPropagator{tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "tracecontext"}), "standalone-w3c"}, false}
		priorityKey = "custom-priority"
	} else if mode == "legacy-keep" {
		p = mappedHeader{keepOnlyPropagator{p}, "x-keep", "ot-baggage-keep"}
	} else if mode == "overwrite" {
		p = decimalPropagator{tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "tracecontext"}), mode}
	} else if mode == "standalone-w3c" || mode == "standalone-missing" || mode == "standalone-request" {
		p = decimalPropagator{tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "tracecontext"}), "standalone-w3c"}
		if mode == "standalone-request" {
			idKey = "request-id"
			p = mappedHeader{p, "custom-id", idKey}
		}
		priorityKey = "custom-priority"
	} else if mode == "keep-only" {
		p = keepOnlyPropagator{p}
	} else if mode == "legacy-priority" {
		priorityKey = "ot-baggage-priority"
		p = renamingPropagator{tracer.NewPropagator(&tracer.PropagatorConfig{
			InjectStyle: "datadog,tracecontext", PriorityHeader: priorityKey, BaggagePrefix: "custom-",
		}), false}
	}
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
	defer span.Finish()
	if mode == "overwrite" {
		span.SetBaggageItem("tenant", "")
	} else if mode == "legacy-priority" {
		span.SetBaggageItem("priority", "tenant")
	} else if mode == "legacy-keep" {
		span.SetBaggageItem("keep", "yes")
	} else if mode == "dynamic-keep" || mode == "rejected-probe" {
		span.SetBaggageItem("tenant", "yes")
		span.SetBaggageItem("route", "checkout")
	}
	initial, final := ext.ManualDrop, ext.ManualKeep
	if mode == "rejected-probe" {
		initial, final = final, initial
	}
	span.SetTag(initial, true)
	staged := metadata.MD{}
	require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(staged)}))
	priority, _ := span.Context().SamplingPriority()
	call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, priority, staged}
	ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, call)

	other := tracer.StartSpan("replacement")
	defer other.Finish()
	other.SetTag(initial, true)
	md := metadata.MD{}
	require.NoError(t, tracer.Inject(other.Context(), grpcutil.MDCarrier(md)))
	require.NotEqual(t, staged.Get(idKey), md.Get(idKey))
	if mode == "keep-only" || mode == "legacy-keep" || mode == "dynamic-keep" || mode == "overwrite" {
		require.Empty(t, md.Get(priorityKey))
		require.Empty(t, md.Get("x-keep"))
	} else {
		require.Equal(t, []string{strconv.Itoa(priority)}, md.Get(priorityKey))
	}
	if mode == "missing-priority" || mode == "standalone-missing" {
		md.Delete(priorityKey)
	}
	require.NotEmpty(t, staged.Get("traceparent"))
	md.Set("traceparent", staged.Get("traceparent")...)
	md.Set("tracestate", staged.Get("tracestate")...)
	span.SetTag(final, true)
	if mode == "keep-only" {
		same, _ := new(config).matchKratos(metadata.NewOutgoingContext(ctx, staged.Copy()), ext.SpanKindClient, method)
		updated, _ := metadata.FromOutgoingContext(same)
		require.Equal(t, []string{"yes"}, updated.Get("x-keep"))
	}
	ctx, _ = new(config).matchKratos(metadata.NewOutgoingContext(ctx, md.Copy()), ext.SpanKindClient, method)
	out, _ := metadata.FromOutgoingContext(ctx)
	assert.Equal(t, md, out)
}

func TestUnaryMarkerWrappedConfig(t *testing.T) {
	const method = "/example.Service/Call"
	t.Setenv("DD_TRACE_128_BIT_TRACEID_GENERATION_ENABLED", "false")
	rules := tracer.TraceSamplingRules(tracer.Rule{Rate: 1})
	for _, mode := range []string{"replacement", "budget", "request-id", "repeated", "renamed"} {
		t.Run(mode, func(t *testing.T) {
			key, limit := "custom-id", 32
			if mode == "request-id" {
				key = tracer.DefaultTraceIDHeader
			}
			if mode == "repeated" {
				limit = 64
			}
			p := writerOnlyPropagator{tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog", TraceHeader: key, MaxTagsHeaderLen: limit})}
			var prop tracer.Propagator = p
			if mode == "request-id" {
				prop = requestIDPropagator{p}
			} else if mode == "renamed" {
				prop = renamingPropagator{tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog", MaxTagsHeaderLen: limit}), false}
			}
			require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithSamplingRules(rules), tracer.WithPropagator(prop)))
			defer tracer.Stop()
			span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.client.request")
			defer span.Finish()
			md := metadata.MD{}
			require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(md)}))
			require.Equal(t, []string{"_dd.p.dm=-3"}, md.Get("x-datadog-tags"))
			call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, ext.PriorityUserKeep, md.Copy()}
			ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, call)
			if mode == "replacement" || mode == "request-id" || mode == "renamed" {
				other := tracer.StartSpan("replacement")
				defer other.Finish()
				md = metadata.MD{}
				require.NoError(t, tracer.Inject(other.Context(), grpcutil.MDCarrier(md)))
				require.NotEqual(t, call.headers.Get(key), md.Get(key))
				if mode == "request-id" {
					md.Set("x-request-id", call.headers.Get("x-request-id")...)
				}
			} else if mode == "repeated" {
				md.Set("x-datadog-tags", "_dd.p.a=1", "_dd.p.b=2")
			} else {
				md.Set("x-datadog-tags", "_dd.p.x="+strings.Repeat("x", 24))
			}
			span.SetTag(ext.ManualKeep, true)
			ctx, _ = new(config).matchKratos(metadata.NewOutgoingContext(ctx, md.Copy()), ext.SpanKindClient, method)
			out, _ := metadata.FromOutgoingContext(ctx)
			if mode == "repeated" {
				tags := out.Get("x-datadog-tags")
				require.Len(t, tags, 1)
				assert.Contains(t, tags[0], "_dd.p.b=2")
				assert.Contains(t, tags[0], "_dd.p.dm=-4")
				assert.LessOrEqual(t, len(tags[0]), limit)
				return
			}
			assert.Equal(t, md, out)
		})
	}
}

type manualMarkerWriter struct{ tracer.TextMapWriter }

func (w manualMarkerWriter) Set(k, v string) {
	if k != "x-datadog-tags" {
		w.TextMapWriter.Set(k, v)
	} else if strings.Contains(v, "_dd.p.dm=-4") {
		w.TextMapWriter.Set("manual-only", "yes")
	}
}

type manualMarkerPropagator struct{ tracer.Propagator }

func (p manualMarkerPropagator) Inject(sc *tracer.SpanContext, carrier any) error {
	return p.Propagator.Inject(sc, manualMarkerWriter{carrier.(tracer.TextMapWriter)})
}

func TestUnaryMarkerChangedMechanism(t *testing.T) {
	const method = "/example.Service/Call"
	p := manualMarkerPropagator{tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog", MaxTagsHeaderLen: 512})}
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
	defer span.Finish()
	span.SetTag(ext.ManualKeep, true)
	md := metadata.MD{}
	require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(md)}))
	require.Equal(t, []string{"yes"}, md.Get("manual-only"))
	call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, ext.PriorityUserKeep, md.Copy()}
	ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, call)
	cfg := new(config)
	WithCustomTag(ext.ManualKeep, 5).apply(cfg)
	ctx, _ = cfg.matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
	out, _ := metadata.FromOutgoingContext(ctx)
	assert.Empty(t, out.Get("manual-only"))
	assert.Equal(t, []string{"2"}, out.Get(tracer.DefaultPriorityHeader))
}

func TestUnaryMarkerUnchangedAppSec(t *testing.T) {
	const method = "/example.Service/Call"
	p := tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog,tracecontext", MaxTagsHeaderLen: 512})
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
	defer span.Finish()
	span.SetTag(ext.ManualKeep, 5)
	staged := metadata.MD{}
	require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(staged)}))
	require.Equal(t, []string{"2"}, staged.Get(tracer.DefaultPriorityHeader))
	call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, ext.PriorityUserKeep, staged}
	ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, call)
	md := metadata.MD{"traceparent": staged.Get("traceparent"), "tracestate": staged.Get("tracestate")}
	cfg := new(config)
	WithCustomTag(ext.ManualKeep, 5).apply(cfg)
	ctx, _ = cfg.matchKratos(metadata.NewOutgoingContext(ctx, md.Copy()), ext.SpanKindClient, method)
	out, _ := metadata.FromOutgoingContext(ctx)
	assert.Equal(t, md, out)
}

func TestUnaryMarkerSamePriority(t *testing.T) {
	const method = "/example.Service/Call"
	p := tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog,tracecontext", MaxTagsHeaderLen: 512})
	rules := tracer.TraceSamplingRules(tracer.Rule{Rate: 1})
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithSamplingRules(rules), tracer.WithPropagator(p)))
	defer tracer.Stop()
	span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.client.request")
	defer span.Finish()
	md := metadata.MD{}
	require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(md)}))
	require.Equal(t, []string{"2"}, md.Get(tracer.DefaultPriorityHeader))
	require.Contains(t, strings.Join(md.Get("tracestate"), ","), "th:0")
	call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, ext.PriorityUserKeep, md.Copy()}
	ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, call)
	span.SetTag(ext.ManualKeep, true)
	ctx, _ = new(config).matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
	out, _ := metadata.FromOutgoingContext(ctx)
	assert.Equal(t, []string{"2"}, out.Get(tracer.DefaultPriorityHeader))
	assert.Contains(t, strings.Join(out.Get("x-datadog-tags"), ","), "_dd.p.dm=-4")
	assert.Contains(t, strings.Join(out.Get("tracestate"), ","), "t.dm:-4")
	assert.NotContains(t, strings.Join(out.Get("tracestate"), ","), "th:")
}

func TestUnaryMarkerStagedDecision(t *testing.T) {
	const method = "/example.Service/Call"
	for _, tc := range []struct {
		name, want string
		longID     bool
	}{
		{"budgeted_keep", "2", true},
		{"wrapped_drop", "-1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DD_TRACE_128_BIT_TRACEID_GENERATION_ENABLED", strconv.FormatBool(tc.longID))
			p := tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog", MaxTagsHeaderLen: 32})
			if !tc.longID {
				p = writerOnlyPropagator{p}
			}
			require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
			defer tracer.Stop()
			span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
			defer span.Finish()
			if !tc.longID {
				span.SetTag(ext.ManualKeep, true)
			}
			md := metadata.MD{}
			require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(md)}))
			initial, _ := span.Context().SamplingPriority()
			call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, initial, md.Copy()}
			ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, call)
			if tc.longID {
				require.Equal(t, 1, initial)
				require.Empty(t, md.Get("x-datadog-tags"))
				span.SetTag(ext.ManualKeep, true)
			} else {
				require.Equal(t, []string{"_dd.p.dm=-4"}, md.Get("x-datadog-tags"))
				span.SetTag(ext.ManualDrop, true)
			}
			ctx, _ = new(config).matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
			out, _ := metadata.FromOutgoingContext(ctx)
			assert.Equal(t, []string{tc.want}, out.Get(tracer.DefaultPriorityHeader))
			assert.Empty(t, out.Get("x-datadog-tags"))
		})
	}
}

func TestUnaryMarkerMiddlewareSampling(t *testing.T) {
	const method = "/example.Service/Call"
	p := tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog,tracecontext", MaxTagsHeaderLen: 512})
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	for _, mode := range []string{"drop", "keep", "appsec"} {
		keep := mode != "drop"
		span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.client.request")
		span.SetBaggageItem("tenant", "original")
		if keep {
			span.SetTag(ext.ManualDrop, true)
		}
		md := metadata.MD{}
		require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(md)}))
		initial, _ := span.Context().SamplingPriority()
		headers := md.Copy()
		if mode == "drop" {
			// Older Kratos markers omitted legacy baggage.
			headers.Delete("ot-baggage-tenant")
		}
		span.SetBaggageItem("tenant", "changed")
		md.Set("ot-baggage-tenant", "later")
		call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, initial, headers}
		ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, call)
		tag, want, flags := ext.ManualDrop, "-1", "-00"
		if keep {
			tag, want, flags = ext.ManualKeep, "2", "-01"
		}
		var opts []Option
		if mode == "appsec" {
			opts = append(opts, WithCustomTag(ext.ManualKeep, 5))
		} else {
			span.SetTag(tag, true)
		}
		err := UnaryClientInterceptor(opts...)(metadata.NewOutgoingContext(ctx, md), method, nil, nil, nil, func(ctx context.Context, _ string, _, _ any, _ *grpc.ClientConn, _ ...grpc.CallOption) error {
			out, _ := metadata.FromOutgoingContext(ctx)
			assert.Equal(t, []string{want}, out.Get(tracer.DefaultPriorityHeader))
			assert.Equal(t, []string{"later"}, out.Get("ot-baggage-tenant"))
			assert.Contains(t, strings.Join(out.Get("tracestate"), ","), "dd=s:"+want)
			assert.True(t, strings.HasSuffix(strings.Join(out.Get("traceparent"), ""), flags))
			return nil
		})
		require.NoError(t, err)
		span.Finish()
	}
}

func TestUnaryMarkerManualDropRefund(t *testing.T) {
	t.Setenv("DD_TRACE_RATE_LIMIT", "2")
	const method = "/example.Service/Call"
	rules := tracer.TraceSamplingRules(tracer.Rule{Rate: 1})
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithSamplingRules(rules)))
	defer tracer.Stop()
	cfg := new(config)
	WithCustomTag(ext.ManualDrop, true).apply(cfg)
	for i := range 5 {
		span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.client.request")
		md := metadata.MD{}
		require.NoError(t, tracer.Inject(span.Context(), stagedCarrier{MDCarrier: grpcutil.MDCarrier(md)}))
		assert.Equal(t, []string{"2"}, md.Get(tracer.DefaultPriorityHeader))
		if i < 4 {
			call := injectedCall{&testKratosCall{key: ext.SpanKindClient + ":" + method}, ext.PriorityUserKeep, md.Copy()}
			ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, call)
			if i >= 2 {
				child, _ := tracer.StartSpanFromContext(ctx, "middleware")
				child.SetTag(ext.ManualDrop, true)
				child.Finish()
				cfg = new(config)
			}
			ctx, _ = cfg.matchKratos(metadata.NewOutgoingContext(ctx, md), ext.SpanKindClient, method)
			out, _ := metadata.FromOutgoingContext(ctx)
			assert.Equal(t, []string{"-1"}, out.Get(tracer.DefaultPriorityHeader))
		}
		span.Finish()
	}
}

func TestUnaryMarkerExplicitParent(t *testing.T) {
	const method = "/example.Service/Call"
	p := tracer.NewPropagator(&tracer.PropagatorConfig{InjectStyle: "datadog", ExtractStyle: "datadog", MaxTagsHeaderLen: 512})
	require.NoError(t, tracer.Start(tracer.WithTestDefaults(nil), tracer.WithLogStartup(false), tracer.WithPropagator(p)))
	defer tracer.Stop()
	parent, err := tracer.Extract(grpcutil.MDCarrier(metadata.Pairs(tracer.DefaultTraceIDHeader, "789", tracer.DefaultParentIDHeader, "123", tracer.DefaultPriorityHeader, "1")))
	require.NoError(t, err)
	// Keep only the outgoing metadata and marker: an active context
	// span would take precedence over the explicit ChildOf option.
	span := tracer.StartSpan("kratos.client.request")
	defer span.Finish()
	ctx := context.WithValue(t.Context(), instrumentation.PackageGoKratosV3, &testKratosCall{key: ext.SpanKindClient + ":" + method})
	md := metadata.Pairs("custom", "value", "baggage", "foo=bar")
	require.NoError(t, tracer.Inject(span.Context(), grpcutil.MDCarrier(md)))
	md.Set("x-datadog-tags", "_dd.p.tid=6928d1a700000000")
	md.Set("x-datadog-origin", "synthetics")
	interceptor := UnaryClientInterceptor(WithSpanOptions(tracer.ChildOf(parent)))
	err = interceptor(metadata.NewOutgoingContext(ctx, md), method, nil, nil, nil, func(ctx context.Context, _ string, _, _ any, _ *grpc.ClientConn, _ ...grpc.CallOption) error {
		out, _ := metadata.FromOutgoingContext(ctx)
		peer, err := tracer.Extract(grpcutil.MDCarrier(out))
		require.NoError(t, err)
		assert.Equal(t, parent.TraceID(), peer.TraceID())
		assert.Empty(t, out.Get("x-datadog-origin"))
		assert.Equal(t, []string{"value"}, out.Get("custom"))
		assert.Equal(t, []string{"foo=bar"}, out.Get("baggage"))
		return nil
	})
	require.NoError(t, err)
	assert.NotEmpty(t, md.Get("x-datadog-tags"))
}

func TestUnaryMarkerExplicitStartOptions(t *testing.T) {
	t.Setenv("DD_TRACE_PROPAGATION_STYLE", "tracecontext")
	const method = "/example.Service/Call"
	for _, kind := range []string{ext.SpanKindClient, ext.SpanKindServer} {
		t.Run(kind, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()
			span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
			defer span.Finish()
			ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, &testKratosCall{key: kind + ":" + method})
			opt := WithSpanOptions(tracer.Tag("explicit", "configured"))
			var downstream context.Context
			if kind == ext.SpanKindClient {
				md := metadata.Pairs("custom", "value")
				require.NoError(t, tracer.Inject(span.Context(), grpcutil.MDCarrier(md)))
				ctx = metadata.NewOutgoingContext(ctx, md)
				err := UnaryClientInterceptor(opt)(ctx, method, nil, nil, nil, func(ctx context.Context, _ string, _, _ any, _ *grpc.ClientConn, _ ...grpc.CallOption) error {
					downstream = ctx
					return nil
				})
				require.NoError(t, err)
				out, _ := metadata.FromOutgoingContext(downstream)
				require.Len(t, out.Get("traceparent"), 1)
				assert.Equal(t, []string{"value"}, out.Get("custom"))
				parent, err := tracer.Extract(grpcutil.MDCarrier(out))
				require.NoError(t, err)
				child, ok := tracer.SpanFromContext(downstream)
				require.True(t, ok)
				assert.Equal(t, child.Context().SpanID(), parent.SpanID())
				assert.NotEqual(t, md.Get("traceparent"), out.Get("traceparent"))
			} else {
				_, err := UnaryServerInterceptor(opt)(ctx, nil, &grpc.UnaryServerInfo{FullMethod: method}, func(ctx context.Context, _ any) (any, error) {
					downstream = ctx
					return nil, nil
				})
				require.NoError(t, err)
			}
			assert.Equal(t, false, downstream.Value(instrumentation.PackageGoKratosV3))
			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)
			assert.Equal(t, "configured", spans[0].Tag("explicit"))
		})
	}
}

func TestUnaryMarkerErrorDetails(t *testing.T) {
	const method = "/example.Service/Call"
	st, err := status.New(codes.Internal, "failed").WithDetails(wrapperspb.String("info"))
	require.NoError(t, err)
	for _, kind := range []string{ext.SpanKindClient, ext.SpanKindServer} {
		for _, record := range []bool{true, false} {
			t.Run(kind+"/record="+strconv.FormatBool(record), func(t *testing.T) {
				mt := mocktracer.Start()
				defer mt.Stop()
				span, ctx := tracer.StartSpanFromContext(t.Context(), "kratos.request")
				call := &testKratosCall{key: kind + ":" + method}
				ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, call)
				opts := []Option{WithErrorDetailTags(), WithAnalytics(true)}
				if !record {
					opts = append(opts, NonErrorCodes(codes.Internal))
				}
				var rpcErr error
				if kind == ext.SpanKindClient {
					rpcErr = UnaryClientInterceptor(opts...)(ctx, method, nil, nil, nil, func(context.Context, string, any, any, *grpc.ClientConn, ...grpc.CallOption) error {
						return st.Err()
					})
				} else {
					_, rpcErr = UnaryServerInterceptor(opts...)(ctx, nil, &grpc.UnaryServerInfo{FullMethod: method}, func(context.Context, any) (any, error) {
						return nil, st.Err()
					})
				}
				require.ErrorIs(t, rpcErr, st.Err())
				require.NotNil(t, call.check)
				assert.Equal(t, record, call.check(rpcErr, st.Code()))
				span.Finish()
				spans := mt.FinishedSpans()
				require.Len(t, spans, 1)
				detail := spans[0].Tag(tagStatusDetailsPrefix + "_0")
				if record {
					assert.Equal(t, `value:"info"`, detail)
				} else {
					assert.Nil(t, detail)
				}
			})
		}
	}
}

func TestUnaryMarkerErrorPolicy(t *testing.T) {
	const method = "/example.Service/Call"
	want := status.Error(codes.NotFound, "missing")
	for _, kind := range []string{ext.SpanKindClient, ext.SpanKindServer} {
		for _, policy := range []string{"codes", "check"} {
			t.Run(kind+"/"+policy, func(t *testing.T) {
				mt := mocktracer.Start()
				defer mt.Stop()
				span, ctx := tracer.StartSpanFromContext(context.Background(), "kratos.request")
				call := &testKratosCall{key: kind + ":" + method}
				ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, call)
				var opt Option = NonErrorCodes(codes.NotFound, codes.DeadlineExceeded)
				if policy == "check" {
					opt = WithErrorCheck(func(m string, err error) bool {
						assert.Equal(t, method, m)
						return err != context.DeadlineExceeded && status.Code(err) != codes.NotFound
					})
				}
				opts := []Option{opt}
				if policy == "codes" {
					opts = append(opts, NoDebugStack())
				}
				var err error
				if kind == ext.SpanKindClient {
					err = UnaryClientInterceptor(opts...)(ctx, method, nil, nil, nil, func(context.Context, string, any, any, *grpc.ClientConn, ...grpc.CallOption) error {
						return want
					})
				} else {
					_, err = UnaryServerInterceptor(opts...)(ctx, nil, &grpc.UnaryServerInfo{FullMethod: method}, func(context.Context, any) (any, error) {
						return nil, want
					})
				}
				require.ErrorIs(t, err, want)
				require.NotNil(t, call.check)
				assert.Equal(t, policy == "codes", call.noDebugStack)
				assert.False(t, call.check(err, codes.NotFound))
				assert.False(t, call.check(context.DeadlineExceeded, codes.DeadlineExceeded))
				assert.False(t, call.check(context.Canceled, codes.Canceled))
				unavailable := errors.Join(status.Error(codes.Unavailable, "down"), context.Canceled)
				assert.True(t, call.check(unavailable, status.Code(unavailable)))
				assert.True(t, call.check(status.Error(codes.Internal, "failed"), codes.Internal))
				assert.Empty(t, mt.FinishedSpans())
				span.Finish()
				assert.Len(t, mt.FinishedSpans(), 1)
			})
		}
	}
}

// Exercise the generic interceptors' marker handling in isolation. The Kratos
// integration suite covers the middleware that supplies the marker.
func TestUnaryInterceptorMarkerDeduplication(t *testing.T) {
	const method = "/example.Service/Call"
	for _, kind := range []string{ext.SpanKindClient, ext.SpanKindServer} {
		for _, tc := range []struct {
			name      string
			marker    any
			wantSpans int
		}{
			{name: "grpc_only", wantSpans: 1},
			{name: "kratos_span", marker: kind + ":" + method},
			{name: "different_method", marker: kind + ":/example.Service/Other", wantSpans: 1},
			{name: "different_kind", marker: "other:" + method, wantSpans: 1},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				mt := mocktracer.Start()
				defer mt.Stop()
				ctx := context.Background()
				if tc.wantSpans == 0 {
					span, spanCtx := tracer.StartSpanFromContext(ctx, "kratos.request")
					defer span.Finish()
					ctx = spanCtx
				}
				if tc.marker != nil {
					ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, tc.marker)
				}
				var downstream context.Context
				if kind == ext.SpanKindClient {
					cc, err := grpc.NewClient("localhost:1", grpc.WithTransportCredentials(insecure.NewCredentials()))
					require.NoError(t, err)
					defer cc.Close()
					err = UnaryClientInterceptor()(ctx, method, nil, nil, cc, func(ctx context.Context, _ string, _, _ any, _ *grpc.ClientConn, _ ...grpc.CallOption) error {
						downstream = ctx
						return nil
					})
					require.NoError(t, err)
				} else {
					_, err := UnaryServerInterceptor()(ctx, nil, &grpc.UnaryServerInfo{FullMethod: method}, func(ctx context.Context, _ any) (any, error) {
						downstream = ctx
						return nil, nil
					})
					require.NoError(t, err)
				}
				assert.Len(t, mt.FinishedSpans(), tc.wantSpans)
				if tc.wantSpans == 0 {
					assert.Equal(t, false, downstream.Value(instrumentation.PackageGoKratosV3), "consume the marker before downstream calls")
				}
			})
		}
	}
}

func TestUnaryServerMarkerRequiresSpan(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()
	const method = "/example.Service/Call"
	ctx := context.WithValue(context.Background(), instrumentation.PackageGoKratosV3, ext.SpanKindServer+":"+method)
	_, err := UnaryServerInterceptor()(ctx, nil, &grpc.UnaryServerInfo{FullMethod: method}, func(ctx context.Context, _ any) (any, error) {
		assert.Equal(t, false, ctx.Value(instrumentation.PackageGoKratosV3))
		return nil, nil
	})
	require.NoError(t, err)
	assert.Len(t, mt.FinishedSpans(), 1, "a marker alone must not bypass the generic instrumentation")
}
