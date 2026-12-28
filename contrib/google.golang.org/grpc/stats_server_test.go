// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package grpc

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DataDog/dd-trace-go/instrumentation/testutils/grpc/v2/fixturepb"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
)

func TestServerStatsHandler(t *testing.T) {
	assert := assert.New(t)

	serviceName := "grpc-service"
	statsHandler := NewServerStatsHandler(WithService(serviceName), WithSpanOptions(tracer.Tag("foo", "bar")))
	server, err := newServerStatsHandlerTestServer(statsHandler)
	if err != nil {
		t.Fatalf("failed to start test server: %s", err)
	}
	defer server.Close()

	mt := mocktracer.Start()
	defer mt.Stop()
	_, err = server.client.Ping(context.Background(), &fixturepb.FixtureRequest{Name: "name"})
	assert.NoError(err)

	waitForSpans(mt, 1)
	spans := mt.FinishedSpans()
	assert.Len(spans, 1)

	span := spans[0]
	assert.Zero(span.ParentID())
	assert.NotZero(span.StartTime())
	assert.True(span.FinishTime().Sub(span.StartTime()) >= 0)
	assert.Equal("grpc.server", span.OperationName())
	tags := span.Tags()
	assert.Equal(ext.AppTypeRPC, tags["span.type"])
	assert.Equal(codes.OK.String(), tags["grpc.code"])
	assert.Equal(serviceName, tags["service.name"])
	assert.Equal("/grpc.Fixture/Ping", tags["resource.name"])
	assert.Equal("/grpc.Fixture/Ping", tags[tagMethodName])
	assert.Equal("bar", tags["foo"])
	assert.Equal("grpc", tags[ext.RPCSystem])
	assert.Equal("/grpc.Fixture/Ping", tags[ext.GRPCFullMethod])
	assert.Equal(ext.SpanKindServer, tags[ext.SpanKind])
	assert.Equal(instrumentation.ServiceSourceWithServiceOption, tags[ext.KeyServiceSource])
}

// TestServerStatsHandlerWithErrorCheck verifies that WithErrorCheck is invoked with
// the correct full method on the stats-handler path, and that a suppressed error does
// not mark the span as errored. The errCheck only matches on the expected method, so a
// suppressed error tag also proves the method was propagated correctly through the context.
func TestServerStatsHandlerWithErrorCheck(t *testing.T) {
	for name, tt := range map[string]struct {
		errCheck func(method string, err error) bool
		wantErr  bool
	}{
		"treat matching method as non-error": {
			errCheck: func(method string, err error) bool {
				if method == "/grpc.Fixture/Ping" && status.Code(err) == codes.InvalidArgument {
					return false
				}
				return true
			},
			wantErr: false,
		},
		"treat other errors as errors": {
			errCheck: func(method string, err error) bool {
				if method == "/other/Method" && status.Code(err) == codes.InvalidArgument {
					return false
				}
				return true
			},
			wantErr: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)

			statsHandler := NewServerStatsHandler(WithErrorCheck(tt.errCheck))
			server, err := newServerStatsHandlerTestServer(statsHandler)
			if err != nil {
				t.Fatalf("failed to start test server: %s", err)
			}
			defer server.Close()

			mt := mocktracer.Start()
			defer mt.Stop()

			_, err = server.client.Ping(context.Background(), &fixturepb.FixtureRequest{Name: "invalid"})
			assert.Error(err)

			waitForSpans(mt, 1)
			spans := mt.FinishedSpans()
			assert.Len(spans, 1)

			span := spans[0]
			assert.Equal(codes.InvalidArgument.String(), span.Tag(tagCode))
			if tt.wantErr {
				assert.NotNil(span.Tag(ext.ErrorMsg))
			} else {
				assert.Nil(span.Tag(ext.ErrorMsg))
			}
		})
	}
}

func newServerStatsHandlerTestServer(statsHandler stats.Handler) (*rig, error) {
	return newRigWithInterceptors(
		[]grpc.ServerOption{
			grpc.StatsHandler(statsHandler),
		},
		[]grpc.DialOption{
			grpc.WithInsecure(),
		},
	)
}

// TestUnknownServiceHandlerStatsResourceName checks that calls served by
// grpc.UnknownServiceHandler do not use the client-chosen method as the span
// resource name of the call span created by NewServerStatsHandler, which would
// make resource cardinality unbounded (#5813). The stream interceptor half was
// fixed in #5888; the stats handler sees no handler information, so it can only
// tell the two apart through WithServiceInfo.
func TestUnknownServiceHandlerStatsResourceName(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	var serviceInfoCalls atomic.Int32
	var server *grpc.Server
	statsHandler := NewServerStatsHandler(WithServiceInfo(func() map[string]grpc.ServiceInfo {
		serviceInfoCalls.Add(1)
		return server.GetServiceInfo()
	}))
	rig, err := newRigWithInterceptors(
		[]grpc.ServerOption{
			grpc.StatsHandler(statsHandler),
			grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
				return status.Error(codes.Unimplemented, "catch-all")
			}),
		},
		[]grpc.DialOption{grpc.WithInsecure()},
	)
	require.NoError(t, err)
	server = rig.server
	defer rig.Close()

	// A registered method keeps its own resource name.
	_, err = rig.client.Ping(context.Background(), &fixturepb.FixtureRequest{Name: "name"})
	require.NoError(t, err)

	// Unregistered methods are served by the catch-all handler.
	methods := []string{"/junk.A/One", "/junk.B/Two", "/junk.C/Three"}
	for _, m := range methods {
		_ = rig.conn.Invoke(context.Background(), m, &fixturepb.FixtureRequest{}, &fixturepb.FixtureReply{})
	}

	// The client can see the final status before the server records the span
	// for the call, so wait for one span per call before reading them. The wait
	// is bounded so a missing span fails the test instead of hanging it.
	want := len(methods) + 1
	var spans []*mocktracer.Span
	require.Eventually(t, func() bool {
		spans = spans[:0]
		for _, s := range mt.FinishedSpans() {
			if s.OperationName() == "grpc.server" {
				spans = append(spans, s)
			}
		}
		return len(spans) >= want
	}, 5*time.Second, 10*time.Millisecond, "expected %d grpc.server spans", want)

	resources := map[any]struct{}{}
	originalMethods := map[string]struct{}{}
	for _, s := range spans {
		resources[s.Tag(ext.ResourceName)] = struct{}{}
		if original, ok := s.Tag(tagMethodOriginal).(string); ok {
			originalMethods[original] = struct{}{}
		}
	}
	require.NotEmpty(t, resources)
	for _, m := range methods {
		assert.NotContains(t, resources, m, "client-chosen method must not become the resource name")
		assert.Contains(t, originalMethods, m, "the requested method must stay in rpc.method_original")
	}
	assert.Contains(t, resources, "/grpc.Fixture/Ping", "a registered method keeps its own resource name")
	assert.Contains(t, resources, resourceUnknownMethod, "unknown-service calls share one resource name")
	assert.EqualValues(t, 1, serviceInfoCalls.Load(), "the WithServiceInfo callback runs once")
}
