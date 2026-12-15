// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package grpc

import (
	"context"
	"errors"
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
			out.Set("custom-tenant", "later")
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
					original := out.Get(key)[0]
					assert.Equal(t, []string{original[:len(original)-1] + tc.sampled}, md.Get(key), key)
				}
				assert.Contains(t, md.Get("tracestate")[0], "dd=s:"+tc.want+";p:"+strings.Split(out.Get("traceparent")[0], "-")[2])
				return nil
			})
			require.NoError(t, err)
		})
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
