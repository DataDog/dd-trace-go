// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package connect

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/connect/v2/connectinprocess"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/x/agenttest"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/x/tracertest"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// closeDroppingStream is a stream wrapper whose Close doesn't close the stream that it wraps.
type closeDroppingStream struct{ connectrpc.ClientStream }

func (closeDroppingStream) Close() error { return nil }

// closeFailingStream is a stream wrapper whose Close closes the stream that it wraps, then fails
// with err.
type closeFailingStream struct {
	connectrpc.ClientStream
	err error
}

func (s closeFailingStream) Close() error { return errors.Join(s.ClientStream.Close(), s.err) }

func TestUnaryClient(t *testing.T) {
	// A stream wrapper may leave connect.Client.CallUnary's Close unforwarded: the end of the
	// context still finishes the span of a successful call.
	t.Run("wrapper that drops Close", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			mt := startMockTracer(t)
			ctx, cancel := context.WithCancel(context.Background())
			dropClose := func(next connectrpc.ClientFunc) connectrpc.ClientFunc {
				return func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
					stream, err := next(ctx, spec)
					if err != nil {
						return nil, err
					}
					return closeDroppingStream{stream}, nil
				}
			}
			client := connectrpc.NewClient(
				fakeTransport(fakeClientFunc(&fakeClientStream{receive: returns(nil)}, connectrpc.ProtocolNameConnect, fakePeerAddr)),
				dropClose, NewClientInterceptor(),
			)
			require.NoError(t, client.CallUnary(ctx, unarySpec, wrapperspb.String("hello"), &wrapperspb.StringValue{}))
			assert.Empty(t, mt.FinishedSpans())
			cancel()
			synctest.Wait()
			spans := spansNamed(mt.FinishedSpans(), operationClient)
			require.Len(t, spans, 1)
			assert.Nil(t, spans[0].Tag(ext.ErrorMsg))
		})
	})

	t.Run("abandoned raw unary stream inside CallUnary", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			mt := startMockTracer(t)
			const sideProcedure = "/test.connect.v2.TestService/Side"
			side := func(next connectrpc.ClientFunc) connectrpc.ClientFunc {
				return func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
					sideCtx, cancel := context.WithCancel(ctx)
					defer cancel()
					stream, err := traceFakeClient(sideCtx, connectrpc.Spec{
						StreamType: connectrpc.StreamTypeUnary, Procedure: sideProcedure,
					}, &fakeClientStream{receive: returns(nil)})
					require.NoError(t, err)
					require.NoError(t, stream.Receive(&wrapperspb.StringValue{}))
					cancel()
					synctest.Wait()
					spans := spansNamed(mt.FinishedSpans(), operationClient)
					require.Len(t, spans, 1)
					assert.Equal(t, sideProcedure, spans[0].Tag(ext.ResourceName))
					return next(ctx, spec)
				}
			}
			client := connectrpc.NewClient(
				fakeTransport(fakeClientFunc(&fakeClientStream{receive: returns(nil)}, connectrpc.ProtocolNameConnect, fakePeerAddr)),
				NewClientInterceptor(), side,
			)
			require.NoError(t, client.CallUnary(context.Background(), unarySpec, wrapperspb.String("hello"), &wrapperspb.StringValue{}))
			assert.Len(t, spansNamed(mt.FinishedSpans(), operationClient), 2)
		})
	})

	t.Run("interceptor sends and discards a unary stream", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			mt := startMockTracer(t)
			ctx, cancel := context.WithCancel(context.Background())
			dropped := errors.New("dropped")
			drop := func(next connectrpc.ClientFunc) connectrpc.ClientFunc {
				return func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
					stream, err := next(ctx, spec)
					require.NoError(t, err)
					require.NoError(t, stream.SendHeaders())
					return nil, dropped
				}
			}
			client := connectrpc.NewClient(
				fakeTransport(fakeClientFunc(&fakeClientStream{}, connectrpc.ProtocolNameConnect, fakePeerAddr)),
				drop, NewClientInterceptor(),
			)
			require.ErrorIs(t, client.CallUnary(ctx, unarySpec, wrapperspb.String("hello"), &wrapperspb.StringValue{}), dropped)
			assert.Empty(t, mt.FinishedSpans())
			cancel()
			synctest.Wait()
			assert.Len(t, spansNamed(mt.FinishedSpans(), operationClient), 1)
		})
	})

	t.Run("GET not modified", func(t *testing.T) {
		mt := startMockTracer(t)
		rig := newTestRig(t, connectTransport, rigOptions{
			serverInterceptors: []connectrpc.ServerInterceptor{NewServerInterceptor()},
			transportOptions:   []connecthttp.Option{connecthttp.WithHTTPGet()},
		})
		_, err := callUnary(context.Background(), rig.client(NewClientInterceptor()), valueNotModified)
		require.True(t, connecthttp.IsNotModifiedError(err), "%v", err)

		clientSpan, serverSpan := requireCallPair(t, mt, methodKindUnary)
		for _, span := range []*mocktracer.Span{clientSpan, serverSpan} {
			side := span.Tag(ext.SpanKind)
			assert.Equal(t, "304", span.Tag(ext.HTTPCode), "%s: %v", side, span.Tags())
			assert.Nil(t, span.Tag(ext.ErrorMsg), side)
			assert.Nil(t, span.Tag(tagConnectErrorCode), side)
		}
	})

	// The not-modified response is the RPC's result, which CallUnary joins with the error of the
	// Close that follows: the call span records a failing Close.
	t.Run("GET not modified and a failing Close", func(t *testing.T) {
		mt := startMockTracer(t)
		rig := newTestRig(t, connectTransport, rigOptions{transportOptions: []connecthttp.Option{connecthttp.WithHTTPGet()}})
		closeFailed := connectrpc.Errorf(connectrpc.CodeUnavailable, "close failed")
		failClose := func(next connectrpc.ClientFunc) connectrpc.ClientFunc {
			return func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
				stream, err := next(ctx, spec)
				if err != nil {
					return nil, err
				}
				return closeFailingStream{ClientStream: stream, err: closeFailed}, nil
			}
		}
		_, err := callUnary(context.Background(), rig.client(NewClientInterceptor(), failClose), valueNotModified)
		require.True(t, connecthttp.IsNotModifiedError(err), "%v", err)
		require.ErrorIs(t, err, closeFailed)

		clients := spansNamed(mt.FinishedSpans(), operationClient)
		require.Len(t, clients, 1)
		assert.Equal(t, "unavailable", clients[0].Tag(tagConnectErrorCode))
		assert.Contains(t, clients[0].Tag(ext.ErrorMsg), "close failed")
	})

	// Only a Connect GET is answered with a 304. connectinprocess hands the server's not-modified
	// error to the client as is in connect v2.0.2 and earlier, so only the protocol tells it apart;
	// later versions drop its cause (connectrpc/connect-go#1059).
	for _, test := range []struct {
		name      string
		transport testTransport
		options   []connecthttp.Option
	}{
		{name: "connect POST", transport: connectTransport},
		{name: "grpc", transport: grpcTransport, options: []connecthttp.Option{connecthttp.WithHTTPGet()}},
		{name: "grpcweb", transport: grpcWebTransport, options: []connecthttp.Option{connecthttp.WithHTTPGet()}},
		{name: "inprocess", transport: inProcessTransport},
	} {
		t.Run("not modified is an error/"+test.name, func(t *testing.T) {
			mt := startMockTracer(t)
			rig := newTestRig(t, test.transport, rigOptions{
				serverInterceptors: []connectrpc.ServerInterceptor{NewServerInterceptor()},
				transportOptions:   test.options,
			})
			_, err := callUnary(context.Background(), rig.client(NewClientInterceptor()), valueNotModified)
			require.Error(t, err)
			require.Equal(t, connectrpc.CodeUnknown, connectrpc.CodeOf(err), "%v", err)
			assert.Equal(t, test.transport.inProcess && !connectV21OrLater, connecthttp.IsNotModifiedError(err))

			clientSpan, serverSpan := requireCallPair(t, mt, methodKindUnary)
			for _, span := range []*mocktracer.Span{clientSpan, serverSpan} {
				side := span.Tag(ext.SpanKind)
				assert.Nil(t, span.Tag(ext.HTTPCode), side)
				assert.NotNil(t, span.Tag(ext.ErrorMsg), side)
				assertStatus(t, test.transport, span, connectrpc.CodeUnknown)
			}
		})
	}

	// The protocol and the peer are only tagged once the transport has reported them: before, the
	// call span has none of their tags.
	for _, test := range []struct {
		name string
		// open makes the panicking interceptor open the stream first.
		open       bool
		wantSystem any
	}{
		{name: "panic before the transport"},
		{name: "panic after the transport", open: true, wantSystem: ext.RPCSystemGRPC},
	} {
		t.Run(test.name, func(t *testing.T) {
			mt := startMockTracer(t)
			panicking := func(next connectrpc.ClientFunc) connectrpc.ClientFunc {
				return func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
					if test.open {
						_, _ = next(ctx, spec)
					}
					panic("unary panic")
				}
			}
			transport := fakeTransport(fakeClientFunc(&fakeClientStream{}, connectrpc.ProtocolNameGRPC, fakePeerAddr))
			// The first interceptor is the outermost, so the tracing one sees the panic.
			client := connectrpc.NewClient(transport, NewClientInterceptor(), panicking)
			assert.PanicsWithValue(t, "unary panic", func() {
				_, _ = callUnary(context.Background(), client, "hello")
			})
			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)
			assert.Equal(t, operationClient, spans[0].OperationName())
			assert.Equal(t, methodKindUnary, spans[0].Tag(tagMethodKind))
			assert.Equal(t, test.wantSystem, spans[0].Tag(ext.RPCSystem))
			if test.wantSystem == nil {
				assert.Nil(t, spans[0].Tag(tagConnectErrorCode))
				assert.Nil(t, spans[0].Tag(tagGRPCStatusCode))
				for _, key := range peerTagKeys {
					assert.Nil(t, spans[0].Tag(key), key)
				}
			} else {
				assert.Equal(t, "localhost", spans[0].Tag(ext.NetworkDestinationName))
				assert.EqualValues(t, 8080, spans[0].Tag(ext.NetworkDestinationPort))
				assert.Nil(t, spans[0].Tag(ext.NetworkDestinationIP))
			}
			assert.Contains(t, spans[0].Tag(ext.ErrorMsg), "unary panic")
		})
	}

	// connecthttp sends the request of a unary call from Send, which fails once its deadline has
	// expired. The context watcher may finish the call span first, on its own goroutine, so the span
	// may finish after the call returns.
	t.Run("deadline expired at Send", func(t *testing.T) {
		for _, transport := range []testTransport{connectTransport, grpcTransport, grpcWebTransport} {
			t.Run(transport.name, func(t *testing.T) {
				mt := startMockTracer(t)
				_, client := newTracedRig(t, transport, nil, nil)
				ctx, cancel := context.WithDeadline(context.Background(), time.Unix(0, 0))
				defer cancel()
				_, err := callUnary(ctx, client, "hello")
				require.Equal(t, connectrpc.CodeDeadlineExceeded, connectrpc.CodeOf(err), "%v", err)

				clients := spansNamed(waitForSpans(t, mt, 1), operationClient)
				require.Len(t, clients, 1)
				assertStatus(t, transport, clients[0], connectrpc.CodeDeadlineExceeded)
				assert.Contains(t, clients[0].Tag(ext.ErrorMsg), "deadline")
			})
		}
	})

	// connect.Client.CallUnary returns the error of the Close that follows the response, joined
	// with the Receive's: the call span records what the caller gets.
	closeFailed := connectrpc.Errorf(connectrpc.CodeUnavailable, "close failed")
	for _, test := range []struct {
		name     string
		stream   *fakeClientStream
		wantCode any
		// wantError is a substring of the recorded error; empty if none may be recorded.
		wantError string
	}{
		{name: "Close succeeds after the response", stream: &fakeClientStream{receive: returns(nil)}},
		{
			name: "Close fails after the response", stream: &fakeClientStream{receive: returns(nil), close: returns(closeFailed)},
			wantCode: "unavailable", wantError: "close failed",
		},
		{
			name:     "the Receive error comes before the Close error",
			stream:   &fakeClientStream{receive: returns(connectrpc.Errorf(connectrpc.CodeInternal, "boom")), close: returns(closeFailed)},
			wantCode: "internal", wantError: "boom",
		},
		{
			name: "a missing response is an error", stream: &fakeClientStream{receive: returns(io.EOF)},
			wantCode: "unknown", wantError: "EOF",
		},
	} {
		t.Run("CallUnary/"+test.name, func(t *testing.T) {
			mt := startMockTracer(t)
			transport := fakeTransport(fakeClientFunc(test.stream, connectrpc.ProtocolNameConnect, fakePeerAddr))
			_, err := callUnary(context.Background(), connectrpc.NewClient(transport, NewClientInterceptor()), "hello")
			assert.Equal(t, test.wantError == "", err == nil, "%v", err)
			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)
			assert.Equal(t, test.wantCode, spans[0].Tag(tagConnectErrorCode))
			if test.wantError == "" {
				assert.Nil(t, spans[0].Tag(ext.ErrorMsg))
			} else {
				assert.Contains(t, spans[0].Tag(ext.ErrorMsg), test.wantError)
			}
		})
	}

	// openUnary opens a traced unary stream over fake and reads its response, as CallUnary does
	// before its deferred Close.
	openUnary := func(t *testing.T, ctx context.Context, fake *fakeClientStream) connectrpc.ClientStream {
		t.Helper()
		stream, err := traceFakeClient(ctx, unarySpec, fake)
		require.NoError(t, err)
		require.NoError(t, stream.Send(wrapperspb.String("hello")))
		require.NoError(t, stream.CloseSend())
		require.NoError(t, stream.Receive(new(wrapperspb.StringValue)))
		return stream
	}

	t.Run("the response leaves the call span open until Close", func(t *testing.T) {
		mt := startMockTracer(t)
		stream := openUnary(t, context.Background(), &fakeClientStream{receive: returns(nil), close: returns(closeFailed)})
		assert.Empty(t, mt.FinishedSpans())
		assert.Equal(t, closeFailed, stream.Close())
		spans := mt.FinishedSpans()
		require.Len(t, spans, 1)
		assert.Equal(t, "unavailable", spans[0].Tag(tagConnectErrorCode))
	})

	// The caller has the RPC's result, so the end of its context is no error.
	t.Run("the end of the context after the response finishes the call span", func(t *testing.T) {
		mt := startMockTracer(t)
		ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
		openUnary(t, ctx, &fakeClientStream{receive: returns(nil)})
		assert.Empty(t, mt.FinishedSpans())
		cancel()
		spans := waitForSpans(t, mt, 1)
		assert.Nil(t, spans[0].Tag(tagConnectErrorCode))
		assert.Nil(t, spans[0].Tag(ext.ErrorMsg))
	})
}

func TestStreamingClientCallSpan(t *testing.T) {
	for _, transport := range testTransports {
		t.Run("finishes when the stream ends/"+transport.name, func(t *testing.T) {
			mt := startMockTracer(t)
			opts := []Option{WithStreamMessages(false)}
			_, client := newTracedRig(t, transport, opts, opts)
			stream, err := client.CallClientStream(context.Background(), clientStreamSpec)
			require.NoError(t, err)
			require.NoError(t, stream.Send(wrapperspb.String(valueError)))
			assert.Empty(t, spansNamed(mt.FinishedSpans(), operationClient), "the call span finished before the stream ended")
			require.NoError(t, stream.CloseSend())
			err = stream.Receive(&wrapperspb.StringValue{})
			require.Equal(t, connectrpc.CodeInternal, connectrpc.CodeOf(err), "%v", err)

			clientSpan, _ := requireCallPair(t, mt, methodKindClientStream)
			assertStatus(t, transport, clientSpan, connectrpc.CodeInternal)
			assert.NotNil(t, clientSpan.Tag(ext.ErrorMsg))
		})

		t.Run("finishes when the context is canceled/"+transport.name, func(t *testing.T) {
			mt := startMockTracer(t)
			opts := []Option{WithStreamMessages(false)}
			_, client := newTracedRig(t, transport, opts, opts)
			ctx, cancel := context.WithCancel(context.Background())
			stream, err := client.CallClientStream(ctx, bidiSpec)
			require.NoError(t, err)
			defer func() { _ = stream.Close() }()
			cancel()
			require.Eventually(t, func() bool {
				return len(spansNamed(mt.FinishedSpans(), operationClient)) == 1
			}, 5*time.Second, time.Millisecond)
			span := spansNamed(mt.FinishedSpans(), operationClient)[0]
			assertStatus(t, transport, span, connectrpc.CodeCanceled)
			assert.Nil(t, span.Tag(ext.ErrorMsg))
		})
	}

	// A client-streaming call ends at its first Receive, which reads its only response: the
	// CloseAndReceive that protoc-gen-connect-go generated before v2.2.0 never calls Close.
	t.Run("client stream ends at its first Receive", func(t *testing.T) {
		for _, transport := range testTransports {
			t.Run(transport.name, func(t *testing.T) {
				mt := startMockTracer(t)
				_, client := newTracedRig(t, transport, nil, nil)
				response, err := callClientStream(context.Background(), client, "hello", "world")
				require.NoError(t, err)
				assert.Equal(t, "world", response.Value)
				clients := spansNamed(mt.FinishedSpans(), operationClient)
				require.Len(t, clients, 1, "the call span is finished once the call returns")
				assert.Nil(t, clients[0].Tag(ext.ErrorMsg))
				assert.Len(t, spansNamed(childrenOf(mt.FinishedSpans(), clients[0]), operationMessage), 3, "two Sends and one Receive")
			})
		}

		// When an operation still in progress keeps the call span open, the io.EOF of a later Receive
		// is the end of the stream, not a missing response.
		t.Run("later Receive", func(t *testing.T) {
			mt := startMockTracer(t)
			sending, release := make(chan struct{}), make(chan struct{})
			var receives atomic.Int32
			stream := &fakeClientStream{
				send: func() error {
					close(sending)
					<-release
					return nil
				},
				receive: func() error {
					if receives.Add(1) == 1 {
						return nil
					}
					return io.EOF
				},
			}
			client := connectrpc.NewClient(fakeTransport(fakeClientFunc(stream, connectrpc.ProtocolNameConnect, fakePeerAddr)), NewClientInterceptor())
			traced, err := client.CallClientStream(context.Background(), clientStreamSpec)
			require.NoError(t, err)
			sent := make(chan struct{})
			go func() {
				defer close(sent)
				sendHello(traced)
			}()
			<-sending
			require.NoError(t, traced.Receive(&wrapperspb.StringValue{}))
			require.ErrorIs(t, traced.Receive(&wrapperspb.StringValue{}), io.EOF)
			assert.Empty(t, spansNamed(mt.FinishedSpans(), operationClient), "the call span finished while Send was running")
			close(release)
			<-sent

			spans := mt.FinishedSpans()
			clients := spansNamed(spans, operationClient)
			require.Len(t, clients, 1)
			assert.Nil(t, clients[0].Tag(ext.ErrorMsg))
			assert.Nil(t, clients[0].Tag(tagConnectErrorCode))
			messages := spansNamed(childrenOf(spans, clients[0]), operationMessage)
			assert.Len(t, messages, 3, "a Send and two Receives")
			for _, span := range messages {
				assert.Nil(t, span.Tag(ext.ErrorMsg))
			}
		})

		// The call span has finished, as for the generated CloseAndReceive, when a caller reads past
		// the only response: connecthttp fails the first Receive if the server sent more than one or
		// none, and then returns io.EOF, but connectinprocess returns what the server sent, then its
		// error, in connect v2.0.2 and earlier (later versions fail it like connecthttp,
		// connectrpc/connect-go#1051). The call span records what the first Receive returned in all
		// cases.
		lost := connectrpc.NewError(connectrpc.CodeDataLoss, "lost")
		for _, test := range []struct {
			name      string
			responses int
			end       error
			// wantInProcess is what the Receives return over connectinprocess in connect v2.0.2 and
			// earlier, and wantHTTP otherwise: a response, the end of the stream, or an error's code.
			wantInProcess, wantHTTP []string
		}{
			{
				name: "an error after the response", responses: 1, end: lost,
				wantInProcess: []string{"response", "data_loss"}, wantHTTP: []string{"data_loss"},
			},
			{
				name: "a second response", responses: 2,
				wantInProcess: []string{"response", "response", "EOF"}, wantHTTP: []string{"unimplemented"},
			},
			{
				name: "an error after a second response", responses: 2, end: lost,
				wantInProcess: []string{"response", "response", "data_loss"}, wantHTTP: []string{"unimplemented"},
			},
		} {
			for _, transport := range testTransports {
				t.Run("reading past the response, "+test.name+"/"+transport.name, func(t *testing.T) {
					mt := startMockTracer(t)
					rig := newTestRig(t, transport, rigOptions{register: func(server *connectrpc.Server) {
						server.Register(connectrpc.Method{Spec: clientStreamSpec, Handler: func(_ context.Context, _ connectrpc.Spec, stream connectrpc.ServerStream) error {
							for stream.Receive(&wrapperspb.StringValue{}) == nil {
							}
							for range test.responses {
								if err := stream.Send(wrapperspb.String("response")); err != nil {
									return err
								}
							}
							return test.end
						}})
					}})
					stream, err := rig.client(NewClientInterceptor()).CallClientStream(context.Background(), clientStreamSpec)
					require.NoError(t, err)
					require.NoError(t, stream.Send(wrapperspb.String("hello")))
					require.NoError(t, stream.CloseSend())
					var receives []string
					var first error
					for {
						var response wrapperspb.StringValue
						err := stream.Receive(&response)
						if receives == nil {
							first = err
						}
						result := response.Value
						if errors.Is(err, io.EOF) {
							result = "EOF"
						} else if err != nil {
							result = connectrpc.CodeOf(err).String()
						}
						receives = append(receives, result)
						if err != nil {
							break
						}
					}
					if transport.inProcess && !connectV21OrLater {
						require.Equal(t, test.wantInProcess, receives)
					} else {
						require.Equal(t, test.wantHTTP, receives)
					}

					spans := mt.FinishedSpans()
					clients := spansNamed(spans, operationClient)
					require.Len(t, clients, 1)
					if first == nil {
						assert.Nil(t, clients[0].Tag(ext.ErrorMsg))
						assertStatus(t, transport, clients[0], 0)
					} else {
						assert.Equal(t, first.Error(), clients[0].Tag(ext.ErrorMsg))
						assertStatus(t, transport, clients[0], connectrpc.CodeOf(first))
					}
					assert.Len(t, spansNamed(spans, operationMessage), 2, "the Send and the first Receive")
					assert.Len(t, spansNamed(childrenOf(spans, clients[0]), operationMessage), 2)
				})
			}
		}
	})

	// A server-streaming call whose request fails to send ends there: connect.Client returns the
	// error without the stream, which connect v2.0.2 and earlier never close (later versions close
	// it, connectrpc/connect-go#1099). TestServerEndsCallFirst covers a Send that returns io.EOF.
	t.Run("server stream ends when its request fails to send", func(t *testing.T) {
		for _, test := range []struct {
			name      string
			transport testTransport
			options   []connecthttp.Option
			request   any
			wantCode  connectrpc.Code
		}{
			{
				name: "message too large/connect", transport: connectTransport, request: wrapperspb.String("hello"),
				options: []connecthttp.Option{connecthttp.WithSendMaxBytes(1)}, wantCode: connectrpc.CodeResourceExhausted,
			},
			{
				name: "message too large/grpc", transport: grpcTransport, request: wrapperspb.String("hello"),
				options: []connecthttp.Option{connecthttp.WithSendMaxBytes(1)}, wantCode: connectrpc.CodeResourceExhausted,
			},
			{
				name: "message too large/grpcweb", transport: grpcWebTransport, request: wrapperspb.String("hello"),
				options: []connecthttp.Option{connecthttp.WithSendMaxBytes(1)}, wantCode: connectrpc.CodeResourceExhausted,
			},
			{name: "not a message/connect", transport: connectTransport, request: "hello", wantCode: connectrpc.CodeInternal},
			{name: "not a message/grpc", transport: grpcTransport, request: "hello", wantCode: connectrpc.CodeInternal},
		} {
			t.Run(test.name, func(t *testing.T) {
				mt := startMockTracer(t)
				rig := newTestRig(t, test.transport, rigOptions{transportOptions: test.options})
				stream, err := rig.client(NewClientInterceptor()).CallServerStream(context.Background(), serverStreamSpec, test.request)
				require.Nil(t, stream)
				require.Error(t, err)
				require.Equal(t, test.wantCode, connectrpc.CodeOf(err), "%v", err)

				clients := spansNamed(mt.FinishedSpans(), operationClient)
				require.Len(t, clients, 1, "the call span is finished once the call returns")
				assertStatus(t, test.transport, clients[0], test.wantCode)
				assert.Equal(t, err.Error(), clients[0].Tag(ext.ErrorMsg))
				// The Send carried the call's only request: its error is the call's.
				messages := spansNamed(childrenOf(mt.FinishedSpans(), clients[0]), operationMessage)
				require.Len(t, messages, 1, "the Send")
				assertStatus(t, test.transport, messages[0], test.wantCode)
				assert.Equal(t, err.Error(), messages[0].Tag(ext.ErrorMsg))
			})
		}
	})

	// A server stream whose request or end of request fails to send ends there, with that error.
	// connect v2.0.2 and earlier never close it; later versions close it once
	// (connectrpc/connect-go#1099), which doesn't finish the call span again.
	rejected := connectrpc.NewError(connectrpc.CodeUnavailable, "unavailable")
	for _, test := range []struct {
		name   string
		stream *fakeClientStream
	}{
		{name: "Send", stream: &fakeClientStream{send: returns(rejected)}},
		{name: "CloseSend", stream: &fakeClientStream{closeSend: returns(rejected)}},
	} {
		t.Run("server stream closed once its "+test.name+" fails", func(t *testing.T) {
			mt := startMockTracer(t)
			// A second finish of the call span leaves no trace in the mock tracer, but runs the
			// error check again.
			var checks, checksAtClose atomic.Int32
			countChecks := WithErrorCheck(func(string, error) bool {
				checks.Add(1)
				return true
			})
			var closes int
			test.stream.close = func() error {
				closes++
				checksAtClose.Store(checks.Load())
				return nil
			}
			client := connectrpc.NewClient(fakeTransport(fakeClientFunc(test.stream, connectrpc.ProtocolNameConnect, fakePeerAddr)), NewClientInterceptor(countChecks))
			stream, err := client.CallServerStream(context.Background(), serverStreamSpec, wrapperspb.String("hello"))
			require.Nil(t, stream)
			require.Equal(t, connectrpc.CodeUnavailable, connectrpc.CodeOf(err), "%v", err)
			wantCloses := 1
			if !connectV21OrLater {
				wantCloses = 0
			}
			assert.Equal(t, wantCloses, closes, "connectrpc/connect-go#1099")
			if closes > 0 {
				assert.Equal(t, checksAtClose.Load(), checks.Load(), "Close finished the call span again")
			}

			clients := spansNamed(mt.FinishedSpans(), operationClient)
			require.Len(t, clients, 1)
			assertStatus(t, connectTransport, clients[0], connectrpc.CodeUnavailable)
			assert.Equal(t, err.Error(), clients[0].Tag(ext.ErrorMsg))
		})
	}

	// A bidirectional call read to the end of the stream ends there: Close is optional once Receive
	// has returned io.EOF.
	t.Run("bidi stream ends at the end of the stream without Close", func(t *testing.T) {
		for _, transport := range testTransports {
			t.Run(transport.name, func(t *testing.T) {
				mt := startMockTracer(t)
				_, client := newTracedRig(t, transport, nil, nil)
				stream, err := client.CallClientStream(context.Background(), bidiSpec)
				require.NoError(t, err)
				require.NoError(t, stream.Send(wrapperspb.String("hello")))
				var response wrapperspb.StringValue
				require.NoError(t, stream.Receive(&response))
				assert.Equal(t, "hello", response.Value)
				require.NoError(t, stream.CloseSend())
				assert.Empty(t, spansNamed(mt.FinishedSpans(), operationClient), "the call span finished before the end of the stream")
				require.ErrorIs(t, stream.Receive(&response), io.EOF)

				clients := spansNamed(mt.FinishedSpans(), operationClient)
				require.Len(t, clients, 1)
				assert.Nil(t, clients[0].Tag(ext.ErrorMsg))
				messages := spansNamed(childrenOf(mt.FinishedSpans(), clients[0]), operationMessage)
				assert.Len(t, messages, 3, "a Send, a Receive and the Receive of the end of the stream")
				for _, span := range messages {
					assert.Nil(t, span.Tag(ext.ErrorMsg))
				}
			})
		}
	})

	// connect.Client returns the error of an interceptor that drops the stream it opened, and never
	// closes that stream: the end of the call's context abandons it.
	dropStream := func(next connectrpc.ClientFunc) connectrpc.ClientFunc {
		return func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
			if _, err := next(ctx, spec); err != nil {
				return nil, err
			}
			return nil, connectrpc.NewError(connectrpc.CodeResourceExhausted, "dropped")
		}
	}
	for _, transport := range testTransports {
		for _, rpc := range testRPCs {
			t.Run("finishes when the context of a dropped stream ends/"+rpc.name+"/"+transport.name, func(t *testing.T) {
				mt := startMockTracer(t)
				// The first interceptor is the outermost.
				client := newTestRig(t, transport, rigOptions{}).client(dropStream, NewClientInterceptor())
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				_, err := rpc.call(ctx, client, "hello")
				require.Equal(t, connectrpc.CodeResourceExhausted, connectrpc.CodeOf(err), "%v", err)
				assert.Empty(t, spansNamed(mt.FinishedSpans(), operationClient), "the call span finished before the context ended")
				cancel()
				require.Eventually(t, func() bool {
					return len(spansNamed(mt.FinishedSpans(), operationClient)) == 1
				}, 5*time.Second, time.Millisecond)
				assert.Empty(t, mt.OpenSpans())
				span := spansNamed(mt.FinishedSpans(), operationClient)[0]
				assert.Equal(t, rpc.kind, span.Tag(tagMethodKind))
				assertStatus(t, transport, span, connectrpc.CodeCanceled)
				assert.Nil(t, span.Tag(ext.ErrorMsg))
			})
		}
	}

	// The tracer sends a trace once all of its spans have finished.
	for _, rpc := range testRPCs {
		t.Run("sends the trace of a dropped stream once its context ends/"+rpc.name, func(t *testing.T) {
			tr, agent, err := tracertest.Bootstrap(t, tracer.WithLogger(testutils.DiscardLogger()))
			require.NoError(t, err)
			client := newTestRig(t, inProcessTransport, rigOptions{}).client(dropStream, NewClientInterceptor())
			parent, ctx := tracer.StartSpanFromContext(context.Background(), "parent")
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			_, err = rpc.call(ctx, client, "hello")
			require.Equal(t, connectrpc.CodeResourceExhausted, connectrpc.CodeOf(err), "%v", err)
			parent.Finish()
			cancel()
			require.Eventually(t, func() bool {
				tr.Flush()
				return agent.FindSpan(agenttest.With().Operation(operationClient)) != nil
			}, 5*time.Second, 10*time.Millisecond)
			assert.NotNil(t, agent.FindSpan(agenttest.With().Operation("parent")))
		})
	}

	t.Run("SendHeaders starts no span", func(t *testing.T) {
		mt := startMockTracer(t)
		stream, err := traceFakeClient(context.Background(), bidiSpec, &fakeClientStream{}, WithStreamCalls(false))
		require.NoError(t, err)
		require.NoError(t, stream.SendHeaders())
		require.NoError(t, stream.CloseSend())
		assert.Empty(t, mt.FinishedSpans())
	})

	// With the span pool, a finished call span's trace may already be flushed and its spans
	// reused, so a late operation must not start a message span under it.
	t.Run("no message spans after the call span has finished", func(t *testing.T) {
		tr, agent, err := tracertest.Bootstrap(t, tracer.WithSpanPool(true), tracer.WithLogger(testutils.DiscardLogger()))
		require.NoError(t, err)
		client := newTestRig(t, connectTransport, rigOptions{}).client(NewClientInterceptor())
		// Starts other spans, which reuse pooled ones, while the streams run.
		done := make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() {
			for i := 1; ; i++ {
				select {
				case <-done:
					return
				default:
					tracer.StartSpan("other").Finish()
					// The tracer drops whole traces once its 1000-trace queue is full.
					if i%256 == 0 {
						tr.Flush()
					}
				}
			}
		})
		for range 10 {
			stream, err := client.CallClientStream(context.Background(), bidiSpec)
			require.NoError(t, err)
			require.NoError(t, stream.Send(wrapperspb.String(valueError)))
			err = stream.Receive(&wrapperspb.StringValue{})
			require.Equal(t, connectrpc.CodeInternal, connectrpc.CodeOf(err), "%v", err)
			_ = stream.Send(wrapperspb.String("late"))
			_ = stream.Receive(&wrapperspb.StringValue{})
			_ = stream.CloseSend()
			require.NoError(t, stream.Close())
		}
		close(done)
		wg.Wait()
		tr.Flush()
		counts := map[string]int{}
		agent.FindSpan(agenttest.With().Condition("count", func(span *agenttest.Span) bool {
			counts[span.Operation]++
			return false
		}))
		require.Equal(t, 10, counts[operationClient])
		// Each stream's first Send and Receive.
		assert.Equal(t, 20, counts[operationMessage])
	})

	// connect reports a stream the server has ended as an io.EOF from Send, and the server's
	// error from Receive.
	for _, transport := range testTransports {
		t.Run("server fails first/"+transport.name, func(t *testing.T) {
			mt := startMockTracer(t)
			rig := newTestRig(t, transport, rigOptions{
				serverInterceptors: []connectrpc.ServerInterceptor{NewServerInterceptor()},
				register: func(server *connectrpc.Server) {
					server.Register(connectrpc.Method{
						Spec: clientStreamSpec,
						Handler: func(context.Context, connectrpc.Spec, connectrpc.ServerStream) error {
							return connectrpc.NewError(connectrpc.CodeNotFound, "nope")
						},
					})
				},
			})
			stream, err := rig.client(NewClientInterceptor()).CallClientStream(context.Background(), clientStreamSpec)
			require.NoError(t, err)
			// Send fails once the transport has processed the end of the stream.
			var sendErr error
			require.Eventually(t, func() bool {
				sendErr = stream.Send(wrapperspb.String("hello"))
				return sendErr != nil
			}, 5*time.Second, time.Millisecond)
			require.ErrorIs(t, sendErr, io.EOF)
			assert.Empty(t, spansNamed(mt.FinishedSpans(), operationClient), "Send's io.EOF finished the call span")
			require.NoError(t, stream.CloseSend())
			err = stream.Receive(&wrapperspb.StringValue{})
			require.Equal(t, connectrpc.CodeNotFound, connectrpc.CodeOf(err), "%v", err)

			clientSpan, _ := requireCallPair(t, mt, methodKindClientStream)
			assertStatus(t, transport, clientSpan, connectrpc.CodeNotFound)
			assert.Contains(t, clientSpan.Tag(ext.ErrorMsg), "nope")
		})
	}

	// connecthttp wraps the end of the stream with CodeUnknown, and connectinprocess returns it as
	// is, or in connect v2.0.2 and earlier as the cause of the server's remote verdict when the
	// handler returned it.
	connectEOF := connectrpc.NewError(connectrpc.CodeUnknown, io.EOF.Error()).WithCause(io.EOF)
	remoteEOF := connectrpc.NewError(connectrpc.CodeUnknown, "").WithCause(io.EOF).WithRemote()
	codedEOF := connectrpc.NewError(connectrpc.CodeInternal, "eof").WithCause(io.EOF)
	nope := connectrpc.NewError(connectrpc.CodeNotFound, "nope")
	unavailable := connectrpc.NewError(connectrpc.CodeUnavailable, "unavailable")
	receive := func(s connectrpc.ClientStream) error { return s.Receive(nil) }
	send := func(s connectrpc.ClientStream) error { return s.Send(wrapperspb.String("hello")) }
	// connect v2.1.0 and later document a Send error that matches io.EOF under errors.Is as the end
	// of the call, which Receive reports. Earlier versions document no such error.
	codedSendOps, codedSendErrs, codedSendCode, codedSendError := []func(connectrpc.ClientStream) error{send}, []error{codedEOF}, any("internal"), "eof"
	if connectV21OrLater {
		codedSendOps, codedSendErrs, codedSendCode, codedSendError = []func(connectrpc.ClientStream) error{send, receive}, []error{codedEOF, nope}, "not_found", "nope"
	}
	for _, test := range []struct {
		name   string
		stream *fakeClientStream
		// ops run in order; their errors must be the stream's own.
		ops       []func(connectrpc.ClientStream) error
		wantErrs  []error
		wantCode  any
		wantError string // a substring of the recorded error; empty if none may be recorded
	}{
		{
			name: "end of stream", stream: &fakeClientStream{},
			ops: []func(connectrpc.ClientStream) error{receive}, wantErrs: []error{io.EOF},
		},
		{
			name: "connect end of stream", stream: &fakeClientStream{receive: returns(connectEOF)},
			ops: []func(connectrpc.ClientStream) error{receive}, wantErrs: []error{connectEOF},
		},
		{
			name: "Send EOF defers to Receive", stream: &fakeClientStream{send: returns(connectEOF), receive: returns(nope)},
			ops: []func(connectrpc.ClientStream) error{send, receive}, wantErrs: []error{connectEOF, nope},
			wantCode: "not_found", wantError: "nope",
		},
		{
			name: "plain Send EOF defers to Receive", stream: &fakeClientStream{send: returns(io.EOF), receive: returns(nope)},
			ops: []func(connectrpc.ClientStream) error{send, receive}, wantErrs: []error{io.EOF, nope},
			wantCode: "not_found", wantError: "nope",
		},
		{
			name: "SendHeaders EOF defers to Receive", stream: &fakeClientStream{sendHeaders: returns(connectEOF), receive: returns(nope)},
			ops:      []func(connectrpc.ClientStream) error{connectrpc.ClientStream.SendHeaders, receive},
			wantErrs: []error{connectEOF, nope}, wantCode: "not_found", wantError: "nope",
		},
		{
			name: "plain SendHeaders EOF defers to Receive", stream: &fakeClientStream{sendHeaders: returns(io.EOF), receive: returns(nope)},
			ops:      []func(connectrpc.ClientStream) error{connectrpc.ClientStream.SendHeaders, receive},
			wantErrs: []error{io.EOF, nope}, wantCode: "not_found", wantError: "nope",
		},
		{
			name: "coded EOF from Send", stream: &fakeClientStream{send: returns(codedEOF), receive: returns(nope)},
			ops: codedSendOps, wantErrs: codedSendErrs, wantCode: codedSendCode, wantError: codedSendError,
		},
		{
			name: "coded EOF from Receive", stream: &fakeClientStream{receive: returns(codedEOF)},
			ops: []func(connectrpc.ClientStream) error{receive}, wantErrs: []error{codedEOF},
			wantCode: "internal", wantError: "eof",
		},
		{
			name: "remote EOF from Receive", stream: &fakeClientStream{receive: returns(remoteEOF)},
			ops: []func(connectrpc.ClientStream) error{receive}, wantErrs: []error{remoteEOF},
			wantCode: "unknown", wantError: "unknown",
		},
		{
			name: "SendHeaders error", stream: &fakeClientStream{sendHeaders: returns(unavailable)},
			ops:      []func(connectrpc.ClientStream) error{connectrpc.ClientStream.SendHeaders},
			wantErrs: []error{unavailable}, wantCode: "unavailable", wantError: "unavailable",
		},
		{
			name: "CloseSend error", stream: &fakeClientStream{closeSend: returns(unavailable)},
			ops:      []func(connectrpc.ClientStream) error{connectrpc.ClientStream.CloseSend},
			wantErrs: []error{unavailable}, wantCode: "unavailable", wantError: "unavailable",
		},
		{
			name: "Close", stream: &fakeClientStream{},
			ops: []func(connectrpc.ClientStream) error{connectrpc.ClientStream.Close}, wantErrs: []error{nil},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			mt := startMockTracer(t)
			stream, err := traceFakeClient(context.Background(), bidiSpec, test.stream, WithStreamMessages(false))
			require.NoError(t, err)
			errs := make([]error, 0, len(test.ops))
			for _, op := range test.ops {
				errs = append(errs, op(stream))
			}
			assert.Equal(t, test.wantErrs, errs)
			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)
			assert.Equal(t, test.wantCode, spans[0].Tag(tagConnectErrorCode))
			if test.wantError == "" {
				assert.Nil(t, spans[0].Tag(ext.ErrorMsg))
			} else {
				assert.Contains(t, spans[0].Tag(ext.ErrorMsg), test.wantError)
			}
		})
	}

	// The end of the context stands for an abandoned stream. A Receive that is running then and
	// returns the end of the response shows that the caller has the RPC's result.
	for _, test := range []struct {
		name string
		rpc  testRPC
		// deadline ends the context with a deadline while the Receive waits for it; otherwise the
		// context is canceled while the Receive is running.
		deadline bool
		// receive is what the first Receive returns once the context has ended.
		receive   error
		wantCode  connectrpc.Code
		wantError bool
	}{
		{name: "unary response", rpc: unaryRPC},
		{name: "unary response after the deadline", rpc: unaryRPC, deadline: true},
		{name: "client-streaming response", rpc: clientStreamRPC},
		{name: "end of a server stream", rpc: serverStreamRPC, receive: io.EOF},
		{name: "connect end of a server stream", rpc: serverStreamRPC, receive: connectEOF},
		{name: "end of a server stream after the deadline", rpc: serverStreamRPC, deadline: true, receive: io.EOF},
		{name: "end of a bidi stream", rpc: bidiRPC, receive: io.EOF},
		{name: "server stream fails with the cancellation", rpc: serverStreamRPC, receive: context.Canceled, wantCode: connectrpc.CodeCanceled},
		{
			name: "server stream fails with the deadline", rpc: serverStreamRPC, deadline: true,
			receive: context.DeadlineExceeded, wantCode: connectrpc.CodeDeadlineExceeded, wantError: true,
		},
	} {
		t.Run("the end of the response in flight when the context ends/"+test.name, func(t *testing.T) {
			// The fake clock only reaches the deadline once every goroutine of the bubble waits, so the
			// Receive is running then, however late the call's goroutine gets to it.
			synctest.Test(t, func(t *testing.T) {
				mt := startMockTracer(t)
				ctx, cancel := context.WithCancel(context.Background())
				if test.deadline {
					ctx, cancel = context.WithTimeout(context.Background(), 10*time.Millisecond)
				}
				defer cancel()
				receiving, release := make(chan struct{}), make(chan struct{})
				stream := &fakeClientStream{receive: func() error {
					close(receiving)
					if test.deadline {
						<-ctx.Done()
					} else {
						<-release
					}
					return test.receive
				}}
				client := connectrpc.NewClient(fakeTransport(fakeClientFunc(stream, connectrpc.ProtocolNameConnect, fakePeerAddr)), NewClientInterceptor())
				called := make(chan error, 1)
				go func() {
					_, err := test.rpc.call(ctx, client, "hello")
					called <- err
				}()
				if !test.deadline {
					<-receiving
					// Returns once the context watcher has started.
					cancel()
					close(release)
				}
				var err error
				requireReturns(t, "the call", func() { err = <-called })
				if test.wantCode == 0 {
					require.True(t, err == nil || errors.Is(err, io.EOF), "%v", err)
				}

				// The context watcher may finish the call span after the call returns: a unary call span
				// waits for Close, and the watcher can claim its finish between the Receive and Close.
				synctest.Wait()
				spans := mt.FinishedSpans()
				clients := spansNamed(spans, operationClient)
				require.Len(t, clients, 1)
				assertStatus(t, connectTransport, clients[0], test.wantCode)
				assert.Equal(t, test.wantError, clients[0].Tag(ext.ErrorMsg) != nil, "error: %v", clients[0].Tag(ext.ErrorMsg))
				if test.wantCode == 0 {
					for _, span := range spansNamed(spans, operationMessage) {
						assert.Nil(t, span.Tag(ext.ErrorMsg), "message span")
					}
				}
			})
		})
	}

	// A Receive that Close interrupts drops its error, but one that was running when the context
	// ended then returned neither the end of the stream nor the RPC's only response: the end of the
	// context is recorded. A single-response stream's response is still the RPC's result, and Close
	// alone abandons the stream.
	torn := connectrpc.NewError(connectrpc.CodeInternal, "protocol error: incomplete envelope: http2: response body closed")
	deadlineErr := connectrpc.NewError(connectrpc.CodeDeadlineExceeded, context.DeadlineExceeded.Error()).WithCause(context.DeadlineExceeded)
	for _, spec := range []connectrpc.Spec{unarySpec, clientStreamSpec, serverStreamSpec, bidiSpec} {
		singleResponse := spec.StreamType == connectrpc.StreamTypeUnary || spec.StreamType == connectrpc.StreamTypeClient
		for _, test := range []struct {
			name string
			// deadline ends the context with its deadline, and cancel cancels it, before Close.
			deadline, cancel bool
			// receive is what the Receive returns once Close has been called.
			receive error
			// recorded is set if the call span records the end of the context.
			recorded bool
		}{
			{name: "deadline then teardown", deadline: true, receive: torn, recorded: true},
			{name: "deadline then its error", deadline: true, receive: deadlineErr, recorded: true},
			{name: "cancellation then teardown", cancel: true, receive: torn, recorded: true},
			{name: "deadline then a message", deadline: true, recorded: !singleResponse},
			{name: "teardown", receive: torn},
		} {
			t.Run("close interrupts a receive/"+spec.StreamType.String()+"/"+test.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					mt := startMockTracer(t)
					ctx, cancel := context.WithTimeout(context.Background(), time.Second)
					defer cancel()
					closed := make(chan struct{})
					stream, err := traceFakeClient(ctx, spec, &fakeClientStream{
						receive: func() error {
							<-closed
							return test.receive
						},
						close: func() error {
							close(closed)
							return nil
						},
					})
					require.NoError(t, err)
					received := make(chan error, 1)
					go func() { received <- stream.Receive(&wrapperspb.StringValue{}) }()
					// The Receive waits for Close.
					synctest.Wait()
					switch {
					case test.deadline:
						<-ctx.Done()
					case test.cancel:
						cancel()
					}
					// The context watcher has run.
					synctest.Wait()
					require.NoError(t, stream.Close())
					assert.Equal(t, test.receive, <-received)

					spans := mt.FinishedSpans()
					clients := spansNamed(spans, operationClient)
					require.Len(t, clients, 1)
					var wantCode connectrpc.Code
					switch {
					case !test.recorded:
					case test.deadline:
						wantCode = connectrpc.CodeDeadlineExceeded
					default:
						wantCode = connectrpc.CodeCanceled
					}
					assertStatus(t, connectTransport, clients[0], wantCode)
					// A cancellation is not an error.
					assert.Equal(t, wantCode == connectrpc.CodeDeadlineExceeded, clients[0].Tag(ext.ErrorMsg) != nil, "error: %v", clients[0].Tag(ext.ErrorMsg))
					for _, span := range spansNamed(spans, operationMessage) {
						assert.Nil(t, span.Tag(ext.ErrorMsg), "message span")
					}
				})
			})
		}
	}

	// A later call that reuses the CallInfo resets it, and its transport fills it in again.
	t.Run("reads the CallInfo once, when the stream opens", func(t *testing.T) {
		mt := startMockTracer(t)
		ctx, info := connectrpc.NewClientContext(context.Background())
		stream, err := traceFakeClient(ctx, bidiSpec, &fakeClientStream{receive: returns(nil)})
		require.NoError(t, err)
		info.Spec, info.Protocol, info.PeerAddr = unarySpec, connectrpc.ProtocolNameGRPC, "10.0.0.1:443"
		sendHello(stream)
		require.NoError(t, stream.Receive(&wrapperspb.StringValue{}))
		require.NoError(t, stream.CloseSend())
		require.NoError(t, stream.Close())

		spans := mt.FinishedSpans()
		require.Len(t, spansNamed(spans, operationClient), 1)
		require.Len(t, spansNamed(spans, operationMessage), 2)
		for _, span := range spans {
			name := span.OperationName()
			assert.Equal(t, bidiProcedure, span.Tag(ext.ResourceName), name)
			assert.Equal(t, methodKindBidiStream, span.Tag(tagMethodKind), name)
			assert.Equal(t, ext.RPCSystemConnectRPC, span.Tag(ext.RPCSystem), name)
			assert.Nil(t, span.Tag(ext.GRPCFullMethod), name)
			assert.Equal(t, "localhost", span.Tag(ext.NetworkDestinationName), name)
			assert.EqualValues(t, 8080, span.Tag(ext.NetworkDestinationPort), name)
			assert.Nil(t, span.Tag(ext.NetworkDestinationIP), name)
		}
	})
}

// TestStreamingClientTerminalError checks which operations of single-request and single-response
// streams end them, and which error the call span records.
func TestStreamingClientTerminalError(t *testing.T) {
	nope := connectrpc.NewError(connectrpc.CodeNotFound, "nope")
	unavailable := connectrpc.NewError(connectrpc.CodeUnavailable, "unavailable")
	// codedEOF is an error with a code that matches io.EOF, as a transport or an interceptor within
	// the tracing one may return when the server has already ended the call.
	codedEOF := connectrpc.NewError(connectrpc.CodeInternal, "stream ended").WithCause(io.EOF)
	// A client stream's caller decides what a write error means. connect v2.1.0 and later document
	// any error that matches io.EOF under errors.Is as the end of the call that Receive reports.
	codedEOFCode, codedEOFError := any("internal"), "stream ended"
	if connectV21OrLater {
		codedEOFCode, codedEOFError = "not_found", "nope"
	}
	for _, test := range []struct {
		name   string
		spec   connectrpc.Spec
		stream *fakeClientStream
		run    func(*clientStream)
		// abandoned is set when the caller of a unary or server-streaming RPC abandons the stream
		// after any failed write, as connect.Client does in connect v2.0.2 and earlier (see
		// abandonsAfterSendEOF), whatever the connect version under test.
		abandoned bool
		wantCode  any
		// wantError is a substring of the recorded error; empty if none may be recorded.
		wantError string
	}{
		{
			name: "server stream: Send EOF ends an abandoned stream", spec: serverStreamSpec, abandoned: true,
			stream:   &fakeClientStream{send: returns(io.EOF)},
			run:      func(c *clientStream) { sendHello(c) },
			wantCode: "unknown", wantError: "EOF",
		},
		{
			name: "server stream: SendHeaders EOF ends an abandoned stream", spec: serverStreamSpec, abandoned: true,
			stream:   &fakeClientStream{sendHeaders: returns(io.EOF)},
			run:      func(c *clientStream) { _ = c.SendHeaders() },
			wantCode: "unknown", wantError: "EOF",
		},
		{
			name: "unary: Send EOF ends an abandoned stream", spec: unarySpec, abandoned: true,
			stream:   &fakeClientStream{send: returns(io.EOF)},
			run:      func(c *clientStream) { sendHello(c) },
			wantCode: "unknown", wantError: "EOF",
		},
		{
			name: "unary: SendHeaders EOF ends an abandoned stream", spec: unarySpec, abandoned: true,
			stream:   &fakeClientStream{sendHeaders: returns(io.EOF)},
			run:      func(c *clientStream) { _ = c.SendHeaders() },
			wantCode: "unknown", wantError: "EOF",
		},
		// A caller that keeps the stream gets the server's verdict, or the end of the stream, from
		// Receive.
		{
			name: "server stream: Send EOF defers to Receive", spec: serverStreamSpec,
			stream: &fakeClientStream{send: returns(io.EOF), receive: returns(nope)},
			run: func(c *clientStream) {
				sendHello(c)
				_ = c.CloseSend()
				_ = c.Receive(nil)
			},
			wantCode: "not_found", wantError: "nope",
		},
		{
			name: "server stream: Send EOF, then the end of the stream", spec: serverStreamSpec,
			stream: &fakeClientStream{send: returns(io.EOF)},
			run: func(c *clientStream) {
				sendHello(c)
				_ = c.CloseSend()
				_ = c.Receive(nil)
			},
		},
		{
			name: "server stream: SendHeaders EOF defers to Receive", spec: serverStreamSpec,
			stream: &fakeClientStream{sendHeaders: returns(io.EOF), receive: returns(nope)},
			run: func(c *clientStream) {
				_ = c.SendHeaders()
				_ = c.Receive(nil)
			},
			wantCode: "not_found", wantError: "nope",
		},
		{
			name: "unary: Send EOF defers to Receive", spec: unarySpec,
			stream: &fakeClientStream{send: returns(io.EOF), receive: returns(nope)},
			run: func(c *clientStream) {
				sendHello(c)
				_ = c.CloseSend()
				_ = c.Receive(nil)
			},
			wantCode: "not_found", wantError: "nope",
		},
		// connect.Client keeps the stream after any error that matches io.EOF under errors.Is.
		{
			name: "unary: a coded Send EOF defers to Receive", spec: unarySpec,
			stream: &fakeClientStream{send: returns(codedEOF), receive: returns(nope)},
			run: func(c *clientStream) {
				sendHello(c)
				_ = c.CloseSend()
				_ = c.Receive(nil)
			},
			wantCode: "not_found", wantError: "nope",
		},
		{
			name: "server stream: a coded Send EOF defers to Receive", spec: serverStreamSpec,
			stream: &fakeClientStream{send: returns(codedEOF), receive: returns(nope)},
			run: func(c *clientStream) {
				sendHello(c)
				_ = c.CloseSend()
				_ = c.Receive(nil)
			},
			wantCode: "not_found", wantError: "nope",
		},
		{
			name: "server stream: a coded SendHeaders EOF defers to Receive", spec: serverStreamSpec,
			stream: &fakeClientStream{sendHeaders: returns(codedEOF), receive: returns(nope)},
			run: func(c *clientStream) {
				_ = c.SendHeaders()
				_ = c.Receive(nil)
			},
			wantCode: "not_found", wantError: "nope",
		},
		{
			name: "unary: a coded Send EOF ends an abandoned stream", spec: unarySpec, abandoned: true,
			stream:   &fakeClientStream{send: returns(codedEOF)},
			run:      func(c *clientStream) { sendHello(c) },
			wantCode: "internal", wantError: "stream ended",
		},
		{
			name: "unary: Send EOF, then a response", spec: unarySpec,
			stream: &fakeClientStream{send: returns(io.EOF), receive: returns(nil)},
			run: func(c *clientStream) {
				sendHello(c)
				_ = c.CloseSend()
				_ = c.Receive(nil)
				_ = c.Close()
			},
		},
		// Other write errors end the stream of a unary or server-streaming RPC.
		{
			name: "server stream: SendHeaders error ends the stream", spec: serverStreamSpec,
			stream:   &fakeClientStream{sendHeaders: returns(unavailable)},
			run:      func(c *clientStream) { _ = c.SendHeaders() },
			wantCode: "unavailable", wantError: "unavailable",
		},
		{
			name: "unary: SendHeaders error ends the stream", spec: unarySpec,
			stream:   &fakeClientStream{sendHeaders: returns(unavailable)},
			run:      func(c *clientStream) { _ = c.SendHeaders() },
			wantCode: "unavailable", wantError: "unavailable",
		},
		{
			name: "server stream: CloseSend EOF ends the stream", spec: serverStreamSpec,
			stream:   &fakeClientStream{closeSend: returns(io.EOF)},
			run:      func(c *clientStream) { _ = c.CloseSend() },
			wantCode: "unknown", wantError: "EOF",
		},
		{
			name: "server stream: Receive EOF is the end of the stream", spec: serverStreamSpec,
			stream: &fakeClientStream{},
			run: func(c *clientStream) {
				sendHello(c)
				_ = c.CloseSend()
				_ = c.Receive(nil)
			},
		},
		// The first Receive of a unary or client-streaming RPC reads its only response.
		{
			name: "client stream: first Receive ends the stream", spec: clientStreamSpec,
			stream: &fakeClientStream{receive: returns(nil)},
			run:    func(c *clientStream) { _ = c.Receive(nil) },
		},
		{
			name: "client stream: first Receive EOF is an error", spec: clientStreamSpec,
			stream:   &fakeClientStream{},
			run:      func(c *clientStream) { _ = c.Receive(nil) },
			wantCode: "unknown", wantError: "EOF",
		},
		{
			name: "client stream: Send EOF defers to the first Receive", spec: clientStreamSpec,
			stream: &fakeClientStream{send: returns(io.EOF), receive: returns(nope)},
			run: func(c *clientStream) {
				sendHello(c)
				_ = c.Receive(nil)
			},
			wantCode: "not_found", wantError: "nope",
		},
		{
			name: "client stream: SendHeaders EOF defers to the first Receive", spec: clientStreamSpec,
			stream: &fakeClientStream{sendHeaders: returns(io.EOF), receive: returns(nope)},
			run: func(c *clientStream) {
				_ = c.SendHeaders()
				_ = c.Receive(nil)
			},
			wantCode: "not_found", wantError: "nope",
		},
		{
			name: "client stream: a coded Send EOF", spec: clientStreamSpec,
			stream: &fakeClientStream{send: returns(codedEOF), receive: returns(nope)},
			run: func(c *clientStream) {
				sendHello(c)
				_ = c.Receive(nil)
			},
			wantCode: codedEOFCode, wantError: codedEOFError,
		},
		{
			name: "client stream: SendHeaders error ends the stream", spec: clientStreamSpec,
			stream:   &fakeClientStream{sendHeaders: returns(unavailable)},
			run:      func(c *clientStream) { _ = c.SendHeaders() },
			wantCode: "unavailable", wantError: "unavailable",
		},
		{
			name: "unary: first Receive EOF is an error", spec: unarySpec,
			stream: &fakeClientStream{},
			run: func(c *clientStream) {
				sendHello(c)
				_ = c.CloseSend()
				_ = c.Receive(nil)
			},
			wantCode: "unknown", wantError: "EOF",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			mt := startMockTracer(t)
			c := newTestClientStream(newConfig(WithStreamMessages(false)), test.spec, test.stream, tracer.StartSpan(operationClient))
			c.sendEOFEnds = test.abandoned
			require.NotPanics(t, func() { test.run(c) })
			require.Len(t, mt.FinishedSpans(), 1)
			finished := mt.FinishedSpans()[0]
			assert.Equal(t, test.wantCode, finished.Tag(tagConnectErrorCode))
			if test.wantError == "" {
				assert.Nil(t, finished.Tag(ext.ErrorMsg))
			} else {
				assert.Contains(t, finished.Tag(ext.ErrorMsg), test.wantError)
			}
		})
	}

	// The message span of a server stream's Send records io.EOF only when it is the call's error.
	for _, abandoned := range []bool{true, false} {
		t.Run(fmt.Sprint("server stream: Send EOF message span/abandoned=", abandoned), func(t *testing.T) {
			mt := startMockTracer(t)
			c := newTestClientStream(newConfig(), serverStreamSpec, &fakeClientStream{send: returns(io.EOF)}, tracer.StartSpan(operationClient))
			c.sendEOFEnds = abandoned
			sendHello(c)
			if !abandoned {
				_ = c.CloseSend()
				_ = c.Receive(nil)
			}
			spans := mt.FinishedSpans()
			require.Len(t, spansNamed(spans, operationClient), 1)
			messages := spansNamed(spans, operationMessage)
			require.NotEmpty(t, messages)
			for _, span := range append(messages, spansNamed(spans, operationClient)...) {
				if abandoned {
					assert.Contains(t, span.Tag(ext.ErrorMsg), "EOF", span.OperationName())
				} else {
					assert.Nil(t, span.Tag(ext.ErrorMsg), span.OperationName())
				}
			}
		})
	}
}

// TestAbandonsAfterSendEOF checks that the probe of connect.Client agrees with the connect version
// under test, and starts no span.
func TestAbandonsAfterSendEOF(t *testing.T) {
	mt := startMockTracer(t)
	for _, streamType := range []connectrpc.StreamType{connectrpc.StreamTypeUnary, connectrpc.StreamTypeServer} {
		assert.Equal(t, !connectV21OrLater, probeSendEOF(streamType), methodKind(streamType))
		assert.Equal(t, !connectV21OrLater, abandonsAfterSendEOF(streamType), methodKind(streamType))
	}
	assert.Empty(t, mt.FinishedSpans())
	assert.Empty(t, mt.OpenSpans())
}

// TestServerEndsCallFirst checks the call span of a unary or server-streaming RPC that the server
// ends before it reads the request. connect v2.0.2 and earlier may then fail the Send with io.EOF,
// which connect.Client returns; later versions return the server's error, or the end of the
// stream, from Receive (connectrpc/connect-go#1047). Either way, the call span records what the
// caller gets.
func TestServerEndsCallFirst(t *testing.T) {
	const unregisteredProcedure = "/test.connect.v2.TestService/Unregistered"
	reject := func(connectrpc.ServerFunc) connectrpc.ServerFunc {
		return func(context.Context, connectrpc.Spec, connectrpc.ServerStream) error {
			return connectrpc.NewError(connectrpc.CodeUnauthenticated, "no credentials")
		}
	}
	registerReturning := func(server *connectrpc.Server) {
		handler := func(context.Context, connectrpc.Spec, connectrpc.ServerStream) error { return nil }
		server.Register(connectrpc.Method{Spec: unarySpec, Handler: handler}, connectrpc.Method{Spec: serverStreamSpec, Handler: handler})
	}
	for _, test := range []struct {
		name string
		rig  rigOptions
		// procedure, if set, replaces the RPC's.
		procedure string
		// wantUnary and wantServer are the codes that a unary and a server-streaming call get over
		// connectinprocess, 0 for the end of the stream, unless connect.Client returns Send's
		// io.EOF.
		wantUnary, wantServer connectrpc.Code
	}{
		{
			name:      "an interceptor rejects the call",
			rig:       rigOptions{serverInterceptors: []connectrpc.ServerInterceptor{reject}},
			wantUnary: connectrpc.CodeUnauthenticated, wantServer: connectrpc.CodeUnauthenticated,
		},
		{
			name: "an unregistered procedure", procedure: unregisteredProcedure,
			wantUnary: connectrpc.CodeUnimplemented, wantServer: connectrpc.CodeUnimplemented,
		},
		// A unary call without a response fails.
		{name: "the handler returns", rig: rigOptions{register: registerReturning}, wantUnary: connectrpc.CodeUnimplemented},
	} {
		for _, spec := range []connectrpc.Spec{unarySpec, serverStreamSpec} {
			if test.procedure != "" {
				spec.Procedure = test.procedure
			}
			for _, transport := range testTransports {
				t.Run(test.name+"/"+methodKind(spec.StreamType)+"/"+transport.name, func(t *testing.T) {
					mt := startMockTracer(t)
					client := newTestRig(t, transport, test.rig).client(NewClientInterceptor())
					var err error
					want := test.wantUnary
					if spec.StreamType == connectrpc.StreamTypeUnary {
						err = client.CallUnary(context.Background(), spec, wrapperspb.String("hello"), &wrapperspb.StringValue{})
					} else {
						want = test.wantServer
						var stream connectrpc.ClientStream
						if stream, err = client.CallServerStream(context.Background(), spec, wrapperspb.String("hello")); err == nil {
							for err == nil {
								err = stream.Receive(&wrapperspb.StringValue{})
							}
							if errors.Is(err, io.EOF) {
								err = nil
							}
							_ = stream.Close()
						}
						if !connectV21OrLater {
							// Send's io.EOF.
							want = connectrpc.CodeUnknown
						}
					}
					if transport.inProcess {
						if want == 0 {
							require.NoError(t, err)
						} else {
							require.Equal(t, want, connectrpc.CodeOf(err), "%v", err)
						}
					}

					spans := mt.FinishedSpans()
					clients := spansNamed(spans, operationClient)
					require.Len(t, clients, 1)
					var failedMessages int
					for _, span := range spansNamed(spans, operationMessage) {
						if span.Tag(ext.ErrorMsg) != nil {
							failedMessages++
						}
					}
					if err == nil {
						assert.Nil(t, clients[0].Tag(ext.ErrorMsg))
						assertStatus(t, transport, clients[0], 0)
						assert.Zero(t, failedMessages)
					} else {
						assert.Equal(t, err.Error(), clients[0].Tag(ext.ErrorMsg))
						assertStatus(t, transport, clients[0], connectrpc.CodeOf(err))
						if spec.StreamType == connectrpc.StreamTypeServer {
							assert.Equal(t, 1, failedMessages, "the Send or the Receive that returned the call's error")
						}
					}
				})
			}
		}
	}
}

func TestStreamingClientErrorCheckReentry(t *testing.T) {
	boom := connectrpc.NewError(connectrpc.CodeInternal, "boom")
	for _, test := range []struct {
		name   string
		spec   connectrpc.Spec
		stream *fakeClientStream
		// expired makes the stream's context done from the start, so the watcher ends it.
		expired bool
		run     func(connectrpc.ClientStream)
	}{
		{
			name: "terminal Receive", spec: bidiSpec, stream: &fakeClientStream{receive: returns(boom)},
			run: func(stream connectrpc.ClientStream) { _ = stream.Receive(nil) },
		},
		{
			name: "first Receive of a client stream", spec: clientStreamSpec, stream: &fakeClientStream{receive: returns(boom)},
			run: func(stream connectrpc.ClientStream) { _ = stream.Receive(nil) },
		},
		{name: "terminal Send", spec: bidiSpec, stream: &fakeClientStream{send: returns(boom)}, run: sendHello},
		{name: "context watcher", spec: bidiSpec, stream: &fakeClientStream{}, expired: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			mt := startMockTracer(t)
			var stream connectrpc.ClientStream
			ready, reentered := make(chan struct{}), make(chan struct{})
			var once sync.Once
			errCheck := WithErrorCheck(func(string, error) bool {
				<-ready
				_ = stream.Close()
				once.Do(func() { close(reentered) })
				return true
			})
			ctx := context.Background()
			if test.expired {
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, time.Unix(0, 0))
				defer cancel()
			}
			var err error
			stream, err = traceFakeClient(ctx, test.spec, test.stream, WithStreamMessages(false), errCheck)
			require.NoError(t, err)
			close(ready)
			if test.run != nil {
				go test.run(stream)
			}
			select {
			case <-reentered:
			case <-time.After(5 * time.Second):
				t.Fatal("the error check reentering the stream deadlocked")
			}
			require.Eventually(t, func() bool { return len(mt.FinishedSpans()) == 1 }, 5*time.Second, time.Millisecond)
			assert.NotNil(t, mt.FinishedSpans()[0].Tag(ext.ErrorMsg))
		})
	}
}

// TestStreamingClientPanics checks that a panic finishes every span with an error and is
// re-raised unchanged.
func TestStreamingClientPanics(t *testing.T) {
	errorPanics := &derefError{}
	connectEOF := connectrpc.NewError(connectrpc.CodeUnknown, io.EOF.Error()).WithCause(io.EOF)
	receive := func(stream connectrpc.ClientStream) { _ = stream.Receive(nil) }
	for _, test := range []struct {
		name string
		spec connectrpc.Spec // bidiSpec if zero
		opts func() []Option
		// openPanic, if set, is called by the transport, which panics with wantPanic instead of
		// opening stream. wantSystem is then the expected rpc.system, and without one the call span
		// has none of the protocol's tags; otherwise it is Connect's.
		openPanic  func(*connectrpc.CallInfo)
		wantSystem any
		stream     *fakeClientStream
		op         func(connectrpc.ClientStream)
		wantPanic  any
		// panicNil runs the case with GODEBUG=panicnil=1, with which recover reports a panic(nil),
		// such as the one wantPanic then stands for, as no panic.
		panicNil  bool
		wantSpans int
	}{
		{name: "opening the stream", openPanic: func(*connectrpc.CallInfo) {}, wantPanic: "open panic", wantSpans: 1},
		{
			name: "opening the stream with an error that panics when unwrapped", openPanic: func(*connectrpc.CallInfo) {},
			wantPanic: wrappedDerefError, wantSpans: 1,
		},
		{
			name: "opening the stream after the transport reported the protocol", wantPanic: "open panic", wantSpans: 1,
			openPanic:  func(info *connectrpc.CallInfo) { info.Spec, info.Protocol = bidiSpec, connectrpc.ProtocolNameGRPC },
			wantSystem: ext.RPCSystemGRPC,
		},
		{
			name: "SendHeaders", stream: &fakeClientStream{sendHeaders: panics("send headers panic")},
			op: func(stream connectrpc.ClientStream) { _ = stream.SendHeaders() }, wantPanic: "send headers panic", wantSpans: 1,
		},
		{name: "Send", stream: &fakeClientStream{send: panics("send panic")}, op: sendHello, wantPanic: "send panic", wantSpans: 2},
		{
			name: "Receive", stream: &fakeClientStream{receive: panics("receive panic")},
			op: func(stream connectrpc.ClientStream) { _ = stream.Receive(nil) }, wantPanic: "receive panic", wantSpans: 2,
		},
		{
			name: "Receive with an error that panics when unwrapped", stream: &fakeClientStream{receive: panics(wrappedDerefError)},
			op: func(stream connectrpc.ClientStream) { _ = stream.Receive(nil) }, wantPanic: wrappedDerefError, wantSpans: 2,
		},
		{
			name: "Send with an error that panics when unwrapped", stream: &fakeClientStream{send: panics(wrappedDerefError)},
			op: sendHello, wantPanic: wrappedDerefError, wantSpans: 2,
		},
		{
			name: "Receive with io.EOF", opts: func() []Option { return []Option{WithStreamMessages(false)} },
			stream: &fakeClientStream{receive: panics(io.EOF)},
			op:     func(stream connectrpc.ClientStream) { _ = stream.Receive(nil) }, wantPanic: io.EOF, wantSpans: 1,
		},
		// A write that returns connect's end-of-stream signal doesn't end a stream with several
		// requests, but a panic with it does.
		{
			name: "SendHeaders with io.EOF", stream: &fakeClientStream{sendHeaders: panics(io.EOF)},
			op: func(stream connectrpc.ClientStream) { _ = stream.SendHeaders() }, wantPanic: io.EOF, wantSpans: 1,
		},
		{name: "Send with io.EOF", stream: &fakeClientStream{send: panics(io.EOF)}, op: sendHello, wantPanic: io.EOF, wantSpans: 2},
		{
			name: "client-streaming Send with io.EOF", spec: clientStreamSpec, stream: &fakeClientStream{send: panics(io.EOF)},
			op: sendHello, wantPanic: io.EOF, wantSpans: 2,
		},
		{name: "Send with connect's io.EOF", stream: &fakeClientStream{send: panics(connectEOF)}, op: sendHello, wantPanic: connectEOF, wantSpans: 2},
		{
			name: "CloseSend", stream: &fakeClientStream{closeSend: panics("close send panic")},
			op: func(stream connectrpc.ClientStream) { _ = stream.CloseSend() }, wantPanic: "close send panic", wantSpans: 1,
		},
		{
			name: "Close", stream: &fakeClientStream{close: panics("close panic")},
			op: func(stream connectrpc.ClientStream) { _ = stream.Close() }, wantPanic: "close panic", wantSpans: 1,
		},
		{
			name: "unary Send", spec: unarySpec, stream: &fakeClientStream{send: panics("unary send panic")},
			op: sendHello, wantPanic: "unary send panic", wantSpans: 1,
		},
		{
			name: "unary Receive", spec: unarySpec, stream: &fakeClientStream{receive: panics("unary receive panic")},
			op: func(stream connectrpc.ClientStream) { _ = stream.Receive(nil) }, wantPanic: "unary receive panic", wantSpans: 1,
		},
		{
			// The option runs for the call span first, then panics for the message span.
			name: "starting a message span", stream: &fakeClientStream{}, op: sendHello, wantPanic: "span option panic", wantSpans: 1,
			opts: func() []Option {
				var calls int
				return []Option{WithSpanOptions(func(*tracer.StartSpanConfig) {
					if calls++; calls > 1 {
						panic("span option panic")
					}
				})}
			},
		},
		{
			name: "error check", op: sendHello, wantPanic: "errCheck panic", wantSpans: 2,
			opts:   func() []Option { return []Option{WithErrorCheck(func(string, error) bool { panic("errCheck panic") })} },
			stream: &fakeClientStream{send: returns(connectrpc.NewError(connectrpc.CodeInternal, "eof").WithCause(io.EOF))},
		},
		{
			name: "opening the stream with an error whose Error method panics", openPanic: func(*connectrpc.CallInfo) {},
			wantPanic: errorPanics, wantSpans: 1,
		},
		{name: "Receive with an error whose Error method panics", stream: &fakeClientStream{receive: panics(errorPanics)}, op: receive, wantPanic: errorPanics, wantSpans: 2},
		{name: "opening the stream with nil", openPanic: func(*connectrpc.CallInfo) {}, panicNil: true, wantSpans: 1},
		{name: "Receive with nil", stream: &fakeClientStream{receive: panics(nil)}, op: receive, panicNil: true, wantSpans: 2},
		{
			name: "error check with nil", op: sendHello, panicNil: true, wantSpans: 2,
			opts: func() []Option {
				return []Option{WithErrorCheck(func(string, error) bool { panicWith(nil); return true })}
			},
			stream: &fakeClientStream{send: returns(connectrpc.NewError(connectrpc.CodeInternal, "eof").WithCause(io.EOF))},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.panicNil && !runsWithPanicNil(t) {
				return
			}
			mt := startMockTracer(t)
			var opts []Option
			if test.opts != nil {
				opts = test.opts()
			}
			spec := test.spec
			if spec.Procedure == "" {
				spec = bidiSpec
			}
			open := NewClientInterceptor(opts...)(func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
				if test.openPanic != nil {
					info, _ := connectrpc.CallInfoForClientContext(ctx)
					test.openPanic(info)
					panic(test.wantPanic)
				}
				return fakeClientFunc(test.stream, connectrpc.ProtocolNameConnect, fakePeerAddr)(ctx, spec)
			})
			assert.PanicsWithValue(t, test.wantPanic, func() {
				stream, err := open(context.Background(), spec)
				require.NoError(t, err)
				test.op(stream)
			})
			spans := mt.FinishedSpans()
			require.Len(t, spans, test.wantSpans)
			for _, span := range spans {
				assert.NotNil(t, span.Tag(ext.ErrorMsg), span.OperationName())
			}
			calls := spansNamed(spans, operationClient)
			require.Len(t, calls, 1)
			wantSystem := any(ext.RPCSystemConnectRPC)
			if test.openPanic != nil {
				wantSystem = test.wantSystem
			}
			assert.Equal(t, wantSystem, calls[0].Tag(ext.RPCSystem))
			if wantSystem == nil {
				assert.Nil(t, calls[0].Tag(tagConnectErrorCode))
				assert.Nil(t, calls[0].Tag(tagGRPCStatusCode))
			}
		})
	}
}

// TestClientOpenGoexit checks that the call span finishes without an error when the code that opens
// the stream calls runtime.Goexit, as t.FailNow does in a test interceptor or fake transport.
func TestClientOpenGoexit(t *testing.T) {
	for _, test := range []struct {
		name string
		// afterOpen calls runtime.Goexit once the transport has opened the stream, which tags the call
		// span with the transport's protocol.
		afterOpen bool
		// panicNil runs the case with GODEBUG=panicnil=1, with which recover reports runtime.Goexit and
		// a panic(nil) alike.
		panicNil bool
	}{
		{name: "before the transport"},
		{name: "after the transport", afterOpen: true},
		{name: "with panicnil", afterOpen: true, panicNil: true},
	} {
		for _, rpc := range testRPCs {
			t.Run(test.name+"/"+rpc.name, func(t *testing.T) {
				if test.panicNil && !runsWithPanicNil(t) {
					return
				}
				mt := startMockTracer(t)
				goexit := func(next connectrpc.ClientFunc) connectrpc.ClientFunc {
					return func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
						if test.afterOpen {
							if _, err := next(ctx, spec); err != nil {
								return nil, err
							}
						}
						runtime.Goexit()
						return nil, nil
					}
				}
				transport := fakeTransport(fakeClientFunc(&fakeClientStream{}, connectrpc.ProtocolNameGRPC, fakePeerAddr))
				client := connectrpc.NewClient(transport, NewClientInterceptor(), goexit)
				o := outcomeOf(t, func() { _, _ = rpc.call(context.Background(), client, "hello") })
				assert.Equal(t, callOutcome{goexit: true}, o)

				assert.Empty(t, mt.OpenSpans())
				spans := mt.FinishedSpans()
				require.Len(t, spans, 1)
				span := spans[0]
				assert.Equal(t, operationClient, span.OperationName())
				assert.Equal(t, rpc.kind, span.Tag(tagMethodKind))
				assert.Nil(t, span.Tag(ext.ErrorMsg))
				if test.afterOpen {
					assert.Equal(t, ext.RPCSystemGRPC, span.Tag(ext.RPCSystem))
					assert.EqualValues(t, connectrpc.Code(0), span.Tag(tagGRPCStatusCode))
				} else {
					assert.Nil(t, span.Tag(ext.RPCSystem))
				}
			})
		}
	}
}

// TestClientRequestGoexit checks that the call span finishes without an error when the Send or
// CloseSend that connect.Client runs before it hands the stream over calls runtime.Goexit, as
// t.FailNow does in a test interceptor or fake transport. CallUnary closes the stream as the
// goroutine exits, but CallServerStream neither closes it nor returns it, and the context of the
// call never ends.
func TestClientRequestGoexit(t *testing.T) {
	goexit := func() error {
		runtime.Goexit()
		return nil
	}
	for _, op := range []struct {
		name   string
		stream *fakeClientStream
	}{
		{name: "Send", stream: &fakeClientStream{send: goexit}},
		{name: "CloseSend", stream: &fakeClientStream{closeSend: goexit}},
	} {
		for _, rpc := range []struct {
			name, kind string
			call       func(client *connectrpc.Client)
		}{
			{name: "unary", kind: methodKindUnary, call: func(client *connectrpc.Client) {
				_ = client.CallUnary(context.Background(), unarySpec, wrapperspb.String("hello"), new(wrapperspb.StringValue))
			}},
			{name: "server stream", kind: methodKindServerStream, call: func(client *connectrpc.Client) {
				_, _ = client.CallServerStream(context.Background(), serverStreamSpec, wrapperspb.String("hello"))
			}},
		} {
			for _, panicNil := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/panicnil=%v", rpc.name, op.name, panicNil), func(t *testing.T) {
					if panicNil && !runsWithPanicNil(t) {
						return
					}
					mt := startMockTracer(t)
					transport := fakeTransport(fakeClientFunc(op.stream, connectrpc.ProtocolNameConnect, fakePeerAddr))
					client := connectrpc.NewClient(transport, NewClientInterceptor())
					assert.Equal(t, callOutcome{goexit: true}, outcomeOf(t, func() { rpc.call(client) }))

					assert.Empty(t, mt.OpenSpans())
					clients := spansNamed(mt.FinishedSpans(), operationClient)
					require.Len(t, clients, 1)
					assert.Equal(t, rpc.kind, clients[0].Tag(tagMethodKind))
					assert.Nil(t, clients[0].Tag(ext.ErrorMsg))
				})
			}
		}
	}
}

// TestClientResponseGoexit checks that the Receive of the response of a unary or client-streaming
// RPC gives no verdict when it calls runtime.Goexit, as t.FailNow does in a fake transport: it read
// no response, so the call span records what ends the stream afterwards, the end of the context
// while it ran or the error of Close, which CallUnary calls as the goroutine exits.
func TestClientResponseGoexit(t *testing.T) {
	closeFailed := connectrpc.NewError(connectrpc.CodeUnavailable, "close failed")
	for _, test := range []struct {
		name string
		// expire makes the context's deadline expire while Receive runs.
		expire    bool
		close     func() error
		wantCode  connectrpc.Code
		wantError string
	}{
		{name: "deadline expires during Receive", expire: true, wantCode: connectrpc.CodeDeadlineExceeded, wantError: "deadline"},
		{name: "Close fails", close: returns(closeFailed), wantCode: connectrpc.CodeUnavailable, wantError: "close failed"},
	} {
		for _, rpc := range []struct {
			name, kind string
			// call makes the RPC: its Receive calls runtime.Goexit. It returns the stream that the
			// caller still has to close, if any.
			call func(t *testing.T, ctx context.Context, client *connectrpc.Client) connectrpc.ClientStream
		}{
			{name: "unary", kind: methodKindUnary, call: func(t *testing.T, ctx context.Context, client *connectrpc.Client) connectrpc.ClientStream {
				assert.Equal(t, callOutcome{goexit: true}, outcomeOf(t, func() {
					_ = client.CallUnary(ctx, unarySpec, wrapperspb.String("hello"), new(wrapperspb.StringValue))
				}))
				return nil
			}},
			{name: "client stream", kind: methodKindClientStream, call: func(t *testing.T, ctx context.Context, client *connectrpc.Client) connectrpc.ClientStream {
				stream, err := client.CallClientStream(ctx, clientStreamSpec)
				require.NoError(t, err)
				require.NoError(t, stream.CloseSend())
				assert.Equal(t, callOutcome{goexit: true}, outcomeOf(t, func() { _ = stream.Receive(new(wrapperspb.StringValue)) }))
				return stream
			}},
		} {
			t.Run(test.name+"/"+rpc.name, func(t *testing.T) {
				mt := startMockTracer(t)
				ctx, cancel := context.WithCancel(context.Background())
				if test.expire {
					ctx, cancel = context.WithTimeout(context.Background(), 10*time.Millisecond)
				}
				defer cancel()
				fake := &fakeClientStream{close: test.close, receive: func() error {
					if test.expire {
						<-ctx.Done()
					}
					runtime.Goexit()
					return nil
				}}
				client := connectrpc.NewClient(fakeTransport(fakeClientFunc(fake, connectrpc.ProtocolNameConnect, fakePeerAddr)), NewClientInterceptor())
				if stream := rpc.call(t, ctx, client); stream != nil {
					err := stream.Close()
					if test.close != nil {
						assert.ErrorIs(t, err, closeFailed)
					}
				}

				// The context watcher may finish the call span on its own goroutine.
				require.Eventually(t, func() bool { return len(spansNamed(mt.FinishedSpans(), operationClient)) > 0 }, 5*time.Second, time.Millisecond)
				clients := spansNamed(mt.FinishedSpans(), operationClient)
				require.Len(t, clients, 1)
				assert.Empty(t, mt.OpenSpans())
				assert.Equal(t, rpc.kind, clients[0].Tag(tagMethodKind))
				assert.Equal(t, test.wantCode.String(), clients[0].Tag(tagConnectErrorCode))
				assert.Contains(t, clients[0].Tag(ext.ErrorMsg), test.wantError)
			})
		}
	}
}

// resettingListener tracks the connections that it accepts, so that a test can reset them.
type resettingListener struct {
	net.Listener
	mu    sync.Mutex
	conns []net.Conn
}

func (l *resettingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err == nil {
		l.mu.Lock()
		l.conns = append(l.conns, conn)
		l.mu.Unlock()
	}
	return conn, err
}

// reset closes the accepted connections with a TCP RST.
func (l *resettingListener) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, conn := range l.conns {
		if tcp, ok := conn.(*net.TCPConn); ok {
			_ = tcp.SetLinger(0)
		}
		_ = conn.Close()
	}
	l.conns = nil
}

// TestStreamingClientConnectionReset checks that a client span records the failure of a call whose
// connection the server resets: connect v2.0.2 and earlier report it as CodeCanceled, although the
// caller didn't cancel the call, and later versions as CodeUnavailable.
func TestStreamingClientConnectionReset(t *testing.T) {
	for _, transport := range []testTransport{connectTransport, grpcTransport, grpcWebTransport} {
		t.Run(transport.name, func(t *testing.T) {
			mt := startMockTracer(t)
			server := connectrpc.NewServer()
			server.Register(connectrpc.Method{Spec: serverStreamSpec, Handler: func(ctx context.Context, _ connectrpc.Spec, stream connectrpc.ServerStream) error {
				if err := stream.Receive(&wrapperspb.StringValue{}); err != nil {
					return err
				}
				if err := stream.Send(wrapperspb.String("first")); err != nil {
					return err
				}
				<-ctx.Done()
				return ctx.Err()
			}})
			mux := http.NewServeMux()
			connecthttp.Mount(mux, server)
			httpServer := httptest.NewUnstartedServer(mux)
			listener := &resettingListener{Listener: httpServer.Listener}
			httpServer.Listener = listener
			httpServer.Config.ErrorLog = log.New(io.Discard, "", 0)
			httpServer.EnableHTTP2 = true
			httpServer.StartTLS()
			t.Cleanup(httpServer.Close)
			client := connectrpc.NewClient(connecthttp.NewTransport(httpServer.Client(), httpServer.URL, transport.httpOptions...), NewClientInterceptor())

			stream, err := client.CallServerStream(context.Background(), serverStreamSpec, wrapperspb.String("hello"))
			require.NoError(t, err)
			require.NoError(t, stream.Receive(&wrapperspb.StringValue{}))
			listener.reset()
			err = stream.Receive(&wrapperspb.StringValue{})
			require.Error(t, err)
			require.NotErrorIs(t, err, io.EOF)
			_ = stream.Close()
			t.Logf("the caller got: %v (%v)", err, connectrpc.CodeOf(err))
			wantCode := connectrpc.CodeUnavailable
			if !connectV21OrLater {
				wantCode = connectrpc.CodeCanceled
			}
			require.Equal(t, wantCode, connectrpc.CodeOf(err), "%v", err)

			spans := mt.FinishedSpans()
			calls := spansNamed(spans, operationClient)
			require.Len(t, calls, 1)
			assertStatus(t, transport, calls[0], connectrpc.CodeOf(err))
			assert.Equal(t, err.Error(), calls[0].Tag(ext.ErrorMsg))
			var failedMessages int
			for _, span := range spansNamed(childrenOf(spans, calls[0]), operationMessage) {
				if span.Tag(ext.ErrorMsg) != nil {
					failedMessages++
				}
			}
			assert.Equal(t, 1, failedMessages, "the Receive that failed")
		})
	}
}

// TestClientVerdictWalkPanic checks that a client call returns a live call's local CodeCanceled
// whose cause panics in its As method, and finishes its span: deciding whether the error holds a
// peer's verdict calls that method, which normalization doesn't.
func TestClientVerdictWalkPanic(t *testing.T) {
	for _, mode := range []struct {
		name string
		opts []Option
	}{
		{name: "call span"},
		{name: "message spans", opts: []Option{WithStreamCalls(false)}},
	} {
		for _, rpc := range []struct {
			name string
			spec connectrpc.Spec
		}{
			{name: "unary", spec: unarySpec},
			{name: "bidi", spec: bidiSpec},
		} {
			t.Run(mode.name+"/"+rpc.name, func(t *testing.T) {
				mt := startMockTracer(t)
				canceled := connectrpc.NewError(connectrpc.CodeCanceled, "local").WithCause(panickingAs{})
				stream, err := traceFakeClient(t.Context(), rpc.spec, &fakeClientStream{receive: returns(canceled)}, mode.opts...)
				require.NoError(t, err)
				require.NoError(t, stream.Send(wrapperspb.String("hello")))
				require.NotPanics(t, func() { assert.Equal(t, canceled, stream.Receive(new(wrapperspb.StringValue))) })
				require.NoError(t, stream.Close())
				assert.Empty(t, mt.OpenSpans())
				spans := mt.FinishedSpans()
				require.NotEmpty(t, spans)
				last := spans[len(spans)-1]
				assert.Equal(t, "canceled", last.Tag(tagConnectErrorCode), last.OperationName())
				assert.Contains(t, last.Tag(ext.ErrorMsg), "local", last.OperationName())
			})
		}
	}
}

// TestClientLocalCancellation checks that a client span records a local CodeCanceled that the call
// returns while its context isn't done, and that other cancellations stay suppressed by default.
func TestClientLocalCancellation(t *testing.T) {
	reset := connectrpc.NewError(connectrpc.CodeCanceled, "read: connection reset by peer")
	remote := connectrpc.NewError(connectrpc.CodeCanceled, "canceled").WithRemote()
	// connect v2.1.0 and later mark remote the errors that the client side produces for a call, with
	// their cause; in earlier versions, only a peer's verdict is remote, and an in-process one may
	// keep the cause that the handler gave it.
	clientSide := connectrpc.NewError(connectrpc.CodeCanceled, "read: connection reset by peer").WithCause(io.ErrUnexpectedEOF).WithRemote()
	for _, test := range []struct {
		name string
		// receive is what the stream's Receive returns, once it has canceled the call's context if
		// cancel is set.
		receive   error
		cancel    bool
		wantError bool
	}{
		{name: "local cancellation of a live call", receive: reset, wantError: true},
		{name: "local cancellation once the context is canceled", receive: reset, cancel: true},
		{name: "remote cancellation", receive: remote},
		// An interceptor inside the tracing one adds context to the server's error.
		{name: "remote cancellation in another connect error", receive: connectrpc.NewError(connectrpc.CodeCanceled, "upstream").WithCause(fmt.Errorf("upstream: %w", remote))},
		// An interceptor inside the tracing one joins its own error with the server's, with
		// errors.Join or a second WithCause.
		{name: "remote cancellation joined after a local one", receive: errors.Join(reset, remote)},
		{name: "remote cancellation in a second cause", receive: connectrpc.NewError(connectrpc.CodeCanceled, "upstream").WithCause(reset).WithCause(remote)},
		{name: "client-side cancellation of a live call", receive: clientSide, wantError: connectV21OrLater},
		{name: "client-side cancellation in another connect error", receive: connectrpc.NewError(connectrpc.CodeCanceled, "upstream").WithCause(clientSide), wantError: connectV21OrLater},
		{name: "client-side cancellation once the context is canceled", receive: clientSide, cancel: true},
		{name: "uncoded cancellation", receive: context.Canceled},
		// What connecthttp returns once an interceptor inside the tracing one has canceled the
		// context that it passed on.
		{name: "cancellation within the call", receive: connectrpc.NewError(connectrpc.CodeCanceled, context.Canceled.Error()).WithCause(context.Canceled)},
	} {
		for _, rpc := range testRPCs {
			t.Run(test.name+"/"+rpc.name, func(t *testing.T) {
				mt := startMockTracer(t)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				stream := &fakeClientStream{receive: func() error {
					if test.cancel {
						cancel()
					}
					return test.receive
				}}
				client := connectrpc.NewClient(fakeTransport(fakeClientFunc(stream, connectrpc.ProtocolNameConnect, fakePeerAddr)), NewClientInterceptor())
				_, err := rpc.call(ctx, client, "hello")
				require.ErrorIs(t, err, test.receive)

				// The context watcher may finish the call span after the call returns.
				require.Eventually(t, func() bool {
					return len(spansNamed(mt.FinishedSpans(), operationClient)) == 1
				}, 5*time.Second, time.Millisecond)
				spans := mt.FinishedSpans()
				call := spansNamed(spans, operationClient)[0]
				assertStatus(t, connectTransport, call, connectrpc.CodeCanceled)
				assert.Equal(t, test.wantError, call.Tag(ext.ErrorMsg) != nil, "call span error: %v", call.Tag(ext.ErrorMsg))
				var failedMessages int
				for _, span := range spansNamed(spans, operationMessage) {
					if span.Tag(ext.ErrorMsg) != nil {
						failedMessages++
					}
				}
				if test.wantError && rpc.kind != methodKindUnary {
					assert.Equal(t, 1, failedMessages, "the Receive that failed")
				} else {
					assert.Zero(t, failedMessages)
				}
			})
		}
	}

	for _, test := range []struct {
		name      string
		cancel    bool
		wantError bool
	}{
		{name: "local cancellation opening a live call", wantError: true},
		{name: "local cancellation opening a canceled call", cancel: true},
	} {
		for _, rpc := range testRPCs {
			t.Run(test.name+"/"+rpc.name, func(t *testing.T) {
				mt := startMockTracer(t)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				failOpen := func(connectrpc.ClientFunc) connectrpc.ClientFunc {
					return func(context.Context, connectrpc.Spec) (connectrpc.ClientStream, error) {
						if test.cancel {
							cancel()
						}
						return nil, reset
					}
				}
				client := connectrpc.NewClient(connectinprocess.New(connectrpc.NewServer()), NewClientInterceptor(), failOpen)
				_, err := rpc.call(ctx, client, "hello")
				require.ErrorIs(t, err, reset)
				spans := mt.FinishedSpans()
				require.Len(t, spans, 1)
				assert.Equal(t, test.wantError, spans[0].Tag(ext.ErrorMsg) != nil, "error: %v", spans[0].Tag(ext.ErrorMsg))
			})
		}
	}

	// The call span finishes once a Send in flight returns, after the context has been canceled: the
	// context was live when the Receive returned its error.
	t.Run("the state of the context when the error is returned decides", func(t *testing.T) {
		mt := startMockTracer(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		sending := make(chan struct{})
		stream := &fakeClientStream{
			send: func() error {
				close(sending)
				<-ctx.Done()
				return ctx.Err()
			},
			receive: returns(reset),
		}
		client := connectrpc.NewClient(fakeTransport(fakeClientFunc(stream, connectrpc.ProtocolNameConnect, fakePeerAddr)), NewClientInterceptor(WithStreamMessages(false)))
		traced, err := client.CallClientStream(ctx, bidiSpec)
		require.NoError(t, err)
		sent := make(chan struct{})
		go func() {
			defer close(sent)
			sendHello(traced)
		}()
		<-sending
		require.ErrorIs(t, traced.Receive(&wrapperspb.StringValue{}), reset)
		assert.Empty(t, spansNamed(mt.FinishedSpans(), operationClient), "the call span finished while Send was running")
		cancel()
		requireReturns(t, "Send", func() { <-sent })

		calls := spansNamed(mt.FinishedSpans(), operationClient)
		require.Len(t, calls, 1)
		assertStatus(t, connectTransport, calls[0], connectrpc.CodeCanceled)
		assert.Equal(t, reset.Error(), calls[0].Tag(ext.ErrorMsg))
	})

	// A server reports the client's disconnection as a local CodeCanceled: it stays a cancellation.
	t.Run("server", func(t *testing.T) {
		mt := startMockTracer(t)
		err := traceFakeServer(context.Background(), bidiSpec, &fakeServerStream{receive: returns(reset)}, receiveMessage)
		require.ErrorIs(t, err, reset)
		for _, span := range mt.FinishedSpans() {
			assert.Nil(t, span.Tag(ext.ErrorMsg), span.OperationName())
		}
		servers := spansNamed(mt.FinishedSpans(), operationServer)
		require.Len(t, servers, 1)
		assertStatus(t, connectTransport, servers[0], connectrpc.CodeCanceled)
	})
}

// TestClientUnknownProtocol checks that a call that no transport carried has none of the tags that
// name a protocol, and so no peer.service derived from rpc.service, but records its error. A
// transport without a wire protocol, such as connectinprocess, carries calls as Connect. A call
// that a transport carried keeps the tags of its protocol when an interceptor within the tracing
// one then fails or panics.
func TestClientUnknownProtocol(t *testing.T) {
	failure := connectrpc.NewError(connectrpc.CodeUnavailable, "circuit open")
	// afterOpen closes the stream that the transport opened, then ends the call with end.
	afterOpen := func(end func() (connectrpc.ClientStream, error)) connectrpc.ClientInterceptor {
		return func(next connectrpc.ClientFunc) connectrpc.ClientFunc {
			return func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
				stream, err := next(ctx, spec)
				if err != nil {
					return nil, err
				}
				_ = stream.Close()
				return end()
			}
		}
	}
	openFails := func(context.Context, connectrpc.Spec) (connectrpc.ClientStream, error) { return nil, failure }
	ownStream := func(context.Context, connectrpc.Spec) (connectrpc.ClientStream, error) {
		return &fakeClientStream{send: returns(failure), closeSend: returns(failure), receive: returns(failure)}, nil
	}
	for _, test := range []struct {
		name string
		// open opens the stream in place of the transport, unless it is nil.
		open connectrpc.ClientFunc
		// nested makes open first call another procedure with the call's context, through an
		// untraced client of the same server: that call's transport fills in the shared CallInfo.
		nested bool
		// inner, if set, is an interceptor within the tracing one that fails or panics once the
		// transport has opened the stream: the transport carried the call.
		inner     connectrpc.ClientInterceptor
		wantPanic any
	}{
		{name: "known protocol"},
		{
			name:  "an inner interceptor fails the call that the transport opened",
			inner: afterOpen(func() (connectrpc.ClientStream, error) { return nil, failure }),
		},
		{
			name: "an inner interceptor panics once the transport opened the stream", wantPanic: "inner panic",
			inner: afterOpen(func() (connectrpc.ClientStream, error) { panic("inner panic") }),
		},
		{
			name: "opening panics", wantPanic: "open panic",
			open: func(context.Context, connectrpc.Spec) (connectrpc.ClientStream, error) { panic("open panic") },
		},
		{name: "opening fails", open: openFails},
		{name: "a stream that an interceptor returns", open: ownStream},
		{name: "opening fails after a nested call", open: openFails, nested: true},
		{name: "a stream that an interceptor returns after a nested call", open: ownStream, nested: true},
	} {
		for _, tt := range testTransports {
			t.Run(test.name+"/"+tt.name, func(t *testing.T) {
				tr, agent, err := tracertest.Bootstrap(t, tracer.WithPeerServiceDefaults(true), tracer.WithLogger(testutils.DiscardLogger()))
				require.NoError(t, err)
				rig := newTestRig(t, tt, rigOptions{})
				interceptors := []connectrpc.ClientInterceptor{NewClientInterceptor()}
				if open := test.open; open != nil {
					if test.nested {
						untraced := rig.client()
						open = func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
							_, err := callUnary(ctx, untraced, "nested")
							require.NoError(t, err)
							return test.open(ctx, spec)
						}
					}
					interceptors = append(interceptors, func(connectrpc.ClientFunc) connectrpc.ClientFunc { return open })
				}
				if test.inner != nil {
					interceptors = append(interceptors, test.inner)
				}
				client := rig.client(interceptors...)
				o := outcomeOf(t, func() { _, _ = callClientStream(context.Background(), client, "hello") })
				assert.Equal(t, callOutcome{panicked: test.wantPanic != nil, value: test.wantPanic}, o)
				tr.Flush()

				spans := agent.(agenttest.SpanLister).Spans()
				var call *agenttest.Span
				for _, span := range spans {
					if span.Operation == operationClient {
						require.Nil(t, call, "more than one call span")
						call = span
					}
				}
				require.NotNil(t, call)
				if test.open == nil {
					assert.Equal(t, tt.system, call.Meta[ext.RPCSystem])
					assert.Equal(t, testServiceName, call.Meta[ext.PeerService])
					if test.inner != nil {
						statusTag := tagConnectErrorCode
						if tt.grpc {
							statusTag = tagGRPCStatusCode
						}
						assert.Contains(t, call.Tags, statusTag)
						assert.EqualValues(t, 1, call.Error)
						assert.NotEmpty(t, call.Meta[ext.ErrorMsg])
					}
					return
				}
				for _, key := range append([]string{ext.RPCSystem, ext.GRPCFullMethod, tagConnectErrorCode, tagGRPCStatusCode, ext.PeerService}, peerTagKeys...) {
					assert.NotContains(t, call.Tags, key)
				}
				assert.EqualValues(t, 1, call.Error)
				assert.NotEmpty(t, call.Meta[ext.ErrorMsg])
				for _, span := range spans {
					if span.Operation == operationMessage {
						assert.NotContains(t, span.Tags, ext.RPCSystem, "message span")
					}
				}
			})
		}
	}
}

// panickingPropagator is a propagator whose Inject panics while armed, before it injects or, with
// afterInject, after.
type panickingPropagator struct {
	tracer.Propagator
	armed       *atomic.Bool
	afterInject bool
}

func (p panickingPropagator) Inject(ctx *tracer.SpanContext, carrier any) error {
	if p.armed.Load() && !p.afterInject {
		panic("propagator bug")
	}
	err := p.Propagator.Inject(ctx, carrier)
	if p.armed.Load() {
		panic("propagator bug")
	}
	return err
}

// TestPassedThroughInjectionPanic checks that a call passed through to a traced call, whose
// injection of the traced call's trace headers panics, doesn't keep the traced call's span from
// finishing, nor drop the members that the application added to the baggage header, even if it
// panics once it has replaced them.
func TestPassedThroughInjectionPanic(t *testing.T) {
	for _, test := range []struct {
		name string
		// recover is set when the interceptor that opens the call passed through recovers its panic,
		// which otherwise escapes through the traced call's Send.
		recover bool
		// afterInject is set when the propagator panics once it has injected the trace headers of
		// a span with a baggage item, user=alice.
		afterInject bool
		// end, if set, ends the traced call once its Send has returned.
		end       func(*testing.T, connectrpc.ClientStream, context.CancelFunc)
		wantError string
	}{
		{name: "recovered, then Close", recover: true, end: func(t *testing.T, stream connectrpc.ClientStream, _ context.CancelFunc) {
			require.NoError(t, stream.Close())
		}},
		{name: "recovered after the injection, then Close", recover: true, afterInject: true, end: func(t *testing.T, stream connectrpc.ClientStream, _ context.CancelFunc) {
			require.NoError(t, stream.Close())
		}},
		{name: "recovered, then the context canceled", recover: true, end: func(_ *testing.T, _ connectrpc.ClientStream, cancel context.CancelFunc) {
			cancel()
		}},
		{name: "escaping the Send", wantError: "panic: propagator bug"},
		{name: "escaping the Send after the injection", afterInject: true, wantError: "panic: propagator bug"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("DD_TRACE_PROPAGATION_STYLE", "datadog,tracecontext,baggage")
			var armed atomic.Bool
			propagator := panickingPropagator{Propagator: tracer.NewPropagator(nil), armed: &armed, afterInject: test.afterInject}
			tr, agent, err := tracertest.Bootstrap(t, tracer.WithPropagator(propagator), tracer.WithLogger(testutils.DiscardLogger()))
			require.NoError(t, err)
			base := context.Background()
			// The call span and the Send's message span.
			wantSpans, wantBaggage := 2, []string{"tenant=acme"}
			var parent *tracer.Span
			if test.afterInject {
				parent, base = tracer.StartSpanFromContext(base, "parent")
				parent.SetBaggageItem("user", "alice")
				wantSpans, wantBaggage = 3, []string{"user=alice", "tenant=acme"}
			}
			base, info := connectrpc.NewClientContext(base)
			ctx, cancel := context.WithCancel(base)
			defer cancel()
			// The interceptor within the tracing one opens, on Send, a call to the same procedure
			// through another traced client with the context that it was given: the call is passed
			// through to the traced call, whose stream injects its trace headers.
			var recovered any
			inner := func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
				send := func() error {
					if test.recover {
						defer func() { recovered = recover() }()
					}
					armed.Store(true)
					defer armed.Store(false)
					_, err := traceFakeClient(ctx, spec, &fakeClientStream{})
					return err
				}
				return fakeClientFunc(&fakeClientStream{send: send}, connectrpc.ProtocolNameConnect, fakePeerAddr)(ctx, spec)
			}
			stream, err := NewClientInterceptor()(inner)(ctx, bidiSpec)
			require.NoError(t, err)
			info.RequestHeader().Add("baggage", "tenant=acme")
			if test.recover {
				require.NoError(t, stream.Send(wrapperspb.String("hello")))
				require.Equal(t, "propagator bug", recovered)
			} else {
				require.PanicsWithValue(t, "propagator bug", func() { _ = stream.Send(wrapperspb.String("hello")) })
			}
			assert.Equal(t, wantBaggage, info.RequestHeader().Values("baggage"))
			if test.end != nil {
				test.end(t, stream, cancel)
			}
			if parent != nil {
				parent.Finish()
			}

			flushUntil(t, tr, agent, wantSpans)
			call := agent.RequireSpan(t, agenttest.With().Operation(operationClient))
			if test.wantError != "" {
				assert.Equal(t, test.wantError, call.Meta[ext.ErrorMsg])
			} else {
				assert.Zero(t, call.Error, "%v", call.Meta)
			}
		})
	}
}

// TestStreamingClientUnsafeErrors checks errors whose methods panic because of a nil pointer.
func TestStreamingClientUnsafeErrors(t *testing.T) {
	ops := []struct {
		name string
		// stream returns a stream that fails with err, or nil if opening it fails with err.
		stream func(err error) *fakeClientStream
		call   func(connectrpc.ClientStream) error
	}{
		{name: "opening the stream", stream: func(error) *fakeClientStream { return nil }},
		{
			name:   "SendHeaders",
			stream: func(err error) *fakeClientStream { return &fakeClientStream{sendHeaders: returns(err)} },
			call:   connectrpc.ClientStream.SendHeaders,
		},
		{
			name:   "Send",
			stream: func(err error) *fakeClientStream { return &fakeClientStream{send: returns(err)} },
			call:   func(stream connectrpc.ClientStream) error { return stream.Send(wrapperspb.String("hello")) },
		},
		{
			name:   "Receive",
			stream: func(err error) *fakeClientStream { return &fakeClientStream{receive: returns(err)} },
			call:   func(stream connectrpc.ClientStream) error { return stream.Receive(nil) },
		},
		{
			name:   "CloseSend",
			stream: func(err error) *fakeClientStream { return &fakeClientStream{closeSend: returns(err)} },
			call:   connectrpc.ClientStream.CloseSend,
		},
	}
	for _, op := range ops {
		for _, unsafe := range unsafeErrors {
			t.Run(op.name+"/"+unsafe.name, func(t *testing.T) {
				mt := startMockTracer(t)
				fake := op.stream(unsafe.err)
				open := NewClientInterceptor()(func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
					if fake == nil {
						return nil, unsafe.err
					}
					return fakeClientFunc(fake, connectrpc.ProtocolNameConnect, fakePeerAddr)(ctx, spec)
				})
				var stream connectrpc.ClientStream
				var err error
				require.Equal(t, callOutcome{}, outcomeOf(t, func() { stream, err = open(context.Background(), bidiSpec) }))
				if op.call != nil {
					require.NoError(t, err)
					require.Equal(t, callOutcome{}, outcomeOf(t, func() { err = op.call(stream) }))
					requireReturns(t, "Close", func() { _ = stream.Close() })
				} else {
					assert.Nil(t, stream)
				}
				assert.True(t, err == unsafe.err, "got %#v, want the stream's own error", err)
				wantError := cmp.Or(unsafe.wantError, "unsafe to inspect")
				calls := spansNamed(mt.FinishedSpans(), operationClient)
				require.Len(t, calls, 1)
				assert.Contains(t, calls[0].Tag(ext.ErrorMsg), wantError)
				for _, span := range spansNamed(mt.FinishedSpans(), operationMessage) {
					assert.Contains(t, span.Tag(ext.ErrorMsg), wantError)
				}
			})
		}
	}

	// Telling whether the error of a Receive that Close interrupts is the server's verdict inspects
	// it. Close abandons the call.
	for _, unsafe := range unsafeErrors {
		t.Run("Receive that Close interrupts/"+unsafe.name, func(t *testing.T) {
			mt := startMockTracer(t)
			receiving, closed := make(chan struct{}), make(chan struct{})
			fake := &fakeClientStream{
				receive: func() error {
					close(receiving)
					<-closed
					return unsafe.err
				},
				close: func() error {
					close(closed)
					return nil
				},
			}
			stream, err := traceFakeClient(context.Background(), bidiSpec, fake)
			require.NoError(t, err)
			closeErr := make(chan error, 1)
			go func() {
				<-receiving
				closeErr <- stream.Close()
			}()
			require.Equal(t, callOutcome{}, outcomeOf(t, func() { err = stream.Receive(nil) }))
			requireReturns(t, "Close", func() { assert.NoError(t, <-closeErr) })
			assert.True(t, err == unsafe.err, "got %#v, want the stream's own error", err)
			// The call span and the Receive's message span.
			spans := waitForSpans(t, mt, 2)
			for _, span := range spans {
				assert.Nil(t, span.Tag(ext.ErrorMsg), "%s: %v", span.OperationName(), span.Tags())
			}
			assert.Len(t, spansNamed(spans, operationClient), 1)
		})
	}
}

func TestStreamingClientMetadataTags(t *testing.T) {
	t.Run("concurrent first Send and Receive", func(t *testing.T) {
		startMockTracer(t)
		for range 30 {
			ctx, info := connectrpc.NewClientContext(context.Background())
			for i := range 200 {
				info.RequestHeader().Set(fmt.Sprintf("X-Meta-%d", i), "value")
			}
			fake := &fakeClientStream{receive: func() error {
				info.RequestHeader().Set("X-Transport", "value")
				return nil
			}}
			stream, err := NewClientInterceptor(WithMetadataTags(), WithStreamMessages(false))(
				fakeClientFunc(fake, "", ""),
			)(ctx, bidiSpec)
			require.NoError(t, err)
			var wg sync.WaitGroup
			wg.Go(func() { _ = stream.Send(nil) })
			wg.Go(func() { _ = stream.Receive(nil) })
			wg.Wait()
			require.NoError(t, stream.Close())
		}
	})

	t.Run("receive first dispatches an in-process stream", func(t *testing.T) {
		mt := startMockTracer(t)
		rig := newTestRig(t, inProcessTransport, rigOptions{
			serverInterceptors: []connectrpc.ServerInterceptor{NewServerInterceptor(WithMetadataTags())},
			register: func(server *connectrpc.Server) {
				server.Register(connectrpc.Method{
					Spec: bidiSpec,
					Handler: func(_ context.Context, _ connectrpc.Spec, stream connectrpc.ServerStream) error {
						return stream.Send(wrapperspb.String("hello"))
					},
				})
			},
		})
		ctx, info := connectrpc.NewClientContext(context.Background())
		stream, err := rig.client(NewClientInterceptor(WithMetadataTags())).CallClientStream(ctx, bidiSpec)
		require.NoError(t, err)
		defer func() { _ = stream.Close() }()
		info.RequestHeader().Set("X-Subscription", "example")
		require.NoError(t, stream.Receive(&wrapperspb.StringValue{}))
		require.ErrorIs(t, stream.Receive(&wrapperspb.StringValue{}), io.EOF)
		client, server := requireCallPair(t, mt, methodKindBidiStream)
		assert.Equal(t, "example", metadataTag(server, "x-subscription"))
		assert.Equal(t, "example", metadataTag(client, "x-subscription"))
	})

	// connectinprocess dispatches the request at the Receive, not at the CloseSend before it.
	t.Run("CloseSend first doesn't dispatch an in-process stream", func(t *testing.T) {
		mt := startMockTracer(t)
		opts := []Option{WithMetadataTags()}
		_, client := newTracedRig(t, inProcessTransport, opts, opts)
		ctx, info := connectrpc.NewClientContext(context.Background())
		stream, err := client.CallClientStream(ctx, bidiSpec)
		require.NoError(t, err)
		defer func() { _ = stream.Close() }()
		require.NoError(t, stream.CloseSend())
		info.RequestHeader().Set("X-Subscription", "example")
		// As a call sharing the CallInfo would.
		info.RequestHeader().Set(tracer.DefaultParentIDHeader, "1234")
		require.ErrorIs(t, stream.Receive(&wrapperspb.StringValue{}), io.EOF)
		clientSpan, serverSpan := requireCallPair(t, mt, methodKindBidiStream)
		assert.Equal(t, "example", metadataTag(serverSpan, "x-subscription"))
		assert.Equal(t, "example", metadataTag(clientSpan, "x-subscription"))
		assert.Equal(t, clientSpan.SpanID(), serverSpan.ParentID())
	})

	// connect.ClientStream documents that CloseSend may send the request header, as a custom
	// transport may do even if it leaves the CallInfo's Protocol empty, as connectinprocess does.
	t.Run("CloseSend first sends the request over a custom transport without a protocol", func(t *testing.T) {
		mt := startMockTracer(t)
		ctx, info := connectrpc.NewClientContext(context.Background())
		var sentParent string
		fake := &fakeClientStream{closeSend: func() error {
			sentParent = info.RequestHeader().Get(tracer.DefaultParentIDHeader)
			return nil
		}}
		stream, err := NewClientInterceptor(WithMetadataTags())(fakeClientFunc(fake, "", ""))(ctx, bidiSpec)
		require.NoError(t, err)
		info.RequestHeader().Set("X-Subscription", "example")
		// A call sharing the CallInfo replaces the trace headers.
		other, err := traceFakeClient(ctx, unarySpec, &fakeClientStream{receive: returns(nil)})
		require.NoError(t, err)
		require.NoError(t, other.Close())
		require.NoError(t, stream.CloseSend())
		require.NoError(t, stream.Close())
		var clientSpan *mocktracer.Span
		for _, span := range spansNamed(mt.FinishedSpans(), operationClient) {
			if span.Tag(tagMethodKind) == methodKindBidiStream {
				clientSpan = span
			}
		}
		require.NotNil(t, clientSpan)
		assert.Equal(t, strconv.FormatUint(clientSpan.SpanID(), 10), sentParent)
		assert.Equal(t, "example", metadataTag(clientSpan, "x-subscription"))
	})

	// connect.ClientStream documents that the first Receive sends the request header, as a custom
	// transport may do in any connect version.
	t.Run("Receive first sends the request over a custom transport", func(t *testing.T) {
		mt := startMockTracer(t)
		ctx, info := connectrpc.NewClientContext(context.Background())
		info.RequestHeader().Set("X-Subscription", "example")
		var sentParent string
		fake := &fakeClientStream{receive: func() error {
			sentParent = info.RequestHeader().Get(tracer.DefaultParentIDHeader)
			return io.EOF
		}}
		stream, err := traceFakeClient(ctx, bidiSpec, fake, WithMetadataTags())
		require.NoError(t, err)
		// A call sharing the CallInfo replaces the trace headers.
		other, err := traceFakeClient(ctx, unarySpec, &fakeClientStream{receive: returns(nil)})
		require.NoError(t, err)
		require.NoError(t, other.Close())
		require.ErrorIs(t, stream.Receive(&wrapperspb.StringValue{}), io.EOF)
		require.NoError(t, stream.Close())
		var clientSpan *mocktracer.Span
		for _, span := range spansNamed(mt.FinishedSpans(), operationClient) {
			if span.Tag(tagMethodKind) == methodKindBidiStream {
				clientSpan = span
			}
		}
		require.NotNil(t, clientSpan)
		assert.Equal(t, strconv.FormatUint(clientSpan.SpanID(), 10), sentParent)
		assert.Equal(t, "example", metadataTag(clientSpan, "x-subscription"))
	})

	// A Receive before any write sends the request where receiveSendsRequest says so.
	for _, transport := range testTransports {
		t.Run("Receive first sends the request/"+transport.name, func(t *testing.T) {
			if !receiveSendsRequest(transport) {
				t.Skip("the first Receive waits for a write to send the request")
			}
			mt := startMockTracer(t)
			opts := []Option{WithMetadataTags()}
			rig := newTestRig(t, transport, rigOptions{
				serverInterceptors: []connectrpc.ServerInterceptor{NewServerInterceptor(opts...)},
				register: func(server *connectrpc.Server) {
					server.Register(connectrpc.Method{Spec: bidiSpec, Handler: func(_ context.Context, _ connectrpc.Spec, stream connectrpc.ServerStream) error {
						return stream.Send(wrapperspb.String("hello"))
					}})
				},
			})
			ctx, info := connectrpc.NewClientContext(context.Background())
			stream, err := rig.client(NewClientInterceptor(opts...)).CallClientStream(ctx, bidiSpec)
			require.NoError(t, err)
			defer func() { _ = stream.Close() }()
			info.RequestHeader().Set("X-Subscription", "example")
			// A call sharing the CallInfo replaces the trace headers.
			other, err := traceFakeClient(ctx, unarySpec, &fakeClientStream{receive: returns(nil)})
			require.NoError(t, err)
			require.NoError(t, other.Close())
			require.NoError(t, stream.Receive(&wrapperspb.StringValue{}))
			require.ErrorIs(t, stream.Receive(&wrapperspb.StringValue{}), io.EOF)
			require.Eventually(t, func() bool {
				spans := mt.FinishedSpans()
				return len(spansNamed(spans, operationClient)) == 2 && len(spansNamed(spans, operationServer)) == 1
			}, 5*time.Second, time.Millisecond)
			spans := mt.FinishedSpans()
			var clientSpan *mocktracer.Span
			for _, span := range spansNamed(spans, operationClient) {
				if span.Tag(tagMethodKind) == methodKindBidiStream {
					clientSpan = span
				}
			}
			require.NotNil(t, clientSpan)
			serverSpan := spansNamed(spans, operationServer)[0]
			assert.Equal(t, "example", metadataTag(serverSpan, "x-subscription"))
			assert.Equal(t, "example", metadataTag(clientSpan, "x-subscription"))
			assert.Equal(t, clientSpan.SpanID(), serverSpan.ParentID())
		})
	}

	for _, transport := range testTransports {
		t.Run("tags the call spans, not the message spans/"+transport.name, func(t *testing.T) {
			mt := startMockTracer(t)
			opts := []Option{WithMetadataTags()}
			_, client := newTracedRig(t, transport, opts, opts)
			ctx, info := connectrpc.NewClientContext(context.Background())
			stream, err := client.CallClientStream(ctx, bidiSpec)
			require.NoError(t, err)
			defer func() { _ = stream.Close() }()
			// Headers set after the stream is opened are still sent, so they are tagged.
			info.RequestHeader().Set("X-Late-Header", "value")
			require.NoError(t, stream.Send(wrapperspb.String("hello")))
			require.NoError(t, stream.Receive(&wrapperspb.StringValue{}))
			require.NoError(t, stream.CloseSend())
			require.ErrorIs(t, stream.Receive(&wrapperspb.StringValue{}), io.EOF)

			clientSpan, serverSpan := requireCallPair(t, mt, methodKindBidiStream)
			assert.Equal(t, "value", metadataTag(clientSpan, "x-late-header"))
			assert.Equal(t, "value", metadataTag(serverSpan, "x-late-header"))
			messages := spansNamed(waitForSpans(t, mt, 8), operationMessage)
			require.Len(t, messages, 6)
			for _, span := range messages {
				assert.Nil(t, metadataTag(span, "x-late-header"))
			}
		})

		t.Run("SendHeaders flushes the headers without a message span/"+transport.name, func(t *testing.T) {
			mt := startMockTracer(t)
			_, client := newTracedRig(t, transport, []Option{WithService("server")}, []Option{WithService("client"), WithMetadataTags()})
			ctx, info := connectrpc.NewClientContext(context.Background())
			stream, err := client.CallClientStream(ctx, bidiSpec)
			require.NoError(t, err)
			info.RequestHeader().Set("X-Flush", "value")
			require.NoError(t, stream.SendHeaders())
			require.NoError(t, stream.CloseSend())
			require.ErrorIs(t, stream.Receive(&wrapperspb.StringValue{}), io.EOF)
			require.NoError(t, stream.Close())

			clientSpan, _ := requireCallPair(t, mt, methodKindBidiStream)
			assert.Equal(t, "value", metadataTag(clientSpan, "x-flush"))
			var clientMessages int
			for _, span := range spansNamed(mt.FinishedSpans(), operationMessage) {
				if span.Tag(ext.ServiceName) == "client" {
					clientMessages++
					assert.Nil(t, metadataTag(span, "x-flush"))
				}
			}
			assert.Equal(t, 1, clientMessages, "only the final Receive creates a client message span")
		})

		t.Run("without call spans, tags one message span per side/"+transport.name, func(t *testing.T) {
			mt := startMockTracer(t)
			_, client := newTracedRig(t, transport,
				[]Option{WithService("server"), WithStreamCalls(false), WithMetadataTags()},
				[]Option{WithService("client"), WithStreamCalls(false), WithMetadataTags()})
			ctx, info := connectrpc.NewClientContext(context.Background())
			info.RequestHeader().Set("X-Meta", "value")
			_, err := callBidi(ctx, client, "a", "b")
			require.NoError(t, err)

			// Each side: two Sends and three Receives.
			spans := waitForSpans(t, mt, 10)
			tagged := map[any]int{}
			for _, span := range spans {
				require.Equal(t, operationMessage, span.OperationName())
				if metadataTag(span, "x-meta") != nil {
					tagged[span.Tag(ext.ServiceName)]++
				}
			}
			assert.Equal(t, map[any]int{"client": 1, "server": 1}, tagged)
		})
	}

	// The first operation that may send the request reads the metadata, before connect sends it:
	// the write side, and Receive, which sends the request as connect.ClientStream documents on
	// every transport but connecthttp before connect v2.1.0 (see receiveSendsRequest). The fake
	// transport uses the Connect protocol, without connecthttp's ClientInfo.
	for _, test := range []struct {
		name string
		spec connectrpc.Spec // bidiSpec if zero
		opts []Option
		// run runs the stream's operations; set sets the metadata.
		run func(stream connectrpc.ClientStream, set func(value string))
		// wantTagged is the finish-order index of the one span with the metadata, or -1 for the
		// call span; wantValue tells which value the write side read.
		wantTagged int
		wantValue  string
	}{
		{
			name: "Receive first, then Send", wantTagged: -1, wantValue: "early",
			run: func(stream connectrpc.ClientStream, set func(string)) {
				_ = stream.Receive(nil)
				set("late")
				sendHello(stream)
				set("later")
				sendHello(stream)
				_ = stream.Close()
			},
		},
		{
			name: "SendHeaders, then Send", opts: []Option{WithStreamMessages(false)}, wantTagged: -1, wantValue: "early",
			run: func(stream connectrpc.ClientStream, set func(string)) {
				_ = stream.SendHeaders()
				set("late")
				sendHello(stream)
				_ = stream.Close()
			},
		},
		{
			name: "unary Send", spec: unarySpec, wantTagged: -1, wantValue: "early",
			run: func(stream connectrpc.ClientStream, set func(string)) {
				sendHello(stream)
				set("late")
				_ = stream.CloseSend()
				_ = stream.Receive(nil)
			},
		},
		{
			name: "without a call span, Receive first, then Send", opts: []Option{WithStreamCalls(false)},
			wantTagged: 0, wantValue: "early",
			run: func(stream connectrpc.ClientStream, set func(string)) {
				_ = stream.Receive(nil)
				set("late")
				sendHello(stream)
				set("later")
				sendHello(stream)
			},
		},
		{
			// The value the write side saw is kept, even if the metadata changes afterwards.
			name: "without a call span, SendHeaders, then Receive", opts: []Option{WithStreamCalls(false)}, wantTagged: 0, wantValue: "early",
			run: func(stream connectrpc.ClientStream, set func(string)) {
				_ = stream.SendHeaders()
				set("late")
				_ = stream.Receive(nil)
				_ = stream.Receive(nil)
			},
		},
		{
			name: "without a call span, Send(nil), then Receive", opts: []Option{WithStreamCalls(false)}, wantTagged: 0, wantValue: "early",
			run: func(stream connectrpc.ClientStream, set func(string)) {
				_ = stream.Send(nil)
				set("late")
				_ = stream.Receive(nil)
				_ = stream.Receive(nil)
			},
		},
		{
			name: "without a call span, CloseSend, then Receive", opts: []Option{WithStreamCalls(false)}, wantTagged: 0, wantValue: "early",
			run: func(stream connectrpc.ClientStream, set func(string)) {
				_ = stream.CloseSend()
				set("late")
				_ = stream.Receive(nil)
				_ = stream.Receive(nil)
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			mt := startMockTracer(t)
			spec := test.spec
			if spec.Procedure == "" {
				spec = bidiSpec
			}
			ctx, info := connectrpc.NewClientContext(context.Background())
			info.RequestHeader().Set("X-Meta", "early")
			stream, err := traceFakeClient(ctx, spec, &fakeClientStream{receive: returns(nil)}, slices.Concat(test.opts, []Option{WithMetadataTags()})...)
			require.NoError(t, err)
			test.run(stream, func(value string) { info.RequestHeader().Set("X-Meta", value) })
			spans := mt.FinishedSpans()
			tagged := test.wantTagged
			if tagged < 0 {
				tagged += len(spans)
			}
			for i, span := range spans {
				if i == tagged {
					assert.Equal(t, test.wantValue, metadataTag(span, "x-meta"), "%d %s", i, span.OperationName())
				} else {
					assert.Nil(t, metadataTag(span, "x-meta"), "%d %s", i, span.OperationName())
				}
			}
		})
	}

	// Under -race, these fail if the interceptor reads the metadata from Receive. connectinprocess
	// itself reads the metadata from the first Receive, and so does connecthttp in connect v2.1.0 and
	// later (see receiveSendsRequest), so only the HTTP transports of earlier versions allow setting
	// it concurrently. With nested, an interceptor within the tracing one makes another call
	// sharing the CallInfo once the transport has opened the stream, through a transport without
	// a wire protocol, which leaves the CallInfo's transport fields describing that call: to
	// another procedure, or with sameProcedure to the same one, whose Spec matches the stream's.
	nestedCall := func(sameProcedure bool) connectrpc.ClientInterceptor {
		return func(next connectrpc.ClientFunc) connectrpc.ClientFunc {
			return func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
				stream, err := next(ctx, spec)
				if err != nil {
					return nil, err
				}
				other := connectrpc.NewClient(fakeTransport(fakeClientFunc(&fakeClientStream{receive: returns(nil)}, "", "")))
				if sameProcedure {
					var nested connectrpc.ClientStream
					if nested, err = other.CallClientStream(ctx, spec); err == nil {
						err = nested.Close()
					}
				} else {
					err = other.CallUnary(ctx, unarySpec, wrapperspb.String("hello"), new(wrapperspb.StringValue))
				}
				if err != nil {
					_ = stream.Close()
					return nil, err
				}
				return stream, nil
			}
		}
	}
	for _, mode := range []struct {
		name   string
		opts   []Option
		nested connectrpc.ClientInterceptor
	}{
		{name: "call span"},
		{name: "message spans", opts: []Option{WithStreamCalls(false)}},
		{name: "call span after a nested call", nested: nestedCall(false)},
		{name: "message spans after a nested call", opts: []Option{WithStreamCalls(false)}, nested: nestedCall(false)},
		{name: "call span after a nested call to the same procedure", nested: nestedCall(true)},
		{name: "message spans after a nested call to the same procedure", opts: []Option{WithStreamCalls(false)}, nested: nestedCall(true)},
	} {
		for _, transport := range []testTransport{connectTransport, grpcTransport, grpcWebTransport} {
			t.Run("header set after Receive started/"+mode.name+"/"+transport.name, func(t *testing.T) {
				if receiveSendsRequest(transport) {
					t.Skip("the first Receive sends the request header")
				}
				mt := startMockTracer(t)
				interceptors := []connectrpc.ClientInterceptor{NewClientInterceptor(slices.Concat(mode.opts, []Option{WithMetadataTags()})...)}
				if mode.nested != nil {
					interceptors = append(interceptors, mode.nested)
				}
				client := newTestRig(t, transport, rigOptions{}).client(interceptors...)
				for range 20 {
					func() {
						ctx, info := connectrpc.NewClientContext(context.Background())
						stream, err := client.CallClientStream(ctx, bidiSpec)
						require.NoError(t, err)
						var wg sync.WaitGroup
						// Close unblocks Receive if the test fails before the end of the stream.
						defer func() {
							_ = stream.Close()
							wg.Wait()
						}()
						started := make(chan struct{})
						wg.Go(func() {
							close(started)
							for {
								if err := stream.Receive(&wrapperspb.StringValue{}); err != nil {
									assert.ErrorIs(t, err, io.EOF)
									return
								}
							}
						})
						<-started
						info.RequestHeader().Set("X-Meta", "value")
						require.NoError(t, stream.Send(wrapperspb.String("hello")))
						require.NoError(t, stream.CloseSend())
						wg.Wait()
					}()
					var tagged int
					for _, span := range mt.FinishedSpans() {
						if metadataTag(span, "x-meta") != nil {
							tagged++
						}
					}
					assert.Equal(t, 1, tagged)
					mt.Reset()
				}
			})
		}
	}

	t.Run("without a call span, tags the first message span", func(t *testing.T) {
		mt := startMockTracer(t)
		ctx, info := connectrpc.NewClientContext(context.Background())
		info.RequestHeader().Set("X-Meta", "value")
		stream, err := traceFakeClient(ctx, bidiSpec, &fakeClientStream{}, WithMetadataTags(), WithStreamCalls(false))
		require.NoError(t, err)
		require.NoError(t, stream.Send(nil))
		require.NoError(t, stream.Send(wrapperspb.String("hello")))
		require.NoError(t, stream.Send(wrapperspb.String("hello")))
		require.ErrorIs(t, stream.Receive(nil), io.EOF)
		spans := mt.FinishedSpans()
		require.Len(t, spans, 3, "Send(nil) creates no message span")
		assert.Equal(t, "value", metadataTag(spans[0], "x-meta"))
		for _, span := range spans[1:] {
			assert.Nil(t, metadataTag(span, "x-meta"))
		}
	})

	t.Run("not after the context ends the stream", func(t *testing.T) {
		mt := startMockTracer(t)
		ctx, cancel := context.WithCancel(context.Background())
		ctx, info := connectrpc.NewClientContext(ctx)
		info.RequestHeader().Set("X-Late", "value")
		stream, err := traceFakeClient(ctx, bidiSpec, &fakeClientStream{}, WithMetadataTags(), WithStreamMessages(false))
		require.NoError(t, err)
		cancel()
		require.Eventually(t, func() bool { return len(mt.FinishedSpans()) == 1 }, 5*time.Second, time.Millisecond)
		require.NoError(t, stream.Send(wrapperspb.String("hello")))
		assert.Nil(t, metadataTag(mt.FinishedSpans()[0], "x-late"))
	})
}

// TestClientOpenError checks that a call whose stream fails to open finishes its span with the
// error, and only has the tags of a protocol if the transport reported it.
func TestClientOpenError(t *testing.T) {
	// rejectOpened fails the call once the transport has opened its stream.
	rejectOpened := func(next connectrpc.ClientFunc) connectrpc.ClientFunc {
		return func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
			stream, err := next(ctx, spec)
			if err != nil {
				return nil, err
			}
			_ = stream.Close()
			return nil, connectrpc.NewError(connectrpc.CodeUnavailable, "rejected")
		}
	}
	peerServer := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(peerServer.Close)
	for _, test := range []struct {
		name      string
		transport connectrpc.Transport
		inner     connectrpc.ClientInterceptor
		// system is the expected rpc.system, and grpc whether the gRPC status tags are expected.
		system any
		grpc   bool
		code   connectrpc.Code
		// peer holds the expected peer tags: a transport that carried the call tags its address.
		peer map[string]any
	}{
		{name: "bad base URL", transport: connecthttp.NewTransport(http.DefaultClient, "://bad"), code: connectrpc.CodeUnavailable},
		{name: "gRPC bad base URL", transport: connecthttp.NewTransport(http.DefaultClient, "://bad", connecthttp.WithGRPC()), code: connectrpc.CodeUnavailable},
		{
			name:      "unknown codec",
			transport: connecthttp.NewTransport(http.DefaultClient, "http://localhost", connecthttp.WithSendCodec("unknown")),
			code:      connectrpc.CodeUnknown,
		},
		{name: "nil in-process server", transport: connectinprocess.New(nil), code: connectrpc.CodeUnknown},
		{
			name:      "gRPC stream rejected by an inner interceptor",
			transport: fakeTransport(fakeClientFunc(&fakeClientStream{}, connectrpc.ProtocolNameGRPC, fakePeerAddr)),
			inner:     rejectOpened,
			system:    ext.RPCSystemGRPC,
			grpc:      true,
			code:      connectrpc.CodeUnavailable,
			peer:      map[string]any{ext.NetworkDestinationName: "localhost", ext.NetworkDestinationPort: 8080},
		},
		{
			// connecthttp takes the address from the URL as it opens the stream. Before v2.1.0, the
			// Close of rejectOpened sends the request.
			name:      "Connect stream rejected by an inner interceptor",
			transport: connecthttp.NewTransport(peerServer.Client(), peerServer.URL),
			inner:     rejectOpened,
			system:    ext.RPCSystemConnectRPC,
			code:      connectrpc.CodeUnavailable,
			peer: map[string]any{
				ext.NetworkDestinationIP:   "127.0.0.1",
				ext.NetworkDestinationPort: peerServer.Listener.Addr().(*net.TCPAddr).Port,
			},
		},
		{
			// connectinprocess reports no protocol, but it carried the call.
			name:      "in-process stream rejected by an inner interceptor",
			transport: connectinprocess.New(connectrpc.NewServer()),
			inner:     rejectOpened,
			system:    ext.RPCSystemConnectRPC,
			code:      connectrpc.CodeUnavailable,
		},
	} {
		for _, rpc := range testRPCs {
			t.Run(test.name+"/"+rpc.name, func(t *testing.T) {
				mt := startMockTracer(t)
				interceptors := []connectrpc.ClientInterceptor{NewClientInterceptor()}
				if test.inner != nil {
					interceptors = append(interceptors, test.inner)
				}
				client := connectrpc.NewClient(test.transport, interceptors...)
				_, err := rpc.call(context.Background(), client, "hello")
				require.Error(t, err)
				require.Equal(t, test.code, connectrpc.CodeOf(err), "%v", err)

				spans := mt.FinishedSpans()
				require.Len(t, spans, 1)
				span := spans[0]
				assert.Equal(t, operationClient, span.OperationName())
				assert.Equal(t, rpc.kind, span.Tag(tagMethodKind))
				assert.Equal(t, rpc.procedure, span.Tag(ext.ResourceName))
				assert.Equal(t, test.system, span.Tag(ext.RPCSystem))
				switch {
				case test.grpc:
					assert.EqualValues(t, test.code, span.Tag(tagGRPCStatusCode))
					assert.Equal(t, rpc.procedure, span.Tag(ext.GRPCFullMethod))
				case test.system != nil:
					assert.Equal(t, test.code.String(), span.Tag(tagConnectErrorCode))
					assert.Nil(t, span.Tag(tagGRPCStatusCode))
					assert.Nil(t, span.Tag(ext.GRPCFullMethod))
				default:
					for _, key := range []string{tagConnectErrorCode, tagGRPCStatusCode, ext.GRPCFullMethod} {
						assert.Nil(t, span.Tag(key), key)
					}
				}
				// The call returns the error that the stream failed to open with.
				assert.Equal(t, err.Error(), span.Tag(ext.ErrorMsg))
				for _, key := range peerTagKeys {
					if want, ok := test.peer[key]; ok {
						assert.EqualValues(t, want, span.Tag(key), key)
					} else {
						assert.Nil(t, span.Tag(key), key)
					}
				}
			})
		}
	}

	// The tracer calls Error while it holds the span's lock: the span records a substitute, and the
	// call still returns the original error.
	for _, rpc := range testRPCs {
		t.Run("error whose Error method panics/"+rpc.name, func(t *testing.T) {
			mt := startMockTracer(t)
			openErr := &derefError{}
			failOpen := func(connectrpc.ClientFunc) connectrpc.ClientFunc {
				return func(context.Context, connectrpc.Spec) (connectrpc.ClientStream, error) { return nil, openErr }
			}
			client := connectrpc.NewClient(connectinprocess.New(connectrpc.NewServer()), NewClientInterceptor(), failOpen)
			var err error
			require.Equal(t, callOutcome{}, outcomeOf(t, func() { _, err = rpc.call(context.Background(), client, "hello") }))
			assert.Same(t, openErr, err)
			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)
			assert.Contains(t, spans[0].Tag(ext.ErrorMsg), "Error panicked")
		})
	}

	// Recording errors neither formats them twice nor lets a formatting panic escape.
	for _, test := range []struct {
		name    string
		openErr func() error
	}{
		{"error whose Error method panics when called again", func() error { return &errorPanicsWhenCalledAgain{} }},
		{"error whose Format method panics", func() error { return formatPanicsError{} }},
	} {
		for _, rpc := range testRPCs {
			t.Run(test.name+"/"+rpc.name, func(t *testing.T) {
				mt := startMockTracer(t)
				openErr := test.openErr()
				failOpen := func(connectrpc.ClientFunc) connectrpc.ClientFunc {
					return func(context.Context, connectrpc.Spec) (connectrpc.ClientStream, error) { return nil, openErr }
				}
				client := connectrpc.NewClient(connectinprocess.New(connectrpc.NewServer()), NewClientInterceptor(), failOpen)
				var err error
				o := outcomeOf(t, func() { _, err = rpc.call(context.Background(), client, "hello") })
				require.Equal(t, callOutcome{}, o)
				assert.Equal(t, openErr, err)
				spans := mt.FinishedSpans()
				require.Len(t, spans, 1)
				assert.NotEmpty(t, spans[0].Tag(ext.ErrorMsg))
				if once, ok := openErr.(*errorPanicsWhenCalledAgain); ok {
					assert.Equal(t, int32(1), once.calls.Load())
				}
			})
		}
	}

	// A panic in the error check finishes the call span with the panic, and reaches the caller.
	for _, rpc := range testRPCs {
		t.Run("error check panics/"+rpc.name, func(t *testing.T) {
			mt := startMockTracer(t)
			failOpen := func(connectrpc.ClientFunc) connectrpc.ClientFunc {
				return func(context.Context, connectrpc.Spec) (connectrpc.ClientStream, error) {
					return nil, connectrpc.NewError(connectrpc.CodeUnavailable, "rejected")
				}
			}
			errCheck := WithErrorCheck(func(string, error) bool { panic("errCheck panic") })
			client := connectrpc.NewClient(connectinprocess.New(connectrpc.NewServer()), NewClientInterceptor(errCheck), failOpen)
			o := outcomeOf(t, func() { _, _ = rpc.call(context.Background(), client, "hello") })
			assert.Equal(t, callOutcome{panicked: true, value: "errCheck panic"}, o)
			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)
			assert.Contains(t, spans[0].Tag(ext.ErrorMsg), "errCheck panic")
		})
	}
}

// errorPanicsWhenCalledAgain returns from its first Error call and panics from the next ones.
type errorPanicsWhenCalledAgain struct{ calls atomic.Int32 }

func (e *errorPanicsWhenCalledAgain) Error() string {
	if e.calls.Add(1) > 1 {
		panic("Error called again")
	}
	return "open failed"
}

// formatPanicsError's Format method panics with a value whose Error method panics too, which fmt
// then re-raises.
type formatPanicsError struct{}

func (formatPanicsError) Error() string          { return "format panics" }
func (formatPanicsError) Format(fmt.State, rune) { panic(&derefError{}) }
