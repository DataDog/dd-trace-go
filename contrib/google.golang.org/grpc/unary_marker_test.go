// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package grpc

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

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
					err := UnaryClientInterceptor(opts...)(ctx, method, nil, nil, nil, func(context.Context, string, any, any, *grpc.ClientConn, ...grpc.CallOption) error {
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

func TestUnaryMarkerExplicitStartOptions(t *testing.T) {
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
				err := UnaryClientInterceptor(opt)(ctx, method, nil, nil, nil, func(ctx context.Context, _ string, _, _ any, _ *grpc.ClientConn, _ ...grpc.CallOption) error {
					downstream = ctx
					return nil
				})
				require.NoError(t, err)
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
