// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package grpc

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/DataDog/dd-trace-go/v2/datastreams"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/dsm"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/httptrace"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils/dsmtest"
)

const (
	dsmTestService  = "/dsm.Test/"
	dsmTestMessages = 5
)

type dsmTestKind struct {
	name            string
	clients, server bool
}

var dsmTestKinds = []dsmTestKind{
	{"Unary", false, false},
	{"ServerStream", false, true},
	{"ClientStream", true, false},
	{"BidiStream", true, true},
}

type dsmTestServer struct {
	during   func(ctx context.Context, value string)
	attempts atomic.Int32
	mu       sync.Mutex
	metadata []metadata.MD
}

func (s *dsmTestServer) received() []metadata.MD {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]metadata.MD(nil), s.metadata...)
}

func (s *dsmTestServer) begin(ctx context.Context, value string) error {
	md, _ := metadata.FromIncomingContext(ctx)
	s.mu.Lock()
	s.metadata = append(s.metadata, md)
	s.mu.Unlock()
	if s.during != nil {
		s.during(ctx, value)
	}
	switch value {
	case "error first":
		return status.Error(codes.NotFound, "not found")
	case "unavailable twice":
		if s.attempts.Add(1) < 3 {
			return status.Error(codes.Unavailable, "try again")
		}
	}
	return nil
}

func (s *dsmTestServer) unary(_ any, ctx context.Context, dec func(any) error, interceptor grpc.UnaryServerInterceptor) (any, error) {
	in := new(wrapperspb.StringValue)
	if err := dec(in); err != nil {
		return nil, err
	}
	handler := func(ctx context.Context, _ any) (any, error) {
		if err := s.begin(ctx, in.Value); err != nil {
			return nil, err
		}
		if in.Value == "wait" {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return wrapperspb.String("reply"), nil
	}
	if interceptor == nil {
		return handler(ctx, in)
	}
	return interceptor(ctx, in, &grpc.UnaryServerInfo{Server: s, FullMethod: dsmTestService + "Unary"}, handler)
}

func (s *dsmTestServer) stream(kind dsmTestKind) grpc.StreamDesc {
	return grpc.StreamDesc{StreamName: kind.name, ClientStreams: kind.clients, ServerStreams: kind.server, Handler: func(_ any, ss grpc.ServerStream) error {
		in := new(wrapperspb.StringValue)
		if err := ss.RecvMsg(in); err != nil {
			return err
		}
		if err := s.begin(ss.Context(), in.Value); err != nil {
			return err
		}
		if kind.server {
			if err := ss.SendMsg(wrapperspb.String("reply")); err != nil {
				return err
			}
		}
		switch in.Value {
		case "wait":
			<-ss.Context().Done()
			return ss.Context().Err()
		case "error midway":
			return status.Error(codes.Internal, "internal")
		}
		for kind.clients {
			if err := ss.RecvMsg(new(wrapperspb.StringValue)); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				return err
			}
		}
		if s.during != nil {
			s.during(ss.Context(), in.Value)
		}
		if !kind.server {
			return ss.SendMsg(wrapperspb.String("reply"))
		}
		for range dsmTestMessages - 1 {
			if err := ss.SendMsg(wrapperspb.String("reply")); err != nil {
				return err
			}
		}
		return nil
	}}
}

func (s *dsmTestServer) start(t *testing.T, opts ...grpc.ServerOption) string {
	t.Helper()
	li, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer(opts...)
	s.register(server)
	go server.Serve(li)
	t.Cleanup(server.Stop)
	return li.Addr().String()
}

func (s *dsmTestServer) register(server *grpc.Server) {
	server.RegisterService(&grpc.ServiceDesc{
		ServiceName: "dsm.Test",
		HandlerType: (*any)(nil),
		Methods:     []grpc.MethodDesc{{MethodName: "Unary", Handler: s.unary}},
		Streams:     []grpc.StreamDesc{s.stream(dsmTestKinds[1]), s.stream(dsmTestKinds[2]), s.stream(dsmTestKinds[3])},
	}, s)
}

func dsmTestDial(t *testing.T, addr string, opts ...grpc.DialOption) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient(addr, append(opts, grpc.WithTransportCredentials(insecure.NewCredentials()))...)
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	return conn
}

func dsmTestCall(ctx context.Context, conn *grpc.ClientConn, kind dsmTestKind, value string) error {
	if kind.name == "Unary" {
		return conn.Invoke(ctx, dsmTestService+kind.name, wrapperspb.String(value), new(wrapperspb.StringValue))
	}
	stream, err := conn.NewStream(ctx, &grpc.StreamDesc{ClientStreams: kind.clients, ServerStreams: kind.server}, dsmTestService+kind.name)
	if err != nil {
		return err
	}
	messages := 1
	if kind.clients {
		messages = dsmTestMessages
	}
	for range messages {
		if err := stream.SendMsg(wrapperspb.String(value)); err != nil {
			break
		}
	}
	if err := stream.CloseSend(); err != nil {
		return err
	}
	for {
		if err := stream.RecvMsg(new(wrapperspb.StringValue)); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		if !kind.server {
			return nil
		}
	}
}

type dsmTestStyle struct {
	name   string
	server []grpc.ServerOption
	client []grpc.DialOption
}

func dsmTestStyles() []dsmTestStyle {
	unaryServer, streamServer := grpc.ChainUnaryInterceptor(UnaryServerInterceptor()), grpc.ChainStreamInterceptor(StreamServerInterceptor())
	unaryClient, streamClient := grpc.WithChainUnaryInterceptor(UnaryClientInterceptor()), grpc.WithChainStreamInterceptor(StreamClientInterceptor())
	statsServer, statsClient := grpc.StatsHandler(NewServerStatsHandler()), grpc.WithStatsHandler(NewClientStatsHandler())
	return []dsmTestStyle{
		{"interceptors", []grpc.ServerOption{unaryServer, streamServer}, []grpc.DialOption{unaryClient, streamClient}},
		{"interceptors twice", []grpc.ServerOption{unaryServer, streamServer, unaryServer, streamServer}, []grpc.DialOption{unaryClient, streamClient, unaryClient, streamClient}},
		{"stats handlers", []grpc.ServerOption{statsServer}, []grpc.DialOption{statsClient}},
		{"both", []grpc.ServerOption{unaryServer, streamServer, statsServer}, []grpc.DialOption{unaryClient, streamClient, statsClient}},
	}
}

func TestDataStreamsEveryKindAndEnding(t *testing.T) {
	for _, style := range dsmTestStyles() {
		for _, kind := range dsmTestKinds {
			for _, tc := range []struct {
				value  string
				cancel bool
				want   codes.Code
			}{
				{value: "ok", want: codes.OK},
				{value: "error first", want: codes.NotFound},
				{value: "error midway", want: codes.Internal},
				{value: "wait", want: codes.DeadlineExceeded},
				{value: "wait", cancel: true, want: codes.Canceled},
			} {
				if kind.name == "Unary" && tc.value == "error midway" {
					continue
				}
				t.Run(style.name+"/"+kind.name+"/"+tc.want.String(), func(t *testing.T) {
					mt := dsmtest.Start(t)
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					if tc.want == codes.DeadlineExceeded {
						ctx, cancel = context.WithTimeout(ctx, 100*time.Millisecond)
						defer cancel()
					}
					var seen []uint64
					var mu sync.Mutex
					srv := &dsmTestServer{during: func(ctx context.Context, _ string) {
						p, _ := datastreams.PathwayFromContext(ctx)
						mu.Lock()
						seen = append(seen, p.GetHash())
						mu.Unlock()
						if tc.cancel {
							cancel()
						}
					}}
					conn := dsmTestDial(t, srv.start(t, style.server...), style.client...)
					err := dsmTestCall(ctx, conn, kind, tc.value)
					assert.Equal(t, tc.want, status.Code(err), "%v", err)

					assert.Equal(t, map[string]int{dsmtest.GRPCIn: 1, dsmtest.GRPCOut: 1}, mt.Counts())
					in, out := mt.Only(dsmtest.GRPCIn), mt.Only(dsmtest.GRPCOut)
					assert.Zero(t, out.Parent)
					assert.Equal(t, out.Hash, in.Parent)
					assert.Zero(t, in.PayloadSize)
					assert.Zero(t, out.PayloadSize)
					mu.Lock()
					defer mu.Unlock()
					require.NotEmpty(t, seen)
					for _, hash := range seen {
						assert.Equal(t, in.Hash, hash)
					}
					for _, md := range srv.received() {
						assert.Equal(t, out.Hash, dsmtest.HeaderHash(t, md.Get(dsm.PathwayKey)))
					}
				})
			}
		}
	}
}

func TestDataStreamsSpanTags(t *testing.T) {
	for _, style := range dsmTestStyles() {
		for _, kind := range dsmTestKinds {
			t.Run(style.name+"/"+kind.name, func(t *testing.T) {
				mt := dsmtest.Start(t)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				srv := &dsmTestServer{}
				conn := dsmTestDial(t, srv.start(t, style.server...), style.client...)
				require.NoError(t, dsmTestCall(ctx, conn, kind, "ok"))
				cancel()
				spans := 1
				if style.name == "both" || style.name == "interceptors twice" {
					spans = 2
				}
				require.Eventually(t, func() bool {
					return len(mt.SpanHashes("server")) >= spans && len(mt.SpanHashes("client")) >= spans
				}, 5*time.Second, 5*time.Millisecond)
				for _, hash := range mt.SpanHashes("server")[:spans] {
					assert.Equal(t, mt.Only(dsmtest.GRPCIn).SpanTag(), hash)
				}
				for _, hash := range mt.SpanHashes("client")[:spans] {
					assert.Equal(t, mt.Only(dsmtest.GRPCOut).SpanTag(), hash)
				}
			})
		}
	}
}

func TestDataStreamsCallsThatNeverReachTheServer(t *testing.T) {
	li, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	require.NoError(t, li.Close())
	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	for _, style := range dsmTestStyles() {
		for _, kind := range dsmTestKinds {
			t.Run(style.name+"/"+kind.name, func(t *testing.T) {
				mt := dsmtest.Start(t)
				conn := dsmTestDial(t, li.Addr().String(), style.client...)
				assert.Equal(t, codes.Unavailable, status.Code(dsmTestCall(context.Background(), conn, kind, "ok")))
				spans := len(mt.SpanHashes("client"))
				assert.NotZero(t, spans)
				assert.Equal(t, 1, mt.Only(dsmtest.GRPCOut).Count)

				assert.Equal(t, codes.Canceled, status.Code(dsmTestCall(canceled, conn, kind, "ok")))
				want := 2
				if len(mt.SpanHashes("client")) == spans {
					want = 1
				}
				assert.Equal(t, want, mt.Only(dsmtest.GRPCOut).Count)
			})
		}
	}
}

func TestDataStreamsStreamLeftUnread(t *testing.T) {
	for _, style := range dsmTestStyles() {
		t.Run(style.name, func(t *testing.T) {
			mt := dsmtest.Start(t)
			srv := &dsmTestServer{}
			conn := dsmTestDial(t, srv.start(t, style.server...), style.client...)
			stream, err := conn.NewStream(t.Context(), &grpc.StreamDesc{ServerStreams: true, ClientStreams: true}, dsmTestService+"BidiStream")
			require.NoError(t, err)
			require.NoError(t, stream.SendMsg(wrapperspb.String("ok")))
			require.NoError(t, stream.RecvMsg(new(wrapperspb.StringValue)))
			assert.Equal(t, map[string]int{dsmtest.GRPCIn: 1, dsmtest.GRPCOut: 1}, mt.Counts())

			require.NoError(t, dsmTestCall(stream.Context(), conn, dsmTestKinds[0], "ok"))
			assert.Equal(t, map[string]int{dsmtest.GRPCIn: 2, dsmtest.GRPCOut: 2}, mt.Counts())
		})
	}
}

func TestDataStreamsRetries(t *testing.T) {
	config := grpc.WithDefaultServiceConfig(`{"methodConfig":[{"name":[{"service":"dsm.Test"}],"retryPolicy":{
		"maxAttempts":3,"initialBackoff":"0.001s","maxBackoff":"0.001s","backoffMultiplier":1,"retryableStatusCodes":["UNAVAILABLE"]}}]}`)
	for _, style := range dsmTestStyles() {
		t.Run(style.name, func(t *testing.T) {
			mt := dsmtest.Start(t)
			srv := &dsmTestServer{}
			conn := dsmTestDial(t, srv.start(t, style.server...), append(style.client, config)...)
			require.NoError(t, dsmTestCall(context.Background(), conn, dsmTestKinds[0], "unavailable twice"))
			want := 1
			if style.name == "stats handlers" || style.name == "both" {
				want = 3
			}
			assert.Equal(t, map[string]int{dsmtest.GRPCIn: 3, dsmtest.GRPCOut: want}, mt.Counts())
			require.Len(t, srv.received(), 3)
			for _, md := range srv.received() {
				assert.Equal(t, mt.Only(dsmtest.GRPCOut).Hash, dsmtest.HeaderHash(t, md.Get(dsm.PathwayKey)))
			}
		})
	}
}

func TestDataStreamsRPCsStayApart(t *testing.T) {
	const calls = 40
	for _, style := range dsmTestStyles() {
		t.Run(style.name, func(t *testing.T) {
			mt := dsmtest.Start(t)
			target := &dsmTestServer{}
			targetConn := dsmTestDial(t, target.start(t), style.client...)
			var sent sync.Map
			srv := &dsmTestServer{during: func(ctx context.Context, value string) {
				p, _ := datastreams.PathwayFromContext(ctx)
				sent.Store(value, p.GetHash())
				assert.NoError(t, dsmTestCall(ctx, targetConn, dsmTestKinds[0], value))
			}}
			conn := dsmTestDial(t, srv.start(t, append(style.server, grpc.NumStreamWorkers(4))...))
			var wg sync.WaitGroup
			parents := map[string]uint64{}
			for _, kind := range dsmTestKinds {
				for i := range calls {
					ctx, value := context.Background(), kind.name+strconv.Itoa(i)
					if i%4 != 0 {
						out, ok := tracer.SetDataStreamsCheckpoint(ctx, "direction:out", "type:kafka", "topic:"+value)
						require.True(t, ok)
						p, _ := datastreams.PathwayFromContext(out)
						parents[value] = p.GetHash()
						carrier := tracer.TextMapCarrier{}
						datastreams.InjectToBase64Carrier(out, carrier)
						ctx = metadata.AppendToOutgoingContext(ctx, dsm.PathwayKey, carrier[dsm.PathwayKey])
					} else {
						parents[value] = 0
					}
					wg.Go(func() { assert.NoError(t, dsmTestCall(ctx, conn, kind, value)) })
				}
			}
			wg.Wait()

			byHash, outs := map[uint64]dsmtest.Checkpoint{}, map[uint64]int{}
			for _, c := range mt.Checkpoints() {
				byHash[c.Hash] = c
				if c.Tags == dsmtest.GRPCOut {
					outs[c.Parent] += c.Count
				}
			}
			for value, parent := range parents {
				hash, ok := sent.Load(value)
				require.True(t, ok)
				in := byHash[hash.(uint64)]
				assert.Equal(t, dsmtest.GRPCIn, in.Tags)
				assert.Equal(t, parent, in.Parent)
				assert.NotZero(t, outs[in.Hash])
			}
			assert.Equal(t, len(dsmTestKinds)*calls, mt.Counts()[dsmtest.GRPCIn])
			assert.Equal(t, 7*calls, mt.Counts()[dsmtest.GRPCOut])
		})
	}
}

type dsmTestCredentials func(ctx context.Context)

func (c dsmTestCredentials) GetRequestMetadata(ctx context.Context, _ ...string) (map[string]string, error) {
	c(ctx)
	return nil, nil
}

func (dsmTestCredentials) RequireTransportSecurity() bool { return false }

func TestDataStreamsRPCInsideRPC(t *testing.T) {
	const method = dsmTestService + "Unary"
	inside := map[string]func(call func(ctx context.Context)) grpc.DialOption{
		"credentials": func(call func(ctx context.Context)) grpc.DialOption {
			return grpc.WithPerRPCCredentials(dsmTestCredentials(call))
		},
		"interceptor": func(call func(ctx context.Context)) grpc.DialOption {
			return grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
				call(ctx)
				return invoker(ctx, method, req, reply, cc, opts...)
			})
		},
	}
	for _, style := range dsmTestStyles() {
		for place, option := range inside {
			for _, kind := range []dsmTestKind{dsmTestKinds[0], dsmTestKinds[3]} {
				t.Run(style.name+"/"+place+"/"+kind.name, func(t *testing.T) {
					mt := dsmtest.Start(t)
					outer, inner := &dsmTestServer{}, &dsmTestServer{}
					other := dsmTestDial(t, inner.start(t, style.server...), style.client...)
					conn := dsmTestDial(t, outer.start(t, style.server...), append(style.client, option(func(ctx context.Context) {
						assert.NoError(t, dsmTestCall(ctx, other, kind, "ok"))
					}))...)
					_, ctx, finish := httptrace.StartRequestSpan(httptest.NewRequest(http.MethodGet, "/", nil))
					defer finish(http.StatusOK, nil)
					require.NoError(t, dsmTestCall(ctx, conn, dsmTestKinds[0], "ok"))

					assert.Equal(t, map[string]int{dsmtest.HTTPIn: 1, dsmtest.GRPCIn: 2, dsmtest.GRPCOut: 2}, mt.Counts())
					out := mt.Only(dsmtest.GRPCOut)
					assert.Equal(t, mt.Only(dsmtest.HTTPIn).Hash, out.Parent)
					require.Len(t, inner.received(), 1)
					for _, md := range append(inner.received(), outer.received()...) {
						assert.Equal(t, out.Hash, dsmtest.HeaderHash(t, md.Get(dsm.PathwayKey)))
					}
				})
			}
		}
	}

	t.Run("same connection", func(t *testing.T) {
		mt := dsmtest.Start(t)
		var conn *grpc.ClientConn
		conn = dsmTestDial(t, (&dsmTestServer{}).start(t), grpc.WithChainStreamInterceptor(StreamClientInterceptor()), grpc.WithChainUnaryInterceptor(UnaryClientInterceptor(), func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			assert.NoError(t, dsmTestCall(ctx, conn, dsmTestKinds[3], "ok"))
			return invoker(ctx, method, req, reply, cc, opts...)
		}))
		require.NoError(t, dsmTestCall(context.Background(), conn, dsmTestKinds[0], "ok"))
		assert.Equal(t, 2, mt.Only(dsmtest.GRPCOut).Count)
	})

	t.Run("without a checkpoint", func(t *testing.T) {
		for name, tc := range map[string]struct {
			method string
			stream bool
			opts   []Option
		}{
			"untraced unary":   {method: method, opts: []Option{WithUntracedMethods(method)}},
			"untraced stream":  {method: dsmTestService + "BidiStream", stream: true, opts: []Option{WithUntracedMethods(dsmTestService + "BidiStream")}},
			"no stream calls":  {method: dsmTestService + "BidiStream", stream: true, opts: []Option{WithStreamCalls(false)}},
			"pubsub":           {method: "/google.pubsub.v1.Publisher/Publish"},
			"pubsub untraced":  {method: "/google.pubsub.v1.Publisher/Publish", opts: []Option{WithUntracedMethods("/google.pubsub.v1.Publisher/Publish")}},
			"pubsub streaming": {method: "/google.pubsub.v1.Subscriber/StreamingPull", stream: true},
		} {
			t.Run(name, func(t *testing.T) {
				mt := dsmtest.Start(t)
				var received metadata.MD
				var mu sync.Mutex
				other := dsmTestDial(t, (&dsmTestServer{}).start(t, grpc.StreamInterceptor(func(_ any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, _ grpc.StreamHandler) error {
					mu.Lock()
					defer mu.Unlock()
					received, _ = metadata.FromIncomingContext(ss.Context())
					return ss.SendMsg(wrapperspb.String(""))
				}), grpc.UnaryInterceptor(func(ctx context.Context, _ any, _ *grpc.UnaryServerInfo, _ grpc.UnaryHandler) (any, error) {
					mu.Lock()
					defer mu.Unlock()
					received, _ = metadata.FromIncomingContext(ctx)
					return wrapperspb.String(""), nil
				}), grpc.UnknownServiceHandler(func(any, grpc.ServerStream) error { return nil })),
					grpc.WithUnaryInterceptor(UnaryClientInterceptor(tc.opts...)), grpc.WithStreamInterceptor(StreamClientInterceptor(tc.opts...)))
				srv := &dsmTestServer{}
				conn := dsmTestDial(t, srv.start(t), grpc.WithUnaryInterceptor(UnaryClientInterceptor()), inside["credentials"](func(ctx context.Context) {
					ctx = metadata.AppendToOutgoingContext(ctx, "x-app", "kept")
					if !tc.stream {
						assert.NoError(t, other.Invoke(ctx, tc.method, wrapperspb.String(""), new(wrapperspb.StringValue)))
						return
					}
					stream, err := other.NewStream(ctx, &grpc.StreamDesc{ClientStreams: true, ServerStreams: true}, tc.method)
					if assert.NoError(t, err) {
						assert.NoError(t, stream.RecvMsg(new(wrapperspb.StringValue)))
					}
				}))
				require.NoError(t, dsmTestCall(context.Background(), conn, dsmTestKinds[0], "ok"))

				assert.Equal(t, map[string]int{dsmtest.GRPCOut: 1}, mt.Counts())
				mu.Lock()
				defer mu.Unlock()
				assert.Equal(t, []string{"kept"}, received.Get("x-app"))
				assert.Empty(t, received.Get(dsm.PathwayKey))
				require.Len(t, srv.received(), 1)
				dsmtest.HeaderHash(t, srv.received()[0].Get(dsm.PathwayKey))
			})
		}
	})
}

func TestDataStreamsUntracedLayerOfTheSameRPC(t *testing.T) {
	mt := dsmtest.Start(t)
	srv := &dsmTestServer{}
	conn := dsmTestDial(t, srv.start(t), grpc.WithChainUnaryInterceptor(UnaryClientInterceptor(), UnaryClientInterceptor(WithUntracedMethods(dsmTestService+"Unary"))))
	require.NoError(t, dsmTestCall(context.Background(), conn, dsmTestKinds[0], "ok"))
	require.Len(t, srv.received(), 1)
	assert.Equal(t, mt.Only(dsmtest.GRPCOut).Hash, dsmtest.HeaderHash(t, srv.received()[0].Get(dsm.PathwayKey)))
}

func TestDataStreamsPropagationStyleNone(t *testing.T) {
	for _, setting := range []string{"DD_TRACE_PROPAGATION_STYLE_INJECT", "DD_TRACE_PROPAGATION_STYLE"} {
		for _, style := range dsmTestStyles() {
			t.Run(setting+"/"+style.name, func(t *testing.T) {
				t.Setenv(setting, "none")
				mt := dsmtest.Start(t)
				srv := &dsmTestServer{}
				conn := dsmTestDial(t, srv.start(t, style.server...), style.client...)
				ctx := metadata.AppendToOutgoingContext(context.Background(), "x-app", "kept", dsm.PathwayKey, "copied", dsm.PathwayKey, "twice")
				for _, kind := range dsmTestKinds {
					require.NoError(t, dsmTestCall(ctx, conn, kind, "ok"))
				}
				require.Len(t, srv.received(), len(dsmTestKinds))
				for _, md := range srv.received() {
					assert.Empty(t, md.Get(dsm.PathwayKey))
					assert.Equal(t, []string{"kept"}, md.Get("x-app"))
				}
				assert.Equal(t, map[string]int{dsmtest.GRPCIn: len(dsmTestKinds)}, mt.Counts())
				assert.Zero(t, mt.Only(dsmtest.GRPCIn).Parent)
				for _, hash := range mt.SpanHashes("client") {
					assert.Empty(t, hash)
				}
			})
		}
	}
}

func TestDataStreamsMetadataChangedBetweenLayers(t *testing.T) {
	incoming := metadata.Pairs("x-app", "kept", dsm.PathwayKey, "copied", dsm.PathwayKey, "twice")
	changes := map[string]func(ctx context.Context) context.Context{
		"append one": func(ctx context.Context) context.Context {
			return metadata.AppendToOutgoingContext(ctx, "x-app", "kept", dsm.PathwayKey, "copied")
		},
		"append two": func(ctx context.Context) context.Context {
			return metadata.AppendToOutgoingContext(ctx, "x-app", "kept", dsm.PathwayKey, "copied", dsm.PathwayKey, "twice")
		},
		"join": func(ctx context.Context) context.Context {
			outgoing, _ := metadata.FromOutgoingContext(ctx)
			return metadata.NewOutgoingContext(ctx, metadata.Join(incoming, outgoing))
		},
		"replace": func(ctx context.Context) context.Context {
			return metadata.NewOutgoingContext(ctx, incoming)
		},
		"replace without a pathway": func(ctx context.Context) context.Context {
			return metadata.NewOutgoingContext(ctx, metadata.Pairs("x-app", "kept"))
		},
	}
	untraced := WithUntracedMethods(dsmTestService+"Unary", dsmTestService+"ServerStream", dsmTestService+"ClientStream", dsmTestService+"BidiStream")
	inner := map[string][]grpc.DialOption{
		"interceptors":          {grpc.WithChainUnaryInterceptor(UnaryClientInterceptor()), grpc.WithChainStreamInterceptor(StreamClientInterceptor())},
		"stats handler":         {grpc.WithStatsHandler(NewClientStatsHandler())},
		"untraced interceptors": {grpc.WithChainUnaryInterceptor(UnaryClientInterceptor(untraced)), grpc.WithChainStreamInterceptor(StreamClientInterceptor(untraced))},
	}
	for change, apply := range changes {
		outer := []grpc.DialOption{
			grpc.WithChainUnaryInterceptor(UnaryClientInterceptor(), func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
				return invoker(apply(ctx), method, req, reply, cc, opts...)
			}),
			grpc.WithChainStreamInterceptor(StreamClientInterceptor(), func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
				return streamer(apply(ctx), desc, cc, method, opts...)
			}),
		}
		for layer, options := range inner {
			for _, kind := range dsmTestKinds {
				t.Run(change+"/"+layer+"/"+kind.name, func(t *testing.T) {
					mt := dsmtest.Start(t)
					srv := &dsmTestServer{}
					conn := dsmTestDial(t, srv.start(t), append(outer, options...)...)
					require.NoError(t, dsmTestCall(context.Background(), conn, kind, "ok"))
					out := mt.Only(dsmtest.GRPCOut)
					assert.Equal(t, 1, out.Count)
					require.Len(t, srv.received(), 1)
					assert.Equal(t, []string{"kept"}, srv.received()[0].Get("x-app"))
					assert.Equal(t, out.Hash, dsmtest.HeaderHash(t, srv.received()[0].Get(dsm.PathwayKey)))
				})
			}
		}
	}
	assert.Equal(t, metadata.Pairs("x-app", "kept", dsm.PathwayKey, "copied", dsm.PathwayKey, "twice"), incoming)
}

func TestDataStreamsUntracedRPCInsideTheSameMethod(t *testing.T) {
	mt := dsmtest.Start(t)
	other := &dsmTestServer{}
	excluded := dsmTestDial(t, other.start(t), grpc.WithUnaryInterceptor(UnaryClientInterceptor(WithUntracedMethods(dsmTestService+"Unary"))))
	conn := dsmTestDial(t, (&dsmTestServer{}).start(t), grpc.WithStatsHandler(NewClientStatsHandler()), grpc.WithPerRPCCredentials(dsmTestCredentials(func(ctx context.Context) {
		assert.NoError(t, dsmTestCall(ctx, excluded, dsmTestKinds[0], "ok"))
	})))
	require.NoError(t, dsmTestCall(context.Background(), conn, dsmTestKinds[0], "ok"))
	assert.Equal(t, 1, mt.Only(dsmtest.GRPCOut).Count)
	require.Len(t, other.received(), 1)
	assert.Empty(t, other.received()[0].Get(dsm.PathwayKey))
}

func TestDataStreamsRepeatedMetadata(t *testing.T) {
	mt := dsmtest.Start(t)
	conn := dsmTestDial(t, (&dsmTestServer{}).start(t, grpc.UnaryInterceptor(UnaryServerInterceptor())))
	ctx := metadata.AppendToOutgoingContext(context.Background(), dsm.PathwayKey, "H4OEGOxLc6SA5MeIumj058eIumg=", dsm.PathwayKey, "other")
	require.NoError(t, dsmTestCall(ctx, conn, dsmTestKinds[0], "ok"))
	assert.Equal(t, uint64(11849898521937609503), mt.Only(dsmtest.GRPCIn).Parent)
}

func TestDataStreamsMetadataOfTheApp(t *testing.T) {
	for _, style := range dsmTestStyles() {
		t.Run(style.name, func(t *testing.T) {
			mt := dsmtest.Start(t)
			srv := &dsmTestServer{}
			conn := dsmTestDial(t, srv.start(t, style.server...), style.client...)
			shared := metadata.Pairs("x-many", "a", "x-many", "b", dsm.PathwayKey, "copied", dsm.PathwayKey, "twice")
			before := shared.Copy()
			ctx := metadata.NewOutgoingContext(context.Background(), shared)
			var wg sync.WaitGroup
			for range 8 {
				wg.Go(func() { assert.NoError(t, dsmTestCall(ctx, conn, dsmTestKinds[0], "ok")) })
			}
			wg.Wait()
			assert.Equal(t, before, shared)
			out := mt.Only(dsmtest.GRPCOut)
			assert.Equal(t, 8, out.Count)
			for _, md := range srv.received() {
				assert.Equal(t, []string{"a", "b"}, md.Get("x-many"))
				assert.Equal(t, out.Hash, dsmtest.HeaderHash(t, md.Get(dsm.PathwayKey)))
			}
		})
	}
}

func TestDataStreamsWithoutSpan(t *testing.T) {
	for name, opts := range map[string][]Option{
		"untraced methods": {WithUntracedMethods(dsmTestService+"Unary", dsmTestService+"BidiStream")},
		"no stream calls":  {WithStreamCalls(false), WithUntracedMethods(dsmTestService + "Unary")},
	} {
		t.Run(name, func(t *testing.T) {
			mt := dsmtest.Start(t)
			srv := &dsmTestServer{}
			addr := srv.start(t, grpc.UnaryInterceptor(UnaryServerInterceptor(opts...)), grpc.StreamInterceptor(StreamServerInterceptor(opts...)))
			conn := dsmTestDial(t, addr, grpc.WithUnaryInterceptor(UnaryClientInterceptor(opts...)), grpc.WithStreamInterceptor(StreamClientInterceptor(opts...)))
			require.NoError(t, dsmTestCall(context.Background(), conn, dsmTestKinds[0], "ok"))
			require.NoError(t, dsmTestCall(context.Background(), conn, dsmTestKinds[3], "ok"))
			assert.Empty(t, mt.Checkpoints())
			for _, md := range srv.received() {
				assert.Empty(t, md.Get(dsm.PathwayKey))
			}
		})
	}
}

func TestDataStreamsUnknownMethod(t *testing.T) {
	for _, style := range dsmTestStyles() {
		t.Run(style.name, func(t *testing.T) {
			mt := dsmtest.Start(t)
			conn := dsmTestDial(t, (&dsmTestServer{}).start(t, style.server...))
			err := conn.Invoke(context.Background(), "/dsm.Test/Unknown", wrapperspb.String(""), new(wrapperspb.StringValue))
			assert.Equal(t, codes.Unimplemented, status.Code(err))
			want := map[string]int{}
			if style.name == "stats handlers" || style.name == "both" {
				want[dsmtest.GRPCIn] = 1
			}
			assert.Equal(t, want, mt.Counts())
		})
	}
}

func TestDataStreamsServeHTTP(t *testing.T) {
	for _, style := range dsmTestStyles() {
		t.Run(style.name, func(t *testing.T) {
			mt := dsmtest.Start(t)
			server := grpc.NewServer(style.server...)
			(&dsmTestServer{}).register(server)
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, ctx, finish := httptrace.StartRequestSpan(r)
				defer finish(http.StatusOK, nil)
				server.ServeHTTP(w, r.WithContext(ctx))
			}))
			srv.Config.Protocols = new(http.Protocols)
			srv.Config.Protocols.SetUnencryptedHTTP2(true)
			srv.Start()
			defer srv.Close()
			conn := dsmTestDial(t, srv.Listener.Addr().String(), style.client...)
			for _, kind := range dsmTestKinds {
				require.NoError(t, dsmTestCall(context.Background(), conn, kind, "ok"))
			}
			assert.Equal(t, map[string]int{dsmtest.GRPCIn: 4, dsmtest.GRPCOut: 4}, mt.Counts())
			assert.Equal(t, mt.Only(dsmtest.GRPCOut).Hash, mt.Only(dsmtest.GRPCIn).Parent)
		})
	}
}

func TestDataStreamsRPCInsideHTTPRequest(t *testing.T) {
	for _, style := range dsmTestStyles() {
		t.Run(style.name, func(t *testing.T) {
			mt := dsmtest.Start(t)
			conn := dsmTestDial(t, (&dsmTestServer{}).start(t, style.server...), style.client...)
			_, ctx, finish := httptrace.StartRequestSpan(httptest.NewRequest(http.MethodGet, "/", nil))
			defer finish(http.StatusOK, nil)
			for _, kind := range dsmTestKinds {
				require.NoError(t, dsmTestCall(ctx, conn, kind, "ok"))
			}
			assert.Equal(t, mt.Only(dsmtest.HTTPIn).Hash, mt.Only(dsmtest.GRPCOut).Parent)
			assert.Equal(t, map[string]int{dsmtest.HTTPIn: 1, dsmtest.GRPCIn: 4, dsmtest.GRPCOut: 4}, mt.Counts())
		})
	}
}

func TestDataStreamsPubSubMethod(t *testing.T) {
	for _, style := range dsmTestStyles() {
		t.Run(style.name, func(t *testing.T) {
			mt := dsmtest.Start(t)
			var received metadata.MD
			server := append(style.server, grpc.UnknownServiceHandler(func(_ any, ss grpc.ServerStream) error {
				received, _ = metadata.FromIncomingContext(ss.Context())
				if err := ss.RecvMsg(new(wrapperspb.StringValue)); err != nil {
					return err
				}
				return ss.SendMsg(wrapperspb.String(""))
			}))
			conn := dsmTestDial(t, (&dsmTestServer{}).start(t, server...), style.client...)
			require.NoError(t, conn.Invoke(context.Background(), "/google.pubsub.v1.Publisher/Publish", wrapperspb.String(""), new(wrapperspb.StringValue)))
			assert.Empty(t, mt.Checkpoints())
			assert.Empty(t, received.Get(dsm.PathwayKey))
		})
	}
}

func TestDataStreamsHeaderIsNotAMetadataTag(t *testing.T) {
	mt := dsmtest.Start(t)
	addr := (&dsmTestServer{}).start(t, grpc.UnaryInterceptor(UnaryServerInterceptor(WithMetadataTags())))
	conn := dsmTestDial(t, addr, grpc.WithUnaryInterceptor(UnaryClientInterceptor()))
	require.NoError(t, dsmTestCall(context.Background(), conn, dsmTestKinds[0], "ok"))
	require.Len(t, mt.FinishedSpans(), 2)
	for _, span := range mt.FinishedSpans() {
		for tag := range span.Tags() {
			assert.NotContains(t, tag, dsm.PathwayKey)
		}
	}
}

func TestDataStreamsTurnedOff(t *testing.T) {
	for _, tc := range []struct{ name, dsm, http string }{
		{"default", "", ""},
		{"dsm off", "false", ""},
		{"http off", "true", "false"},
	} {
		for _, style := range dsmTestStyles() {
			t.Run(tc.name+"/"+style.name, func(t *testing.T) {
				if tc.dsm != "" {
					t.Setenv("DD_DATA_STREAMS_ENABLED", tc.dsm)
				}
				if tc.http != "" {
					t.Setenv("DD_DATA_STREAMS_HTTP_ENABLED", tc.http)
				}
				mt := dsmtest.StartWithEnv(t)
				srv := &dsmTestServer{}
				conn := dsmTestDial(t, srv.start(t, style.server...), style.client...)
				for _, kind := range dsmTestKinds {
					require.NoError(t, dsmTestCall(context.Background(), conn, kind, "ok"))
				}
				assert.Empty(t, mt.Checkpoints())
				for _, md := range srv.received() {
					assert.Empty(t, md.Get(dsm.PathwayKey))
				}

				ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(dsm.PathwayKey, "x", "y", "z"))
				ctx = metadata.AppendToOutgoingContext(ctx, "y", "z")
				assert.Zero(t, testing.AllocsPerRun(100, func() {
					dsmServer(ctx, nil, "/s/M")
					dsmClient(ctx, nil, nil, "/s/M")
					dsmUntracedClient(ctx, nil, "/s/M")
				}))
			})
		}
	}
}
