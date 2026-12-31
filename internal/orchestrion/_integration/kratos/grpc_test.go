// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package kratos

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"

	"github.com/go-kratos/kratos/v3/middleware"
	kratosgrpc "github.com/go-kratos/kratos/v3/transport/grpc"
	kratoshttp "github.com/go-kratos/kratos/v3/transport/http"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/harness"
)

func TestGRPC(t *testing.T) { harness.Run(t, new(GRPCTestCase)) }

func TestStream(t *testing.T) { harness.Run(t, new(StreamCase)) }

func TestRejectedHTTP(t *testing.T) { harness.Run(t, &TestCase{reject: true}) }

func TestHTTPClient(t *testing.T) { harness.Run(t, &TestCase{client: true}) }

func TestRejectedGRPC(t *testing.T) { harness.Run(t, &GRPCTestCase{reject: true}) }

func TestAppSecGRPC(t *testing.T) { harness.Run(t, new(AppSecGRPCCase)) }

func TestServerSelectors(t *testing.T) {
	var calls []string
	record := func(name string) middleware.Middleware {
		return func(next middleware.Handler) middleware.Handler {
			return func(ctx context.Context, req any) (any, error) {
				calls = append(calls, name)
				return next(ctx, req)
			}
		}
	}
	srv := kratoshttp.NewServer(kratoshttp.Middleware(record("default")), func(s *kratoshttp.Server) {
		s.Use("*", record("fallback"))
		s.Use("/exact", record("exact"))
	})
	for _, path := range []string{"/exact", "/other"} {
		srv.Route("/").GET(path, func(ctx kratoshttp.Context) error {
			kratoshttp.SetOperation(ctx, path)
			_, err := ctx.Middleware(func(context.Context, any) (any, error) { return nil, nil })(ctx, nil)
			return err
		})
		srv.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
	}
	require.Equal(t, []string{"default", "exact", "default", "fallback"}, calls)
}

func TestSharedOptions(t *testing.T) {
	ms := make([]middleware.Middleware, 1, 2)
	ms[0] = func(next middleware.Handler) middleware.Handler { return next }
	httpOpts := make([]kratoshttp.ClientOption, 1, 2)
	httpOpts[0] = kratoshttp.WithMiddleware(ms...)
	grpcOpts := make([]kratosgrpc.ClientOption, 1, 2)
	grpcOpts[0] = kratosgrpc.WithMiddleware(ms...)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			client, err := kratoshttp.NewClient(t.Context(), httpOpts...)
			if err == nil {
				_ = client.Close()
			}
			conn, err := kratosgrpc.NewClient(t.Context(), grpcOpts...)
			if err == nil {
				_ = conn.Close()
			}
		})
	}
	wg.Wait()
	require.Nil(t, ms[:2][1])
	require.Nil(t, httpOpts[:2][1])
	require.Nil(t, grpcOpts[:2][1])
}

func TestFinalHTTPStatus(t *testing.T) {
	for _, otel := range []bool{false, true} {
		for _, code := range []int{201, 204} {
			t.Run(strconv.Itoa(code)+"/otel="+strconv.FormatBool(otel), func(t *testing.T) {
				harness.Run(t, &TestCase{status: code, otel: otel})
			})
		}
	}
}
