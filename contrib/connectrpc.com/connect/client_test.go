// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package connect

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	connectrpc "connectrpc.com/connect"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/x/agenttest"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/x/llmobstest"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/x/tracertest"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

type onceFormattedError struct{ calls atomic.Int32 }

func (e *onceFormattedError) Error() string {
	if e.calls.Add(1) > 1 {
		panic("error formatted more than once")
	}
	return "request failed"
}

// fakeClientConn is a StreamingClientConn whose methods can be replaced. By default, Send and
// the Close methods succeed and Receive reports the end of the stream.
type fakeClientConn struct {
	header                                     http.Header
	headerCalls                                atomic.Int32
	spec                                       func() connectrpc.Spec
	peer                                       func() connectrpc.Peer
	requestHeader                              func() http.Header
	send, receive, closeRequest, closeResponse func() error
}

func newFakeClientConn() *fakeClientConn {
	return &fakeClientConn{header: make(http.Header)}
}

func (c *fakeClientConn) Spec() connectrpc.Spec {
	if c.spec != nil {
		return c.spec()
	}
	return bidiClientSpec
}

func (c *fakeClientConn) Peer() connectrpc.Peer {
	if c.peer != nil {
		return c.peer()
	}
	return connectrpc.Peer{Addr: "localhost:8080", Protocol: connectrpc.ProtocolConnect}
}

func (c *fakeClientConn) Send(any) error             { return callOr(c.send, nil) }
func (c *fakeClientConn) Receive(any) error          { return callOr(c.receive, io.EOF) }
func (c *fakeClientConn) CloseRequest() error        { return callOr(c.closeRequest, nil) }
func (c *fakeClientConn) CloseResponse() error       { return callOr(c.closeResponse, nil) }
func (*fakeClientConn) ResponseHeader() http.Header  { return make(http.Header) }
func (*fakeClientConn) ResponseTrailer() http.Header { return make(http.Header) }

func (c *fakeClientConn) RequestHeader() http.Header {
	c.headerCalls.Add(1)
	if c.requestHeader != nil {
		return c.requestHeader()
	}
	return c.header
}

func sendHello(stream connectrpc.StreamingClientConn) { _ = stream.Send(wrapperspb.String("hello")) }

// traceFakeClient returns conn wrapped by a client interceptor configured with opts.
func traceFakeClient(ctx context.Context, conn connectrpc.StreamingClientConn, opts ...Option) connectrpc.StreamingClientConn {
	return NewClientInterceptor(opts...).WrapStreamingClient(func(context.Context, connectrpc.Spec) connectrpc.StreamingClientConn {
		return conn
	})(ctx, bidiClientSpec)
}

// streamingClientInterceptor is an interceptor that only wraps streaming clients.
type streamingClientInterceptor func(connectrpc.StreamingClientFunc) connectrpc.StreamingClientFunc

func (streamingClientInterceptor) WrapUnary(next connectrpc.UnaryFunc) connectrpc.UnaryFunc {
	return next
}

func (i streamingClientInterceptor) WrapStreamingClient(next connectrpc.StreamingClientFunc) connectrpc.StreamingClientFunc {
	return i(next)
}

func (streamingClientInterceptor) WrapStreamingHandler(next connectrpc.StreamingHandlerFunc) connectrpc.StreamingHandlerFunc {
	return next
}

// receiveHookConn passes what its conn's Receive returns through hook.
type receiveHookConn struct {
	connectrpc.StreamingClientConn
	hook func(error) error
}

func (c *receiveHookConn) Receive(message any) error {
	return c.hook(c.StreamingClientConn.Receive(message))
}

// closingServerURL returns the URL of an HTTP/1.1 server that reads each request up to the end of
// its chunked body, then closes the connection without responding. It stops when the test ends.
func closingServerURL(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				var read []byte
				buf := make([]byte, 4096)
				for !bytes.Contains(read, []byte("\r\n0\r\n\r\n")) {
					n, err := conn.Read(buf)
					if err != nil {
						return
					}
					read = append(read, buf[:n]...)
				}
			}()
		}
	}()
	return "http://" + listener.Addr().String()
}

// streamingHandlerInterceptor is an interceptor that only wraps streaming handlers.
type streamingHandlerInterceptor func(connectrpc.StreamingHandlerFunc) connectrpc.StreamingHandlerFunc

func (streamingHandlerInterceptor) WrapUnary(next connectrpc.UnaryFunc) connectrpc.UnaryFunc {
	return next
}

func (streamingHandlerInterceptor) WrapStreamingClient(next connectrpc.StreamingClientFunc) connectrpc.StreamingClientFunc {
	return next
}

func (i streamingHandlerInterceptor) WrapStreamingHandler(next connectrpc.StreamingHandlerFunc) connectrpc.StreamingHandlerFunc {
	return i(next)
}

func TestUnaryClient(t *testing.T) {
	t.Run("GET not modified", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()
		mux := http.NewServeMux()
		mux.Handle(unaryProcedure, connectrpc.NewUnaryHandler(unaryProcedure,
			func(context.Context, *connectrpc.Request[wrapperspb.StringValue]) (*connectrpc.Response[wrapperspb.StringValue], error) {
				return nil, connectrpc.NewNotModifiedError(nil)
			},
			connectrpc.WithIdempotency(connectrpc.IdempotencyNoSideEffects),
			connectrpc.WithInterceptors(NewServerInterceptor())))
		server := httptest.NewServer(mux)
		defer server.Close()
		client := connectrpc.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](server.Client(), server.URL+unaryProcedure,
			connectrpc.WithHTTPGet(),
			connectrpc.WithIdempotency(connectrpc.IdempotencyNoSideEffects),
			connectrpc.WithInterceptors(NewClientInterceptor()))

		_, err := client.CallUnary(context.Background(), connectrpc.NewRequest(wrapperspb.String("hello")))
		require.True(t, connectrpc.IsNotModifiedError(err), "%v", err)

		clientSpan, serverSpan := requireCallPair(t, mt, methodKindUnary)
		for _, span := range []*mocktracer.Span{clientSpan, serverSpan} {
			assert.Equal(t, "304", span.Tag(ext.HTTPCode), "%v", span.Tags())
			assert.Nil(t, span.Tag(ext.ErrorMsg))
			assert.Nil(t, span.Tag(tagConnectErrorCode))
		}
	})

	t.Run("panic", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()
		panicking := connectrpc.UnaryInterceptorFunc(func(connectrpc.UnaryFunc) connectrpc.UnaryFunc {
			return func(context.Context, connectrpc.AnyRequest) (connectrpc.AnyResponse, error) {
				panic("unary panic")
			}
		})
		// The first interceptor is the outermost, so the tracing one sees the panic.
		client := connectrpc.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](
			inMemoryHTTPClient{handler: http.NotFoundHandler()}, "http://unused"+unaryProcedure,
			connectrpc.WithInterceptors(NewClientInterceptor(), panicking))
		assert.PanicsWithValue(t, "unary panic", func() {
			_, _ = client.CallUnary(context.Background(), connectrpc.NewRequest(wrapperspb.String("hello")))
		})
		spans := mt.FinishedSpans()
		require.Len(t, spans, 1)
		assert.Equal(t, "connect.client", spans[0].OperationName())
		assert.Equal(t, "connectrpc", spans[0].Tag(ext.RPCSystem))
		assert.Contains(t, spans[0].Tag(ext.ErrorMsg), "unary panic")
	})

	t.Run("an error is formatted only once", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()
		failure := &onceFormattedError{}
		fail := connectrpc.UnaryInterceptorFunc(func(connectrpc.UnaryFunc) connectrpc.UnaryFunc {
			return func(context.Context, connectrpc.AnyRequest) (connectrpc.AnyResponse, error) {
				return nil, failure
			}
		})
		client := connectrpc.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](
			inMemoryHTTPClient{handler: http.NotFoundHandler()}, "http://unused"+unaryProcedure,
			connectrpc.WithInterceptors(NewClientInterceptor(), fail))

		var err error
		require.NotPanics(t, func() {
			_, err = client.CallUnary(context.Background(), connectrpc.NewRequest(wrapperspb.String("hello")))
		})
		require.Same(t, failure, err)
		assert.Equal(t, int32(1), failure.calls.Load())
		spans := mt.FinishedSpans()
		require.Len(t, spans, 1)
		assert.Equal(t, "request failed", spans[0].Tag(ext.ErrorMsg))
	})

	// connect decodes a null detail in a Connect error body as a nil detail, which it keeps.
	t.Run("null error detail", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"code":"not_found","message":"nope","details":[null,{"type":"google.protobuf.Duration","value":"CAE"}]}`)
		}))
		defer server.Close()
		client := connectrpc.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](server.Client(), server.URL+unaryProcedure,
			connectrpc.WithInterceptors(NewClientInterceptor(WithErrorDetailTags())))
		var err error
		require.Equal(t, callOutcome{}, outcomeOf(t, func() {
			_, err = client.CallUnary(context.Background(), connectrpc.NewRequest(wrapperspb.String("hello")))
		}))
		require.Equal(t, connectrpc.CodeNotFound, connectrpc.CodeOf(err), "%v", err)
		spans := mt.FinishedSpans()
		require.Len(t, spans, 1)
		assert.Equal(t, "not_found", spans[0].Tag(tagConnectErrorCode))
		// The tag's index is the detail's position in the body.
		assert.Equal(t, map[string]any{"connect.status_details._1": "seconds:1"}, tagsWithPrefix(spans[0], "connect.status_details."))
	})

	// The tracer calls Error while it holds the span's lock: the span records a substitute, and the
	// call still returns the original error.
	t.Run("error whose Error method panics", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()
		callErr := &derefError{}
		failing := connectrpc.UnaryInterceptorFunc(func(connectrpc.UnaryFunc) connectrpc.UnaryFunc {
			return func(context.Context, connectrpc.AnyRequest) (connectrpc.AnyResponse, error) { return nil, callErr }
		})
		client := connectrpc.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](
			inMemoryHTTPClient{handler: http.NotFoundHandler()}, "http://unused"+unaryProcedure,
			connectrpc.WithInterceptors(NewClientInterceptor(), failing))
		var err error
		require.Equal(t, callOutcome{}, outcomeOf(t, func() {
			_, err = client.CallUnary(context.Background(), connectrpc.NewRequest(wrapperspb.String("hello")))
		}))
		assert.Same(t, callErr, err)
		spans := mt.FinishedSpans()
		require.Len(t, spans, 1)
		assert.Contains(t, spans[0].Tag(ext.ErrorMsg), "Error panicked")
	})

	// With GODEBUG=panicnil=1, recover reports panic(nil) as no panic.
	t.Run("panic(nil)", func(t *testing.T) {
		if !runsWithPanicNil(t) {
			return
		}
		mt := mocktracer.Start()
		defer mt.Stop()
		panicking := connectrpc.UnaryInterceptorFunc(func(connectrpc.UnaryFunc) connectrpc.UnaryFunc {
			return func(context.Context, connectrpc.AnyRequest) (connectrpc.AnyResponse, error) {
				panicWith(nil)
				return nil, nil
			}
		})
		client := connectrpc.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](
			inMemoryHTTPClient{handler: http.NotFoundHandler()}, "http://unused"+unaryProcedure,
			connectrpc.WithInterceptors(NewClientInterceptor(), panicking))
		assert.Equal(t, callOutcome{panicked: true}, outcomeOf(t, func() {
			_, _ = client.CallUnary(context.Background(), connectrpc.NewRequest(wrapperspb.String("hello")))
		}))
		spans := mt.FinishedSpans()
		require.Len(t, spans, 1)
		assert.Equal(t, "panic: <nil>", spans[0].Tag(ext.ErrorMsg))
	})
}

func TestStreamingClientCallSpan(t *testing.T) {
	t.Run("finishes when the stream ends", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()
		opts := []Option{WithStreamMessages(false)}
		rig := newTestRig(t, opts, opts)
		stream := rig.client(clientStreamProcedure).CallClientStream(context.Background())
		require.NoError(t, stream.Send(wrapperspb.String("error")))
		assert.Empty(t, spansNamed(mt.FinishedSpans(), operationClient), "the call span finished before the stream ended")
		_, err := stream.CloseAndReceive()
		require.Error(t, err)
		clientSpan, _ := requireCallPair(t, mt, methodKindClientStream)
		assert.Equal(t, "internal", clientSpan.Tag(tagConnectErrorCode))
		assert.NotNil(t, clientSpan.Tag(ext.ErrorMsg))
	})

	t.Run("finishes when the context is canceled", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()
		opts := []Option{WithStreamMessages(false)}
		rig := newTestRig(t, opts, opts)
		ctx, cancel := context.WithCancel(context.Background())
		_ = rig.client(bidiProcedure).CallBidiStream(ctx)
		cancel()
		require.Eventually(t, func() bool {
			return len(spansNamed(mt.FinishedSpans(), operationClient)) == 1
		}, 5*time.Second, time.Millisecond)
		span := spansNamed(mt.FinishedSpans(), operationClient)[0]
		assert.Equal(t, "canceled", span.Tag(tagConnectErrorCode))
		assert.Nil(t, span.Tag(ext.ErrorMsg))
	})

	// The end of the context stands for an abandoned stream. A Receive that is running then and
	// returns the end of the stream shows that the caller has the RPC's result.
	for _, test := range []struct {
		name       string
		streamType connectrpc.StreamType
		// deadline ends the context with a deadline while the Receive waits for it; otherwise the
		// context is canceled while the Receive is running.
		deadline bool
		// receive is what the Receive that is running when the context ends returns.
		receive error
		// noMessage makes that Receive the first one of a client-streaming response, which then has
		// no message: CloseAndReceive fails with CodeUnimplemented, which the call span records.
		noMessage bool
		wantCode  any
		wantError bool
	}{
		{name: "end of a server stream", streamType: connectrpc.StreamTypeServer, receive: io.EOF},
		{name: "end of a server stream after the deadline", streamType: connectrpc.StreamTypeServer, deadline: true, receive: io.EOF},
		{name: "end of a bidi stream", streamType: connectrpc.StreamTypeBidi, receive: io.EOF},
		{name: "end of a client-streaming response", streamType: connectrpc.StreamTypeClient, receive: io.EOF},
		{
			name: "client-streaming response without a message", streamType: connectrpc.StreamTypeClient, noMessage: true,
			receive: io.EOF, wantCode: "unimplemented", wantError: true,
		},
		{
			name: "client-streaming response without a message after the deadline", streamType: connectrpc.StreamTypeClient,
			deadline: true, noMessage: true, receive: io.EOF, wantCode: "unimplemented", wantError: true,
		},
		{name: "server stream fails with the cancellation", streamType: connectrpc.StreamTypeServer, receive: context.Canceled, wantCode: "canceled"},
		{
			name: "server stream fails with the deadline", streamType: connectrpc.StreamTypeServer, deadline: true,
			receive: context.DeadlineExceeded, wantCode: "deadline_exceeded", wantError: true,
		},
	} {
		t.Run("the end of the response in flight when the context ends/"+test.name, func(t *testing.T) {
			// The fake clock only reaches the deadline once every goroutine of the bubble waits, so the
			// Receive is running then, however late the call's goroutine gets to it.
			synctest.Test(t, func(t *testing.T) {
				mt := mocktracer.Start()
				defer mt.Stop()
				ctx, cancel := context.WithCancel(context.Background())
				if test.deadline {
					ctx, cancel = context.WithTimeout(context.Background(), 10*time.Millisecond)
				}
				defer cancel()
				procedure := map[connectrpc.StreamType]string{
					connectrpc.StreamTypeClient: clientStreamProcedure,
					connectrpc.StreamTypeServer: serverStreamProcedure,
					connectrpc.StreamTypeBidi:   bidiProcedure,
				}[test.streamType]
				receiving, release := make(chan struct{}), make(chan struct{})
				var receives int
				conn := newFakeClientConn()
				conn.spec = func() connectrpc.Spec {
					return connectrpc.Spec{Procedure: procedure, StreamType: test.streamType, IsClient: true}
				}
				conn.receive = func() error {
					// connect reads a client-streaming response with two Receives: the second one reads
					// the end of the stream.
					if receives++; test.streamType == connectrpc.StreamTypeClient && receives == 1 && !test.noMessage {
						return nil
					}
					close(receiving)
					if test.deadline {
						<-ctx.Done()
					} else {
						<-release
					}
					return test.receive
				}
				inject := streamingClientInterceptor(func(connectrpc.StreamingClientFunc) connectrpc.StreamingClientFunc {
					return func(context.Context, connectrpc.Spec) connectrpc.StreamingClientConn { return conn }
				})
				// The first interceptor is the outermost, so the tracing one wraps the fake conn.
				client := connectrpc.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](http.DefaultClient, "http://fake.invalid"+procedure,
					connectrpc.WithInterceptors(NewClientInterceptor(), inject))
				called := make(chan error, 1)
				go func() {
					switch test.streamType {
					case connectrpc.StreamTypeClient:
						stream := client.CallClientStream(ctx)
						_ = stream.Send(wrapperspb.String("hello"))
						_, err := stream.CloseAndReceive()
						called <- err
					case connectrpc.StreamTypeServer:
						stream, err := client.CallServerStream(ctx, connectrpc.NewRequest(wrapperspb.String("hello")))
						if err != nil {
							called <- err
							return
						}
						for stream.Receive() {
						}
						_ = stream.Close()
						called <- stream.Err()
					default:
						stream := client.CallBidiStream(ctx)
						_ = stream.Send(wrapperspb.String("hello"))
						_ = stream.CloseRequest()
						_, err := stream.Receive()
						_ = stream.CloseResponse()
						called <- err
					}
				}()
				if !test.deadline {
					<-receiving
					// Returns once the context watcher has started.
					cancel()
					close(release)
				}
				var err error
				requireReturns(t, "the call", func() { err = <-called })
				switch {
				case test.noMessage:
					require.Equal(t, connectrpc.CodeUnimplemented, connectrpc.CodeOf(err), "%v", err)
				case test.wantCode == nil:
					require.True(t, err == nil || errors.Is(err, io.EOF), "%v", err)
				}

				spans := mt.FinishedSpans()
				clients := spansNamed(spans, operationClient)
				require.Len(t, clients, 1)
				assert.Equal(t, test.wantCode, clients[0].Tag(tagConnectErrorCode))
				assert.Equal(t, test.wantError, clients[0].Tag(ext.ErrorMsg) != nil, "error: %v", clients[0].Tag(ext.ErrorMsg))
				if test.wantCode == nil {
					for _, span := range spansNamed(spans, operationMessage) {
						assert.Nil(t, span.Tag(ext.ErrorMsg), "message span")
					}
				}
			})
		})
	}

	// With the span pool, a finished call span's trace may already be flushed and its spans
	// reused, so a late operation must not start a message span under it.
	t.Run("no message spans after the call span has finished", func(t *testing.T) {
		tr, agent, err := tracertest.Bootstrap(t, tracer.WithSpanPool(true), tracer.WithLogger(testutils.DiscardLogger()))
		require.NoError(t, err)
		mux := http.NewServeMux()
		mux.Handle(bidiProcedure, connectrpc.NewBidiStreamHandler(bidiProcedure, bidiHandler))
		server := newTLSServer(t, mux)
		client := connectrpc.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](server.Client(), server.URL+bidiProcedure,
			connectrpc.WithInterceptors(NewClientInterceptor()))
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
			stream := client.CallBidiStream(context.Background())
			require.NoError(t, stream.Send(wrapperspb.String("error")))
			_, err := stream.Receive()
			require.Equal(t, connectrpc.CodeInternal, connectrpc.CodeOf(err))
			_ = stream.Send(wrapperspb.String("late"))
			_, _ = stream.Receive()
			require.NoError(t, stream.CloseResponse())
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
	for _, protocol := range testProtocols {
		t.Run("server fails first/"+protocol.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()
			const procedure = "/test.connect.v1.TestService/FailFast"
			mux := http.NewServeMux()
			mux.Handle(procedure, connectrpc.NewClientStreamHandler(procedure,
				func(context.Context, *connectrpc.ClientStream[wrapperspb.StringValue]) (*connectrpc.Response[wrapperspb.StringValue], error) {
					return nil, connectrpc.NewError(connectrpc.CodeNotFound, errors.New("nope"))
				},
				connectrpc.WithInterceptors(NewServerInterceptor())))
			server := newTLSServer(t, mux)
			client := connectrpc.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](server.Client(), server.URL+procedure,
				append([]connectrpc.ClientOption{connectrpc.WithInterceptors(NewClientInterceptor())}, protocol.opts...)...)

			stream := client.CallClientStream(context.Background())
			_ = stream.Send(wrapperspb.String("hello")) // starts the request
			conn, err := stream.Conn()
			require.NoError(t, err)
			// ResponseHeader returns once the server has ended the RPC; Send fails once the
			// transport has processed the end of the stream.
			conn.ResponseHeader()
			var sendErr error
			require.Eventually(t, func() bool {
				sendErr = stream.Send(wrapperspb.String("hello"))
				return sendErr != nil
			}, 5*time.Second, time.Millisecond)
			require.ErrorIs(t, sendErr, io.EOF)
			assert.Empty(t, spansNamed(mt.FinishedSpans(), operationClient), "Send's io.EOF finished the call span")
			_, err = stream.CloseAndReceive()
			require.Equal(t, connectrpc.CodeNotFound, connectrpc.CodeOf(err))

			clientSpan, _ := requireCallPair(t, mt, methodKindClientStream)
			if protocol.grpc {
				assert.EqualValues(t, connectrpc.CodeNotFound, clientSpan.Tag(tagGRPCStatusCode))
			} else {
				assert.Equal(t, "not_found", clientSpan.Tag(tagConnectErrorCode))
			}
			assert.Contains(t, clientSpan.Tag(ext.ErrorMsg), "nope")
		})
	}

	// assertCallError checks that span records err, or no error if err is nil, with its status.
	assertCallError := func(t *testing.T, grpc bool, span *mocktracer.Span, err error) {
		t.Helper()
		if err == nil {
			assert.Nil(t, span.Tag(ext.ErrorMsg))
		} else {
			assert.Equal(t, err.Error(), span.Tag(ext.ErrorMsg))
		}
		switch {
		case grpc && err == nil:
			assert.EqualValues(t, 0, span.Tag(tagGRPCStatusCode))
		case grpc:
			assert.EqualValues(t, connectrpc.CodeOf(err), span.Tag(tagGRPCStatusCode))
		case err == nil:
			assert.Nil(t, span.Tag(tagConnectErrorCode))
		default:
			assert.Equal(t, connectrpc.CodeOf(err).String(), span.Tag(tagConnectErrorCode))
		}
	}

	// CloseAndReceive reads the single response of a client-streaming RPC with two Receives, and
	// reports a response without a message, or with more than one, as CodeUnimplemented: the call
	// span records what it returns. A caller that reads the stream through Conn() gets the call span
	// of what its Receives returned, unless they are CloseAndReceive's. Message spans record what
	// their Receive returned.
	zeroMessages := connectrpc.NewError(connectrpc.CodeUnimplemented, errors.New("unary response has zero messages"))
	multipleMessages := connectrpc.NewError(connectrpc.CodeUnimplemented, errors.New("unary response has multiple messages"))
	lost := connectrpc.NewError(connectrpc.CodeDataLoss, errors.New("lost"))
	for _, test := range []struct {
		name      string
		responses int   // the response messages that the server sends
		end       error // the error that the server ends the RPC with
		// codeEOF makes an inner interceptor code every error of the traced conn's Receive as
		// unavailable, the end of the stream included, as an interceptor that translates errors
		// would.
		codeEOF bool
		// viaConn reads the response through Conn() until a Receive fails, instead of with
		// CloseAndReceive.
		viaConn bool
		// wantErr is what the call span records, and what CloseAndReceive returns.
		wantErr error
	}{
		{name: "no response message", wantErr: zeroMessages},
		{name: "extra response message", responses: 2, wantErr: multipleMessages},
		{name: "extra response message before an error", responses: 2, end: lost, wantErr: multipleMessages},
		{name: "error after the response message", responses: 1, end: lost, wantErr: lost},
		{name: "no response message with a coded end of stream", codeEOF: true, wantErr: zeroMessages},
		{name: "coded end of stream after the response message", responses: 1, codeEOF: true},
		// A first Receive that returns the end of the stream is CloseAndReceive's.
		{name: "Conn() reader/no response message", viaConn: true, wantErr: zeroMessages},
		{name: "Conn() reader/extra response message", responses: 2, viaConn: true},
		{name: "Conn() reader/extra response message before an error", responses: 2, end: lost, viaConn: true, wantErr: lost},
		{name: "Conn() reader/error after the response message", responses: 1, end: lost, viaConn: true, wantErr: lost},
		{name: "Conn() reader/no response message with a coded end of stream", codeEOF: true, viaConn: true, wantErr: zeroMessages},
		// connect's end of stream is any error that wraps io.EOF.
		{name: "Conn() reader/coded end of stream after the response message", responses: 1, codeEOF: true, viaConn: true},
	} {
		for _, protocol := range testProtocols {
			t.Run(test.name+"/"+protocol.name, func(t *testing.T) {
				mt := mocktracer.Start()
				defer mt.Stop()
				respond := streamingHandlerInterceptor(func(connectrpc.StreamingHandlerFunc) connectrpc.StreamingHandlerFunc {
					return func(_ context.Context, conn connectrpc.StreamingHandlerConn) error {
						for conn.Receive(&wrapperspb.StringValue{}) == nil {
						}
						for range test.responses {
							if err := conn.Send(wrapperspb.String("response")); err != nil {
								return err
							}
						}
						return test.end
					}
				})
				mux := http.NewServeMux()
				mux.Handle(clientStreamProcedure, connectrpc.NewClientStreamHandler(clientStreamProcedure, clientStreamHandler,
					connectrpc.WithInterceptors(respond)))
				// received is what the traced conn's Receives return.
				var received []error
				inner := streamingClientInterceptor(func(next connectrpc.StreamingClientFunc) connectrpc.StreamingClientFunc {
					return func(ctx context.Context, spec connectrpc.Spec) connectrpc.StreamingClientConn {
						return &receiveHookConn{StreamingClientConn: next(ctx, spec), hook: func(err error) error {
							if err != nil && test.codeEOF {
								err = connectrpc.NewError(connectrpc.CodeUnavailable, err)
							}
							received = append(received, err)
							return err
						}}
					}
				})
				rig := &testRig{server: newTLSServer(t, mux), protocolOpts: append([]connectrpc.ClientOption{connectrpc.WithInterceptors(inner)}, protocol.opts...)}

				stream := rig.client(clientStreamProcedure).CallClientStream(context.Background())
				require.NoError(t, stream.Send(wrapperspb.String("hello")))
				if test.viaConn {
					conn, err := stream.Conn()
					require.NoError(t, err)
					require.NoError(t, conn.CloseRequest())
					for conn.Receive(&wrapperspb.StringValue{}) == nil {
					}
					_ = conn.CloseResponse()
				} else {
					_, err := stream.CloseAndReceive()
					if test.wantErr == nil {
						require.NoError(t, err)
					} else {
						require.EqualError(t, err, test.wantErr.Error())
						require.Equal(t, connectrpc.CodeOf(test.wantErr), connectrpc.CodeOf(err))
					}
				}

				spans := mt.FinishedSpans()
				calls := spansNamed(spans, operationClient)
				require.Len(t, calls, 1)
				assertCallError(t, protocol.grpc, calls[0], test.wantErr)
				// One message span per Send and per Receive, in that order.
				messages := spansNamed(spans, operationMessage)
				require.Len(t, messages, 1+len(received))
				assert.Nil(t, messages[0].Tag(ext.ErrorMsg), "Send")
				for i, err := range received {
					if err == nil || (errors.Is(err, io.EOF) && connectrpc.CodeOf(err) == connectrpc.CodeUnknown) {
						assert.Nil(t, messages[1+i].Tag(ext.ErrorMsg), "Receive %d", i+1)
					} else {
						assert.Equal(t, err.Error(), messages[1+i].Tag(ext.ErrorMsg), "Receive %d", i+1)
					}
				}
			})
		}
	}

	// connect reports a response that never comes, because the server closes the connection, as an
	// unavailable error that wraps io.ErrUnexpectedEOF. Before v1.17 it wrapped io.EOF, the shape
	// the coded end-of-stream rows above cover.
	for _, protocol := range testProtocols {
		if protocol.name == "grpc" {
			// gRPC requires HTTP/2.
			continue
		}
		t.Run("connection closed without a response/"+protocol.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()
			transport := &http.Transport{}
			defer transport.CloseIdleConnections()
			client := connectrpc.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](&http.Client{Transport: transport},
				closingServerURL(t)+clientStreamProcedure, append([]connectrpc.ClientOption{connectrpc.WithInterceptors(NewClientInterceptor())}, protocol.opts...)...)
			var err error
			requireReturns(t, "the call", func() {
				stream := client.CallClientStream(context.Background())
				_ = stream.Send(wrapperspb.String("hello"))
				_, err = stream.CloseAndReceive()
			})
			require.Error(t, err)
			calls := spansNamed(mt.FinishedSpans(), operationClient)
			require.Len(t, calls, 1)
			assertCallError(t, protocol.grpc, calls[0], err)
		})
	}

	sentinelEOF := connectrpc.NewError(connectrpc.CodeUnknown, io.EOF)
	codedEOF := connectrpc.NewError(connectrpc.CodeInternal, io.EOF)
	nope := connectrpc.NewError(connectrpc.CodeNotFound, errors.New("nope"))
	unavailable := connectrpc.NewError(connectrpc.CodeUnavailable, errors.New("unavailable"))
	for _, test := range []struct {
		name string
		conn func(*fakeClientConn)
		// run returns the errors of the operations it runs, which must be the conn's own.
		run       func(connectrpc.StreamingClientConn) []error
		wantErrs  []error
		wantCode  any
		wantError string // a substring of the recorded error; empty if none may be recorded
	}{
		{
			name:     "end of stream",
			run:      func(s connectrpc.StreamingClientConn) []error { return []error{s.Receive(nil)} },
			wantErrs: []error{io.EOF},
		},
		{
			name: "Send EOF defers to Receive", conn: func(c *fakeClientConn) { c.send, c.receive = returns(sentinelEOF), returns(nope) },
			run: func(s connectrpc.StreamingClientConn) []error {
				return []error{s.Send(wrapperspb.String("hello")), s.Receive(nil)}
			},
			wantErrs: []error{sentinelEOF, nope}, wantCode: "not_found", wantError: "nope",
		},
		{
			name: "coded EOF from Send", conn: func(c *fakeClientConn) { c.send = returns(codedEOF) },
			run:      func(s connectrpc.StreamingClientConn) []error { return []error{s.Send(wrapperspb.String("hello"))} },
			wantErrs: []error{codedEOF}, wantCode: "internal", wantError: "EOF",
		},
		{
			name: "coded EOF from Receive", conn: func(c *fakeClientConn) { c.receive = returns(codedEOF) },
			run:      func(s connectrpc.StreamingClientConn) []error { return []error{s.Receive(nil)} },
			wantErrs: []error{codedEOF}, wantCode: "internal", wantError: "EOF",
		},
		{
			name: "CloseRequest error", conn: func(c *fakeClientConn) { c.closeRequest = returns(unavailable) },
			run:      func(s connectrpc.StreamingClientConn) []error { return []error{s.CloseRequest()} },
			wantErrs: []error{unavailable}, wantCode: "unavailable", wantError: "unavailable",
		},
		{
			name:     "CloseResponse",
			run:      func(s connectrpc.StreamingClientConn) []error { return []error{s.CloseResponse()} },
			wantErrs: []error{nil},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()
			conn := newFakeClientConn()
			if test.conn != nil {
				test.conn(conn)
			}
			errs := test.run(traceFakeClient(context.Background(), conn, WithStreamMessages(false)))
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

	// A panic while recovering from a panic in a conn method would replace the original panic.
	t.Run("reads the spec and peer only once", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()
		var peerCalls atomic.Int32
		conn := newFakeClientConn()
		conn.spec = func() connectrpc.Spec { panic("spec panic") }
		conn.peer = func() connectrpc.Peer {
			if peerCalls.Add(1) > 1 {
				panic("peer panic")
			}
			return connectrpc.Peer{Addr: "localhost:8080", Protocol: connectrpc.ProtocolConnect}
		}
		conn.receive = returns(nil)
		stream := traceFakeClient(context.Background(), conn)
		assert.NotPanics(t, func() { _ = stream.Send(wrapperspb.String("hello")) })
		assert.NotPanics(t, func() { _ = stream.Receive(&wrapperspb.StringValue{}) })
		assert.NotPanics(t, func() { _ = stream.CloseRequest() })
		assert.NotPanics(t, func() { _ = stream.CloseResponse() })
		assert.Len(t, spansNamed(mt.FinishedSpans(), operationClient), 1)
		assert.Len(t, spansNamed(mt.FinishedSpans(), operationMessage), 2)
	})
}

func TestStreamingClientErrorCheckReentry(t *testing.T) {
	boom := connectrpc.NewError(connectrpc.CodeInternal, errors.New("boom"))
	for _, test := range []struct {
		name string
		conn func(*fakeClientConn)
		// expired makes the stream's context done from the start, so the watcher ends it.
		expired bool
		run     func(connectrpc.StreamingClientConn)
	}{
		{
			name: "terminal Receive", conn: func(c *fakeClientConn) { c.receive = returns(boom) },
			run: func(stream connectrpc.StreamingClientConn) { _ = stream.Receive(nil) },
		},
		{name: "terminal Send", conn: func(c *fakeClientConn) { c.send = returns(boom) }, run: sendHello},
		{name: "context watcher", expired: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()
			var stream connectrpc.StreamingClientConn
			ready, reentered := make(chan struct{}), make(chan struct{})
			var once sync.Once
			errCheck := WithErrorCheck(func(string, error) bool {
				<-ready
				_ = stream.CloseResponse()
				once.Do(func() { close(reentered) })
				return true
			})
			ctx := context.Background()
			if test.expired {
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, time.Unix(0, 0))
				defer cancel()
			}
			conn := newFakeClientConn()
			if test.conn != nil {
				test.conn(conn)
			}
			stream = traceFakeClient(ctx, conn, WithStreamMessages(false), errCheck)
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
	connectEOF := connectrpc.NewError(connectrpc.CodeUnknown, io.EOF)
	receive := func(stream connectrpc.StreamingClientConn) { _ = stream.Receive(nil) }
	for _, test := range []struct {
		name string
		opts func() []Option
		conn func(*fakeClientConn) // nil if creating the connection panics with wantPanic
		op   func(connectrpc.StreamingClientConn)
		// unknownProtocol is set if the panic happens before the conn reports its protocol: the call
		// span then has none of the protocol's tags.
		unknownProtocol bool
		wantPanic       any
		// panicNil runs the case with GODEBUG=panicnil=1, with which recover reports a panic(nil),
		// such as the one wantPanic then stands for, as no panic.
		panicNil  bool
		wantSpans int
	}{
		{name: "creating the connection", unknownProtocol: true, wantPanic: "constructor panic", wantSpans: 1},
		{
			name: "creating the connection with an error that panics when unwrapped", unknownProtocol: true,
			wantPanic: wrappedDerefError, wantSpans: 1,
		},
		{
			name: "reading the peer", unknownProtocol: true, wantPanic: "peer panic", wantSpans: 1,
			conn: func(c *fakeClientConn) { c.peer = func() connectrpc.Peer { panic("peer panic") } },
		},
		{
			name: "reading the request header", wantPanic: "header panic", wantSpans: 1,
			conn: func(c *fakeClientConn) { c.requestHeader = func() http.Header { panic("header panic") } },
		},
		{name: "Send", conn: func(c *fakeClientConn) { c.send = panics("send panic") }, op: sendHello, wantPanic: "send panic", wantSpans: 2},
		{
			name: "Receive", conn: func(c *fakeClientConn) { c.receive = panics("receive panic") },
			op: func(stream connectrpc.StreamingClientConn) { _ = stream.Receive(nil) }, wantPanic: "receive panic", wantSpans: 2,
		},
		{
			name: "Receive with an error that panics when unwrapped", conn: func(c *fakeClientConn) { c.receive = panics(wrappedDerefError) },
			op: func(stream connectrpc.StreamingClientConn) { _ = stream.Receive(nil) }, wantPanic: wrappedDerefError, wantSpans: 2,
		},
		{
			name: "Send with an error that panics when unwrapped", conn: func(c *fakeClientConn) { c.send = panics(wrappedDerefError) },
			op: sendHello, wantPanic: wrappedDerefError, wantSpans: 2,
		},
		{
			name: "Receive with io.EOF", opts: func() []Option { return []Option{WithStreamMessages(false)} },
			conn: func(c *fakeClientConn) { c.receive = panics(io.EOF) },
			op:   func(stream connectrpc.StreamingClientConn) { _ = stream.Receive(nil) }, wantPanic: io.EOF, wantSpans: 1,
		},
		// A Send that returns connect's end-of-stream signal doesn't end the stream, but a panic with
		// it does.
		{name: "Send with io.EOF", conn: func(c *fakeClientConn) { c.send = panics(io.EOF) }, op: sendHello, wantPanic: io.EOF, wantSpans: 2},
		{
			name: "Send with connect's io.EOF", conn: func(c *fakeClientConn) { c.send = panics(connectEOF) },
			op: sendHello, wantPanic: connectEOF, wantSpans: 2,
		},
		{
			name: "CloseRequest", conn: func(c *fakeClientConn) { c.closeRequest = panics("close request panic") },
			op: func(stream connectrpc.StreamingClientConn) { _ = stream.CloseRequest() }, wantPanic: "close request panic", wantSpans: 1,
		},
		{
			name: "CloseResponse", conn: func(c *fakeClientConn) { c.closeResponse = panics("close response panic") },
			op: func(stream connectrpc.StreamingClientConn) { _ = stream.CloseResponse() }, wantPanic: "close response panic", wantSpans: 1,
		},
		{
			// The option runs for the call span first, then panics for the message span.
			name: "starting a message span", conn: func(*fakeClientConn) {}, op: sendHello, wantPanic: "span option panic", wantSpans: 1,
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
			opts: func() []Option { return []Option{WithErrorCheck(func(string, error) bool { panic("errCheck panic") })} },
			conn: func(c *fakeClientConn) { c.send = returns(connectrpc.NewError(connectrpc.CodeInternal, io.EOF)) },
		},
		{
			name: "creating the connection with an error whose Error method panics", unknownProtocol: true,
			wantPanic: errorPanics, wantSpans: 1,
		},
		{
			name: "Receive with an error whose Error method panics", conn: func(c *fakeClientConn) { c.receive = panics(errorPanics) },
			op: receive, wantPanic: errorPanics, wantSpans: 2,
		},
		{name: "creating the connection with nil", unknownProtocol: true, panicNil: true, wantSpans: 1},
		{name: "Receive with nil", conn: func(c *fakeClientConn) { c.receive = panics(nil) }, op: receive, panicNil: true, wantSpans: 2},
		{
			name: "error check with nil", op: sendHello, panicNil: true, wantSpans: 2,
			opts: func() []Option {
				return []Option{WithErrorCheck(func(string, error) bool { panicWith(nil); return true })}
			},
			conn: func(c *fakeClientConn) { c.send = returns(connectrpc.NewError(connectrpc.CodeInternal, io.EOF)) },
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.panicNil && !runsWithPanicNil(t) {
				return
			}
			mt := mocktracer.Start()
			defer mt.Stop()
			var opts []Option
			if test.opts != nil {
				opts = test.opts()
			}
			newConn := NewClientInterceptor(opts...).WrapStreamingClient(func(context.Context, connectrpc.Spec) connectrpc.StreamingClientConn {
				if test.conn == nil {
					panic(test.wantPanic)
				}
				conn := newFakeClientConn()
				test.conn(conn)
				return conn
			})
			assert.PanicsWithValue(t, test.wantPanic, func() {
				stream := newConn(context.Background(), bidiClientSpec)
				if test.op != nil {
					test.op(stream)
				}
			})
			spans := mt.FinishedSpans()
			require.Len(t, spans, test.wantSpans)
			for _, span := range spans {
				assert.NotNil(t, span.Tag(ext.ErrorMsg), span.OperationName())
			}
			calls := spansNamed(spans, operationClient)
			require.Len(t, calls, 1)
			wantSystem, wantCode := any("connectrpc"), any("unknown")
			if test.unknownProtocol {
				wantSystem, wantCode = nil, nil
			}
			assert.Equal(t, wantSystem, calls[0].Tag(ext.RPCSystem))
			assert.Equal(t, wantCode, calls[0].Tag(tagConnectErrorCode))
		})
	}
}

// goexitInterceptor calls runtime.Goexit when a client opens a call, as t.FailNow does in a test
// interceptor: once the transport has opened it if afterOpen is set.
type goexitInterceptor struct{ afterOpen bool }

func (i goexitInterceptor) WrapUnary(next connectrpc.UnaryFunc) connectrpc.UnaryFunc {
	return func(ctx context.Context, request connectrpc.AnyRequest) (connectrpc.AnyResponse, error) {
		if i.afterOpen {
			_, _ = next(ctx, request)
		}
		runtime.Goexit()
		return nil, nil
	}
}

func (i goexitInterceptor) WrapStreamingClient(next connectrpc.StreamingClientFunc) connectrpc.StreamingClientFunc {
	return func(ctx context.Context, spec connectrpc.Spec) connectrpc.StreamingClientConn {
		if i.afterOpen {
			_ = next(ctx, spec)
		}
		runtime.Goexit()
		return nil
	}
}

func (goexitInterceptor) WrapStreamingHandler(next connectrpc.StreamingHandlerFunc) connectrpc.StreamingHandlerFunc {
	return next
}

// TestClientOpenGoexit checks that the call span finishes without an error when the code that opens
// the call calls runtime.Goexit, as t.FailNow does in a test interceptor or fake transport.
func TestClientOpenGoexit(t *testing.T) {
	type client = connectrpc.Client[wrapperspb.StringValue, wrapperspb.StringValue]
	rpcs := []struct {
		name, procedure, kind string
		call                  func(*client)
	}{
		{
			name: "unary", procedure: unaryProcedure, kind: methodKindUnary,
			call: func(c *client) {
				_, _ = c.CallUnary(context.Background(), connectrpc.NewRequest(wrapperspb.String("hello")))
			},
		},
		{name: "client", procedure: clientStreamProcedure, kind: methodKindClientStream, call: func(c *client) { c.CallClientStream(context.Background()) }},
		{
			name: "server", procedure: serverStreamProcedure, kind: methodKindServerStream,
			call: func(c *client) {
				_, _ = c.CallServerStream(context.Background(), connectrpc.NewRequest(wrapperspb.String("hello")))
			},
		},
		{name: "bidi", procedure: bidiProcedure, kind: methodKindBidiStream, call: func(c *client) { c.CallBidiStream(context.Background()) }},
	}
	for _, test := range []struct {
		name string
		// afterOpen calls runtime.Goexit once the transport has opened the call: it has then sent a
		// unary call, and created a stream's connection.
		afterOpen bool
		// panicNil runs the case with GODEBUG=panicnil=1, with which recover reports runtime.Goexit and
		// a panic(nil) alike.
		panicNil bool
	}{
		{name: "before the transport"},
		{name: "after the transport", afterOpen: true},
		{name: "with panicnil", afterOpen: true, panicNil: true},
	} {
		for _, rpc := range rpcs {
			t.Run(test.name+"/"+rpc.name, func(t *testing.T) {
				if test.panicNil && !runsWithPanicNil(t) {
					return
				}
				mt := mocktracer.Start()
				defer mt.Stop()
				rig := newTestRig(t, nil, nil, connectrpc.WithGRPC(), connectrpc.WithInterceptors(goexitInterceptor{afterOpen: test.afterOpen}))
				assert.Equal(t, callOutcome{goexit: true}, outcomeOf(t, func() { rpc.call(rig.client(rpc.procedure)) }))

				assert.Empty(t, mt.OpenSpans())
				calls := spansNamed(mt.FinishedSpans(), operationClient)
				require.Len(t, calls, 1)
				span := calls[0]
				assert.Equal(t, rpc.kind, span.Tag(tagMethodKind))
				assert.Nil(t, span.Tag(ext.ErrorMsg))
				// A unary call reports its protocol before it is opened, a stream once its connection
				// reaches the tracing interceptor, which it never does here.
				if rpc.kind == methodKindUnary {
					assert.Equal(t, "grpc", span.Tag(ext.RPCSystem))
					assert.EqualValues(t, 0, span.Tag(tagGRPCStatusCode))
				} else {
					assert.Nil(t, span.Tag(ext.RPCSystem))
					assert.Nil(t, span.Tag(tagGRPCStatusCode))
				}
			})
		}
	}
}

// TestStreamingClientGoexit checks that runtime.Goexit in a connection, as t.FailNow calls it in a
// fake one, leaves no span open: the spans that it interrupts finish without an error, as on a
// return, and the call span once the stream ends.
func TestStreamingClientGoexit(t *testing.T) {
	// goexitOnce calls runtime.Goexit the first time that it is called, then returns nil: the stream
	// can then still be ended.
	goexitOnce := func() func() error {
		var called atomic.Bool
		return func() error {
			if !called.Swap(true) {
				runtime.Goexit()
			}
			return nil
		}
	}
	for _, test := range []struct {
		name string
		opts []Option
		spec connectrpc.Spec       // bidiClientSpec if zero
		conn func(*fakeClientConn) // nil if creating the connection calls runtime.Goexit
		op   func(connectrpc.StreamingClientConn)
		// unknownProtocol is set if runtime.Goexit is called before the conn reports its protocol: the
		// call span then has none of the protocol's tags.
		unknownProtocol bool
		wantSpans       int
	}{
		{name: "creating the connection", unknownProtocol: true, wantSpans: 1},
		{
			name: "reading the peer", unknownProtocol: true, wantSpans: 1,
			conn: func(c *fakeClientConn) {
				c.peer = func() connectrpc.Peer {
					runtime.Goexit()
					return connectrpc.Peer{}
				}
			},
		},
		{
			name: "reading the request header", wantSpans: 1,
			conn: func(c *fakeClientConn) {
				c.requestHeader = func() http.Header {
					runtime.Goexit()
					return nil
				}
			},
		},
		{name: "creating the connection without a call span", opts: []Option{WithStreamCalls(false)}},
		{name: "Send", conn: func(c *fakeClientConn) { c.send = goexitOnce() }, op: sendHello, wantSpans: 2},
		{
			name: "Receive", conn: func(c *fakeClientConn) { c.receive = goexitOnce() },
			op: func(stream connectrpc.StreamingClientConn) { _ = stream.Receive(nil) }, wantSpans: 2,
		},
		{
			// A second Receive that returned a message would make the call span record that the
			// response has more than one (see endReceive).
			name: "second Receive of a client-streaming RPC",
			spec: connectrpc.Spec{Procedure: clientStreamProcedure, StreamType: connectrpc.StreamTypeClient, IsClient: true},
			conn: func(c *fakeClientConn) {
				goexit := goexitOnce()
				var receives atomic.Int32
				c.receive = func() error {
					if receives.Add(1) == 1 {
						return nil
					}
					return goexit()
				}
			},
			op: func(stream connectrpc.StreamingClientConn) {
				_ = stream.Receive(nil) // the message
				_ = stream.Receive(nil)
			},
			wantSpans: 3,
		},
		{
			name: "CloseRequest", conn: func(c *fakeClientConn) { c.closeRequest = goexitOnce() },
			op: func(stream connectrpc.StreamingClientConn) { _ = stream.CloseRequest() }, wantSpans: 1,
		},
		{
			name: "CloseResponse", conn: func(c *fakeClientConn) { c.closeResponse = goexitOnce() },
			op: func(stream connectrpc.StreamingClientConn) { _ = stream.CloseResponse() }, wantSpans: 1,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()
			newConn := NewClientInterceptor(test.opts...).WrapStreamingClient(func(context.Context, connectrpc.Spec) connectrpc.StreamingClientConn {
				if test.conn == nil {
					runtime.Goexit()
				}
				conn := newFakeClientConn()
				test.conn(conn)
				return conn
			})
			spec := test.spec
			if spec == (connectrpc.Spec{}) {
				spec = bidiClientSpec
			}
			var stream connectrpc.StreamingClientConn
			assert.Equal(t, callOutcome{goexit: true}, outcomeOf(t, func() {
				stream = newConn(context.Background(), spec)
				test.op(stream)
			}))
			if stream != nil {
				// The stream's owner still ends it.
				require.NoError(t, stream.CloseResponse())
			}

			assert.Empty(t, mt.OpenSpans())
			spans := mt.FinishedSpans()
			require.Len(t, spans, test.wantSpans)
			for _, span := range spans {
				assert.Nil(t, span.Tag(ext.ErrorMsg), span.OperationName())
			}
			if test.wantSpans == 0 {
				return
			}
			calls := spansNamed(spans, operationClient)
			require.Len(t, calls, 1)
			var wantSystem any = "connectrpc"
			if test.unknownProtocol {
				wantSystem = nil
			}
			assert.Equal(t, wantSystem, calls[0].Tag(ext.RPCSystem))
			assert.Nil(t, calls[0].Tag(tagConnectErrorCode))
		})
	}
}

// TestServerStreamRequestGoexit checks that the call span of a server-streaming RPC finishes
// without an error when the Send or CloseRequest that connect.Client.CallServerStream runs calls
// runtime.Goexit, as t.FailNow does in a test interceptor or fake connection: CallServerStream
// then neither closes the stream nor returns it, and the context of the call never ends.
func TestServerStreamRequestGoexit(t *testing.T) {
	goexit := func() error {
		runtime.Goexit()
		return nil
	}
	for _, test := range []struct {
		name     string
		conn     func(*fakeClientConn)
		panicNil bool
	}{
		{name: "Send", conn: func(c *fakeClientConn) { c.send = goexit }},
		{name: "CloseRequest", conn: func(c *fakeClientConn) { c.closeRequest = goexit }},
		{name: "Send with panicnil", conn: func(c *fakeClientConn) { c.send = goexit }, panicNil: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.panicNil && !runsWithPanicNil(t) {
				return
			}
			mt := mocktracer.Start()
			defer mt.Stop()
			fake := streamingClientInterceptor(func(connectrpc.StreamingClientFunc) connectrpc.StreamingClientFunc {
				return func(_ context.Context, spec connectrpc.Spec) connectrpc.StreamingClientConn {
					conn := newFakeClientConn()
					conn.spec = func() connectrpc.Spec { return spec }
					test.conn(conn)
					return conn
				}
			})
			client := connectrpc.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](
				http.DefaultClient, "http://localhost"+serverStreamProcedure,
				connectrpc.WithInterceptors(NewClientInterceptor(), fake),
			)
			assert.Equal(t, callOutcome{goexit: true}, outcomeOf(t, func() {
				_, _ = client.CallServerStream(context.Background(), connectrpc.NewRequest(wrapperspb.String("hello")))
			}))

			assert.Empty(t, mt.OpenSpans())
			calls := spansNamed(mt.FinishedSpans(), operationClient)
			require.Len(t, calls, 1)
			assert.Equal(t, methodKindServerStream, calls[0].Tag(tagMethodKind))
			assert.Nil(t, calls[0].Tag(ext.ErrorMsg))
		})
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

// TestClientConnectionReset checks that a client span records the failure of a call whose
// connection the server resets: connect reports it as CodeCanceled since v1.21.1, although the
// caller didn't cancel the call.
func TestClientConnectionReset(t *testing.T) {
	for _, rpc := range []struct {
		name string
		// call makes the RPC and returns the caller's error. reset resets the server's connections;
		// handling is closed once the unary handler runs.
		call           func(t *testing.T, rig *testRig, handling <-chan struct{}, reset func()) error
		failedMessages int
	}{
		{
			name: "unary",
			call: func(t *testing.T, rig *testRig, handling <-chan struct{}, reset func()) error {
				go func() {
					select {
					case <-handling:
						reset()
					case <-t.Context().Done():
					}
				}()
				_, err := rig.client(unaryProcedure).CallUnary(context.Background(), connectrpc.NewRequest(wrapperspb.String("hello")))
				return err
			},
		},
		{
			name: "server stream", failedMessages: 1,
			call: func(t *testing.T, rig *testRig, _ <-chan struct{}, reset func()) error {
				stream, err := rig.client(serverStreamProcedure).CallServerStream(context.Background(), connectrpc.NewRequest(wrapperspb.String("hello")))
				require.NoError(t, err)
				require.True(t, stream.Receive(), "%v", stream.Err())
				reset()
				require.False(t, stream.Receive())
				err = stream.Err()
				_ = stream.Close()
				return err
			},
		},
	} {
		for _, protocol := range testProtocols {
			t.Run(rpc.name+"/"+protocol.name, func(t *testing.T) {
				mt := mocktracer.Start()
				defer mt.Stop()
				handling := make(chan struct{})
				// A transport may retry the request on a new connection.
				handled := sync.OnceFunc(func() { close(handling) })
				mux := http.NewServeMux()
				mux.Handle(unaryProcedure, connectrpc.NewUnaryHandler(unaryProcedure,
					func(ctx context.Context, _ *connectrpc.Request[wrapperspb.StringValue]) (*connectrpc.Response[wrapperspb.StringValue], error) {
						handled()
						<-ctx.Done()
						return nil, ctx.Err()
					}))
				mux.Handle(serverStreamProcedure, connectrpc.NewServerStreamHandler(serverStreamProcedure,
					func(ctx context.Context, _ *connectrpc.Request[wrapperspb.StringValue], stream *connectrpc.ServerStream[wrapperspb.StringValue]) error {
						if err := stream.Send(wrapperspb.String("first")); err != nil {
							return err
						}
						<-ctx.Done()
						return ctx.Err()
					}))
				server := httptest.NewUnstartedServer(mux)
				listener := &resettingListener{Listener: server.Listener}
				server.Listener = listener
				server.Config.ErrorLog = log.New(io.Discard, "", 0)
				rig := &testRig{server: startTLSServer(t, server), protocolOpts: protocol.opts}

				err := rpc.call(t, rig, handling, listener.reset)
				require.Error(t, err)
				require.NotErrorIs(t, err, io.EOF)
				code := connectrpc.CodeOf(err)
				t.Logf("connect %s: the caller got %q (%v)", connectrpc.Version, err, code)

				spans := mt.FinishedSpans()
				calls := spansNamed(spans, operationClient)
				require.Len(t, calls, 1)
				if protocol.grpc {
					assert.EqualValues(t, code, calls[0].Tag(tagGRPCStatusCode))
				} else {
					assert.Equal(t, code.String(), calls[0].Tag(tagConnectErrorCode))
				}
				assert.Equal(t, err.Error(), calls[0].Tag(ext.ErrorMsg))
				var failedMessages int
				for _, span := range spansNamed(spans, operationMessage) {
					if span.Tag(ext.ErrorMsg) != nil {
						failedMessages++
					}
				}
				assert.Equal(t, rpc.failedMessages, failedMessages, "the Receive that failed")
			})
		}
	}
}

// rstCancelClient fails every request as net/http does when the peer resets the HTTP/2 stream with
// CANCEL.
type rstCancelClient struct{}

func (rstCancelClient) Do(*http.Request) (*http.Response, error) {
	return nil, errors.New("stream error: stream ID 1; CANCEL; received from peer")
}

// pastDeadlineContext has a deadline that has passed, but its timer hasn't fired yet: Err is nil.
type pastDeadlineContext struct{ context.Context }

func (pastDeadlineContext) Deadline() (time.Time, bool) { return time.Now().Add(-time.Second), true }

// TestClientPeerStreamCancel checks that a client span records a peer's RST_STREAM(CANCEL) on a
// call that the caller didn't cancel, whichever code connect reports it with: CodeCanceled, or
// since v1.20.0 CodeDeadlineExceeded once the call's deadline has passed.
func TestClientPeerStreamCancel(t *testing.T) {
	for _, test := range []struct {
		name string
		ctx  context.Context
	}{
		{name: "live call", ctx: context.Background()},
		{name: "deadline passed, timer not fired", ctx: pastDeadlineContext{context.Background()}},
	} {
		t.Run(test.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()
			client := connectrpc.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](rstCancelClient{}, "http://unused"+unaryProcedure,
				connectrpc.WithInterceptors(NewClientInterceptor()))
			_, err := client.CallUnary(test.ctx, connectrpc.NewRequest(wrapperspb.String("hello")))
			require.Error(t, err)
			t.Logf("connect %s: the caller got %q (%v)", connectrpc.Version, err, connectrpc.CodeOf(err))

			calls := spansNamed(mt.FinishedSpans(), operationClient)
			require.Len(t, calls, 1)
			assert.Equal(t, connectrpc.CodeOf(err).String(), calls[0].Tag(tagConnectErrorCode))
			assert.Equal(t, err.Error(), calls[0].Tag(ext.ErrorMsg))
		})
	}
}

// TestClientLocalCancellation checks that a client span records a CodeCanceled error that the call
// returns while its context isn't done and that the server didn't send, such as connect v1.21.1's
// error for a connection reset, and that other cancellations stay suppressed by default.
func TestClientLocalCancellation(t *testing.T) {
	reset := connectrpc.NewError(connectrpc.CodeCanceled, errors.New("read tcp: connection reset by peer"))
	// A server's CodeCanceled, as connect decodes it from the response.
	sent := connectrpc.NewWireError(connectrpc.CodeCanceled, errors.New("canceled"))
	rejectAll := WithErrorCheck(func(string, error) bool { return false })
	for _, test := range []struct {
		name string
		opts []Option
		// err is what the call returns, once it has canceled the call's context if cancel is set.
		err       error
		cancel    bool
		wantError bool
	}{
		{name: "local cancellation of a live call", err: reset, wantError: true},
		{name: "local cancellation once the context is canceled", err: reset, cancel: true},
		{name: "server's cancellation", err: sent},
		{name: "wrapped server's cancellation", err: fmt.Errorf("call: %w", sent)},
		// An interceptor inside the tracing one adds context to the server's error.
		{name: "server's cancellation in another connect error", err: connectrpc.NewError(connectrpc.CodeCanceled, fmt.Errorf("upstream: %w", sent))},
		// An interceptor inside the tracing one joins its own error with the server's.
		{name: "server's cancellation joined after a local one", err: errors.Join(reset, sent)},
		{name: "uncoded cancellation", err: context.Canceled},
		// What connect returns once an interceptor inside the tracing one has canceled the context
		// that it passed on.
		{name: "cancellation within the call", err: connectrpc.NewError(connectrpc.CodeCanceled, context.Canceled)},
		{name: "the error check rejects a local cancellation", opts: []Option{rejectAll}, err: reset},
		{name: "without non-error codes, server's cancellation", opts: []Option{NonErrorCodes()}, err: sent, wantError: true},
		{
			name: "without non-error codes, local cancellation once the context is canceled", opts: []Option{NonErrorCodes()},
			err: reset, cancel: true, wantError: true,
		},
		{
			name: "other non-error codes, local cancellation once the context is canceled", opts: []Option{NonErrorCodes(connectrpc.CodeNotFound)},
			err: reset, cancel: true, wantError: true,
		},
	} {
		t.Run(test.name+"/unary", func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			fail := connectrpc.UnaryInterceptorFunc(func(connectrpc.UnaryFunc) connectrpc.UnaryFunc {
				return func(context.Context, connectrpc.AnyRequest) (connectrpc.AnyResponse, error) {
					if test.cancel {
						cancel()
					}
					return nil, test.err
				}
			})
			// The first interceptor is the outermost, so the tracing one sees the error.
			client := connectrpc.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](
				inMemoryHTTPClient{handler: http.NotFoundHandler()}, "http://unused"+unaryProcedure,
				connectrpc.WithInterceptors(NewClientInterceptor(test.opts...), fail))
			_, err := client.CallUnary(ctx, connectrpc.NewRequest(wrapperspb.String("hello")))
			require.ErrorIs(t, err, test.err)

			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)
			assert.Equal(t, "canceled", spans[0].Tag(tagConnectErrorCode))
			assert.Equal(t, test.wantError, spans[0].Tag(ext.ErrorMsg) != nil, "error: %v", spans[0].Tag(ext.ErrorMsg))
		})

		t.Run(test.name+"/stream", func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			conn := newFakeClientConn()
			conn.receive = func() error {
				if test.cancel {
					cancel()
				}
				return test.err
			}
			traced := traceFakeClient(ctx, conn, test.opts...)
			require.ErrorIs(t, traced.Receive(&wrapperspb.StringValue{}), test.err)

			spans := mt.FinishedSpans()
			for _, operation := range []string{operationClient, operationMessage} {
				named := spansNamed(spans, operation)
				require.Len(t, named, 1, operation)
				assert.Equal(t, "canceled", named[0].Tag(tagConnectErrorCode), operation)
				assert.Equal(t, test.wantError, named[0].Tag(ext.ErrorMsg) != nil, "%s error: %v", operation, named[0].Tag(ext.ErrorMsg))
			}
		})
	}

	// The call span finishes once a Send in flight returns, after the context has been canceled: the
	// context was live when the Receive returned its error.
	t.Run("the state of the context when the error is returned decides", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		sending := make(chan struct{})
		conn := newFakeClientConn()
		conn.send = func() error {
			close(sending)
			<-ctx.Done()
			return ctx.Err()
		}
		conn.receive = returns(reset)
		traced := traceFakeClient(ctx, conn, WithStreamMessages(false))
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
		assert.Equal(t, "canceled", calls[0].Tag(tagConnectErrorCode))
		assert.Equal(t, reset.Error(), calls[0].Tag(ext.ErrorMsg))
	})

	// connect decodes a server's CodeCanceled as a wire error over every protocol and type of call.
	for _, protocol := range testProtocols {
		t.Run("server's cancellation over "+protocol.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()
			rig := newTestRig(t, nil, nil, protocol.opts...)
			_, err := rig.client(unaryProcedure).CallUnary(context.Background(), connectrpc.NewRequest(wrapperspb.String("canceled")))
			require.Equal(t, connectrpc.CodeCanceled, connectrpc.CodeOf(err), "%v", err)
			require.True(t, connectrpc.IsWireError(err), "%v", err)
			stream, err := rig.client(serverStreamProcedure).CallServerStream(context.Background(), connectrpc.NewRequest(wrapperspb.String("canceled")))
			require.NoError(t, err)
			require.False(t, stream.Receive())
			require.Equal(t, connectrpc.CodeCanceled, connectrpc.CodeOf(stream.Err()), "%v", stream.Err())
			require.True(t, connectrpc.IsWireError(stream.Err()), "%v", stream.Err())
			require.NoError(t, stream.Close())
			clientStream := rig.client(clientStreamProcedure).CallClientStream(context.Background())
			require.NoError(t, clientStream.Send(wrapperspb.String("canceled")))
			_, err = clientStream.CloseAndReceive()
			require.Equal(t, connectrpc.CodeCanceled, connectrpc.CodeOf(err), "%v", err)
			require.True(t, connectrpc.IsWireError(err), "%v", err)
			bidi := rig.client(bidiProcedure).CallBidiStream(context.Background())
			require.NoError(t, bidi.Send(wrapperspb.String("canceled")))
			require.NoError(t, bidi.CloseRequest())
			_, err = bidi.Receive()
			require.Equal(t, connectrpc.CodeCanceled, connectrpc.CodeOf(err), "%v", err)
			require.True(t, connectrpc.IsWireError(err), "%v", err)
			require.NoError(t, bidi.CloseResponse())

			// The server's call spans may finish after the client's calls have returned.
			require.Eventually(t, func() bool {
				return len(spansNamed(mt.FinishedSpans(), operationServer)) == 4
			}, 5*time.Second, time.Millisecond)
			spans := mt.FinishedSpans()
			require.Len(t, spansNamed(spans, operationClient), 4)
			for _, span := range spans {
				assert.Nil(t, span.Tag(ext.ErrorMsg), "%s %s", span.OperationName(), span.Tag(ext.SpanKind))
			}
		})
	}

	// A server reports the client's disconnection as a CodeCanceled that the client didn't send: it
	// stays a cancellation.
	t.Run("server", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()
		conn := newFakeHandlerConn()
		conn.receive = returns(reset)
		require.ErrorIs(t, traceFakeHandler(context.Background(), conn, receiveMessage), reset)
		spans := mt.FinishedSpans()
		require.NotEmpty(t, spans)
		for _, span := range spans {
			assert.Nil(t, span.Tag(ext.ErrorMsg), span.OperationName())
		}
		servers := spansNamed(spans, operationServer)
		require.Len(t, servers, 1)
		assert.Equal(t, "canceled", servers[0].Tag(tagConnectErrorCode))
	})
}

// cancelWithin is an interceptor that cancels the context that it passes on, as an interceptor
// that hedges calls or bounds their duration may.
type cancelWithin struct{}

func (cancelWithin) WrapUnary(next connectrpc.UnaryFunc) connectrpc.UnaryFunc {
	return func(ctx context.Context, request connectrpc.AnyRequest) (connectrpc.AnyResponse, error) {
		ctx, cancel := context.WithCancel(ctx)
		cancel()
		return next(ctx, request)
	}
}

func (cancelWithin) WrapStreamingClient(next connectrpc.StreamingClientFunc) connectrpc.StreamingClientFunc {
	return func(ctx context.Context, spec connectrpc.Spec) connectrpc.StreamingClientConn {
		ctx, cancel := context.WithCancel(ctx)
		cancel()
		return next(ctx, spec)
	}
}

func (cancelWithin) WrapStreamingHandler(next connectrpc.StreamingHandlerFunc) connectrpc.StreamingHandlerFunc {
	return next
}

// TestClientCancellationWithinCall checks that the client spans of a call don't record the
// cancellation of the context that an interceptor inside the tracing one passed on, although the
// call's context is live: it is a cancellation, not a connection failure.
func TestClientCancellationWithinCall(t *testing.T) {
	server := newTLSServer(t, recordingHandler(make(chan http.Header, 4)))
	for _, protocol := range testProtocols {
		t.Run(protocol.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()
			opts := append([]connectrpc.ClientOption{connectrpc.WithInterceptors(NewClientInterceptor(), cancelWithin{})}, protocol.opts...)
			unary := connectrpc.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](server.Client(), server.URL+unaryProcedure, opts...)
			_, err := unary.CallUnary(context.Background(), connectrpc.NewRequest(wrapperspb.String("hello")))
			require.Equal(t, connectrpc.CodeCanceled, connectrpc.CodeOf(err), "%v", err)
			require.ErrorIs(t, err, context.Canceled)
			stream := connectrpc.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](server.Client(), server.URL+serverStreamProcedure, opts...)
			_, err = stream.CallServerStream(context.Background(), connectrpc.NewRequest(wrapperspb.String("hello")))
			require.Equal(t, connectrpc.CodeCanceled, connectrpc.CodeOf(err), "%v", err)
			require.ErrorIs(t, err, context.Canceled)

			require.Eventually(t, func() bool { return len(spansNamed(mt.FinishedSpans(), operationClient)) == 2 }, 5*time.Second, time.Millisecond)
			spans := mt.FinishedSpans()
			require.NotEmpty(t, spansNamed(spans, operationMessage))
			for _, span := range spans {
				if protocol.grpc {
					assert.EqualValues(t, connectrpc.CodeCanceled, span.Tag(tagGRPCStatusCode), span.OperationName())
				} else {
					assert.Equal(t, "canceled", span.Tag(tagConnectErrorCode), span.OperationName())
				}
				assert.Nil(t, span.Tag(ext.ErrorMsg), span.OperationName())
			}
		})
	}
}

// TestClientUnknownProtocol checks that a call whose connection reports no protocol has none of the
// tags that name one, and so no peer.service derived from rpc.service, but records its error.
func TestClientUnknownProtocol(t *testing.T) {
	failure := connectrpc.NewError(connectrpc.CodeUnavailable, errors.New("circuit open"))
	for _, test := range []struct {
		name string
		// open opens the connection in place of connect, unless it is nil.
		open      connectrpc.StreamingClientFunc
		wantPanic any
	}{
		{name: "known protocol"},
		{
			name: "opening panics", wantPanic: "open panic",
			open: func(context.Context, connectrpc.Spec) connectrpc.StreamingClientConn { panic("open panic") },
		},
		{
			name: "a connection that an interceptor returns",
			open: func(_ context.Context, spec connectrpc.Spec) connectrpc.StreamingClientConn {
				conn := newFakeClientConn()
				conn.spec = func() connectrpc.Spec { return spec }
				conn.peer = func() connectrpc.Peer { return connectrpc.Peer{} }
				conn.send, conn.closeRequest, conn.receive = returns(failure), returns(failure), returns(failure)
				return conn
			},
		},
	} {
		for _, protocol := range testProtocols {
			t.Run(test.name+"/"+protocol.name, func(t *testing.T) {
				tr, agent, err := tracertest.Bootstrap(t, tracer.WithPeerServiceDefaults(true), tracer.WithLogger(testutils.DiscardLogger()))
				require.NoError(t, err)
				mux := http.NewServeMux()
				mux.Handle(clientStreamProcedure, connectrpc.NewClientStreamHandler(clientStreamProcedure, clientStreamHandler))
				opts := slices.Clone(protocol.opts)
				if test.open != nil {
					open := streamingClientInterceptor(func(connectrpc.StreamingClientFunc) connectrpc.StreamingClientFunc { return test.open })
					opts = append(opts, connectrpc.WithInterceptors(open))
				}
				rig := &testRig{server: newTLSServer(t, mux), protocolOpts: opts}
				o := outcomeOf(t, func() {
					stream := rig.client(clientStreamProcedure).CallClientStream(context.Background())
					_ = stream.Send(wrapperspb.String("hello"))
					_, _ = stream.CloseAndReceive()
				})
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
					assert.Equal(t, protocol.system, call.Meta[ext.RPCSystem])
					assert.Equal(t, "test.connect.v1.TestService", call.Meta[ext.PeerService])
					return
				}
				for _, key := range []string{ext.RPCSystem, ext.GRPCFullMethod, tagConnectErrorCode, tagGRPCStatusCode, ext.PeerService} {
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

// TestStreamingClientUnsafeErrors checks errors whose methods panic because of a nil pointer.
func TestStreamingClientUnsafeErrors(t *testing.T) {
	ops := []struct {
		name string
		// spec is the stream's, bidiClientSpec if zero.
		spec connectrpc.Spec
		set  func(*fakeClientConn, error)
		call func(connectrpc.StreamingClientConn) error
	}{
		{
			name: "Send", set: func(c *fakeClientConn, err error) { c.send = returns(err) },
			call: func(stream connectrpc.StreamingClientConn) error { return stream.Send(wrapperspb.String("hello")) },
		},
		{
			name: "Receive", set: func(c *fakeClientConn, err error) { c.receive = returns(err) },
			call: func(stream connectrpc.StreamingClientConn) error { return stream.Receive(nil) },
		},
		{
			// A client-streaming Receive counts the responses (see endReceive).
			name: "client-streaming Receive", spec: connectrpc.Spec{Procedure: clientStreamProcedure, StreamType: connectrpc.StreamTypeClient, IsClient: true},
			set:  func(c *fakeClientConn, err error) { c.receive = returns(err) },
			call: func(stream connectrpc.StreamingClientConn) error { return stream.Receive(nil) },
		},
		{
			name: "CloseRequest", set: func(c *fakeClientConn, err error) { c.closeRequest = returns(err) },
			call: func(stream connectrpc.StreamingClientConn) error { return stream.CloseRequest() },
		},
	}
	for _, op := range ops {
		for _, unsafe := range unsafeErrors {
			t.Run(op.name+"/"+unsafe.name, func(t *testing.T) {
				mt := mocktracer.Start()
				defer mt.Stop()
				conn := newFakeClientConn()
				op.set(conn, unsafe.err)
				spec := op.spec
				if spec.Procedure == "" {
					spec = bidiClientSpec
				}
				stream := NewClientInterceptor().WrapStreamingClient(func(context.Context, connectrpc.Spec) connectrpc.StreamingClientConn {
					return conn
				})(context.Background(), spec)
				var err error
				require.Equal(t, callOutcome{}, outcomeOf(t, func() { err = op.call(stream) }))
				assert.True(t, err == unsafe.err, "got %#v, want the connection's own error", err)
				requireReturns(t, "CloseResponse", func() { _ = stream.CloseResponse() })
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
}

func TestStreamingClientMetadataTags(t *testing.T) {
	t.Run("tags the call spans, not the message spans", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()
		opts := []Option{WithMetadataTags()}
		rig := newTestRig(t, opts, opts)
		stream := rig.client(bidiProcedure).CallBidiStream(context.Background())
		// Headers set after the stream is created are still sent, so they are tagged.
		stream.RequestHeader().Set("X-Late-Header", "value")
		runBidi(t, stream)
		clientSpan, serverSpan := requireCallPair(t, mt, methodKindBidiStream)
		assert.Equal(t, "value", metadataTag(clientSpan, "x-late-header"))
		assert.Equal(t, "value", metadataTag(serverSpan, "x-late-header"))
		messages := spansNamed(mt.FinishedSpans(), operationMessage)
		require.Len(t, messages, 6)
		for _, span := range messages {
			assert.Nil(t, metadataTag(span, "x-late-header"))
		}
	})

	t.Run("Send(nil) flushes the headers without a message span", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()
		rig := newTestRig(t, []Option{WithService("server")}, []Option{WithService("client"), WithMetadataTags()})
		stream := rig.client(bidiProcedure).CallBidiStream(context.Background())
		stream.RequestHeader().Set("X-Flush", "value")
		require.NoError(t, stream.Send(nil))
		require.NoError(t, stream.CloseRequest())
		_, err := stream.Receive()
		require.ErrorIs(t, err, io.EOF)
		require.NoError(t, stream.CloseResponse())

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

	// Only the write side reads the metadata: Receive may run concurrently with the application
	// setting it, or with net/http adding cookies once the first Send has started the request.
	for _, test := range []struct {
		name string
		opts []Option
		// run runs the stream's operations, calling setHeader after the first one.
		run func(stream connectrpc.StreamingClientConn, setHeader func())
		// wantTagged is the finish-order index of the one span with the metadata, or -1 for the
		// call span; wantValue tells whether it was read before or after setHeader.
		wantTagged int
		wantValue  string
	}{
		{
			name: "Receive first, then Send", wantTagged: -1, wantValue: "late",
			run: func(stream connectrpc.StreamingClientConn, setHeader func()) {
				_ = stream.Receive(nil)
				setHeader()
				sendHello(stream)
				_ = stream.CloseResponse()
			},
		},
		{
			name: "without a call span, Receive first, then Send", opts: []Option{WithStreamCalls(false)}, wantTagged: 1, wantValue: "late",
			run: func(stream connectrpc.StreamingClientConn, setHeader func()) {
				_ = stream.Receive(nil)
				setHeader()
				sendHello(stream)
			},
		},
		{
			// The value the write side saw is kept, even if the headers change afterwards.
			name: "without a call span, Send(nil), then Receive", opts: []Option{WithStreamCalls(false)}, wantTagged: 0, wantValue: "early",
			run: func(stream connectrpc.StreamingClientConn, setHeader func()) {
				_ = stream.Send(nil)
				setHeader()
				_ = stream.Receive(nil)
				_ = stream.Receive(nil)
			},
		},
		{
			name: "without a call span, CloseRequest, then Receive", opts: []Option{WithStreamCalls(false)}, wantTagged: 0, wantValue: "early",
			run: func(stream connectrpc.StreamingClientConn, setHeader func()) {
				_ = stream.CloseRequest()
				setHeader()
				_ = stream.Receive(nil)
				_ = stream.Receive(nil)
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()
			conn := newFakeClientConn()
			conn.header.Set("X-Meta", "early")
			conn.receive = returns(nil)
			stream := traceFakeClient(context.Background(), conn, append(test.opts, WithMetadataTags())...)
			created := conn.headerCalls.Load()
			test.run(stream, func() { conn.header.Set("X-Meta", "late") })
			assert.Equal(t, created+1, conn.headerCalls.Load(), "metadata reads")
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

	// Under -race, these fail if the interceptor reads the metadata from Receive.
	for _, mode := range []struct {
		name string
		opts []Option
	}{
		{name: "call span"},
		{name: "message spans", opts: []Option{WithStreamCalls(false)}},
	} {
		for _, test := range []struct {
			name string
			jar  bool
		}{
			{name: "cookie jar", jar: true},
			{name: "header set after Receive started"},
		} {
			t.Run("read on the write side/"+mode.name+"/"+test.name, func(t *testing.T) {
				mt := mocktracer.Start()
				defer mt.Stop()
				mux := http.NewServeMux()
				mux.Handle(bidiProcedure, connectrpc.NewBidiStreamHandler(bidiProcedure, bidiHandler))
				server := newTLSServer(t, mux)
				httpClient := server.Client()
				if test.jar {
					jar, err := cookiejar.New(nil)
					require.NoError(t, err)
					serverURL, err := url.Parse(server.URL)
					require.NoError(t, err)
					jar.SetCookies(serverURL, []*http.Cookie{{Name: "session", Value: "secret"}})
					httpClient.Jar = jar
				}
				client := connectrpc.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](httpClient, server.URL+bidiProcedure,
					connectrpc.WithInterceptors(NewClientInterceptor(append(mode.opts, WithMetadataTags())...)))
				for range 20 {
					stream := client.CallBidiStream(context.Background())
					var wg sync.WaitGroup
					started := make(chan struct{})
					wg.Go(func() {
						close(started)
						for {
							if _, err := stream.Receive(); err != nil {
								assert.ErrorIs(t, err, io.EOF)
								return
							}
						}
					})
					<-started
					stream.RequestHeader().Set("X-Meta", "value")
					require.NoError(t, stream.Send(wrapperspb.String("hello")))
					require.NoError(t, stream.CloseRequest())
					wg.Wait()
					require.NoError(t, stream.CloseResponse())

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
		mt := mocktracer.Start()
		defer mt.Stop()
		conn := newFakeClientConn()
		conn.header.Set("X-Meta", "value")
		stream := traceFakeClient(context.Background(), conn, WithMetadataTags(), WithStreamCalls(false))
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
		mt := mocktracer.Start()
		defer mt.Stop()
		ctx, cancel := context.WithCancel(context.Background())
		conn := newFakeClientConn()
		conn.header.Set("X-Late", "value")
		stream := traceFakeClient(ctx, conn, WithMetadataTags(), WithStreamMessages(false))
		cancel()
		require.Eventually(t, func() bool { return len(mt.FinishedSpans()) == 1 }, 5*time.Second, time.Millisecond)
		reads := conn.headerCalls.Load()
		require.NoError(t, stream.Send(wrapperspb.String("hello")))
		assert.Equal(t, reads+1, conn.headerCalls.Load(), "Send reads the metadata")
		assert.Nil(t, metadataTag(mt.FinishedSpans()[0], "x-late"))
	})
}

// forwardedHeader returns the request header of a call that an upstream service traced, with an
// application header, as a proxy that forwards its incoming headers sends them.
func forwardedHeader(t *testing.T) http.Header {
	t.Helper()
	upstream := tracer.StartSpan("upstream")
	defer upstream.Finish()
	header := make(http.Header)
	require.NoError(t, tracer.Inject(upstream.Context(), tracer.HTTPHeadersCarrier(header)))
	header.Set("X-Forwarded-App", "kept")
	return header
}

// forwardedTraceKeys returns the keys of the trace headers of forwarded.
func forwardedTraceKeys(forwarded http.Header) []string {
	keys := slices.Collect(maps.Keys(forwarded))
	return slices.DeleteFunc(keys, func(key string) bool { return key == "X-Forwarded-App" })
}

// injectedKeys returns the keys of the trace headers that the tracer injects.
func injectedKeys(t *testing.T) []string {
	t.Helper()
	span := tracer.StartSpan("keys")
	defer span.Finish()
	header := make(http.Header)
	require.NoError(t, tracer.Inject(span.Context(), tracer.HTTPHeadersCarrier(header)))
	require.NotEmpty(t, header)
	return slices.Collect(maps.Keys(header))
}

// addHeader adds the values of from to into, as connect merges the request header of a request or
// of a CallInfo into a stream's.
func addHeader(into, from http.Header) {
	for key, values := range from {
		into[key] = append(into[key], values...)
	}
}

// mergeOnceOpen merges header into the request header of the streams that it opens once they are
// open, as connect v1.19.0 and later do with the request header of a CallInfo.
func mergeOnceOpen(header http.Header) connectrpc.Interceptor {
	return streamingClientInterceptor(func(next connectrpc.StreamingClientFunc) connectrpc.StreamingClientFunc {
		return func(ctx context.Context, spec connectrpc.Spec) connectrpc.StreamingClientConn {
			conn := next(ctx, spec)
			addHeader(conn.RequestHeader(), header)
			return conn
		}
	})
}

// recordingHandler returns a handler for the test procedures that sends the request header of
// each call to received.
func recordingHandler(received chan<- http.Header, opts ...connectrpc.HandlerOption) http.Handler {
	mux := http.NewServeMux()
	mux.Handle(unaryProcedure, connectrpc.NewUnaryHandler(unaryProcedure,
		func(ctx context.Context, request *connectrpc.Request[wrapperspb.StringValue]) (*connectrpc.Response[wrapperspb.StringValue], error) {
			received <- request.Header().Clone()
			return unaryHandler(ctx, request)
		}, opts...))
	mux.Handle(clientStreamProcedure, connectrpc.NewClientStreamHandler(clientStreamProcedure,
		func(ctx context.Context, stream *connectrpc.ClientStream[wrapperspb.StringValue]) (*connectrpc.Response[wrapperspb.StringValue], error) {
			received <- stream.RequestHeader().Clone()
			return clientStreamHandler(ctx, stream)
		}, opts...))
	mux.Handle(serverStreamProcedure, connectrpc.NewServerStreamHandler(serverStreamProcedure,
		func(ctx context.Context, request *connectrpc.Request[wrapperspb.StringValue], stream *connectrpc.ServerStream[wrapperspb.StringValue]) error {
			received <- request.Header().Clone()
			return serverStreamHandler(ctx, request, stream)
		}, opts...))
	mux.Handle(bidiProcedure, connectrpc.NewBidiStreamHandler(bidiProcedure,
		func(ctx context.Context, stream *connectrpc.BidiStream[wrapperspb.StringValue, wrapperspb.StringValue]) error {
			received <- stream.RequestHeader().Clone()
			return bidiHandler(ctx, stream)
		}, opts...))
	return mux
}

func drainServerStream(t *testing.T, stream *connectrpc.ServerStreamForClient[wrapperspb.StringValue], err error) {
	t.Helper()
	require.NoError(t, err)
	for stream.Receive() {
	}
	require.NoError(t, stream.Err())
	require.NoError(t, stream.Close())
}

// TestStreamingClientTraceHeaders checks that the server of a client stream receives each trace
// header once, from the client's span, even if the application forwards the trace headers of
// another call: connect merges the headers of a server stream's request, and those of a CallInfo,
// into the stream's once it is open, and the application may add some before the first Send. Trace
// headers that the application replaces or deletes are sent as it leaves them.
func TestStreamingClientTraceHeaders(t *testing.T) {
	type client = connectrpc.Client[wrapperspb.StringValue, wrapperspb.StringValue]
	for _, protocol := range testProtocols {
		for _, mode := range []struct {
			name string
			opts []Option
			// callSpan is set if the server span of a stream is a child of a client call span,
			// rather than of the application's span.
			callSpan bool
		}{
			{name: "call span", callSpan: true},
			{name: "message spans", opts: []Option{WithStreamCalls(false)}},
			{name: "no spans", opts: []Option{WithStreamCalls(false), WithStreamMessages(false)}},
		} {
			for _, test := range []struct {
				name, procedure string
				// mergeOnceOpen merges the forwarded header into the stream's once it is open.
				mergeOnceOpen bool
				// forwardInside makes an interceptor inside the tracing one add the forwarded header
				// to the stream's before the tracing one injects into it.
				forwardInside bool
				// sent is set if the application replaces or deletes the trace headers, which are then
				// sent as it leaves them: with the forwarded header's values, or none.
				sent func(forwarded http.Header, key string) []string
				call func(t *testing.T, ctx context.Context, client *client, forwarded http.Header)
			}{
				{
					name: "unary/request header", procedure: unaryProcedure,
					call: func(t *testing.T, ctx context.Context, client *client, forwarded http.Header) {
						request := connectrpc.NewRequest(wrapperspb.String("hello"))
						addHeader(request.Header(), forwarded)
						_, err := client.CallUnary(ctx, request)
						require.NoError(t, err)
					},
				},
				{
					name: "server stream/request header", procedure: serverStreamProcedure,
					call: func(t *testing.T, ctx context.Context, client *client, forwarded http.Header) {
						request := connectrpc.NewRequest(wrapperspb.String("hello"))
						addHeader(request.Header(), forwarded)
						stream, err := client.CallServerStream(ctx, request)
						drainServerStream(t, stream, err)
					},
				},
				{
					name: "server stream/forwarded inside and in the request header", procedure: serverStreamProcedure, forwardInside: true,
					call: func(t *testing.T, ctx context.Context, client *client, forwarded http.Header) {
						// The interceptor inside adds X-Forwarded-App.
						request := connectrpc.NewRequest(wrapperspb.String("hello"))
						for _, key := range forwardedTraceKeys(forwarded) {
							request.Header()[key] = forwarded[key]
						}
						stream, err := client.CallServerStream(ctx, request)
						drainServerStream(t, stream, err)
					},
				},
				{
					name: "server stream/merged once open", procedure: serverStreamProcedure, mergeOnceOpen: true,
					call: func(t *testing.T, ctx context.Context, client *client, _ http.Header) {
						stream, err := client.CallServerStream(ctx, connectrpc.NewRequest(wrapperspb.String("hello")))
						drainServerStream(t, stream, err)
					},
				},
				{
					name: "client stream/added before Send", procedure: clientStreamProcedure,
					call: func(t *testing.T, ctx context.Context, client *client, forwarded http.Header) {
						stream := client.CallClientStream(ctx)
						addHeader(stream.RequestHeader(), forwarded)
						require.NoError(t, stream.Send(wrapperspb.String("hello")))
						_, err := stream.CloseAndReceive()
						require.NoError(t, err)
					},
				},
				{
					name: "client stream/added before CloseRequest", procedure: clientStreamProcedure,
					call: func(t *testing.T, ctx context.Context, client *client, forwarded http.Header) {
						stream := client.CallClientStream(ctx)
						addHeader(stream.RequestHeader(), forwarded)
						_, err := stream.CloseAndReceive()
						require.NoError(t, err)
					},
				},
				{
					name: "client stream/merged once open", procedure: clientStreamProcedure, mergeOnceOpen: true,
					call: func(t *testing.T, ctx context.Context, client *client, _ http.Header) {
						stream := client.CallClientStream(ctx)
						require.NoError(t, stream.Send(wrapperspb.String("hello")))
						_, err := stream.CloseAndReceive()
						require.NoError(t, err)
					},
				},
				{
					name: "bidi/added before Send", procedure: bidiProcedure,
					call: func(t *testing.T, ctx context.Context, client *client, forwarded http.Header) {
						stream := client.CallBidiStream(ctx)
						addHeader(stream.RequestHeader(), forwarded)
						runBidi(t, stream)
					},
				},
				{
					name: "bidi/set before Send", procedure: bidiProcedure,
					sent: func(forwarded http.Header, key string) []string { return forwarded.Values(key) },
					call: func(t *testing.T, ctx context.Context, client *client, forwarded http.Header) {
						stream := client.CallBidiStream(ctx)
						for key := range forwarded {
							stream.RequestHeader().Set(key, forwarded.Get(key))
						}
						runBidi(t, stream)
					},
				},
				{
					name: "bidi/replaced with several values before Send", procedure: bidiProcedure,
					// Values that differ from the injected ones: a forwarded value may be the same.
					sent: func(http.Header, string) []string { return []string{"replaced", "extra"} },
					call: func(t *testing.T, ctx context.Context, client *client, forwarded http.Header) {
						stream := client.CallBidiStream(ctx)
						for _, key := range forwardedTraceKeys(forwarded) {
							stream.RequestHeader().Set(key, "replaced")
							stream.RequestHeader().Add(key, "extra")
						}
						stream.RequestHeader().Set("X-Forwarded-App", "kept")
						runBidi(t, stream)
					},
				},
				{
					name: "bidi/deleted before Send", procedure: bidiProcedure,
					sent: func(http.Header, string) []string { return nil },
					call: func(t *testing.T, ctx context.Context, client *client, forwarded http.Header) {
						stream := client.CallBidiStream(ctx)
						for key := range forwarded {
							stream.RequestHeader().Del(key)
						}
						stream.RequestHeader().Set("X-Forwarded-App", "kept")
						runBidi(t, stream)
					},
				},
				{
					name: "bidi/merged once open", procedure: bidiProcedure, mergeOnceOpen: true,
					call: func(t *testing.T, ctx context.Context, client *client, _ http.Header) {
						runBidi(t, client.CallBidiStream(ctx))
					},
				},
			} {
				t.Run(protocol.name+"/"+mode.name+"/"+test.name, func(t *testing.T) {
					// A server per test, so that a failed one leaves no header behind.
					received := make(chan http.Header, 1)
					server := newTLSServer(t, recordingHandler(received, connectrpc.WithInterceptors(NewServerInterceptor())))
					mt := mocktracer.Start()
					defer mt.Stop()
					keys := injectedKeys(t)
					forwarded := forwardedHeader(t)
					var interceptors []connectrpc.Interceptor
					if test.mergeOnceOpen {
						interceptors = append(interceptors, mergeOnceOpen(forwarded))
					}
					interceptors = append(interceptors, NewClientInterceptor(mode.opts...))
					if test.forwardInside {
						interceptors = append(interceptors, mergeOnceOpen(forwarded))
					}
					opts := append([]connectrpc.ClientOption{connectrpc.WithInterceptors(interceptors...)}, protocol.opts...)
					c := connectrpc.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](server.Client(), server.URL+test.procedure, opts...)
					parent, ctx := tracer.StartSpanFromContext(context.Background(), "parent")
					test.call(t, ctx, c, forwarded)
					parent.Finish()

					got := <-received
					assert.Equal(t, []string{"kept"}, got.Values("X-Forwarded-App"))
					if test.sent != nil {
						for _, key := range keys {
							assert.Equal(t, test.sent(forwarded, key), got.Values(key), key)
						}
						return
					}
					for _, key := range keys {
						assert.Len(t, got.Values(key), 1, key)
					}
					parentID := parent.Context().SpanID()
					if mode.callSpan || test.procedure == unaryProcedure {
						clients := spansNamed(mt.FinishedSpans(), operationClient)
						require.Len(t, clients, 1)
						parentID = clients[0].SpanID()
					}
					require.Eventually(t, func() bool { return len(spansNamed(mt.FinishedSpans(), operationServer)) == 1 }, 5*time.Second, time.Millisecond)
					assert.Equal(t, parentID, spansNamed(mt.FinishedSpans(), operationServer)[0].ParentID(), "server span's parent")
				})
			}
		}
	}
}

// TestStreamingClientBaggage checks that the W3C baggage that the application adds to a client
// stream's request header is sent with the span's, unlike the other trace headers that it forwards:
// baggage is a list that the application may extend.
func TestStreamingClientBaggage(t *testing.T) {
	type client = connectrpc.Client[wrapperspb.StringValue, wrapperspb.StringValue]
	for _, mode := range []struct {
		name string
		opts []Option
	}{
		{name: "call span"},
		{name: "no spans", opts: []Option{WithStreamCalls(false), WithStreamMessages(false)}},
	} {
		for _, test := range []struct {
			name, procedure string
			call            func(t *testing.T, ctx context.Context, client *client, forwarded http.Header)
		}{
			{
				name: "server stream/request header", procedure: serverStreamProcedure,
				call: func(t *testing.T, ctx context.Context, client *client, forwarded http.Header) {
					request := connectrpc.NewRequest(wrapperspb.String("hello"))
					addHeader(request.Header(), forwarded)
					request.Header().Set("Baggage", "app.user=42")
					stream, err := client.CallServerStream(ctx, request)
					drainServerStream(t, stream, err)
				},
			},
			{
				name: "bidi/added before Send", procedure: bidiProcedure,
				call: func(t *testing.T, ctx context.Context, client *client, forwarded http.Header) {
					stream := client.CallBidiStream(ctx)
					addHeader(stream.RequestHeader(), forwarded)
					stream.RequestHeader().Add("Baggage", "app.user=42")
					runBidi(t, stream)
				},
			},
		} {
			t.Run(mode.name+"/"+test.name, func(t *testing.T) {
				received := make(chan http.Header, 1)
				server := newTLSServer(t, recordingHandler(received))
				mt := mocktracer.Start()
				defer mt.Stop()
				c := connectrpc.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](server.Client(), server.URL+test.procedure,
					connectrpc.WithInterceptors(NewClientInterceptor(mode.opts...)))
				forwarded := forwardedHeader(t)
				parent, ctx := tracer.StartSpanFromContext(context.Background(), "parent")
				parent.SetBaggageItem("dd.item", "1")
				injected := make(http.Header)
				require.NoError(t, tracer.Inject(parent.Context(), tracer.HTTPHeadersCarrier(injected)))
				test.call(t, ctx, c, forwarded)
				parent.Finish()

				got := <-received
				assert.Equal(t, []string{"dd.item=1", "app.user=42"}, got.Values("Baggage"))
				// The dedupe of the trace headers injected after Baggage, whose order is random.
				for key := range injected {
					if key != "Baggage" {
						assert.Len(t, got.Values(key), 1, key)
					}
				}
			})
		}
	}
}

// TestTraceHeadersDedupeBaggage checks that dedupe drops the values added to the trace headers
// recorded after W3C baggage: the injection records them in the random order of the header map.
func TestTraceHeadersDedupeBaggage(t *testing.T) {
	traceID := http.CanonicalHeaderKey(tracer.DefaultTraceIDHeader)
	header := http.Header{"Baggage": {"dd.item=1"}, traceID: {"1"}}
	headers := traceHeaders{header: header, injected: []string{"Baggage", "dd.item=1", traceID, "1"}}
	header.Add("Baggage", "app.user=42")
	header.Add(tracer.DefaultTraceIDHeader, "2")
	headers.dedupe()
	assert.Equal(t, []string{"dd.item=1", "app.user=42"}, header.Values("Baggage"))
	assert.Equal(t, []string{"1"}, header.Values(tracer.DefaultTraceIDHeader))
}

// TestPassedThroughStreamTraceHeaders checks that a stream to the same procedure that another
// client opens with the context of a traced stream, which the interceptor passes through, sends
// the traced stream's trace headers once, whenever it is opened.
func TestPassedThroughStreamTraceHeaders(t *testing.T) {
	serverOpts := connectrpc.WithInterceptors(NewServerInterceptor())
	for _, mode := range []struct {
		name     string
		opts     []Option
		callSpan bool
	}{
		{name: "call span", callSpan: true},
		{name: "no spans", opts: []Option{WithStreamCalls(false), WithStreamMessages(false)}},
	} {
		for _, variant := range []struct {
			name string
			// primaryOpts configure the client of the traced stream.
			primaryOpts []connectrpc.ClientOption
			// forwardInside makes an interceptor inside the tracing one of each client add the
			// forwarded header to the streams that it opens, before the tracing one injects into
			// them, rather than the request header of the stream passed through.
			forwardInside bool
		}{
			{name: "same protocol"},
			// Only the trace headers are passed through, not the protocol's headers.
			{name: "other protocol", primaryOpts: []connectrpc.ClientOption{connectrpc.WithGRPC()}},
			{name: "forwarded inside", forwardInside: true},
		} {
			for _, when := range []string{"while the traced stream opens", "once it is open", "once it has ended"} {
				t.Run(mode.name+"/"+variant.name+"/"+when, func(t *testing.T) {
					// Servers per test, so that a failed one leaves no header behind.
					primaryReceived, passedReceived := make(chan http.Header, 1), make(chan http.Header, 1)
					primary := newTLSServer(t, recordingHandler(primaryReceived, serverOpts))
					secondary := newTLSServer(t, recordingHandler(passedReceived, serverOpts))
					mt := mocktracer.Start()
					defer mt.Stop()
					keys := injectedKeys(t)
					forwarded := forwardedHeader(t)
					inner := func(interceptors ...connectrpc.Interceptor) []connectrpc.Interceptor {
						if variant.forwardInside {
							interceptors = append(interceptors, mergeOnceOpen(forwarded))
						}
						return interceptors
					}
					// passThrough opens a server stream to the secondary server through another client, with
					// the forwarded header.
					passThrough := func(ctx context.Context) {
						c := connectrpc.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](secondary.Client(), secondary.URL+serverStreamProcedure,
							connectrpc.WithInterceptors(inner(NewClientInterceptor(mode.opts...))...))
						request := connectrpc.NewRequest(wrapperspb.String("hello"))
						if !variant.forwardInside {
							addHeader(request.Header(), forwarded)
						}
						stream, err := c.CallServerStream(ctx, request)
						drainServerStream(t, stream, err)
					}
					var callCtx context.Context
					capture := streamingClientInterceptor(func(next connectrpc.StreamingClientFunc) connectrpc.StreamingClientFunc {
						return func(ctx context.Context, spec connectrpc.Spec) connectrpc.StreamingClientConn {
							callCtx = ctx
							if when == "while the traced stream opens" {
								passThrough(ctx)
							}
							return next(ctx, spec)
						}
					})
					opts := append([]connectrpc.ClientOption{connectrpc.WithInterceptors(inner(NewClientInterceptor(mode.opts...), capture)...)}, variant.primaryOpts...)
					c := connectrpc.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](primary.Client(), primary.URL+serverStreamProcedure, opts...)
					parent, ctx := tracer.StartSpanFromContext(context.Background(), "parent")
					defer parent.Finish()
					stream, err := c.CallServerStream(ctx, connectrpc.NewRequest(wrapperspb.String("hello")))
					require.NoError(t, err)
					if when == "once it is open" {
						passThrough(callCtx)
					}
					drainServerStream(t, stream, err)
					if when == "once it has ended" {
						passThrough(callCtx)
					}
					primaryHeader, passedHeader := <-primaryReceived, <-passedReceived

					parentID := parent.Context().SpanID()
					if mode.callSpan {
						clients := spansNamed(mt.FinishedSpans(), operationClient)
						require.Len(t, clients, 1)
						parentID = clients[0].SpanID()
					}
					assert.Equal(t, strconv.FormatUint(parentID, 10), primaryHeader.Get(tracer.DefaultParentIDHeader))
					for _, key := range keys {
						assert.Len(t, passedHeader.Values(key), 1, key)
						assert.Equal(t, primaryHeader.Values(key), passedHeader.Values(key), key)
					}
					assert.Equal(t, []string{"kept"}, passedHeader.Values("X-Forwarded-App"))
					if variant.primaryOpts != nil {
						assert.NotEqual(t, primaryHeader.Get("Content-Type"), passedHeader.Get("Content-Type"), "the stream passed through keeps its protocol's headers")
					}
				})
			}
		}
	}
}

// TestPassedThroughStreamCallerBaggage checks that, with LLM Observability enabled, whose tracer
// merges the W3C baggage of the request header into the one it injects, a stream passed through to
// a traced one gets the span's baggage merged with its own, not the traced stream's: the streams
// may go to different servers.
func TestPassedThroughStreamCallerBaggage(t *testing.T) {
	t.Setenv("DD_TRACE_PROPAGATION_STYLE", "datadog,tracecontext,baggage")
	collector := llmobstest.New(t)
	_, _, err := tracertest.Bootstrap(t, tracer.WithLLMObsEnabled(true), tracer.WithLLMObsMLApp("connect-test"),
		tracer.WithLogStartup(false), tracer.WithLogger(testutils.DiscardLogger()), collector.TracerOption())
	require.NoError(t, err)
	for _, mode := range []struct {
		name string
		opts []Option
	}{
		{name: "call span"},
		{name: "no call span", opts: []Option{WithStreamCalls(false)}},
		{name: "no spans", opts: []Option{WithStreamCalls(false), WithStreamMessages(false)}},
	} {
		for _, when := range []string{"while the traced stream opens", "once it is open", "once it has ended"} {
			t.Run(mode.name+"/"+when, func(t *testing.T) {
				parent, ctx := tracer.StartSpanFromContext(context.Background(), "parent")
				defer parent.Finish()
				parent.SetBaggageItem("user", "alice")
				// Each stream's request header holds baggage as the tracing interceptor injects into
				// it, as if an interceptor within that one forwarded the baggage of a request.
				passed := newFakeClientConn()
				passed.header.Set("Baggage", "passed=2")
				passThrough := func(ctx context.Context) {
					require.NoError(t, traceFakeClient(ctx, passed, mode.opts...).Send(nil))
				}
				conn := newFakeClientConn()
				conn.header.Set("Baggage", "traced=1")
				var callCtx context.Context
				stream := NewClientInterceptor(mode.opts...).WrapStreamingClient(func(ctx context.Context, _ connectrpc.Spec) connectrpc.StreamingClientConn {
					callCtx = ctx
					if when == "while the traced stream opens" {
						passThrough(ctx)
					}
					return conn
				})(ctx, bidiClientSpec)
				if when == "once it is open" {
					passThrough(callCtx)
				}
				require.NoError(t, stream.Send(nil))
				require.NoError(t, stream.CloseResponse())
				if when == "once it has ended" {
					passThrough(callCtx)
				}
				assert.Equal(t, []string{"user=alice,traced=1"}, conn.header.Values("Baggage"), "traced stream")
				assert.Equal(t, []string{"user=alice,passed=2"}, passed.header.Values("Baggage"), "stream passed through")
			})
		}
	}
}

// httpHeadersPropagator injects the span ID into a tracer.HTTPHeadersCarrier only, as a propagator
// that the application sets with tracer.WithPropagator may.
type httpHeadersPropagator struct{}

const httpHeadersPropagatorKey = "X-Span"

func (httpHeadersPropagator) Inject(ctx *tracer.SpanContext, carrier any) error {
	header, ok := carrier.(tracer.HTTPHeadersCarrier)
	if !ok {
		return tracer.ErrInvalidCarrier
	}
	header.Set(httpHeadersPropagatorKey, strconv.FormatUint(ctx.SpanID(), 10))
	return nil
}

func (httpHeadersPropagator) Extract(any) (*tracer.SpanContext, error) {
	return nil, tracer.ErrSpanContextNotFound
}

// TestStreamingClientPropagatorCarrier checks that a stream injects its trace headers through a
// tracer.HTTPHeadersCarrier, as a unary call does, and drops the values added to them since.
func TestStreamingClientPropagatorCarrier(t *testing.T) {
	_, _, err := tracertest.Bootstrap(t, tracer.WithPropagator(httpHeadersPropagator{}), tracer.WithLogger(testutils.DiscardLogger()))
	require.NoError(t, err)
	for _, mode := range []struct {
		name string
		opts []Option
	}{
		{name: "call span"},
		{name: "no spans", opts: []Option{WithStreamCalls(false), WithStreamMessages(false)}},
	} {
		t.Run(mode.name, func(t *testing.T) {
			parent, ctx := tracer.StartSpanFromContext(context.Background(), "parent")
			defer parent.Finish()
			conn := newFakeClientConn()
			stream := traceFakeClient(ctx, conn, mode.opts...)
			injected := conn.header.Values(httpHeadersPropagatorKey)
			require.Len(t, injected, 1)
			if len(mode.opts) > 0 {
				assert.Equal(t, strconv.FormatUint(parent.Context().SpanID(), 10), injected[0])
			}
			conn.header.Add(httpHeadersPropagatorKey, "forwarded")
			require.NoError(t, stream.Send(nil))
			assert.Equal(t, injected, conn.header.Values(httpHeadersPropagatorKey))
			require.NoError(t, stream.CloseResponse())
		})
	}
}

// multiValuePropagator injects the trace and span IDs as two values of one key into a
// tracer.HTTPHeadersCarrier, as a propagator that the application sets with tracer.WithPropagator
// may.
type multiValuePropagator struct{}

const multiValuePropagatorKey = "X-Ids"

func (multiValuePropagator) Inject(ctx *tracer.SpanContext, carrier any) error {
	header, ok := carrier.(tracer.HTTPHeadersCarrier)
	if !ok {
		return tracer.ErrInvalidCarrier
	}
	http.Header(header).Del(multiValuePropagatorKey)
	http.Header(header).Add(multiValuePropagatorKey, strconv.FormatUint(ctx.TraceIDLower(), 10))
	http.Header(header).Add(multiValuePropagatorKey, strconv.FormatUint(ctx.SpanID(), 10))
	return nil
}

func (multiValuePropagator) Extract(any) (*tracer.SpanContext, error) {
	return nil, tracer.ErrSpanContextNotFound
}

// TestStreamingClientMultiValuePropagator checks that a stream, and a stream passed through to it
// once it is open, send every value that a propagator injects into one key, once.
func TestStreamingClientMultiValuePropagator(t *testing.T) {
	_, _, err := tracertest.Bootstrap(t, tracer.WithPropagator(multiValuePropagator{}), tracer.WithLogger(testutils.DiscardLogger()))
	require.NoError(t, err)
	for _, mode := range []struct {
		name string
		opts []Option
	}{
		{name: "call span"},
		{name: "no call span", opts: []Option{WithStreamCalls(false)}},
		{name: "no spans", opts: []Option{WithStreamCalls(false), WithStreamMessages(false)}},
	} {
		t.Run(mode.name, func(t *testing.T) {
			parent, ctx := tracer.StartSpanFromContext(context.Background(), "parent")
			defer parent.Finish()
			var callCtx context.Context
			conn := newFakeClientConn()
			stream := NewClientInterceptor(mode.opts...).WrapStreamingClient(func(ctx context.Context, _ connectrpc.Spec) connectrpc.StreamingClientConn {
				callCtx = ctx
				return conn
			})(ctx, bidiClientSpec)
			injected := slices.Clone(conn.header.Values(multiValuePropagatorKey))
			require.Len(t, injected, 2)
			conn.header.Add(multiValuePropagatorKey, "forwarded")
			require.NoError(t, stream.Send(nil))
			assert.Equal(t, injected, conn.header.Values(multiValuePropagatorKey), "traced stream")

			passed := newFakeClientConn()
			passedStream := traceFakeClient(callCtx, passed, mode.opts...)
			passed.header.Add(multiValuePropagatorKey, "forwarded")
			require.NoError(t, passedStream.Send(nil))
			assert.Equal(t, injected, passed.header.Values(multiValuePropagatorKey), "stream passed through")
			require.NoError(t, stream.CloseResponse())
		})
	}
}

// appendingPropagator adds the span ID to the values of a key of a tracer.HTTPHeadersCarrier, as a
// propagator that the application sets with tracer.WithPropagator may.
type appendingPropagator struct{}

const appendingPropagatorKey = "X-Hops"

func (appendingPropagator) Inject(ctx *tracer.SpanContext, carrier any) error {
	header, ok := carrier.(tracer.HTTPHeadersCarrier)
	if !ok {
		return tracer.ErrInvalidCarrier
	}
	http.Header(header).Add(appendingPropagatorKey, strconv.FormatUint(ctx.SpanID(), 10))
	return nil
}

func (appendingPropagator) Extract(any) (*tracer.SpanContext, error) {
	return nil, tracer.ErrSpanContextNotFound
}

// TestStreamingClientAppendingPropagator checks that a stream, and a stream passed through to it
// once it is open, send the value that a propagator adds to a key that their request header already
// holds, whether or not the key's values have room for it: the stream passed through keeps its own
// values, not the traced stream's.
func TestStreamingClientAppendingPropagator(t *testing.T) {
	_, _, err := tracertest.Bootstrap(t, tracer.WithPropagator(appendingPropagator{}), tracer.WithLogger(testutils.DiscardLogger()))
	require.NoError(t, err)
	for _, mode := range []struct {
		name string
		opts []Option
	}{
		{name: "call span"},
		{name: "no call span", opts: []Option{WithStreamCalls(false)}},
		{name: "no spans", opts: []Option{WithStreamCalls(false), WithStreamMessages(false)}},
	} {
		// Three values added one by one leave room for a fourth.
		for _, hops := range [][]string{{"edge"}, {"edge", "proxy", "gateway"}} {
			t.Run(fmt.Sprintf("%s/%d values", mode.name, len(hops)), func(t *testing.T) {
				parent, ctx := tracer.StartSpanFromContext(context.Background(), "parent")
				defer parent.Finish()
				var callCtx context.Context
				conn := newFakeClientConn()
				for _, hop := range hops {
					conn.header.Add(appendingPropagatorKey, hop)
				}
				stream := NewClientInterceptor(mode.opts...).WrapStreamingClient(func(ctx context.Context, _ connectrpc.Spec) connectrpc.StreamingClientConn {
					callCtx = ctx
					return conn
				})(ctx, bidiClientSpec)
				injected := slices.Clone(conn.header.Values(appendingPropagatorKey))
				require.Len(t, injected, len(hops)+1)
				conn.header.Add(appendingPropagatorKey, "forwarded")
				require.NoError(t, stream.Send(nil))
				assert.Equal(t, injected, conn.header.Values(appendingPropagatorKey), "traced stream")

				passed := newFakeClientConn()
				passedHops := make([]string, 0, len(hops))
				for _, hop := range hops {
					passedHops = append(passedHops, "passed "+hop)
					passed.header.Add(appendingPropagatorKey, "passed "+hop)
				}
				passedStream := traceFakeClient(callCtx, passed, mode.opts...)
				require.NoError(t, passedStream.Send(nil))
				assert.Equal(t, append(passedHops, injected[len(hops)]), passed.header.Values(appendingPropagatorKey), "stream passed through")
				require.NoError(t, stream.CloseResponse())
			})
		}
	}
}

// noTraceHeadersPropagator injects nothing, as the tracer does with
// DD_TRACE_PROPAGATION_STYLE_INJECT set to none.
type noTraceHeadersPropagator struct{}

func (noTraceHeadersPropagator) Inject(*tracer.SpanContext, any) error { return nil }

func (noTraceHeadersPropagator) Extract(any) (*tracer.SpanContext, error) {
	return nil, tracer.ErrSpanContextNotFound
}

// TestStreamingClientWithoutTraceHeaders checks that a stream without spans, or passed through,
// that gets no trace headers is the transport's.
func TestStreamingClientWithoutTraceHeaders(t *testing.T) {
	_, _, err := tracertest.Bootstrap(t, tracer.WithPropagator(noTraceHeadersPropagator{}), tracer.WithLogger(testutils.DiscardLogger()))
	require.NoError(t, err)
	parent, ctx := tracer.StartSpanFromContext(context.Background(), "parent")
	defer parent.Finish()
	var callCtx context.Context
	conn := newFakeClientConn()
	stream := NewClientInterceptor(WithStreamCalls(false), WithStreamMessages(false)).WrapStreamingClient(func(ctx context.Context, _ connectrpc.Spec) connectrpc.StreamingClientConn {
		callCtx = ctx
		return conn
	})(ctx, bidiClientSpec)
	assert.Same(t, conn, stream)
	assert.Empty(t, conn.header)
	passed := newFakeClientConn()
	assert.Same(t, passed, traceFakeClient(callCtx, passed))
	assert.Empty(t, passed.header)
}

// injectPanicPropagator panics when it injects.
type injectPanicPropagator struct{}

func (injectPanicPropagator) Inject(*tracer.SpanContext, any) error { panic("propagator bug") }

func (injectPanicPropagator) Extract(any) (*tracer.SpanContext, error) {
	return nil, tracer.ErrSpanContextNotFound
}

// TestStreamingClientAbortedOpenInjectionPanic checks that a propagator that panics as a stream
// whose opening failed links the trace headers of its span leaves the failure to the caller.
func TestStreamingClientAbortedOpenInjectionPanic(t *testing.T) {
	_, _, err := tracertest.Bootstrap(t, tracer.WithPropagator(injectPanicPropagator{}), tracer.WithLogger(testutils.DiscardLogger()))
	require.NoError(t, err)
	for _, mode := range []struct {
		name string
		opts []Option
	}{
		{name: "call span"},
		{name: "no call span", opts: []Option{WithStreamCalls(false)}},
		{name: "no spans", opts: []Option{WithStreamCalls(false), WithStreamMessages(false)}},
	} {
		for _, abort := range []struct {
			name string
			// next is the transport: it fails, or returns a stream whose opening then fails.
			next func() connectrpc.StreamingClientConn
			// wantPanic is what the caller recovers; nil for runtime.Goexit.
			wantPanic any
		}{
			{name: "panic", next: func() connectrpc.StreamingClientConn { panic("open failed") }, wantPanic: "open failed"},
			{name: "runtime.Goexit", next: func() connectrpc.StreamingClientConn {
				runtime.Goexit()
				return nil
			}},
			{name: "panic once the transport returned", next: func() connectrpc.StreamingClientConn {
				conn := newFakeClientConn()
				conn.peer = func() connectrpc.Peer { panic("open failed") }
				return conn
			}, wantPanic: "open failed"},
		} {
			t.Run(mode.name+"/"+abort.name, func(t *testing.T) {
				parent, ctx := tracer.StartSpanFromContext(context.Background(), "parent")
				defer parent.Finish()
				open := NewClientInterceptor(mode.opts...).WrapStreamingClient(func(context.Context, connectrpc.Spec) connectrpc.StreamingClientConn {
					return abort.next()
				})
				var recovered any
				returned := false
				done := make(chan struct{})
				go func() {
					defer close(done)
					defer func() { recovered = recover() }()
					open(ctx, bidiClientSpec)
					returned = true
				}()
				<-done
				assert.False(t, returned)
				assert.Equal(t, abort.wantPanic, recovered)
			})
		}
	}
}

// TestStreamingClientTraceHeadersSpanPool checks that the trace headers of a stream, and of a
// stream passed through to it, are written once its span has finished without reading the span: the
// tracer recycles it, with the span pool, for the spans that another goroutine starts, so reading
// it would race them, and inject their traces.
func TestStreamingClientTraceHeadersSpanPool(t *testing.T) {
	tr, _, err := tracertest.Bootstrap(t, tracer.WithSpanPool(true), tracer.WithLogger(testutils.DiscardLogger()))
	require.NoError(t, err)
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
	defer func() {
		close(done)
		wg.Wait()
	}()
	// traceIDs returns the trace and parent IDs that the span of ctx injects.
	traceIDs := func(ctx context.Context) (traceID, parentID string) {
		span, _ := tracer.SpanFromContext(ctx)
		return strconv.FormatUint(span.Context().TraceIDLower(), 10), strconv.FormatUint(span.Context().SpanID(), 10)
	}
	// finishParent finishes parent, if any, and lets the tracer recycle the spans of its trace.
	finishParent := func(parent *tracer.Span) {
		parent.Finish()
		tr.Flush()
		time.Sleep(time.Millisecond)
	}
	for _, mode := range []struct {
		name string
		opts []Option
	}{
		{name: "call span"},
		// The stream injects the application's span, which finishes before the late write.
		{name: "no call span", opts: []Option{WithStreamCalls(false)}},
		// Likewise, with the wrapper of streams without spans.
		{name: "no spans", opts: []Option{WithStreamCalls(false), WithStreamMessages(false)}},
	} {
		for _, test := range []struct {
			name string
			// late writes the request header of stream, or of a stream passed through to it with ctx,
			// and returns the header.
			late func(ctx context.Context, stream connectrpc.StreamingClientConn, forwarded http.Header) (http.Header, error)
		}{
			{
				name: "first write",
				late: func(_ context.Context, stream connectrpc.StreamingClientConn, forwarded http.Header) (http.Header, error) {
					addHeader(stream.RequestHeader(), forwarded)
					return stream.RequestHeader(), stream.Send(nil)
				},
			},
			{
				name: "stream passed through",
				late: func(ctx context.Context, _ connectrpc.StreamingClientConn, _ http.Header) (http.Header, error) {
					conn := newFakeClientConn()
					return conn.header, traceFakeClient(ctx, conn).Send(nil)
				},
			},
		} {
			t.Run(mode.name+"/"+test.name, func(t *testing.T) {
				forwarded := forwardedHeader(t)
				for range 100 {
					var callCtx context.Context
					var traceID, parentID string
					conn := newFakeClientConn()
					parent, ctx := tracer.StartSpanFromContext(context.Background(), "parent")
					stream := NewClientInterceptor(mode.opts...).WrapStreamingClient(func(ctx context.Context, _ connectrpc.Spec) connectrpc.StreamingClientConn {
						callCtx = ctx
						traceID, parentID = traceIDs(ctx)
						return conn
					})(ctx, bidiClientSpec)
					require.Equal(t, []string{traceID}, conn.header.Values(tracer.DefaultTraceIDHeader))
					require.Equal(t, []string{parentID}, conn.header.Values(tracer.DefaultParentIDHeader))
					require.NoError(t, stream.CloseResponse())
					finishParent(parent)

					header, err := test.late(callCtx, stream, forwarded)
					require.NoError(t, err)
					require.Equal(t, []string{traceID}, header.Values(tracer.DefaultTraceIDHeader))
					require.Equal(t, []string{parentID}, header.Values(tracer.DefaultParentIDHeader))
				}
			})
		}
		// The call span of a stream whose opening fails is finished, and the application's may be
		// too, before a stream opened with the context that the failed opening saw is passed
		// through to it.
		for _, abort := range []struct {
			name string
			// next is the transport: it fails, or returns a stream whose opening then fails.
			next func() connectrpc.StreamingClientConn
		}{
			{name: "panic", next: func() connectrpc.StreamingClientConn { panic("open failed") }},
			{name: "runtime.Goexit", next: func() connectrpc.StreamingClientConn {
				runtime.Goexit()
				return nil
			}},
			{name: "panic once the transport returned", next: func() connectrpc.StreamingClientConn {
				conn := newFakeClientConn()
				conn.peer = func() connectrpc.Peer { panic("open failed") }
				return conn
			}},
		} {
			for _, parentEnd := range []string{"after", "while", "none"} {
				name := mode.name + "/stream passed through after a failed opening/" + abort.name
				switch parentEnd {
				case "while":
					// An interceptor within the tracing one finishes the application's span.
					name += " that the application's span finished during"
				case "none":
					// The call span is then the root of its trace, which its finish sends to be
					// recycled. Without a call span, the stream has no trace headers.
					if len(mode.opts) > 0 {
						continue
					}
					name += " without parent"
				}
				t.Run(name, func(t *testing.T) {
					for range 100 {
						var callCtx context.Context
						var traceID, parentID string
						var parent *tracer.Span
						ctx := context.Background()
						if parentEnd != "none" {
							parent, ctx = tracer.StartSpanFromContext(ctx, "parent")
						}
						open := NewClientInterceptor(mode.opts...).WrapStreamingClient(func(ctx context.Context, _ connectrpc.Spec) connectrpc.StreamingClientConn {
							callCtx = ctx
							traceID, parentID = traceIDs(ctx)
							if parentEnd == "while" {
								finishParent(parent)
							}
							return abort.next()
						})
						opened := make(chan struct{})
						go func() {
							defer close(opened)
							defer func() { _ = recover() }()
							open(ctx, bidiClientSpec)
						}()
						<-opened
						if parentEnd == "after" {
							finishParent(parent)
						}

						conn := newFakeClientConn()
						require.NoError(t, traceFakeClient(callCtx, conn).Send(nil))
						require.Equal(t, []string{traceID}, conn.header.Values(tracer.DefaultTraceIDHeader))
						require.Equal(t, []string{parentID}, conn.header.Values(tracer.DefaultParentIDHeader))
					}
				})
			}
		}
		// An interceptor within the tracing one may finish the application's span while the stream
		// opens, and open a stream passed through to it meanwhile: both streams inject the span that
		// the opening started with.
		for _, passed := range []bool{false, true} {
			name := mode.name + "/stream whose opening outlived the application's span"
			if passed {
				name = mode.name + "/stream passed through after the application's span finished during the opening"
			}
			t.Run(name, func(t *testing.T) {
				for range 100 {
					var traceID, parentID string
					conn, passedConn := newFakeClientConn(), newFakeClientConn()
					parent, ctx := tracer.StartSpanFromContext(context.Background(), "parent")
					stream := NewClientInterceptor(mode.opts...).WrapStreamingClient(func(ctx context.Context, _ connectrpc.Spec) connectrpc.StreamingClientConn {
						traceID, parentID = traceIDs(ctx)
						finishParent(parent)
						if passed {
							require.NoError(t, traceFakeClient(ctx, passedConn).Send(nil))
						}
						return conn
					})(ctx, bidiClientSpec)
					header := conn.header
					if passed {
						header = passedConn.header
					}
					require.Equal(t, []string{traceID}, header.Values(tracer.DefaultTraceIDHeader))
					require.Equal(t, []string{parentID}, header.Values(tracer.DefaultParentIDHeader))
					require.NoError(t, stream.CloseResponse())
				}
			})
		}
	}
}
