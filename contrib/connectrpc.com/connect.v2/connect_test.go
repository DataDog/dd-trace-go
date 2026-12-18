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
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"path"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/connect/v2/connectinprocess"

	"github.com/DataDog/dd-trace-go/v2/contrib/connectrpc.com/connecttrace"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/x/llmobstest"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/x/tracertest"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

func flushOnOpen(next connectrpc.ClientFunc) connectrpc.ClientFunc {
	return func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
		stream, err := next(ctx, spec)
		if err != nil {
			return nil, err
		}
		if err := stream.SendHeaders(); err != nil {
			_ = stream.Close()
			return nil, err
		}
		return stream, nil
	}
}

type callOnSendStream struct {
	connectrpc.ClientStream
	call func()
}

func (s callOnSendStream) Send(message any) error {
	s.call()
	return s.ClientStream.Send(message)
}

func TestClientInjectionBeforeStreamOpen(t *testing.T) {
	t.Run("flush during open", func(t *testing.T) {
		mt := startMockTracer(t)
		rig := newTestRig(t, connectTransport, rigOptions{
			serverInterceptors: []connectrpc.ServerInterceptor{NewServerInterceptor()},
		})
		_, err := callUnary(context.Background(), rig.client(NewClientInterceptor(), flushOnOpen), "hello")
		require.NoError(t, err)
		client, server := requireCallPair(t, mt, methodKindUnary)
		assert.Equal(t, client.TraceID(), server.TraceID())
		assert.Equal(t, client.SpanID(), server.ParentID())
	})
	t.Run("interceptor replaces an injected header", func(t *testing.T) {
		mt := startMockTracer(t)
		rig := newTestRig(t, connectTransport, rigOptions{
			serverInterceptors: []connectrpc.ServerInterceptor{NewServerInterceptor()},
		})
		replace := func(next connectrpc.ClientFunc) connectrpc.ClientFunc {
			return func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
				info, ok := connectrpc.CallInfoForClientContext(ctx)
				require.True(t, ok)
				info.RequestHeader().Set(tracer.DefaultParentIDHeader, "1234")
				return next(ctx, spec)
			}
		}
		_, err := callUnary(context.Background(), rig.client(NewClientInterceptor(), replace), "hello")
		require.NoError(t, err)
		client, server := requireCallPair(t, mt, methodKindUnary)
		assert.Equal(t, client.SpanID(), server.ParentID())
	})
}

// peerTagKeys are the network.destination.* tags of client spans.
var peerTagKeys = []string{ext.NetworkDestinationIP, ext.NetworkDestinationName, ext.NetworkDestinationPort}

// assertPeer checks the network.destination.* tags of a client span.
func assertPeer(t *testing.T, tt testTransport, span *mocktracer.Span) {
	t.Helper()
	if !tt.hasPeer() {
		for _, key := range peerTagKeys {
			assert.Nil(t, span.Tag(key), key)
		}
		return
	}
	assert.Equal(t, "127.0.0.1", span.Tag(ext.NetworkDestinationIP))
	assert.Nil(t, span.Tag(ext.NetworkDestinationName))
	// The tracer stores the port as a float64 metric.
	port, ok := span.Tag(ext.NetworkDestinationPort).(float64)
	assert.True(t, ok)
	assert.Positive(t, port)
}

// assertCallSpans checks the tags that a client call span and the server call span of the
// same RPC share, their parentage and their peer tags.
func assertCallSpans(t *testing.T, tt testTransport, rpc testRPC, client, server *mocktracer.Span) {
	t.Helper()
	assert.Equal(t, operationClient, client.OperationName())
	assert.Equal(t, operationServer, server.OperationName())
	assert.Equal(t, ext.SpanKindClient, client.Tag(ext.SpanKind))
	assert.Equal(t, ext.SpanKindServer, server.Tag(ext.SpanKind))
	assert.Equal(t, client.TraceID(), server.TraceID())
	assert.Equal(t, client.SpanID(), server.ParentID())
	for _, span := range []*mocktracer.Span{client, server} {
		side := span.Tag(ext.SpanKind)
		assert.Equal(t, rpc.procedure, span.Tag(ext.ResourceName), side)
		assert.Equal(t, testServiceName, span.Tag(ext.RPCService), side)
		assert.Equal(t, rpc.method, span.Tag(ext.RPCMethod), side)
		assert.Equal(t, rpc.kind, span.Tag(tagMethodKind), side)
		assert.Equal(t, tt.system, span.Tag(ext.RPCSystem), side)
		assert.Equal(t, "connectrpc.com/connect.v2", span.Tag(ext.Component), side)
		assert.Equal(t, ext.AppTypeRPC, span.Tag(ext.SpanType), side)
		if tt.grpc {
			assert.Equal(t, rpc.procedure, span.Tag(ext.GRPCFullMethod), side)
		} else {
			assert.Nil(t, span.Tag(ext.GRPCFullMethod), side)
		}
	}
	assertPeer(t, tt, client)
	for _, key := range peerTagKeys {
		assert.Nil(t, server.Tag(key), key)
	}
}

// failedSpans returns the spans that recorded an error.
func failedSpans(spans []*mocktracer.Span) []*mocktracer.Span {
	var failed []*mocktracer.Span
	for _, span := range spans {
		if span.Tag(ext.ErrorMsg) != nil {
			failed = append(failed, span)
		}
	}
	return failed
}

func spanByResource(t *testing.T, spans []*mocktracer.Span, resource string) *mocktracer.Span {
	t.Helper()
	for _, span := range spans {
		if span.Tag(ext.ResourceName) == resource {
			return span
		}
	}
	t.Fatalf("no span for %s", resource)
	return nil
}

// sideCallInterceptor returns an interceptor that makes another RPC with call, with the intercepted
// call's context, before each call.
func sideCallInterceptor(call func(context.Context)) connectrpc.ClientInterceptor {
	return func(next connectrpc.ClientFunc) connectrpc.ClientFunc {
		return func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
			call(ctx)
			return next(ctx, spec)
		}
	}
}

type originalStreamKey struct{}

func TestUnary(t *testing.T) {
	// WithStreamCalls and WithStreamMessages only apply to streaming RPCs.
	for _, mode := range []struct {
		name string
		opts []Option
	}{
		{name: "default"},
		{name: "without stream calls", opts: []Option{WithStreamCalls(false)}},
		{name: "without stream calls or messages", opts: []Option{WithStreamCalls(false), WithStreamMessages(false)}},
	} {
		for _, transport := range testTransports {
			t.Run(mode.name+"/"+transport.name, func(t *testing.T) {
				mt := startMockTracer(t)
				opts := append([]Option{
					WithService("connect-test"),
					WithMetadataTags(),
					WithIgnoredMetadata("X-Ignored"),
					WithRequestTags(),
					WithCustomTag("custom-tag", "custom-value"),
					WithSpanOptions(tracer.Tag("span-option", "span-value")),
				}, mode.opts...)
				_, client := newTracedRig(t, transport, opts, opts)
				ctx, info := connectrpc.NewClientContext(context.Background())
				for key, value := range map[string]string{
					"X-Test":            "visible",
					"X-Ignored":         "hidden",
					"Authorization":     "Bearer secret",
					"B3":                "trace-span-1",
					"Ot-Baggage-Secret": "secret",
					"Payload-Bin":       "binary",
					"X-B3-Traceid":      "trace",
				} {
					info.RequestHeader().Set(key, value)
				}
				response, err := callUnary(ctx, client, "hello")
				require.NoError(t, err)
				assert.Equal(t, "hello", response.Value)

				clientSpan, serverSpan := requireCallPair(t, mt, methodKindUnary)
				assert.Len(t, mt.FinishedSpans(), 2)
				assert.Zero(t, clientSpan.ParentID())
				assertCallSpans(t, transport, unaryRPC, clientSpan, serverSpan)
				requestTag, otherRequestTag := tagConnectRequest, tagGRPCRequest
				if transport.grpc {
					requestTag, otherRequestTag = otherRequestTag, requestTag
				}
				for _, span := range []*mocktracer.Span{clientSpan, serverSpan} {
					side := span.Tag(ext.SpanKind)
					assert.Equal(t, "connect-test", span.Tag(ext.ServiceName), side)
					assert.Equal(t, "opt.with_service", span.Tag(ext.KeyServiceSource), side)
					assert.Equal(t, "custom-value", span.Tag("custom-tag"), side)
					assert.Equal(t, "span-value", span.Tag("span-option"), side)
					assert.Equal(t, "visible", metadataTag(span, "x-test"), side)
					// x-datadog-trace-id is injected by the client interceptor.
					for _, key := range []string{"authorization", "b3", "ot-baggage-secret", "x-b3-traceid", "x-ignored", "payload-bin", "x-datadog-trace-id"} {
						assert.Nil(t, metadataTag(span, key), "%s %s", side, key)
					}
					assert.Nil(t, span.Tag(ext.ErrorMsg), side)
					assertStatus(t, transport, span, 0)
					assert.Equal(t, `"hello"`, span.Tag(requestTag), side)
					assert.Nil(t, span.Tag(otherRequestTag), side)
				}
			})
		}
	}
}

func TestUnaryErrors(t *testing.T) {
	for _, test := range []struct {
		name  string
		value string // selects the handler's error, see testHandlerError
		opts  []Option
		// code is the status of both spans and the code of the caller's error, and inProcess the one
		// over connectinprocess, if it differs.
		code, inProcess connectrpc.Code
		wantError       bool
		// wantDetails expects the error detail tag, and no stack.
		wantDetails bool
	}{
		{name: "not found is an error", value: valueNotFound, code: connectrpc.CodeNotFound, wantError: true},
		{name: "non-error code keeps the status", value: valueNotFound, opts: []Option{NonErrorCodes(connectrpc.CodeNotFound)}, code: connectrpc.CodeNotFound},
		{name: "explicit code beats the cause", value: valueCodedCanceled, code: connectrpc.CodeInternal, wantError: true},
		{name: "EOF is an error", value: valueEOF, code: connectrpc.CodeUnknown, wantError: true},
		{name: "uncoded error is unknown", value: valuePlainError, code: connectrpc.CodeUnknown, wantError: true},
		{
			name: "error check suppresses the error", value: valueError, code: connectrpc.CodeInternal,
			opts: []Option{WithErrorCheck(func(procedure string, _ error) bool { return procedure != unaryProcedure })},
		},
		{
			name: "error details", value: valueErrorDetails, opts: []Option{WithErrorDetailTags(), NoDebugStack()},
			code: connectrpc.CodeInternal, wantError: true, wantDetails: true,
		},
		// Only connecthttp sends an uncoded error that wraps os.ErrDeadlineExceeded as
		// CodeDeadlineExceeded.
		{name: "uncoded os deadline", value: valueOSDeadline, code: connectrpc.CodeDeadlineExceeded, inProcess: connectrpc.CodeUnknown, wantError: true},
	} {
		for _, transport := range testTransports {
			t.Run(test.name+"/"+transport.name, func(t *testing.T) {
				mt := startMockTracer(t)
				_, client := newTracedRig(t, transport, test.opts, test.opts)
				_, err := callUnary(context.Background(), client, test.value)
				code := test.code
				if transport.inProcess {
					code = cmp.Or(test.inProcess, code)
				}
				require.Equal(t, code, connectrpc.CodeOf(err), "%v", err)

				clientSpan, serverSpan := requireCallPair(t, mt, methodKindUnary)
				assert.Len(t, mt.FinishedSpans(), 2)
				assert.Zero(t, clientSpan.ParentID())
				assertCallSpans(t, transport, unaryRPC, clientSpan, serverSpan)
				detailTag, otherDetailTag := "connect.status_details._0", "grpc.status_details._0"
				if transport.grpc {
					detailTag, otherDetailTag = otherDetailTag, detailTag
				}
				for _, span := range []*mocktracer.Span{clientSpan, serverSpan} {
					side := span.Tag(ext.SpanKind)
					assertStatus(t, transport, span, code)
					if test.wantError {
						assert.NotNil(t, span.Tag(ext.ErrorMsg), side)
					} else {
						assert.Nil(t, span.Tag(ext.ErrorMsg), side)
					}
					assert.Nil(t, span.Tag(otherDetailTag), side)
					if test.wantDetails {
						assert.Equal(t, "seconds:1", span.Tag(detailTag), side)
						assert.Nil(t, span.Tag(ext.ErrorHandlingStack), side)
					} else {
						assert.Nil(t, span.Tag(detailTag), side)
					}
				}
			})
		}
	}

	// A single-response call whose handler sends no response is an error on the client: connecthttp
	// reports it as unimplemented, except for Connect unary calls in connect v2.0.2 and earlier, whose
	// empty body is an empty message (connectrpc/connect-go#1108), and connectinprocess in connect
	// v2.0.2 and earlier as an io.EOF on client streams.
	noResponse := func(_ context.Context, _ connectrpc.Spec, stream connectrpc.ServerStream) error {
		for {
			if err := stream.Receive(&wrapperspb.StringValue{}); err != nil {
				return nil
			}
		}
	}
	for _, rpc := range []testRPC{unaryRPC, clientStreamRPC} {
		for _, transport := range testTransports {
			t.Run("no response/"+rpc.name+"/"+transport.name, func(t *testing.T) {
				mt := startMockTracer(t)
				rig := newTestRig(t, transport, rigOptions{
					serverInterceptors: []connectrpc.ServerInterceptor{NewServerInterceptor()},
					register: func(server *connectrpc.Server) {
						server.Register(
							connectrpc.Method{Spec: unarySpec, Handler: noResponse},
							connectrpc.Method{Spec: clientStreamSpec, Handler: noResponse},
						)
					},
				})
				_, err := rpc.call(context.Background(), rig.client(NewClientInterceptor()), "hello")
				clientSpan, serverSpan := requireCallPair(t, mt, rpc.kind)
				assert.Nil(t, serverSpan.Tag(ext.ErrorMsg))
				if transport.name == connectTransport.name && rpc.kind == methodKindUnary && connectV202OrEarlier {
					require.NoError(t, err)
					assert.Nil(t, clientSpan.Tag(ext.ErrorMsg))
					return
				}
				require.Error(t, err)
				assert.NotNil(t, clientSpan.Tag(ext.ErrorMsg), clientSpan.Tags())
				if transport.grpc {
					assert.NotZero(t, clientSpan.Tag(tagGRPCStatusCode))
				} else {
					assert.NotNil(t, clientSpan.Tag(tagConnectErrorCode))
				}
				if rpc.kind == methodKindClientStream {
					// The Receive of the missing response.
					assert.Len(t, failedSpans(spansNamed(childrenOf(mt.FinishedSpans(), clientSpan), operationMessage)), 1)
				}
			})
		}
	}

	// A traced server answers as an untraced one, and in time: the tracer calls Error while it holds
	// the span's lock, and with GODEBUG=panicnil=1 recover reports panic(nil) as no panic. A panic
	// fails the call with CodeInternal: connectinprocess recovers it, and HTTP/2 resets the stream.
	for _, test := range []struct {
		name     string
		panicNil bool
		// fail ends the handler after it has received the request.
		fail      func() error
		wantError string // a substring of the error that the traced server's call span records
		// wantCode is the code that the client gets and the status of the server's call span, if set.
		wantCode connectrpc.Code
	}{
		{name: "error whose Error method panics", fail: func() error { return &derefError{} }, wantError: "Error panicked"},
		{name: "panic(nil)", panicNil: true, fail: func() error { panicWith(nil); return nil }, wantError: "panic: <nil>"},
		{name: "panic", fail: func() error { panic("boom") }, wantError: "panic: boom", wantCode: connectrpc.CodeInternal},
		{
			name: "panic with a coded error", fail: func() error { panic(connectrpc.NewError(connectrpc.CodeNotFound, "boom")) },
			wantError: "not_found: boom", wantCode: connectrpc.CodeInternal,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.panicNil && !runsWithPanicNil(t) {
				return
			}
			handler := func(ctx context.Context, spec connectrpc.Spec, stream connectrpc.ServerStream) error {
				if err := receiveMessage(ctx, spec, stream); err != nil {
					return err
				}
				return test.fail()
			}
			for _, transport := range testTransports {
				t.Run(transport.name, func(t *testing.T) {
					mt := startMockTracer(t)
					codes := make(map[bool]connectrpc.Code)
					for _, traced := range []bool{false, true} {
						opts := rigOptions{
							register: func(server *connectrpc.Server) {
								server.Register(connectrpc.Method{Spec: unarySpec, Handler: handler})
							},
							discardErrorLog: true,
						}
						if traced {
							opts.serverInterceptors = []connectrpc.ServerInterceptor{NewServerInterceptor()}
						}
						client := newTestRig(t, transport, opts).client()
						var err error
						require.Equal(t, callOutcome{}, outcomeOf(t, func() {
							ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
							defer cancel()
							_, err = callUnary(ctx, client, "hello")
						}), "traced: %v", traced)
						codes[traced] = connectrpc.CodeOf(err)
					}
					assert.Equal(t, codes[false], codes[true])
					assert.NotEqual(t, connectrpc.CodeDeadlineExceeded, codes[true])
					serverSpan := requireServerCallSpan(t, mt)
					assert.Contains(t, serverSpan.Tag(ext.ErrorMsg), test.wantError)
					if test.wantCode != 0 {
						assert.Equal(t, test.wantCode, codes[true])
						assertStatus(t, transport, serverSpan, test.wantCode)
					}
				})
			}
		})
	}
}

func TestStreaming(t *testing.T) {
	modes := []struct {
		name            string
		opts            []Option
		calls, messages bool
	}{
		{name: "calls and messages", calls: true, messages: true},
		{name: "calls only", opts: []Option{WithStreamMessages(false)}, calls: true},
		{name: "messages only", opts: []Option{WithStreamCalls(false)}, messages: true},
	}
	outcomes := []struct {
		name, value string
		// code is the status of the failed spans, or 0 if the call succeeds.
		code connectrpc.Code
	}{
		{name: "ok", value: "hello"},
		{name: "failed", value: valueNotFound, code: connectrpc.CodeNotFound},
		{name: "handler EOF", value: valueEOF, code: connectrpc.CodeUnknown},
	}
	for _, rpc := range testRPCs {
		if rpc.kind == methodKindUnary {
			continue
		}
		for _, transport := range testTransports {
			for _, mode := range modes {
				for _, outcome := range outcomes {
					t.Run(rpc.name+"/"+transport.name+"/"+mode.name+"/"+outcome.name, func(t *testing.T) {
						mt := startMockTracer(t)
						// The service tells the sides apart.
						_, client := newTracedRig(t, transport,
							append([]Option{WithService("server")}, mode.opts...),
							append([]Option{WithService("client")}, mode.opts...))
						values, err := rpc.call(context.Background(), client, outcome.value)
						switch {
						case outcome.code == 0:
							require.NoError(t, err)
							assert.Equal(t, rpc.want, values)
						case outcome.value == valueEOF && transport.inProcess && rpc.kind == methodKindServerStream && connectV202OrEarlier:
							// connectinprocess keeps the handler's io.EOF as the cause of the client's
							// error in connect v2.0.2 and earlier, so a caller that reads until io.EOF
							// takes it for the end of the stream (connectrpc/connect-go#1059).
							require.NoError(t, err)
						default:
							require.Equal(t, outcome.code, connectrpc.CodeOf(err), "%v", err)
						}

						messages := rpc.ok
						if outcome.code != 0 {
							messages = rpc.failed
						}
						want, wantFailed := map[string]int{}, map[string]int{}
						if mode.calls {
							want["connect.client/client"], want["connect.server/server"] = 1, 1
							if outcome.code != 0 {
								wantFailed["connect.client/client"], wantFailed["connect.server/server"] = 1, 1
							}
						}
						if mode.messages {
							want["connect.message/client"], want["connect.message/server"] = messages.client, messages.server
							if outcome.code != 0 {
								// The Receive that got the handler's error.
								wantFailed["connect.message/client"] = 1
							}
						}
						var wantTotal int
						for _, n := range want {
							wantTotal += n
						}
						spans := waitForSpans(t, mt, wantTotal)
						got := map[string]int{}
						callSpanIDs := map[any]uint64{}
						for _, span := range spans {
							got[fmt.Sprint(span.OperationName(), "/", span.Tag(ext.ServiceName))]++
							if span.OperationName() != operationMessage {
								callSpanIDs[span.Tag(ext.ServiceName)] = span.SpanID()
							}
						}
						require.Equal(t, want, got)

						failed := map[string]int{}
						for _, span := range spans {
							side := span.Tag(ext.ServiceName)
							name := fmt.Sprint(span.OperationName(), "/", side)
							assert.Equal(t, rpc.procedure, span.Tag(ext.ResourceName), name)
							assert.Equal(t, testServiceName, span.Tag(ext.RPCService), name)
							assert.Equal(t, rpc.method, span.Tag(ext.RPCMethod), name)
							assert.Equal(t, rpc.kind, span.Tag(tagMethodKind), name)
							assert.Equal(t, transport.system, span.Tag(ext.RPCSystem), name)
							assert.Equal(t, "connectrpc.com/connect.v2", span.Tag(ext.Component), name)
							assert.Equal(t, ext.AppTypeRPC, span.Tag(ext.SpanType), name)
							// The normal end of a stream is not an error.
							if span.Tag(ext.ErrorMsg) != nil {
								failed[name]++
								assertStatus(t, transport, span, outcome.code)
							} else {
								assertStatus(t, transport, span, 0)
							}
							if transport.grpc {
								assert.Equal(t, rpc.procedure, span.Tag(ext.GRPCFullMethod), name)
							} else {
								assert.Nil(t, span.Tag(ext.GRPCFullMethod), name)
							}
							if side == "client" {
								assertPeer(t, transport, span)
							} else {
								assert.Nil(t, span.Tag(ext.NetworkDestinationIP), name)
							}
							switch {
							case span.OperationName() == operationClient:
								assert.Equal(t, ext.SpanKindClient, span.Tag(ext.SpanKind))
								assert.Zero(t, span.ParentID())
							case span.OperationName() == operationServer:
								assert.Equal(t, ext.SpanKindServer, span.Tag(ext.SpanKind))
								assert.Equal(t, callSpanIDs["client"], span.ParentID())
							case mode.calls:
								assert.Nil(t, span.Tag(ext.SpanKind), name)
								assert.Equal(t, callSpanIDs[side], span.ParentID(), name)
								if side == "server" {
									assert.EqualValues(t, 1, span.Tag("_dd.measured"), name)
								} else {
									assert.Nil(t, span.Tag("_dd.measured"), name)
								}
							default:
								// Without call spans, message spans are local roots.
								assert.Equal(t, side, span.Tag(ext.SpanKind), name)
								assert.Zero(t, span.ParentID(), name)
							}
						}
						assert.Equal(t, wantFailed, failed)
					})
				}
			}
		}
	}
}

// TestStreamingFailsAfterAMessage checks streams that fail after a message was exchanged: the
// call spans carry the error, and the earlier message spans don't.
func TestStreamingFailsAfterAMessage(t *testing.T) {
	for _, test := range []struct {
		name, kind string
		// code is the status of the failed spans and the code of the caller's error, and inProcess
		// the one over connectinprocess, if it differs.
		code, inProcess connectrpc.Code
		run             func(t *testing.T, client *connectrpc.Client, code connectrpc.Code)
	}{
		{
			name: "server", kind: methodKindServerStream, code: connectrpc.CodeDataLoss,
			run: func(t *testing.T, client *connectrpc.Client, _ connectrpc.Code) {
				values, err := callServerStream(context.Background(), client, valueFailAfterOne)
				require.Equal(t, connectrpc.CodeDataLoss, connectrpc.CodeOf(err), "%v", err)
				assert.Equal(t, []string{valueFailAfterOne + "-1"}, values)
			},
		},
		{name: "bidi", kind: methodKindBidiStream, code: connectrpc.CodeInternal, run: bidiFailingWith(valueError)},
		// Only connecthttp sends an uncoded error that wraps os.ErrDeadlineExceeded as
		// CodeDeadlineExceeded.
		{
			name: "bidi with an os deadline", kind: methodKindBidiStream, code: connectrpc.CodeDeadlineExceeded, inProcess: connectrpc.CodeUnknown,
			run: bidiFailingWith(valueOSDeadline),
		},
	} {
		for _, transport := range testTransports {
			t.Run(test.name+"/"+transport.name, func(t *testing.T) {
				mt := startMockTracer(t)
				_, client := newTracedRig(t, transport, []Option{WithService("server")}, []Option{WithService("client")})
				code := test.code
				if transport.inProcess {
					code = cmp.Or(test.inProcess, code)
				}
				test.run(t, client, code)
				clientSpan, serverSpan := requireCallPair(t, mt, test.kind)
				for _, span := range []*mocktracer.Span{clientSpan, serverSpan} {
					assert.NotNil(t, span.Tag(ext.ErrorMsg), span.OperationName())
					assertStatus(t, transport, span, code)
				}
				// Only the client's last Receive, which reports the error, fails.
				messages := spansNamed(mt.FinishedSpans(), operationMessage)
				failed := failedSpans(messages)
				require.Len(t, failed, 1, "%d message spans", len(messages))
				assert.Equal(t, "client", failed[0].Tag(ext.ServiceName))
				assertStatus(t, transport, failed[0], code)
			})
		}
	}
}

// bidiFailingWith returns a run function of TestStreamingFailsAfterAMessage that exchanges a
// message on a bidi stream, then sends value, whose error the server fails with.
func bidiFailingWith(value string) func(*testing.T, *connectrpc.Client, connectrpc.Code) {
	return func(t *testing.T, client *connectrpc.Client, code connectrpc.Code) {
		stream, err := client.CallClientStream(context.Background(), bidiSpec)
		require.NoError(t, err)
		require.NoError(t, stream.Send(wrapperspb.String("hello")))
		require.NoError(t, stream.Receive(&wrapperspb.StringValue{}))
		require.NoError(t, stream.Send(wrapperspb.String(value)))
		err = stream.Receive(&wrapperspb.StringValue{})
		require.Equal(t, code, connectrpc.CodeOf(err), "%v", err)
		require.NoError(t, stream.CloseSend())
		require.NoError(t, stream.Close())
	}
}

// TestStreamingConcurrentBidi sends and receives on a bidi stream from two goroutines, and closes a
// stream while it receives, as connect allows.
func TestStreamingConcurrentBidi(t *testing.T) {
	const iterations, messages = 10, 20
	for _, transport := range testTransports {
		t.Run(transport.name, func(t *testing.T) {
			mt := startMockTracer(t)
			opts := []Option{WithMetadataTags(), WithRequestTags()}
			_, client := newTracedRig(t, transport, append([]Option{WithService("server")}, opts...), append([]Option{WithService("client")}, opts...))
			for range iterations {
				ctx, info := connectrpc.NewClientContext(context.Background())
				if receiveSendsRequest(transport) {
					info.RequestHeader().Set("X-Concurrent", "value")
				}
				stream, err := client.CallClientStream(ctx, bidiSpec)
				require.NoError(t, err)
				var wg sync.WaitGroup
				wg.Go(func() {
					defer func() { assert.NoError(t, stream.Close()) }()
					for {
						err := stream.Receive(&wrapperspb.StringValue{})
						if errors.Is(err, io.EOF) {
							return
						}
						if !assert.NoError(t, err) {
							return
						}
					}
				})
				wg.Go(func() {
					if !receiveSendsRequest(transport) {
						info.RequestHeader().Set("X-Concurrent", "value")
					}
					for range messages {
						if !assert.NoError(t, stream.Send(wrapperspb.String("hello"))) {
							return
						}
					}
					assert.NoError(t, stream.CloseSend())
				})
				wg.Wait()
			}

			// Each side has a call span, a span per message sent, and a span per message received
			// plus the end of the stream.
			want := map[string]int{
				"connect.client/client":  iterations,
				"connect.message/client": iterations * (2*messages + 1),
				"connect.server/server":  iterations,
				"connect.message/server": iterations * (2*messages + 1),
			}
			require.Eventually(t, func() bool {
				return len(spansNamed(mt.FinishedSpans(), operationServer)) == iterations
			}, 5*time.Second, time.Millisecond)
			requestTag := tagConnectRequest
			if transport.grpc {
				requestTag = tagGRPCRequest
			}
			got := map[string]int{}
			metadataTagged, requestTagged := map[any]int{}, map[any]int{}
			for _, span := range mt.FinishedSpans() {
				side := span.Tag(ext.ServiceName)
				got[fmt.Sprint(span.OperationName(), "/", side)]++
				assert.Nil(t, span.Tag(ext.ErrorMsg), "%s: %v", span.OperationName(), span.Tags())
				if metadataTag(span, "x-concurrent") != nil {
					assert.NotEqual(t, operationMessage, span.OperationName())
					metadataTagged[side]++
				}
				if span.Tag(requestTag) != nil {
					requestTagged[side]++
				}
			}
			assert.Equal(t, want, got)
			assert.Equal(t, map[any]int{"client": iterations, "server": iterations}, metadataTagged)
			// The client tags what it sends, the server what it receives.
			assert.Equal(t, map[any]int{"client": iterations * messages, "server": iterations * messages}, requestTagged)
		})

		t.Run("close while receiving/"+transport.name, func(t *testing.T) {
			mt := startMockTracer(t)
			_, client := newTracedRig(t, transport, []Option{WithService("server")}, []Option{WithService("client")})
			for range iterations {
				stream, err := client.CallClientStream(context.Background(), bidiSpec)
				require.NoError(t, err)
				require.NoError(t, stream.Send(wrapperspb.String("hello")))
				require.NoError(t, stream.Receive(&wrapperspb.StringValue{}))
				received := make(chan error, 1)
				go func() { received <- stream.Receive(&wrapperspb.StringValue{}) }()
				requireReturns(t, "Close", func() { assert.NoError(t, stream.Close()) })
				requireReturns(t, "Receive", func() { assert.Error(t, <-received) })
			}
			require.Eventually(t, func() bool {
				return len(spansNamed(mt.FinishedSpans(), operationServer)) == iterations
			}, 5*time.Second, time.Millisecond)
			clients := spansNamed(mt.FinishedSpans(), operationClient)
			assert.Len(t, clients, iterations)
			for _, span := range clients {
				// Each call span finishes once, after its stream's last operation.
				for _, message := range spansNamed(childrenOf(mt.FinishedSpans(), span), operationMessage) {
					assert.False(t, message.FinishTime().After(span.FinishTime()))
				}
			}
			for _, span := range mt.FinishedSpans() {
				if span.Tag(ext.ServiceName) == "client" {
					assert.Nil(t, span.Tag(ext.ErrorMsg), "%s: %v", span.OperationName(), span.Tags())
				}
			}
		})
	}

	// Close unblocks a pending Receive, which then fails because the stream was torn down:
	// abandoning a stream with Close, like canceling its context, is not an error. A Receive that
	// failed before Close keeps its error, and so does one that was running when Close was called
	// and returns the server's verdict: transports decode it from the response, which Close only
	// discards.
	// torn is what connecthttp returns, for every protocol, to a Receive that Close interrupts: an
	// incomplete envelope, whose code is CodeInternal since connect v2.0.1 (CodeInvalidArgument
	// before it).
	torn := connectrpc.NewError(connectrpc.CodeInternal, "protocol error: incomplete envelope: http2: response body closed")
	verdict := connectrpc.NewError(connectrpc.CodeNotFound, "nope").WithRemote()
	// An interceptor within the tracing one may wrap the server's verdict in an error of its own, or
	// join it with another.
	wrapped := connectrpc.NewError(connectrpc.CodeNotFound, "upstream").WithCause(verdict)
	joined := errors.Join(connectrpc.NewError(connectrpc.CodeUnavailable, "retry"), verdict)
	for _, test := range []struct {
		name string
		// interrupted makes Receive return once Close has been called.
		interrupted bool
		// receive is what Receive returns.
		receive   error
		wantError any
	}{
		{name: "close abandons a pending receive", interrupted: true, receive: torn},
		{name: "close after a failed receive", receive: torn, wantError: torn.Error()},
		{name: "close while a receive returns the server's verdict", interrupted: true, receive: verdict, wantError: verdict.Error()},
		{name: "close while a receive returns the server's verdict in another error", interrupted: true, receive: wrapped, wantError: wrapped.Error()},
		{name: "close while a receive returns the server's verdict joined with another error", interrupted: true, receive: joined, wantError: joined.Error()},
		{name: "close while a receive returns a message", interrupted: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			mt := startMockTracer(t)
			receiving, closed := make(chan struct{}), make(chan struct{})
			stream, err := traceFakeClient(context.Background(), bidiSpec, &fakeClientStream{
				receive: func() error {
					close(receiving)
					if test.interrupted {
						<-closed
					}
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
			<-receiving
			if !test.interrupted {
				require.Equal(t, test.receive, <-received)
			}
			require.NoError(t, stream.Close())
			if test.interrupted {
				requireReturns(t, "Receive", func() { assert.Equal(t, test.receive, <-received) })
			}

			spans := mt.FinishedSpans()
			clients := spansNamed(spans, operationClient)
			require.Len(t, clients, 1)
			assert.Equal(t, test.wantError, clients[0].Tag(ext.ErrorMsg), "call span")
			messages := spansNamed(childrenOf(spans, clients[0]), operationMessage)
			require.Len(t, messages, 1)
			assert.Equal(t, test.wantError, messages[0].Tag(ext.ErrorMsg), "Receive message span")
		})
	}

	// The stream was abandoned before such a Receive started, and an in-process server may answer
	// Close with a verdict.
	t.Run("a receive that starts after close keeps no verdict", func(t *testing.T) {
		mt := startMockTracer(t)
		sending, releaseSend := make(chan struct{}), make(chan struct{})
		stream, err := traceFakeClient(context.Background(), bidiSpec, &fakeClientStream{
			send: func() error {
				close(sending)
				<-releaseSend
				return nil
			},
			receive: returns(verdict),
		})
		require.NoError(t, err)
		// The running Send keeps the call span open.
		sent := make(chan error, 1)
		go func() { sent <- stream.Send(wrapperspb.String("hello")) }()
		<-sending
		require.NoError(t, stream.Close())
		assert.Equal(t, verdict, stream.Receive(&wrapperspb.StringValue{}))
		close(releaseSend)
		requireReturns(t, "Send", func() { assert.NoError(t, <-sent) })

		spans := mt.FinishedSpans()
		clients := spansNamed(spans, operationClient)
		require.Len(t, clients, 1)
		assert.Nil(t, clients[0].Tag(tagConnectErrorCode))
		assert.Nil(t, clients[0].Tag(ext.ErrorMsg))
		messages := spansNamed(childrenOf(spans, clients[0]), operationMessage)
		require.Len(t, messages, 2)
		for _, span := range messages {
			assert.Nil(t, span.Tag(ext.ErrorMsg))
		}
	})

	// connecthttp's Close waits for the response headers, then discards the response body. A
	// Receive that is running then returns either the server's verdict, if it has read it, or the
	// error of the discarded body.
	const raceIterations = 100
	for _, transport := range []testTransport{connectTransport, grpcTransport, grpcWebTransport} {
		t.Run("close races the server's verdict/"+transport.name, func(t *testing.T) {
			mt := startMockTracer(t)
			failed := make(chan struct{}, 1)
			rig := newTestRig(t, transport, rigOptions{register: func(server *connectrpc.Server) {
				server.Register(connectrpc.Method{Spec: bidiSpec, Handler: func(_ context.Context, _ connectrpc.Spec, stream connectrpc.ServerStream) error {
					for {
						var request wrapperspb.StringValue
						if err := stream.Receive(&request); err != nil {
							return err
						}
						if request.Value == valueNotFound {
							failed <- struct{}{}
							return connectrpc.NewError(connectrpc.CodeNotFound, "nope")
						}
						if err := stream.Send(&request); err != nil {
							return err
						}
					}
				}})
			}})
			receiving := make(chan struct{}, 1)
			client := rig.client(NewClientInterceptor(), signalReceives(receiving))
			outcomes := map[string]int{}
			for range raceIterations {
				mt.Reset()
				stream, err := client.CallClientStream(context.Background(), bidiSpec)
				require.NoError(t, err)
				require.NoError(t, stream.Send(wrapperspb.String("hello")))
				require.NoError(t, stream.Receive(&wrapperspb.StringValue{}))
				<-receiving
				received := make(chan error, 1)
				go func() { received <- stream.Receive(&wrapperspb.StringValue{}) }()
				<-receiving
				_ = stream.Send(wrapperspb.String(valueNotFound))
				<-failed
				time.Sleep(time.Duration(rand.IntN(200)) * time.Microsecond)
				require.NoError(t, stream.Close())
				var receiveErr error
				requireReturns(t, "Receive", func() { receiveErr = <-received })

				clients := spansNamed(mt.FinishedSpans(), operationClient)
				require.Len(t, clients, 1)
				recorded := clients[0].Tag(ext.ErrorMsg) != nil
				switch gotVerdict := connectrpc.CodeOf(receiveErr) == connectrpc.CodeNotFound; {
				case gotVerdict && recorded:
					outcomes["verdict recorded"]++
					assertStatus(t, transport, clients[0], connectrpc.CodeNotFound)
				case gotVerdict:
					outcomes["verdict missed"]++
				case recorded:
					outcomes["interrupted receive recorded"]++
				default:
					outcomes["interrupted receive"]++
				}
			}
			t.Logf("%d calls: %v", raceIterations, outcomes)
			assert.Zero(t, outcomes["verdict missed"], "%v", outcomes)
			assert.Zero(t, outcomes["interrupted receive recorded"], "%v", outcomes)
		})
	}

	// A rejecting HTTP status is a local error in connect v2.0.2 and earlier, but its message
	// distinguishes it from the teardown without reading response metadata that an inner
	// interceptor may not have synchronized. Later versions mark it remote
	// (connectrpc/connect-go#1055).
	ownError := errors.New("inner interceptor failure")
	for _, test := range []struct {
		name string
		open func(t *testing.T) closeRaceSetup
		// receiveErr checks the error that the Receive returns.
		receiveErr func(t *testing.T, err error)
		wantCode   connectrpc.Code
		// abortable is set when Close may abort the call before the response arrives, as it does
		// in connect versions later than v2.0.2 (connectrpc/connect-go#1057): the Receive then
		// returns its own cancellation, which is not recorded.
		abortable bool
	}{
		{
			name: "a response whose HTTP status rejects the call",
			open: func(t *testing.T) closeRaceSetup {
				server, respond := newRejectingServer(t)
				return closeRaceSetup{httpClient: server.Client(), baseURL: server.URL, release: func() { close(respond) }}
			},
			receiveErr: func(t *testing.T, err error) {
				assert.Equal(t, connectrpc.CodeUnavailable, connectrpc.CodeOf(err), "%v", err)
			},
			wantCode:  connectrpc.CodeUnavailable,
			abortable: !connectV202OrEarlier,
		},
		{
			name: "an inner interceptor's own error as such a response arrives",
			open: func(t *testing.T) closeRaceSetup {
				server, respond := newRejectingServer(t)
				proceed := make(chan struct{})
				return closeRaceSetup{
					httpClient: server.Client(),
					baseURL:    server.URL,
					inner: func(next connectrpc.ClientFunc) connectrpc.ClientFunc {
						return func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
							stream, err := next(ctx, spec)
							if err != nil {
								return nil, err
							}
							return failingStream{ClientStream: stream, proceed: proceed, respond: respond, err: ownError}, nil
						}
					},
					release: func() { close(proceed) },
				}
			},
			receiveErr: func(t *testing.T, err error) { assert.Equal(t, ownError, err) },
		},
		{
			name:       "the end of the transport's context/" + context.Canceled.Error(),
			open:       endingTransportContext(context.Canceled),
			receiveErr: func(t *testing.T, err error) { assert.ErrorIs(t, err, context.Canceled) },
		},
		{
			name:       "the end of the transport's context/" + context.DeadlineExceeded.Error(),
			open:       endingTransportContext(context.DeadlineExceeded),
			receiveErr: func(t *testing.T, err error) { assert.ErrorIs(t, err, context.DeadlineExceeded) },
		},
	} {
		for _, transport := range []testTransport{connectTransport, grpcTransport, grpcWebTransport} {
			t.Run("close while a receive returns an error that is not the server's verdict/"+test.name+"/"+transport.name, func(t *testing.T) {
				mt := startMockTracer(t)
				setup := test.open(t)
				receiving, closing := make(chan struct{}, 1), make(chan struct{}, 1)
				interceptors := []connectrpc.ClientInterceptor{NewClientInterceptor(), signalOperations(receiving, closing)}
				if setup.inner != nil {
					interceptors = append(interceptors, setup.inner)
				}
				client := connectrpc.NewClient(connecthttp.NewTransport(setup.httpClient, setup.baseURL, transport.httpOptions...), interceptors...)
				stream, err := client.CallClientStream(context.Background(), bidiSpec)
				require.NoError(t, err)
				require.NoError(t, stream.Send(wrapperspb.String("hello")))
				received := make(chan error, 1)
				go func() { received <- stream.Receive(&wrapperspb.StringValue{}) }()
				<-receiving
				closed := make(chan error, 1)
				go func() { closed <- stream.Close() }()
				// Close has started, so the Receive returns once Close was called.
				<-closing
				setup.release()
				var receiveErr error
				requireReturns(t, "Receive", func() { receiveErr = <-received })
				requireReturns(t, "Close", func() { <-closed })
				wantCode := test.wantCode
				if test.abortable && connectrpc.CodeOf(receiveErr) == connectrpc.CodeCanceled {
					wantCode = 0
				} else {
					test.receiveErr(t, receiveErr)
				}

				spans := mt.FinishedSpans()
				clients := spansNamed(spans, operationClient)
				require.Len(t, clients, 1)
				assertStatus(t, transport, clients[0], wantCode)
				if wantCode != 0 {
					assert.NotNil(t, clients[0].Tag(ext.ErrorMsg))
					var failedMessages int
					for _, span := range spansNamed(spans, operationMessage) {
						if span.Tag(ext.ErrorMsg) != nil {
							failedMessages++
						}
					}
					assert.Equal(t, 1, failedMessages)
				} else {
					for _, span := range spans {
						assert.Nil(t, span.Tag(ext.ErrorMsg), "%s: %v", span.OperationName(), span.Tags())
					}
				}
			})
		}
	}

	// Unlike the end of a context that an inner interceptor gave the transport, the RPC's deadline
	// is recorded. Up to connect v2.0.2, connecthttp's Close waits for the response headers, so the
	// Close of a call whose server never answers returns with the pending Receive once the deadline
	// has passed. Later versions abort the call instead, which abandons it before its deadline,
	// unless the deadline passes first.
	for _, transport := range []testTransport{connectTransport, grpcTransport, grpcWebTransport} {
		t.Run("close while a receive waits for the RPC's deadline/"+transport.name, func(t *testing.T) {
			mt := startMockTracer(t)
			rig := newTestRig(t, transport, rigOptions{register: func(server *connectrpc.Server) {
				server.Register(connectrpc.Method{Spec: clientStreamSpec, Handler: func(ctx context.Context, _ connectrpc.Spec, _ connectrpc.ServerStream) error {
					<-ctx.Done()
					return ctx.Err()
				}})
			}})
			receiving := make(chan struct{}, 1)
			client := rig.client(NewClientInterceptor(), signalReceives(receiving))
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			stream, err := client.CallClientStream(ctx, clientStreamSpec)
			require.NoError(t, err)
			require.NoError(t, stream.Send(wrapperspb.String("hello")))
			require.NoError(t, stream.CloseSend())
			received := make(chan error, 1)
			go func() { received <- stream.Receive(&wrapperspb.StringValue{}) }()
			<-receiving
			requireReturns(t, "Close", func() { _ = stream.Close() })
			var receiveErr error
			requireReturns(t, "Receive", func() { receiveErr = <-received })

			clients := spansNamed(mt.FinishedSpans(), operationClient)
			require.Len(t, clients, 1)
			code := connectrpc.CodeOf(receiveErr)
			if connectV202OrEarlier {
				require.Equal(t, connectrpc.CodeDeadlineExceeded, code, "%v", receiveErr)
			}
			switch code {
			case connectrpc.CodeDeadlineExceeded:
				assertStatus(t, transport, clients[0], code)
				assert.NotNil(t, clients[0].Tag(ext.ErrorMsg))
			case connectrpc.CodeCanceled:
				assertStatus(t, transport, clients[0], 0)
				assert.Nil(t, clients[0].Tag(ext.ErrorMsg))
			default:
				t.Fatalf("Receive: %v", receiveErr)
			}
		})
	}
}

// closeRaceSetup is what a test of a Receive that returns once Close has started runs on.
type closeRaceSetup struct {
	httpClient connecthttp.HTTPClient
	baseURL    string
	// inner, unless nil, runs within the tracing interceptor.
	inner connectrpc.ClientInterceptor
	// release makes the Receive return. It is called once Close has started.
	release func()
}

// newRejectingServer starts a server that answers every request with an HTTP 503, as a proxy may,
// once respond is closed.
func newRejectingServer(t *testing.T) (server *httptest.Server, respond chan struct{}) {
	respond = make(chan struct{})
	server = newHTTP2TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-respond
		http.Error(w, "upstream unavailable", http.StatusServiceUnavailable)
	}), false)
	return server, respond
}

// endingTransportContext returns the setup of a call whose transport an inner interceptor gives a
// context that release ends with end, and whose HTTP client answers with an HTTP 503 once that
// context has ended and the transport's Receive has returned.
func endingTransportContext(end error) func(t *testing.T) closeRaceSetup {
	return func(*testing.T) closeRaceSetup {
		httpClient := heldHTTPClient{status: http.StatusServiceUnavailable, release: make(chan struct{})}
		transportContexts := make(chan *endingContext, 1)
		inner := func(next connectrpc.ClientFunc) connectrpc.ClientFunc {
			return func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
				ending := newEndingContext(ctx, end)
				transportContexts <- ending
				stream, err := next(ending, spec)
				if err != nil {
					return nil, err
				}
				return releasingStream{ClientStream: stream, release: httpClient.release}, nil
			}
		}
		return closeRaceSetup{
			httpClient: httpClient,
			baseURL:    "http://example.invalid",
			inner:      inner,
			release:    func() { (<-transportContexts).end() },
		}
	}
}

// failingStream's Receive fails with err, without calling the transport's, once proceed is closed.
// It first closes respond, which lets a rejecting server answer, then waits, so that connecthttp
// has recorded the response by then without the Receive synchronizing with it.
type failingStream struct {
	connectrpc.ClientStream
	proceed <-chan struct{}
	respond chan struct{}
	err     error
}

func (s failingStream) Receive(any) error {
	<-s.proceed
	close(s.respond)
	time.Sleep(20 * time.Millisecond)
	return s.err
}

// heldHTTPClient answers a request with status once the request's context has ended and release
// is closed, as net/http may when the response headers arrive as the context ends.
type heldHTTPClient struct {
	status  int
	release chan struct{}
}

func (c heldHTTPClient) Do(request *http.Request) (*http.Response, error) {
	if request.Body != nil {
		// connecthttp writes the request messages to a pipe, which Close closes.
		go func() { _, _ = io.Copy(io.Discard, request.Body) }()
	}
	<-request.Context().Done()
	<-c.release
	return &http.Response{
		Status:     fmt.Sprint(c.status, " ", http.StatusText(c.status)),
		StatusCode: c.status,
		Proto:      "HTTP/2.0",
		ProtoMajor: 2,
		Header:     http.Header{},
		Body:       http.NoBody,
		Request:    request,
	}, nil
}

// releasingStream closes release once its transport's Receive has returned, which lets a
// heldHTTPClient answer, then waits before returning, so that connecthttp has recorded the
// response by then without the Receive synchronizing with it.
type releasingStream struct {
	connectrpc.ClientStream
	release chan struct{}
}

func (s releasingStream) Receive(message any) error {
	err := s.ClientStream.Receive(message)
	close(s.release)
	time.Sleep(20 * time.Millisecond)
	return err
}

// endingContext is a context that ends with err once end is called, as one that an interceptor
// derives with a cancel function or a deadline does.
type endingContext struct {
	context.Context
	done chan struct{}
	err  error
}

func newEndingContext(parent context.Context, err error) *endingContext {
	return &endingContext{Context: parent, done: make(chan struct{}), err: err}
}

func (c *endingContext) end() { close(c.done) }

func (c *endingContext) Done() <-chan struct{} { return c.done }

func (c *endingContext) Err() error {
	select {
	case <-c.done:
		return c.err
	default:
		return nil
	}
}

// signalReceives returns an interceptor that sends on receiving whenever a Receive of a stream that
// it opens starts.
func signalReceives(receiving chan<- struct{}) connectrpc.ClientInterceptor {
	return signalOperations(receiving, nil)
}

// signalOperations returns an interceptor that sends on receiving whenever a Receive of a stream
// that it opens starts, and on closing, unless it is nil, whenever a Close starts.
func signalOperations(receiving, closing chan<- struct{}) connectrpc.ClientInterceptor {
	return func(next connectrpc.ClientFunc) connectrpc.ClientFunc {
		return func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
			stream, err := next(ctx, spec)
			if err != nil {
				return nil, err
			}
			return signalingStream{ClientStream: stream, receiving: receiving, closing: closing}, nil
		}
	}
}

type signalingStream struct {
	connectrpc.ClientStream
	receiving, closing chan<- struct{}
}

func (s signalingStream) Receive(message any) error {
	s.receiving <- struct{}{}
	return s.ClientStream.Receive(message)
}

func (s signalingStream) Close() error {
	if s.closing != nil {
		s.closing <- struct{}{}
	}
	return s.ClientStream.Close()
}

func TestStreamingWithoutCallSpans(t *testing.T) {
	for _, test := range []struct {
		name string
		// ambient puts the parent in the client's context, and spanOption passes it to
		// WithSpanOptions; with neither, the message spans have no parent.
		ambient, spanOption bool
		// wantClientKind and wantServerKind are the message spans' span.kind, which only local
		// roots have. A parent propagated to the server is remote.
		wantClientKind, wantServerKind any
	}{
		{name: "ambient parent", ambient: true, wantServerKind: "server"},
		{name: "span options parent", spanOption: true},
		{name: "no parent", wantClientKind: "client", wantServerKind: "server"},
	} {
		for _, transport := range testTransports {
			t.Run(test.name+"/"+transport.name, func(t *testing.T) {
				mt := startMockTracer(t)
				parent := tracer.StartSpan("parent")
				opts := []Option{WithStreamCalls(false), WithRequestTags(), WithMetadataTags()}
				if test.spanOption {
					opts = append(opts, WithSpanOptions(tracer.ChildOf(parent.Context())))
				}
				ctx := context.Background()
				if test.ambient {
					ctx = tracer.ContextWithSpan(ctx, parent)
				}
				wantServerKind := test.wantServerKind
				if test.ambient && transport.inProcess {
					// connectinprocess serves the call on the client's context, so the parent is local.
					wantServerKind = nil
				}
				ctx, info := connectrpc.NewClientContext(ctx)
				info.RequestHeader().Set("X-Message-Header", "value")
				_, client := newTracedRig(t, transport, slices.Concat(opts, []Option{WithService("server")}), slices.Concat(opts, []Option{WithService("client")}))
				echoed, err := callBidi(ctx, client, "hello")
				require.NoError(t, err)
				assert.Equal(t, []string{"hello"}, echoed)
				parent.Finish()

				spans := waitForSpans(t, mt, 7)
				assert.Empty(t, spansNamed(spans, operationClient))
				assert.Empty(t, spansNamed(spans, operationServer))
				messages := spansNamed(spans, operationMessage)
				require.Len(t, messages, 6)
				requestTag := tagConnectRequest
				if transport.grpc {
					requestTag = tagGRPCRequest
				}
				metadataTagged, requestTagged := map[any]int{}, map[any]int{}
				for _, span := range messages {
					side := span.Tag(ext.ServiceName)
					if test.ambient || test.spanOption {
						assert.Equal(t, parent.Context().TraceIDLower(), span.TraceID(), side)
						assert.Equal(t, parent.Context().SpanID(), span.ParentID(), side)
					} else {
						assert.Zero(t, span.ParentID(), side)
					}
					if side == "client" {
						assert.Equal(t, test.wantClientKind, span.Tag(ext.SpanKind))
						assertPeer(t, transport, span)
					} else {
						assert.Equal(t, wantServerKind, span.Tag(ext.SpanKind))
					}
					if value := metadataTag(span, "x-message-header"); value != nil {
						assert.Equal(t, "value", value)
						metadataTagged[side]++
					}
					if value := span.Tag(requestTag); value != nil {
						assert.Equal(t, `"hello"`, value)
						requestTagged[side]++
					}
				}
				// Metadata goes on each side's first message span only. The request is tagged on the
				// client's Send and the server's successful Receive.
				assert.Equal(t, map[any]int{"client": 1, "server": 1}, metadataTagged)
				assert.Equal(t, map[any]int{"client": 1, "server": 1}, requestTagged)
			})
		}
	}
}

// TestStartTimeTags checks the tags that samplers and span options see when a span starts. A
// client only learns its protocol once the transport has opened the stream, after its call span
// has started.
func TestStartTimeTags(t *testing.T) {
	for _, transport := range testTransports {
		t.Run(transport.name, func(t *testing.T) {
			mt := startMockTracer(t)
			var (
				mu     sync.Mutex
				starts []map[string]any
			)
			capture := WithSpanOptions(func(cfg *tracer.StartSpanConfig) {
				mu.Lock()
				defer mu.Unlock()
				starts = append(starts, maps.Clone(cfg.Tags))
			})
			_, client := newTracedRig(t, transport, []Option{capture}, []Option{capture})
			_, err := callUnary(context.Background(), client, "hello")
			require.NoError(t, err)
			_, err = callBidi(context.Background(), client, "hello")
			require.NoError(t, err)
			spans := waitForSpans(t, mt, 10)

			mu.Lock()
			defer mu.Unlock()
			require.Len(t, starts, 10)
			var clientCalls int
			for _, tags := range starts {
				assert.Contains(t, []any{unaryProcedure, bidiProcedure}, tags[ext.ResourceName])
				assert.Equal(t, testServiceName, tags[ext.RPCService])
				assert.Contains(t, []any{"Unary", "Bidi"}, tags[ext.RPCMethod])
				assert.Contains(t, []any{methodKindUnary, methodKindBidiStream}, tags[tagMethodKind])
				if tags[ext.SpanKind] == ext.SpanKindClient {
					clientCalls++
					assert.NotContains(t, tags, ext.RPCSystem)
					assert.NotContains(t, tags, ext.GRPCFullMethod)
					continue
				}
				assert.Equal(t, transport.system, tags[ext.RPCSystem], tags)
				if transport.grpc {
					assert.Equal(t, tags[ext.ResourceName], tags[ext.GRPCFullMethod])
				} else {
					assert.NotContains(t, tags, ext.GRPCFullMethod)
				}
			}
			assert.Equal(t, 2, clientCalls)
			// The protocol tags are set on client call spans once the stream is open.
			for _, span := range spansNamed(spans, operationClient) {
				assert.Equal(t, transport.system, span.Tag(ext.RPCSystem))
			}
		})
	}
}

// TestPassThrough checks the calls that an interceptor must not trace: calls to an untraced
// procedure, and streams without call and message spans. The client gets the transport's stream
// and the handler the transport's ServerStream, unwrapped. Untraced calls must not inject the
// caller's span, but streams that are only untraced because both of their span types are disabled
// do.
func TestPassThrough(t *testing.T) {
	untraced := func(procedure string) []Option { return []Option{WithUntracedMethods(procedure)} }
	noSpans := []Option{WithStreamCalls(false), WithStreamMessages(false)}
	for _, test := range []struct {
		name string
		opts []Option
		// inner adds a default interceptor after the tested one on each side, as Orchestrion does,
		// which must leave the call untraced too.
		inner        bool
		rpc          testRPC
		wantInjected bool
	}{
		{name: "untraced method/unary", opts: untraced(unaryProcedure), rpc: unaryRPC},
		{name: "untraced method/bidi", opts: untraced(bidiProcedure), rpc: bidiRPC},
		{name: "no call or message spans/bidi", opts: noSpans, rpc: bidiRPC, wantInjected: true},
		{name: "untraced method with an inner interceptor/unary", opts: untraced(unaryProcedure), inner: true, rpc: unaryRPC},
		{name: "untraced method with an inner interceptor/bidi", opts: untraced(bidiProcedure), inner: true, rpc: bidiRPC},
		{name: "no call or message spans with an inner interceptor/bidi", opts: noSpans, inner: true, rpc: bidiRPC, wantInjected: true},
	} {
		for _, transport := range testTransports {
			t.Run(test.name+"/"+transport.name, func(t *testing.T) {
				mt := startMockTracer(t)
				type received struct {
					traceID  string
					original bool
				}
				calls := make(chan received, 1)
				record := func(handler connectrpc.ServerFunc) connectrpc.ServerFunc {
					return func(ctx context.Context, spec connectrpc.Spec, stream connectrpc.ServerStream) error {
						info, _ := connectrpc.CallInfoForServerContext(ctx)
						calls <- received{
							traceID:  info.RequestHeader().Get(tracer.DefaultTraceIDHeader),
							original: stream == ctx.Value(originalStreamKey{}),
						}
						return handler(ctx, spec, stream)
					}
				}
				// keepOriginal passes the transport's stream to the handler.
				keepOriginal := func(next connectrpc.ServerFunc) connectrpc.ServerFunc {
					return func(ctx context.Context, spec connectrpc.Spec, stream connectrpc.ServerStream) error {
						return next(context.WithValue(ctx, originalStreamKey{}, stream), spec, stream)
					}
				}
				serverInterceptors := []connectrpc.ServerInterceptor{keepOriginal, NewServerInterceptor(test.opts...)}
				if test.inner {
					serverInterceptors = append(serverInterceptors, NewServerInterceptor())
				}
				rig := newTestRig(t, transport, rigOptions{
					serverInterceptors: serverInterceptors,
					register: func(server *connectrpc.Server) {
						server.Register(
							connectrpc.Method{Spec: unarySpec, Handler: record(handleUnary)},
							connectrpc.Method{Spec: bidiSpec, Handler: record(handleBidi)},
						)
					},
				})
				var opened, returned connectrpc.ClientStream
				keep := func(stream *connectrpc.ClientStream) connectrpc.ClientInterceptor {
					return func(next connectrpc.ClientFunc) connectrpc.ClientFunc {
						return func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
							s, err := next(ctx, spec)
							*stream = s
							return s, err
						}
					}
				}
				clientInterceptors := []connectrpc.ClientInterceptor{keep(&returned), NewClientInterceptor(test.opts...)}
				if test.inner {
					clientInterceptors = append(clientInterceptors, NewClientInterceptor())
				}
				client := rig.client(append(clientInterceptors, keep(&opened))...)

				parent, ctx := tracer.StartSpanFromContext(context.Background(), "parent")
				_, err := test.rpc.call(ctx, client, "hello")
				require.NoError(t, err)
				parent.Finish()

				require.NotNil(t, opened)
				assert.True(t, returned == opened, "client stream is wrapped")
				got := <-calls
				assert.True(t, got.original, "handler stream is wrapped")
				assert.Equal(t, test.wantInjected, got.traceID != "", "trace context injected")
				spans := mt.FinishedSpans()
				require.Len(t, spans, 1)
				assert.Equal(t, "parent", spans[0].OperationName())
			})
		}
	}
}

func TestDoubleInstrumentationIsDeduplicated(t *testing.T) {
	const sideProcedure = "/test.connect.v2.TestService/Side"
	sideSpec := connectrpc.Spec{StreamType: connectrpc.StreamTypeUnary, Procedure: sideProcedure}
	t.Run("canceled nested stream does not race parent metadata", func(t *testing.T) {
		startMockTracer(t)
		ctx, info := connectrpc.NewClientContext(context.Background())
		side := func(next connectrpc.ClientFunc) connectrpc.ClientFunc {
			return func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
				childCtx, cancel := context.WithCancel(ctx)
				_, err := traceFakeClient(childCtx, sideSpec, &fakeClientStream{})
				require.NoError(t, err)
				cancel()
				for range 10_000 {
					info.RequestHeader().Set("X-Application", "value")
					runtime.Gosched()
				}
				return next(ctx, spec)
			}
		}
		client := connectrpc.NewClient(
			fakeTransport(fakeClientFunc(&fakeClientStream{receive: returns(nil)}, connectrpc.ProtocolNameConnect, fakePeerAddr)),
			NewClientInterceptor(), side,
		)
		require.NoError(t, client.CallUnary(ctx, unarySpec, wrapperspb.String("hello"), &wrapperspb.StringValue{}))
		assert.Equal(t, "value", info.RequestHeader().Get("X-Application"))
	})

	t.Run("concurrent operations on a nested stream", func(t *testing.T) {
		startMockTracer(t)
		ctx, info := connectrpc.NewClientContext(context.Background())
		side := func(next connectrpc.ClientFunc) connectrpc.ClientFunc {
			return func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
				sent, received := make(chan string, 1), make(chan string, 1)
				startedSend, startedReceive := make(chan struct{}), make(chan struct{})
				fake := &fakeClientStream{
					send: func() error {
						sent <- info.RequestHeader().Get(tracer.DefaultParentIDHeader)
						close(startedSend)
						<-startedReceive
						return nil
					},
					receive: func() error {
						received <- info.RequestHeader().Get(tracer.DefaultParentIDHeader)
						close(startedReceive)
						<-startedSend
						return nil
					},
				}
				var want string
				open := func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
					span, ok := tracer.SpanFromContext(ctx)
					require.True(t, ok)
					want = strconv.FormatUint(span.Context().SpanID(), 10)
					return fakeClientFunc(fake, connectrpc.ProtocolNameConnect, fakePeerAddr)(ctx, spec)
				}
				stream, err := NewClientInterceptor()(open)(ctx, connectrpc.Spec{
					StreamType: connectrpc.StreamTypeBidi, Procedure: sideProcedure,
				})
				require.NoError(t, err)
				var wg sync.WaitGroup
				wg.Go(func() { _ = stream.Send(nil) })
				wg.Go(func() { _ = stream.Receive(nil) })
				wg.Wait()
				assert.Equal(t, want, <-sent)
				assert.Equal(t, want, <-received)
				require.NoError(t, stream.Close())
				return next(ctx, spec)
			}
		}
		client := connectrpc.NewClient(
			fakeTransport(fakeClientFunc(&fakeClientStream{receive: returns(nil)}, connectrpc.ProtocolNameConnect, fakePeerAddr)),
			NewClientInterceptor(), side,
		)
		require.NoError(t, client.CallUnary(ctx, unarySpec, wrapperspb.String("hello"), &wrapperspb.StringValue{}))
	})

	registerWithSide := func(server *connectrpc.Server) {
		registerTestService(server)
		server.Register(connectrpc.Method{Spec: sideSpec, Handler: handleUnary})
	}
	// A stream wrapper of an interceptor outside the tracing one, as Orchestrion orders them, makes
	// a call sharing the CallInfo before the traced stream sends the request header.
	t.Run("nested call from an outer stream wrapper", func(t *testing.T) {
		mt := startMockTracer(t)
		rig := newTestRig(t, connectTransport, rigOptions{
			serverInterceptors: []connectrpc.ServerInterceptor{NewServerInterceptor()},
			register:           registerWithSide,
		})
		child := rig.client(NewClientInterceptor())
		side := func(next connectrpc.ClientFunc) connectrpc.ClientFunc {
			return func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
				stream, err := next(ctx, spec)
				if err != nil {
					return nil, err
				}
				return callOnSendStream{ClientStream: stream, call: func() {
					assert.NoError(t, child.CallUnary(ctx, sideSpec, wrapperspb.String("side"), &wrapperspb.StringValue{}))
				}}, nil
			}
		}
		parent, ctx := tracer.StartSpanFromContext(context.Background(), "parent")
		_, err := callUnary(ctx, rig.client(side, NewClientInterceptor()), "hello")
		require.NoError(t, err)
		parent.Finish()
		clients := spansNamed(mt.FinishedSpans(), operationClient)
		servers := spansNamed(mt.FinishedSpans(), operationServer)
		require.Len(t, clients, 2)
		require.Len(t, servers, 2)
		mainClient, sideClient := spanByResource(t, clients, unaryProcedure), spanByResource(t, clients, sideProcedure)
		mainServer, sideServer := spanByResource(t, servers, unaryProcedure), spanByResource(t, servers, sideProcedure)
		assert.Equal(t, mainClient.SpanID(), mainServer.ParentID())
		assert.Equal(t, sideClient.SpanID(), sideServer.ParentID())
	})

	clients := func(interceptors ...func() connectrpc.ClientInterceptor) func() []connectrpc.ClientInterceptor {
		return func() []connectrpc.ClientInterceptor {
			built := make([]connectrpc.ClientInterceptor, len(interceptors))
			for i, interceptor := range interceptors {
				built[i] = interceptor()
			}
			return built
		}
	}
	servers := func(interceptors ...func() connectrpc.ServerInterceptor) func() []connectrpc.ServerInterceptor {
		return func() []connectrpc.ServerInterceptor {
			built := make([]connectrpc.ServerInterceptor, len(interceptors))
			for i, interceptor := range interceptors {
				built[i] = interceptor()
			}
			return built
		}
	}
	var (
		client = func() connectrpc.ClientInterceptor { return NewClientInterceptor() }
		server = func() connectrpc.ServerInterceptor { return NewServerInterceptor() }
		// Orchestrion appends its interceptor to a chain that the application instruments manually.
		manualClient = func() connectrpc.ClientInterceptor { return NewClientInterceptor(WithService("manual")) }
		manualServer = func() connectrpc.ServerInterceptor { return NewServerInterceptor(WithService("manual")) }
	)
	for _, test := range []struct {
		name        string
		rpc         testRPC
		client      func() []connectrpc.ClientInterceptor
		server      func() []connectrpc.ServerInterceptor
		wantService any
	}{
		{name: "chained client interceptors/unary", rpc: unaryRPC, client: clients(client, client), server: servers(server)},
		{name: "chained client interceptors/bidi", rpc: bidiRPC, client: clients(client, client), server: servers(server)},
		{name: "chained server interceptors/unary", rpc: unaryRPC, client: clients(client), server: servers(server, server)},
		{name: "chained server interceptors/bidi", rpc: bidiRPC, client: clients(client), server: servers(server, server)},
		{
			name: "manual and woven interceptors/unary", rpc: unaryRPC, wantService: "manual",
			client: clients(manualClient, client), server: servers(manualServer, server),
		},
		{
			name: "manual and woven interceptors/bidi", rpc: bidiRPC, wantService: "manual",
			client: clients(manualClient, client), server: servers(manualServer, server),
		},
	} {
		for _, transport := range testTransports {
			t.Run(test.name+"/"+transport.name, func(t *testing.T) {
				mt := startMockTracer(t)
				rig := newTestRig(t, transport, rigOptions{serverInterceptors: test.server()})
				_, err := test.rpc.call(context.Background(), rig.client(test.client()...), "hello")
				require.NoError(t, err)
				clientSpan, serverSpan := requireCallPair(t, mt, test.rpc.kind)
				assert.Equal(t, clientSpan.SpanID(), serverSpan.ParentID())
				if test.wantService != nil {
					assert.Equal(t, test.wantService, clientSpan.Tag(ext.ServiceName))
					assert.Equal(t, test.wantService, serverSpan.Tag(ext.ServiceName))
				}
			})
		}
	}

	// An outer interceptor that traces a stream without a call span still handles it.
	for _, transport := range testTransports {
		t.Run("chained interceptors without call spans/bidi/"+transport.name, func(t *testing.T) {
			mt := startMockTracer(t)
			rig := newTestRig(t, transport, rigOptions{serverInterceptors: []connectrpc.ServerInterceptor{
				NewServerInterceptor(WithStreamCalls(false)), NewServerInterceptor(),
			}})
			_, err := callBidi(context.Background(), rig.client(NewClientInterceptor(WithStreamCalls(false)), NewClientInterceptor()), "hello")
			require.NoError(t, err)
			// Each side sends one message and receives it, then the end of the stream.
			spans := waitForSpans(t, mt, 6)
			assert.Len(t, spansNamed(spans, operationMessage), 6)
			assert.Len(t, spans, 6)
		})
	}

	// An RPC that an interceptor makes to another procedure, with the context of the call it
	// intercepts, is another call, which is traced and propagated.
	for _, test := range []struct {
		name string
		rpc  testRPC
		// sideStream makes the side call a bidi stream, rather than a unary call to sideProcedure.
		sideStream   bool
		sideAsync    bool
		interceptors func(side connectrpc.ClientInterceptor) []connectrpc.ClientInterceptor
	}{
		{
			name: "inner interceptor makes a unary call/unary", rpc: unaryRPC,
			interceptors: func(side connectrpc.ClientInterceptor) []connectrpc.ClientInterceptor {
				return []connectrpc.ClientInterceptor{NewClientInterceptor(), side}
			},
		},
		{
			name: "inner interceptor makes a unary call/bidi", rpc: bidiRPC,
			interceptors: func(side connectrpc.ClientInterceptor) []connectrpc.ClientInterceptor {
				return []connectrpc.ClientInterceptor{NewClientInterceptor(), side}
			},
		},
		{
			name: "inner interceptor makes a unary call in a goroutine", rpc: unaryRPC, sideAsync: true,
			interceptors: func(side connectrpc.ClientInterceptor) []connectrpc.ClientInterceptor {
				return []connectrpc.ClientInterceptor{NewClientInterceptor(), side}
			},
		},
		{
			name: "inner interceptor opens a stream/unary", rpc: unaryRPC, sideStream: true,
			interceptors: func(side connectrpc.ClientInterceptor) []connectrpc.ClientInterceptor {
				return []connectrpc.ClientInterceptor{NewClientInterceptor(), side}
			},
		},
		{
			// Orchestrion appends an interceptor to every connect.NewClient call.
			name: "woven chain/unary", rpc: unaryRPC,
			interceptors: func(side connectrpc.ClientInterceptor) []connectrpc.ClientInterceptor {
				return []connectrpc.ClientInterceptor{NewClientInterceptor(), side, NewClientInterceptor()}
			},
		},
		{
			name: "woven chain/bidi", rpc: bidiRPC,
			interceptors: func(side connectrpc.ClientInterceptor) []connectrpc.ClientInterceptor {
				return []connectrpc.ClientInterceptor{NewClientInterceptor(), side, NewClientInterceptor()}
			},
		},
	} {
		for _, transport := range testTransports {
			t.Run(test.name+"/"+transport.name, func(t *testing.T) {
				mt := startMockTracer(t)
				rig := newTestRig(t, transport, rigOptions{
					serverInterceptors: []connectrpc.ServerInterceptor{NewServerInterceptor()},
					register:           registerWithSide,
				})
				sideClient := rig.client(NewClientInterceptor())
				sideResource := sideProcedure
				if test.sideStream {
					sideResource = bidiProcedure
				}
				side := sideCallInterceptor(func(ctx context.Context) {
					if test.sideAsync {
						done := make(chan error, 1)
						go func() {
							done <- sideClient.CallUnary(ctx, sideSpec, wrapperspb.String("side"), &wrapperspb.StringValue{})
						}()
						assert.NoError(t, <-done)
						return
					}
					if test.sideStream {
						_, err := callBidi(ctx, sideClient, "side")
						assert.NoError(t, err)
						return
					}
					assert.NoError(t, sideClient.CallUnary(ctx, sideSpec, wrapperspb.String("side"), &wrapperspb.StringValue{}))
				})
				_, err := test.rpc.call(context.Background(), rig.client(test.interceptors(side)...), "hello")
				require.NoError(t, err)

				require.Eventually(t, func() bool {
					spans := mt.FinishedSpans()
					return len(spansNamed(spans, operationClient)) >= 2 && len(spansNamed(spans, operationServer)) >= 2
				}, 5*time.Second, time.Millisecond)
				clientSpans, serverSpans := spansNamed(mt.FinishedSpans(), operationClient), spansNamed(mt.FinishedSpans(), operationServer)
				require.Len(t, clientSpans, 2)
				require.Len(t, serverSpans, 2)
				mainClient, sideClientSpan := spanByResource(t, clientSpans, test.rpc.procedure), spanByResource(t, clientSpans, sideResource)
				mainServer, sideServer := spanByResource(t, serverSpans, test.rpc.procedure), spanByResource(t, serverSpans, sideResource)
				assert.Equal(t, mainClient.SpanID(), sideClientSpan.ParentID())
				assert.Equal(t, mainClient.SpanID(), mainServer.ParentID())
				assert.Equal(t, sideClientSpan.SpanID(), sideServer.ParentID())
			})
		}
	}

	// A call made by a handler, with the handler's context, is traced. The transports that serve it
	// on that context parent its server span even without a client interceptor.
	const outerProcedure = "/test.connect.v2.TestService/Outer"
	outerSpec := connectrpc.Spec{StreamType: connectrpc.StreamTypeUnary, Procedure: outerProcedure}
	// forwardUnary returns a handler that forwards its request to unaryProcedure through client.
	forwardUnary := func(client *connectrpc.Client) connectrpc.ServerFunc {
		return func(ctx context.Context, _ connectrpc.Spec, stream connectrpc.ServerStream) error {
			var request wrapperspb.StringValue
			if err := stream.Receive(&request); err != nil {
				return err
			}
			response, err := callUnary(ctx, client, request.Value)
			if err != nil {
				return err
			}
			return stream.Send(response)
		}
	}
	for _, transport := range []struct {
		name string
		new  func(*connectrpc.Server) connectrpc.Transport
	}{
		{name: "in-process transport", new: func(server *connectrpc.Server) connectrpc.Transport { return connectinprocess.New(server) }},
		{name: "in-memory transport", new: func(server *connectrpc.Server) connectrpc.Transport {
			mux := http.NewServeMux()
			connecthttp.Mount(mux, server)
			return connecthttp.NewTransport(inMemoryHTTPClient{handler: mux}, "http://in-memory")
		}},
	} {
		for _, test := range []struct {
			name string
			// innerClientTraced adds a client interceptor to the client that the outer handler uses.
			innerClientTraced bool
		}{
			{name: transport.name + " and outbound call from handler", innerClientTraced: true},
			{name: transport.name + " from handler without a client interceptor"},
		} {
			t.Run(test.name, func(t *testing.T) {
				mt := startMockTracer(t)
				innerServer := connectrpc.NewServer(NewServerInterceptor())
				registerTestService(innerServer)
				var innerInterceptors []connectrpc.ClientInterceptor
				if test.innerClientTraced {
					innerInterceptors = append(innerInterceptors, NewClientInterceptor())
				}
				innerClient := connectrpc.NewClient(transport.new(innerServer), innerInterceptors...)
				outerServer := connectrpc.NewServer(NewServerInterceptor())
				outerServer.Register(connectrpc.Method{Spec: outerSpec, Handler: forwardUnary(innerClient)})
				outerClient := connectrpc.NewClient(transport.new(outerServer), NewClientInterceptor())
				var response wrapperspb.StringValue
				require.NoError(t, outerClient.CallUnary(context.Background(), outerSpec, wrapperspb.String("hello"), &response))
				assert.Equal(t, "hello", response.Value)

				clientSpans := spansNamed(mt.FinishedSpans(), operationClient)
				serverSpans := spansNamed(mt.FinishedSpans(), operationServer)
				require.Len(t, serverSpans, 2)
				outerServerSpan, innerServerSpan := spanByResource(t, serverSpans, outerProcedure), spanByResource(t, serverSpans, unaryProcedure)
				assert.Equal(t, spanByResource(t, clientSpans, outerProcedure).SpanID(), outerServerSpan.ParentID())
				if !test.innerClientTraced {
					require.Len(t, clientSpans, 1)
					assert.Equal(t, outerServerSpan.SpanID(), innerServerSpan.ParentID())
					return
				}
				require.Len(t, clientSpans, 2)
				innerClientSpan := spanByResource(t, clientSpans, unaryProcedure)
				assert.Equal(t, outerServerSpan.SpanID(), innerClientSpan.ParentID())
				assert.Equal(t, innerClientSpan.SpanID(), innerServerSpan.ParentID())
			})
		}

		// A handler that forwards the call to the same procedure, as a gateway does, makes another
		// call even when only one side is traced: the outer call's span is then still active in the
		// handler's context, and only the CallInfo tells the calls apart.
		for _, test := range []struct {
			name string
			// clientsTraced traces the clients only; otherwise the servers only.
			clientsTraced bool
		}{
			{name: transport.name + " and same procedure from an untraced handler", clientsTraced: true},
			{name: transport.name + " and same procedure from a handler without a client interceptor"},
		} {
			t.Run(test.name, func(t *testing.T) {
				mt := startMockTracer(t)
				var clientInterceptors []connectrpc.ClientInterceptor
				var serverInterceptors []connectrpc.ServerInterceptor
				tracedOperation := operationServer
				if test.clientsTraced {
					clientInterceptors, tracedOperation = []connectrpc.ClientInterceptor{NewClientInterceptor()}, operationClient
				} else {
					serverInterceptors = []connectrpc.ServerInterceptor{NewServerInterceptor()}
				}
				backend := connectrpc.NewServer(serverInterceptors...)
				registerTestService(backend)
				gateway := connectrpc.NewServer(serverInterceptors...)
				gateway.Register(connectrpc.Method{Spec: unarySpec, Handler: forwardUnary(connectrpc.NewClient(transport.new(backend), clientInterceptors...))})
				response, err := callUnary(context.Background(), connectrpc.NewClient(transport.new(gateway), clientInterceptors...), "hello")
				require.NoError(t, err)
				assert.Equal(t, "hello", response.Value)

				spans := mt.FinishedSpans()
				assert.Len(t, spans, 2)
				traced := spansNamed(spans, tracedOperation)
				require.Len(t, traced, 2)
				// The forwarded call's span finishes first.
				forwarded, outer := traced[0], traced[1]
				assert.Zero(t, outer.ParentID())
				assert.Equal(t, outer.SpanID(), forwarded.ParentID())
				assert.Equal(t, outer.TraceID(), forwarded.TraceID())
				for _, span := range traced {
					assert.Equal(t, unaryProcedure, span.Tag(ext.ResourceName))
				}
			})
		}
	}

	// A call to the same procedure through another client with the context of the traced call, as
	// failover or mirroring interceptors make, shares the traced call's CallInfo: it is part of the
	// traced call, and stays in its trace. Under a span of its own, it is another call.
	for _, rpc := range []testRPC{unaryRPC, bidiRPC} {
		for _, ownSpan := range []bool{false, true} {
			name := "same procedure through another client/"
			if ownSpan {
				name = "same procedure through another client under another span/"
			}
			for _, transport := range testTransports {
				t.Run(name+rpc.name+"/"+transport.name, func(t *testing.T) {
					mt := startMockTracer(t)
					primary := newTestRig(t, transport, rigOptions{serverInterceptors: []connectrpc.ServerInterceptor{NewServerInterceptor()}})
					secondary := newTestRig(t, transport, rigOptions{serverInterceptors: []connectrpc.ServerInterceptor{NewServerInterceptor(WithService("secondary"))}})
					secondaryClient := secondary.client(NewClientInterceptor())
					failover := sideCallInterceptor(func(ctx context.Context) {
						if ownSpan {
							var span *tracer.Span
							span, ctx = tracer.StartSpanFromContext(ctx, "failover")
							defer span.Finish()
						}
						_, err := rpc.call(ctx, secondaryClient, "failover")
						assert.NoError(t, err)
					})
					_, err := rpc.call(context.Background(), primary.client(NewClientInterceptor(), failover), "hello")
					require.NoError(t, err)

					require.Eventually(t, func() bool { return len(spansNamed(mt.FinishedSpans(), operationServer)) >= 2 }, 5*time.Second, time.Millisecond)
					var primaryServer, secondaryServer *mocktracer.Span
					for _, span := range spansNamed(mt.FinishedSpans(), operationServer) {
						if span.Tag(ext.ServiceName) == "secondary" {
							secondaryServer = span
						} else {
							primaryServer = span
						}
					}
					require.NotNil(t, primaryServer)
					require.NotNil(t, secondaryServer)
					clientSpans := spansNamed(mt.FinishedSpans(), operationClient)
					if !ownSpan {
						require.Len(t, clientSpans, 1)
						assert.Equal(t, clientSpans[0].SpanID(), secondaryServer.ParentID())
						assert.Equal(t, clientSpans[0].SpanID(), primaryServer.ParentID())
						return
					}
					require.Len(t, clientSpans, 2)
					userSpans := spansNamed(mt.FinishedSpans(), "failover")
					require.Len(t, userSpans, 1)
					mainClient, failoverClient := clientSpans[0], clientSpans[1]
					if mainClient.SpanID() == secondaryServer.ParentID() {
						mainClient, failoverClient = failoverClient, mainClient
					}
					assert.Equal(t, failoverClient.SpanID(), secondaryServer.ParentID())
					assert.Equal(t, userSpans[0].SpanID(), failoverClient.ParentID())
					assert.Equal(t, mainClient.SpanID(), userSpans[0].ParentID())
					assert.Equal(t, mainClient.SpanID(), primaryServer.ParentID())
				})
			}
		}
	}

	// A call to another procedure sharing the CallInfo replaces the traced call's trace headers. A
	// later call to the same procedure, such as a failover, sends the traced call's, even if an
	// interceptor within its tracing one sends them while it opens the stream.
	for _, rpc := range []testRPC{unaryRPC, bidiRPC} {
		for _, transport := range testTransports {
			t.Run("same procedure after a call to another one/"+rpc.name+"/"+transport.name, func(t *testing.T) {
				mt := startMockTracer(t)
				rig := newTestRig(t, transport, rigOptions{
					serverInterceptors: []connectrpc.ServerInterceptor{NewServerInterceptor()},
					register:           registerWithSide,
				})
				sideClient := rig.client(NewClientInterceptor())
				failoverClient := rig.client(NewClientInterceptor(), flushOnOpen)
				failover := sideCallInterceptor(func(ctx context.Context) {
					assert.NoError(t, sideClient.CallUnary(ctx, sideSpec, wrapperspb.String("side"), &wrapperspb.StringValue{}))
					_, err := rpc.call(ctx, failoverClient, "failover")
					assert.NoError(t, err)
				})
				_, err := rpc.call(context.Background(), rig.client(NewClientInterceptor(), failover), "hello")
				require.NoError(t, err)

				require.Eventually(t, func() bool { return len(spansNamed(mt.FinishedSpans(), operationServer)) >= 3 }, 5*time.Second, time.Millisecond)
				clientSpans, serverSpans := spansNamed(mt.FinishedSpans(), operationClient), spansNamed(mt.FinishedSpans(), operationServer)
				require.Len(t, clientSpans, 2)
				require.Len(t, serverSpans, 3)
				mainClient, sideClientSpan := spanByResource(t, clientSpans, rpc.procedure), spanByResource(t, clientSpans, sideProcedure)
				for _, span := range serverSpans {
					want := mainClient.SpanID()
					if span.Tag(ext.ResourceName) == sideProcedure {
						want = sideClientSpan.SpanID()
					}
					assert.Equal(t, want, span.ParentID(), "%v", span.Tag(ext.ResourceName))
				}
			})
		}
	}

	// A transport that opens its streams through another traced client shares the CallInfo of the
	// outer client's call, which traces it.
	for _, rpc := range []testRPC{unaryRPC, bidiRPC} {
		for _, transport := range testTransports {
			t.Run("client over a client transport/"+rpc.name+"/"+transport.name, func(t *testing.T) {
				mt := startMockTracer(t)
				rig := newTestRig(t, transport, rigOptions{serverInterceptors: []connectrpc.ServerInterceptor{NewServerInterceptor()}})
				inner := rig.client(NewClientInterceptor())
				outer := connectrpc.NewClient(fakeTransport(func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
					return inner.CallClientStream(ctx, spec)
				}), NewClientInterceptor())
				values, err := rpc.call(context.Background(), outer, "hello")
				require.NoError(t, err)
				assert.Equal(t, rpc.want, values)
				clientSpan, serverSpan := requireCallPair(t, mt, rpc.kind)
				assert.Equal(t, clientSpan.SpanID(), serverSpan.ParentID())
				assert.Equal(t, transport.system, clientSpan.Tag(ext.RPCSystem))
			})
		}
	}
}

// TestHeaderCarrier checks the carrier that injects into and extracts from a connect header.
func TestHeaderCarrier(t *testing.T) {
	cfg := newConfig()
	inject := func(ctx context.Context, header *connectrpc.Header) {
		cfg.core.Inject(ctx, headerCarrier{header: header})
	}

	t.Run("drops added values", func(t *testing.T) {
		startMockTracer(t)
		parent, ctx := tracer.StartSpanFromContext(context.Background(), "parent")
		defer parent.Finish()
		parent.SetBaggageItem("user", "alice")
		header := new(connectrpc.Header)
		inject(ctx, header)
		injected := injectedSlices(header)
		traceID := header.Get(tracer.DefaultTraceIDHeader)
		unchanged := cloneHeader(header)
		dropAdded(header, injected)
		assert.Equal(t, headerSnapshot(unchanged), headerSnapshot(header), "nothing added")

		header.Add(tracer.DefaultTraceIDHeader, "1")
		header.Add(tracer.DefaultTraceIDHeader, "2")
		header.Set(tracer.DefaultParentIDHeader, "3") // replaced, not added to
		header.Add("baggage", "tenant=acme")
		dropAdded(header, injected)
		assert.Equal(t, []string{traceID}, header.Values(tracer.DefaultTraceIDHeader))
		assert.Equal(t, []string{"3"}, header.Values(tracer.DefaultParentIDHeader))
		assert.Len(t, header.Values("baggage"), 2)
		// The mark survives: a later call through the CallInfo still removes the injected value.
		clearInjected(header)
		assert.Empty(t, header.Values(tracer.DefaultTraceIDHeader))
	})

	// The tracer extracts only the last W3C baggage value, but the client sends the members that the
	// application adds as values of their own. This needs the real tracer, and W3C propagation only:
	// the Datadog headers carry the span's baggage too.
	t.Run("extracts every baggage value", func(t *testing.T) {
		t.Setenv("DD_TRACE_PROPAGATION_STYLE", "tracecontext,baggage")
		_, _, err := tracertest.Bootstrap(t, tracer.WithLogger(testutils.DiscardLogger()))
		require.NoError(t, err)
		parent, ctx := tracer.StartSpanFromContext(context.Background(), "parent")
		defer parent.Finish()
		parent.SetBaggageItem("user", "alice")
		header := new(connectrpc.Header)
		newConfig().core.Inject(ctx, headerCarrier{header: header})
		header.Add("baggage", "tenant=acme")
		spanContext, err := tracer.Extract(headerCarrier{header: header})
		require.NoError(t, err)
		baggage := map[string]string{}
		spanContext.ForeachBaggageItem(func(key, value string) bool {
			baggage[key] = value
			return true
		})
		assert.Equal(t, map[string]string{"user": "alice", "tenant": "acme"}, baggage)
		assert.Equal(t, []string{"user=alice", "tenant=acme"}, header.Values("baggage"), "header unchanged")
	})

	// A CallInfo reused across calls keeps its request header.
	t.Run("replaces earlier values", func(t *testing.T) {
		startMockTracer(t)
		header := new(connectrpc.Header)
		header.Add(tracer.DefaultParentIDHeader, "1")
		header.Add(tracer.DefaultParentIDHeader, "2")
		first, firstCtx := tracer.StartSpanFromContext(context.Background(), "first")
		defer first.Finish()
		second, secondCtx := tracer.StartSpanFromContext(context.Background(), "second")
		defer second.Finish()
		inject(firstCtx, header)
		inject(secondCtx, header)
		assert.Equal(t, []string{strconv.FormatUint(second.Context().SpanID(), 10)}, header.Values(tracer.DefaultParentIDHeader))
		for key, values := range header.All() {
			assert.Len(t, values, 1, key)
		}
	})

	t.Run("extracts what it injects", func(t *testing.T) {
		mt := startMockTracer(t)
		_, err := tracer.Extract(headerCarrier{header: new(connectrpc.Header)})
		assert.ErrorIs(t, err, tracer.ErrSpanContextNotFound)
		parent, ctx := tracer.StartSpanFromContext(context.Background(), "parent")
		header := new(connectrpc.Header)
		inject(ctx, header)
		spanContext, err := tracer.Extract(headerCarrier{header: header})
		require.NoError(t, err)
		child := tracer.StartSpan("child", tracer.ChildOf(spanContext))
		child.Finish()
		parent.Finish()
		spans := spansNamed(mt.FinishedSpans(), "child")
		require.Len(t, spans, 1)
		assert.Equal(t, parent.Context().SpanID(), spans[0].ParentID())
		assert.Equal(t, parent.Context().TraceIDLower(), spans[0].TraceID())
	})

	t.Run("carrier reads every value", func(t *testing.T) {
		header := new(connectrpc.Header)
		header.Add("X-Multi", "a")
		header.Add("x-multi", "b")
		header.Set("X-Single", "c")
		var got []string
		require.NoError(t, headerCarrier{header: header}.ForeachKey(func(key, value string) error {
			got = append(got, key+"="+value)
			return nil
		}))
		assert.ElementsMatch(t, []string{"X-Multi=a", "X-Multi=b", "X-Single=c"}, got)
	})

	// The carrier marks the values that it injects past their length, which only works because
	// connect keeps the slices that SetValues is given and yields them from All and Values.
	t.Run("connect keeps the slices that it is given", func(t *testing.T) {
		header := new(connectrpc.Header)
		values := make([]string, 1, 2)
		header.SetValues("x-key", values)
		var keys []string
		for key, got := range header.All() {
			keys = append(keys, key)
			assert.Same(t, &values[0], &got[0])
			assert.Equal(t, 2, cap(got))
		}
		assert.Equal(t, []string{"X-Key"}, keys)
		assert.Same(t, &values[0], &header.Values("X-Key")[0])
		// NewClientInterceptor warns if a connect release stops doing so.
		assert.True(t, headerKeepsSlices(new(connectrpc.Header)))
	})

	t.Run("removes only what it injected", func(t *testing.T) {
		header := new(connectrpc.Header)
		header.Set("Authorization", "Bearer token")
		for _, key := range []string{"Injected", "Set-After", "Set-Same", "Set-Multiple", "Added-After", "Overwritten", "Overwritten-Added"} {
			headerCarrier{header: header}.Set(key, "injected")
		}
		headerCarrier{header: header}.Set("Empty-Added", "")
		header.Add("Empty-Added", "application")
		headerCarrier{header: header}.Set("Empty-Set", "")
		header.Set("Empty-Set", "")
		header.Set("Set-After", "application")
		header.Set("Set-Same", header.Get("Set-Same"))
		header.SetValues("Set-Multiple", []string{"injected", "application"})
		header.Add("Added-After", "application")
		header.Add("Added-After", "another")
		// Header.Values returns a slice that aliases the header.
		header.Values("Overwritten")[0] = "application"
		header.Add("Overwritten-Added", "added")
		header.Values("Overwritten-Added")[0] = "application"
		header.SetValues("Spare-Capacity", append(make([]string, 0, injectedCap), "application"))
		clearInjected(header)
		assert.Equal(t, map[string][]string{
			"Authorization":     {"Bearer token"},
			"Set-After":         {"application"},
			"Set-Same":          {"injected"},
			"Set-Multiple":      {"injected", "application"},
			"Added-After":       {"application", "another"},
			"Overwritten":       {"application"},
			"Overwritten-Added": {"application", "added"},
			"Empty-Added":       {"application"},
			"Empty-Set":         {""},
			"Spare-Capacity":    {"application"},
		}, headerSnapshot(header))
	})

	// The mark survives injectedCap-4 values that the application adds, six: with more, the
	// injected value is kept.
	t.Run("values added within the mark's capacity", func(t *testing.T) {
		require.Equal(t, 6, injectedCap-4, "the package documentation says six")
		for _, added := range []int{injectedCap - 4, injectedCap - 3} {
			header := new(connectrpc.Header)
			headerCarrier{header: header}.Set("Baggage", "injected")
			var want []string
			for i := range added {
				header.Add("Baggage", strconv.Itoa(i))
				want = append(want, strconv.Itoa(i))
			}
			if added > injectedCap-4 {
				want = slices.Insert(want, 0, "injected")
			}
			clearInjected(header)
			assert.Equal(t, want, header.Values("Baggage"), "%d added values", added)
		}
	})

	// The application's baggage that the tracer merged into the injected value takes its place, and
	// a write-back of the injected values keeps it with them.
	t.Run("merged baggage", func(t *testing.T) {
		header := new(connectrpc.Header)
		setInjected(header, "Baggage", "user=alice,tenant=acme", "tenant=acme,llmobs.parent_id=stale")
		header.Add("Baggage", "added")
		injected := injectedSlices(header)
		clearInjected(header)
		assert.Equal(t, []string{"tenant=acme,llmobs.parent_id=stale", "added"}, header.Values("Baggage"))
		restoreInjected(header, injected)
		values := header.Values("Baggage")
		require.True(t, isInjected(values))
		assert.Equal(t, []string{"user=alice,tenant=acme"}, values)
		assert.Equal(t, "tenant=acme,llmobs.parent_id=stale", mergedBaggage(values))
	})

	// A call that restores its trace headers, once another call sharing the CallInfo replaced them,
	// writes the values that it injected, not those that the application overwrote them with in
	// place: the other call's injection overwrote those.
	t.Run("restores the injected values", func(t *testing.T) {
		header := new(connectrpc.Header)
		headerCarrier{header: header}.Set("Traceparent", "parent")
		injected := injectedSlices(header)
		header.Values("Traceparent")[0] = "application"
		clearInjected(header)
		headerCarrier{header: header}.Set("Traceparent", "other")
		restoreInjected(header, injected)
		assert.Equal(t, []string{"parent"}, header.Values("Traceparent"))
		assert.True(t, isInjected(header.Values("Traceparent")))
	})

	// A call that shares the CallInfo replaces the injection, and the application may change it.
	for _, test := range []struct {
		name              string
		change            func(*connectrpc.Header)
		changed, replaced bool
	}{
		{name: "unchanged", change: func(*connectrpc.Header) {}},
		{name: "a value added", change: func(h *connectrpc.Header) { h.Add("Baggage", "application") }},
		{name: "a value set", change: func(h *connectrpc.Header) { h.Set("Baggage", "application") }, changed: true},
		{name: "a value overwritten in place", change: func(h *connectrpc.Header) { h.Values("Baggage")[0] = "application" }, changed: true},
		{name: "a value deleted", change: func(h *connectrpc.Header) { h.Delete("Baggage") }, changed: true},
		{name: "injected again", change: func(h *connectrpc.Header) {
			clearInjected(h)
			headerCarrier{header: h}.Set("Traceparent", "other")
		}, changed: true, replaced: true},
		{name: "another key injected", change: func(h *connectrpc.Header) {
			headerCarrier{header: h}.Set("X-Datadog-Origin", "synthetics")
		}, changed: true, replaced: true},
		{name: "cleared", change: clearInjected, changed: true, replaced: true},
	} {
		t.Run("injection "+test.name, func(t *testing.T) {
			header := new(connectrpc.Header)
			header.Set("Authorization", "Bearer token")
			headerCarrier{header: header}.Set("Traceparent", "parent")
			headerCarrier{header: header}.Set("Baggage", "user=alice")
			injected := injectedSlices(header)
			require.Len(t, injected, 2)
			test.change(header)
			assert.Equal(t, test.changed, injectionChanged(header, injected), "changed")
			assert.Equal(t, test.replaced, injectionReplaced(header, injected), "replaced")
		})
	}

	t.Run("carrier stops at the handler's error", func(t *testing.T) {
		header := new(connectrpc.Header)
		header.Set("X-One", "a")
		header.Set("X-Two", "b")
		stop := errors.New("stop")
		var calls int
		err := headerCarrier{header: header}.ForeachKey(func(string, string) error {
			calls++
			return stop
		})
		assert.ErrorIs(t, err, stop)
		assert.Equal(t, 1, calls)
	})
}

// TestLibrary checks that connecttrace mirrors connect's codes, stream types and protocol names,
// and that library reports what connect's errors are.
func TestLibrary(t *testing.T) {
	t.Run("codes", func(t *testing.T) {
		for code := range connectrpc.Code(21) {
			assert.Equal(t, code.String(), connecttrace.Code(code).String(), "code %d", code)
		}
		assert.EqualValues(t, connectrpc.CodeCanceled, connecttrace.CodeCanceled)
		assert.EqualValues(t, connectrpc.CodeUnknown, connecttrace.CodeUnknown)
		assert.EqualValues(t, connectrpc.CodeDeadlineExceeded, connecttrace.CodeDeadlineExceeded)
		assert.EqualValues(t, connectrpc.CodeInternal, connecttrace.CodeInternal)
	})

	t.Run("stream types", func(t *testing.T) {
		assert.EqualValues(t, connectrpc.StreamTypeUnary, connecttrace.StreamTypeUnary)
		assert.EqualValues(t, connectrpc.StreamTypeClient, connecttrace.StreamTypeClient)
		assert.EqualValues(t, connectrpc.StreamTypeServer, connecttrace.StreamTypeServer)
		assert.EqualValues(t, connectrpc.StreamTypeBidi, connecttrace.StreamTypeBidi)
	})

	t.Run("protocol names", func(t *testing.T) {
		assert.Same(t, connecttrace.ProtocolFor("connect"), connecttrace.ProtocolFor(connectrpc.ProtocolNameConnect))
		assert.Same(t, connecttrace.ProtocolFor("grpc"), connecttrace.ProtocolFor(connectrpc.ProtocolNameGRPC))
		assert.Same(t, connecttrace.ProtocolFor("grpcweb"), connecttrace.ProtocolFor(connectrpc.ProtocolNameGRPCWeb))
	})

	t.Run("inspect error", func(t *testing.T) {
		notFound := connectrpc.NewError(connectrpc.CodeNotFound, "nope")
		remote := notFound.WithRemote()
		for _, test := range []struct {
			name string
			err  error
			want connecttrace.ErrorInfo
		}{
			{name: "connect error", err: notFound, want: connecttrace.ErrorInfo{Coded: true, Code: connecttrace.Code(connectrpc.CodeNotFound)}},
			{name: "wrapped", err: fmt.Errorf("call: %w", notFound), want: connecttrace.ErrorInfo{Coded: true, Code: connecttrace.Code(connectrpc.CodeNotFound)}},
			{
				name: "explicit code beats a cancellation", err: connectrpc.NewError(connectrpc.CodeInternal, "canceled").WithCause(context.Canceled),
				want: connecttrace.ErrorInfo{Coded: true, Code: connecttrace.CodeInternal},
			},
			{name: "remote error", err: remote, want: connecttrace.ErrorInfo{Coded: true, Code: connecttrace.Code(connectrpc.CodeNotFound), Remote: true}},
			{
				name: "remote error with a cause", err: notFound.WithCause(io.ErrUnexpectedEOF).WithRemote(),
				want: connecttrace.ErrorInfo{Coded: true, Code: connecttrace.Code(connectrpc.CodeNotFound), Remote: true, ClientSide: !connectV202OrEarlier},
			},
			{name: "wrapped remote error", err: fmt.Errorf("call: %w", remote), want: connecttrace.ErrorInfo{Coded: true, Code: connecttrace.Code(connectrpc.CodeNotFound), Remote: true}},
			{
				name: "local error caused by a remote error", err: connectrpc.NewError(connectrpc.CodeUnavailable, "retry").WithCause(remote),
				want: connecttrace.ErrorInfo{Coded: true, Code: connecttrace.Code(connectrpc.CodeUnavailable)},
			},
			{name: "not modified", err: connecthttp.NewNotModifiedError(), want: connecttrace.ErrorInfo{Coded: true, Code: connecttrace.CodeUnknown}},
			{name: "typed nil connect error", err: (*connectrpc.Error)(nil), want: connecttrace.ErrorInfo{Coded: true, Nil: true, Code: connecttrace.CodeUnknown}},
			{name: "nil connect error in the chain", err: nilConnectErrorWrapper{}, want: connecttrace.ErrorInfo{Coded: true, Nil: true, Code: connecttrace.CodeUnknown}},
			{name: "not a connect error", err: errors.New("boom")},
			{name: "cancellation", err: context.Canceled},
		} {
			t.Run(test.name, func(t *testing.T) {
				var got connecttrace.ErrorInfo
				require.NotPanics(t, func() { got = library.InspectError(test.err) })
				assert.Equal(t, test.want, got)
			})
		}

		// Clients receive the server's errors as remote errors.
		for _, tt := range testTransports {
			t.Run("received over "+tt.name, func(t *testing.T) {
				_, err := callUnary(context.Background(), newTestRig(t, tt, rigOptions{}).client(), valueNotFound)
				require.Error(t, err)
				assert.Equal(t, connecttrace.ErrorInfo{Coded: true, Code: connecttrace.Code(connectrpc.CodeNotFound), Remote: true}, library.InspectError(err))
			})
		}

		// connect v2.1.0 and later mark remote, with its local cause, an error that the client
		// side produced, and v2.0.2 and earlier keep it local.
		t.Run("client side failure", func(t *testing.T) {
			server := httptest.NewServer(http.NotFoundHandler())
			server.Close()
			client := connectrpc.NewClient(connecthttp.NewTransport(server.Client(), server.URL))
			_, err := callUnary(context.Background(), client, "hello")
			require.Error(t, err)
			info := library.InspectError(err)
			assert.True(t, info.Coded, "%v", err)
			assert.Equal(t, !connectV202OrEarlier, info.Remote, "%v", err)
			assert.Equal(t, !connectV202OrEarlier, info.ClientSide, "%v", err)
		})
	})

	t.Run("not modified", func(t *testing.T) {
		assert.True(t, library.IsNotModified(connecthttp.NewNotModifiedError()))
		assert.True(t, library.IsNotModified(fmt.Errorf("call: %w", connecthttp.NewNotModifiedError())))
		assert.False(t, library.IsNotModified(connectrpc.NewError(connectrpc.CodeUnknown, "not modified")))
		assert.False(t, library.IsNotModified(errors.New("boom")))
	})

	t.Run("verdict", func(t *testing.T) {
		verdict := connectrpc.NewError(connectrpc.CodeCanceled, "canceled").WithRemote()
		assert.True(t, library.HoldsVerdict(verdict))
		assert.True(t, library.HoldsVerdict(fmt.Errorf("call: %w", verdict)))
		// An interceptor's *connectrpc.Error that adds context to the server's error.
		upstream := connectrpc.NewError(connectrpc.CodeCanceled, "upstream").WithCause(fmt.Errorf("upstream: %w", verdict))
		assert.True(t, library.HoldsVerdict(upstream))
		// Two interceptors' errors.
		assert.True(t, library.HoldsVerdict(connectrpc.NewError(connectrpc.CodeCanceled, "retry").WithCause(upstream)))
		// An interceptor's error joined with the server's, after it: errors.Join joins them, and so
		// does WithCause for an error that has a cause.
		local := connectrpc.NewError(connectrpc.CodeCanceled, "canceled")
		assert.True(t, library.HoldsVerdict(errors.Join(local, verdict)))
		assert.True(t, library.HoldsVerdict(connectrpc.NewError(connectrpc.CodeCanceled, "retry").WithCause(local).WithCause(verdict)))
		assert.False(t, library.HoldsVerdict(errors.Join(local, context.Canceled)))
		// An error whose As method yields the server's.
		assert.True(t, library.HoldsVerdict(connectErrorAs{err: verdict}))
		assert.True(t, library.HoldsVerdict(errors.Join(local, connectErrorAs{err: verdict})))
		assert.False(t, library.HoldsVerdict(connectErrorAs{err: local}))
		// An error that adapts itself through its As method, with itself as the cause: the walk
		// checks what As yields and goes on with the error's own chain, as errors.As does.
		requireReturns(t, "HoldsVerdict", func() {
			assert.False(t, library.HoldsVerdict(&selfAdaptingError{code: connectrpc.CodeCanceled}))
			assert.True(t, library.HoldsVerdict(&selfAdaptingError{code: connectrpc.CodeCanceled, cause: verdict}))
			assert.True(t, library.HoldsVerdict(connectrpc.NewError(connectrpc.CodeCanceled, "upstream").WithCause(&selfAdaptingError{code: connectrpc.CodeCanceled, cause: verdict})))
		})
		// connect v2.1.0 and later also mark remote the errors that the client side produces, with
		// their cause.
		clientSide := connectrpc.NewError(connectrpc.CodeCanceled, "reset").WithCause(io.ErrUnexpectedEOF).WithRemote()
		assert.Equal(t, !connectV21OrLater, library.HoldsVerdict(connectrpc.NewError(connectrpc.CodeCanceled, "upstream").WithCause(clientSide)))
		assert.False(t, library.HoldsVerdict(connectrpc.NewError(connectrpc.CodeCanceled, "canceled")))
		assert.False(t, library.HoldsVerdict(connectrpc.NewError(connectrpc.CodeCanceled, "canceled").WithCause(context.Canceled)))
		assert.False(t, library.HoldsVerdict(context.Canceled))
		assert.False(t, library.HoldsVerdict(nil))
		require.NotPanics(t, func() {
			assert.False(t, library.HoldsVerdict((*connectrpc.Error)(nil)))
			assert.False(t, library.HoldsVerdict(connectrpc.NewError(connectrpc.CodeCanceled, "upstream").WithCause(nilConnectErrorWrapper{})))
			assert.True(t, library.HoldsVerdict(errors.Join(nilConnectErrorWrapper{}, verdict)))
		})
	})

	t.Run("error details", func(t *testing.T) {
		detail := errorWithDetails(connectrpc.CodeInternal).Details()[0]
		undecodable := &connectrpc.ErrorDetail{Type: "does.not.Exist", Value: []byte{1}}
		withUndecodable := connectrpc.NewError(connectrpc.CodeInternal, "boom").WithDetail(undecodable).WithDetail(detail)
		for _, test := range []struct {
			name string
			err  error
			want map[int]string
		}{
			{name: "connect", err: errorWithDetails(connectrpc.CodeInternal), want: map[int]string{0: "seconds:1"}},
			{name: "wrapped", err: fmt.Errorf("call: %w", errorWithDetails(connectrpc.CodeInternal)), want: map[int]string{0: "seconds:1"}},
			{name: "remote", err: errorWithDetails(connectrpc.CodeInternal).WithRemote(), want: map[int]string{0: "seconds:1"}},
			{name: "undecodable detail is skipped", err: withUndecodable, want: map[int]string{1: "seconds:1"}},
			{name: "not a connect error", err: errors.New("boom"), want: map[int]string{}},
			{name: "typed nil connect error", err: (*connectrpc.Error)(nil), want: map[int]string{}},
			{name: "nil connect error in the chain", err: nilConnectErrorWrapper{}, want: map[int]string{}},
		} {
			t.Run(test.name, func(t *testing.T) {
				if len(test.want) == 0 {
					// FinishSpan replaces an error that is unsafe to inspect before the library sees
					// it, so the library also gets the error as is. With no detail to tag, the zero
					// ErrorDetailTags is not used.
					require.NotPanics(t, func() { library.ErrorDetails(test.err, connecttrace.ErrorDetailTags{}) })
				}
				want := make(map[string]any, len(test.want))
				for index, detail := range test.want {
					want[fmt.Sprintf("connect.status_details._%d", index)] = detail
				}
				finished := finishedWith(t, newConfig(WithErrorDetailTags()), test.err)
				assert.Equal(t, want, tagsWithPrefix(finished, "connect.status_details."))
			})
		}
	})
}

// TestInProcess checks what connectinprocess changes: it serves calls on the client's context,
// has no wire protocol nor network peer, and recovers handler panics.
func TestInProcess(t *testing.T) {
	// The server span's parent comes from the context, even when the client sends no trace headers.
	for _, rpc := range testRPCs {
		t.Run("parent from the context/"+rpc.name, func(t *testing.T) {
			mt := startMockTracer(t)
			rig := newTestRig(t, inProcessTransport, rigOptions{serverInterceptors: []connectrpc.ServerInterceptor{NewServerInterceptor()}})
			parent, ctx := tracer.StartSpanFromContext(context.Background(), "parent")
			values, err := rpc.call(ctx, rig.client(), "hello")
			require.NoError(t, err)
			assert.Equal(t, rpc.want, values)
			parent.Finish()

			// The client-streaming client returns once it has received the response, which may be
			// before the handler returns and the server span finishes.
			require.Eventually(t, func() bool { return len(spansNamed(mt.FinishedSpans(), operationServer)) == 1 }, 5*time.Second, time.Millisecond)
			serverSpans := spansNamed(mt.FinishedSpans(), operationServer)
			require.Len(t, serverSpans, 1)
			assert.Equal(t, parent.Context().SpanID(), serverSpans[0].ParentID())
			assert.Equal(t, parent.Context().TraceIDLower(), serverSpans[0].TraceID())
		})
	}

	for _, rpc := range testRPCs {
		t.Run("tags/"+rpc.name, func(t *testing.T) {
			mt := startMockTracer(t)
			_, client := newTracedRig(t, inProcessTransport, nil, nil)
			_, err := rpc.call(context.Background(), client, "hello")
			require.NoError(t, err)
			clientSpan, serverSpan := requireCallPair(t, mt, rpc.kind)
			assertCallSpans(t, inProcessTransport, rpc, clientSpan, serverSpan)
			spans := mt.FinishedSpans()
			assert.Len(t, spans, 2+rpc.ok.client+rpc.ok.server)
			for _, span := range spans {
				assert.Equal(t, ext.RPCSystemConnectRPC, span.Tag(ext.RPCSystem), span.OperationName())
				for _, key := range append([]string{ext.GRPCFullMethod, tagGRPCStatusCode, tagConnectErrorCode}, peerTagKeys...) {
					assert.Nil(t, span.Tag(key), "%s %s", span.OperationName(), key)
				}
			}
		})
	}

	// The transport recovers the handler's panic and fails the call with CodeInternal, the status of
	// the server span, which records the panic that the interceptor re-raises.
	for _, rpc := range testRPCs {
		t.Run("server panic/"+rpc.name, func(t *testing.T) {
			mt := startMockTracer(t)
			_, client := newTracedRig(t, inProcessTransport, nil, nil)
			_, err := rpc.call(context.Background(), client, valuePanic)
			require.Equal(t, connectrpc.CodeInternal, connectrpc.CodeOf(err), "%v", err)
			assert.ErrorContains(t, err, "panic in server")

			clientSpan, serverSpan := requireCallPair(t, mt, rpc.kind)
			assert.Contains(t, serverSpan.Tag(ext.ErrorMsg), "panic")
			assertStatus(t, inProcessTransport, serverSpan, connectrpc.CodeInternal)
			assert.Contains(t, clientSpan.Tag(ext.ErrorMsg), "panic in server")
			assertStatus(t, inProcessTransport, clientSpan, connectrpc.CodeInternal)
		})
	}

	// A not-modified error is not a 304 without HTTP, even when connectinprocess keeps the handler's,
	// as it does in connect v2.0.2 and earlier (later versions drop its cause,
	// connectrpc/connect-go#1059).
	t.Run("not modified", func(t *testing.T) {
		mt := startMockTracer(t)
		_, client := newTracedRig(t, inProcessTransport, nil, nil)
		_, err := callUnary(context.Background(), client, valueNotModified)
		require.Equal(t, connectrpc.CodeUnknown, connectrpc.CodeOf(err), "%v", err)
		require.Equal(t, connectV202OrEarlier, connecthttp.IsNotModifiedError(err), "%v", err)
		clientSpan, serverSpan := requireCallPair(t, mt, methodKindUnary)
		for _, span := range []*mocktracer.Span{clientSpan, serverSpan} {
			side := span.Tag(ext.SpanKind)
			assert.Nil(t, span.Tag(ext.HTTPCode), side)
			assert.Contains(t, span.Tag(ext.ErrorMsg), "not modified", side)
			assertStatus(t, inProcessTransport, span, connectrpc.CodeUnknown)
		}
	})
}

// TestUnknownHandler checks that a server traces the calls routed to its unknown handler as
// bidi_streaming RPCs of an unrecognized method: the client chose the procedure, so the server's
// spans share one resource and rpc.method, and keep the requested method in rpc.method_original.
func TestUnknownHandler(t *testing.T) {
	const unknownProcedure = "/test.connect.v2.TestService/Unknown"
	manyProcedures := make([]string, 20)
	for i := range manyProcedures {
		manyProcedures[i] = fmt.Sprintf("%s%d", unknownProcedure, i)
	}
	passThrough := func(next connectrpc.ServerFunc) connectrpc.ServerFunc { return next }
	for _, test := range []struct {
		name       string
		streamType connectrpc.StreamType
		// procedures are called in turn; nil calls unknownProcedure.
		procedures []string
		// serverInterceptors precede the traced one, which serverOpts configure, and which wrap, if
		// set, wraps in an interceptor of its own.
		serverInterceptors []connectrpc.ServerInterceptor
		serverOpts         []Option
		wrap               func(connectrpc.ServerInterceptor) connectrpc.ServerInterceptor
		// noUnknownHandler leaves the server without an unknown handler, so that no interceptor runs.
		noUnknownHandler bool
		wantServer       bool
		// registered is set when the procedures are registered methods, whose spans keep their names.
		registered bool
		wantCode   connectrpc.Code
	}{
		{name: "bidi", streamType: connectrpc.StreamTypeBidi, wantServer: true},
		{name: "unary", streamType: connectrpc.StreamTypeUnary, wantServer: true},
		{name: "many procedures", streamType: connectrpc.StreamTypeUnary, procedures: manyProcedures, wantServer: true},
		{
			name: "after another interceptor", streamType: connectrpc.StreamTypeBidi,
			serverInterceptors: []connectrpc.ServerInterceptor{passThrough}, wantServer: true,
		},
		// The stack of SetUnknownHandler is then deeper than a stack trace's usual 32 frames.
		{
			name: "deep within another interceptor", streamType: connectrpc.StreamTypeBidi, wantServer: true,
			wrap: func(ic connectrpc.ServerInterceptor) connectrpc.ServerInterceptor { return nestInterceptor(ic, 40) },
		},
		{
			name: "without call spans", streamType: connectrpc.StreamTypeBidi, procedures: manyProcedures[:3],
			serverOpts: []Option{WithStreamCalls(false)}, wantServer: true,
		},
		// The test service's bidi method is registered without a Schema: its Spec is shaped like the
		// unknown handler's.
		{
			name: "registered method", streamType: connectrpc.StreamTypeBidi, procedures: []string{bidiProcedure},
			wantServer: true, registered: true,
		},
		{name: "untraced", streamType: connectrpc.StreamTypeBidi, serverOpts: []Option{WithUntracedMethods(unknownProcedure)}},
		{name: "no unknown handler", streamType: connectrpc.StreamTypeUnary, noUnknownHandler: true, wantCode: connectrpc.CodeUnimplemented},
	} {
		procedures := test.procedures
		if procedures == nil {
			procedures = []string{unknownProcedure}
		}
		callSpans := newConfig(test.serverOpts...).core.StreamCalls()
		for _, transport := range testTransports {
			t.Run(test.name+"/"+transport.name, func(t *testing.T) {
				mt := startMockTracer(t)
				traced := NewServerInterceptor(test.serverOpts...)
				if test.wrap != nil {
					traced = test.wrap(traced)
				}
				rig := newTestRig(t, transport, rigOptions{
					serverInterceptors: append(slices.Clone(test.serverInterceptors), traced),
					register: func(server *connectrpc.Server) {
						registerTestService(server)
						if !test.noUnknownHandler {
							server.SetUnknownHandler(handleBidi)
						}
					},
				})
				// Every message span is then the server's.
				client := rig.client(NewClientInterceptor(WithStreamMessages(false)))
				for _, procedure := range procedures {
					spec := connectrpc.Spec{StreamType: test.streamType, Procedure: procedure}
					var err error
					if test.streamType == connectrpc.StreamTypeUnary {
						var response wrapperspb.StringValue
						err = client.CallUnary(context.Background(), spec, wrapperspb.String("hello"), &response)
					} else {
						var stream connectrpc.ClientStream
						stream, err = client.CallClientStream(context.Background(), spec)
						require.NoError(t, err)
						require.NoError(t, stream.Send(wrapperspb.String("hello")))
						var response wrapperspb.StringValue
						require.NoError(t, stream.Receive(&response))
						assert.Equal(t, "hello", response.Value)
						require.NoError(t, stream.CloseSend())
						require.ErrorIs(t, stream.Receive(&response), io.EOF)
						require.NoError(t, stream.Close())
					}
					if test.wantCode != 0 {
						require.Equal(t, test.wantCode, connectrpc.CodeOf(err), "%v", err)
					} else {
						require.NoError(t, err)
					}
				}

				if !test.wantServer {
					clientSpans := spansNamed(waitForSpans(t, mt, 1), operationClient)
					require.Len(t, clientSpans, 1)
					if test.wantCode != 0 {
						assertStatus(t, transport, clientSpans[0], test.wantCode)
						assert.NotNil(t, clientSpans[0].Tag(ext.ErrorMsg))
					}
					assert.Empty(t, spansNamed(mt.FinishedSpans(), operationServer))
					assert.Empty(t, spansNamed(mt.FinishedSpans(), operationMessage))
					return
				}
				// The handler receives the request and the end of the stream, and sends the response.
				wantMessages := 3 * len(procedures)
				wantServerSpans := 0
				if callSpans {
					wantServerSpans = len(procedures)
				}
				require.Eventually(t, func() bool {
					spans := mt.FinishedSpans()
					return len(spansNamed(spans, operationServer)) == wantServerSpans && len(spansNamed(spans, operationMessage)) == wantMessages
				}, 5*time.Second, time.Millisecond)
				spans := mt.FinishedSpans()
				// procedureOf maps the client span and the server call span of each call to its procedure.
				procedureOf := make(map[uint64]string)
				clientSpans := spansNamed(spans, operationClient)
				require.Len(t, clientSpans, len(procedures))
				for _, span := range clientSpans {
					procedure := span.Tag(ext.ResourceName).(string)
					procedureOf[span.SpanID()] = procedure
					assert.Equal(t, methodKind(test.streamType), span.Tag(tagMethodKind))
					assert.Equal(t, path.Base(procedure), span.Tag(ext.RPCMethod))
					assert.Nil(t, span.Tag(tagRPCMethodOriginal))
					assert.Nil(t, span.Tag(ext.ErrorMsg))
				}
				assert.ElementsMatch(t, procedures, slices.Collect(maps.Values(procedureOf)))
				serverSpans := spansNamed(spans, operationServer)
				for _, span := range serverSpans {
					procedureOf[span.SpanID()] = procedureOf[span.ParentID()]
				}
				resources := make(map[any]bool)
				for _, span := range append(serverSpans, spansNamed(spans, operationMessage)...) {
					procedure, ok := procedureOf[span.ParentID()]
					require.True(t, ok, "%s span outside of a call", span.OperationName())
					name := span.OperationName() + " " + procedure
					resources[span.Tag(ext.ResourceName)] = true
					assert.Equal(t, testServiceName, span.Tag(ext.RPCService), name)
					assert.Equal(t, methodKindBidiStream, span.Tag(tagMethodKind), name)
					if transport.grpc {
						assert.Equal(t, procedure, span.Tag(ext.GRPCFullMethod), name)
					}
					if test.registered {
						assert.Equal(t, procedure, span.Tag(ext.ResourceName), name)
						assert.Equal(t, path.Base(procedure), span.Tag(ext.RPCMethod), name)
						assert.Nil(t, span.Tag(tagRPCMethodOriginal), name)
						continue
					}
					assert.Equal(t, otherMethod, span.Tag(ext.RPCMethod), name)
					assert.Equal(t, path.Base(procedure), span.Tag(tagRPCMethodOriginal), name)
				}
				if !test.registered {
					assert.Equal(t, map[any]bool{otherMethod: true}, resources, "the server's spans share one resource")
				}
			})
		}
	}
}

// nestInterceptor wraps ic in depth interceptors, each of which wraps the handler with the next one
// as it is itself wrapping, from a deeper call.
func nestInterceptor(ic connectrpc.ServerInterceptor, depth int) connectrpc.ServerInterceptor {
	if depth == 0 {
		return ic
	}
	inner := nestInterceptor(ic, depth-1)
	return func(next connectrpc.ServerFunc) connectrpc.ServerFunc { return wrapWith(inner, next) }
}

//go:noinline
func wrapWith(ic connectrpc.ServerInterceptor, next connectrpc.ServerFunc) connectrpc.ServerFunc {
	return ic(next)
}

// TestRemoteErrorStatus checks that a server span reports a remote error that its handler returns,
// such as the error of a call it made, with the code that the transports send for it,
// CodeInternal, while recording the original error.
func TestRemoteErrorStatus(t *testing.T) {
	for _, rpc := range testRPCs {
		for _, transport := range testTransports {
			t.Run(rpc.name+"/"+transport.name, func(t *testing.T) {
				mt := startMockTracer(t)
				_, client := newTracedRig(t, transport, nil, nil)
				_, err := rpc.call(context.Background(), client, valueRemoteError)
				require.Equal(t, connectrpc.CodeInternal, connectrpc.CodeOf(err), "%v", err)
				clientSpan, serverSpan := requireCallPair(t, mt, rpc.kind)
				for _, span := range []*mocktracer.Span{clientSpan, serverSpan} {
					assertStatus(t, transport, span, connectrpc.CodeInternal)
					assert.NotNil(t, span.Tag(ext.ErrorMsg), span.OperationName())
				}
				assert.Contains(t, serverSpan.Tag(ext.ErrorMsg), "upstream not found")
			})
		}
	}

	// A handler returns the error of a call it made to another server.
	for _, test := range []struct {
		name            string
		serverOpts      []Option
		wantServerError bool
	}{
		{name: "nested call", wantServerError: true},
		{name: "NonErrorCodes sees the code sent", serverOpts: []Option{NonErrorCodes(connectrpc.CodeInternal)}},
		{name: "NonErrorCodes ignores the remote code", serverOpts: []Option{NonErrorCodes(connectrpc.CodeNotFound)}, wantServerError: true},
	} {
		for _, transport := range testTransports {
			t.Run(test.name+"/"+transport.name, func(t *testing.T) {
				mt := startMockTracer(t)
				upstream := connectrpc.NewServer()
				registerTestService(upstream)
				upstreamClient := connectrpc.NewClient(connectinprocess.New(upstream))
				rig := newTestRig(t, transport, rigOptions{
					serverInterceptors: []connectrpc.ServerInterceptor{NewServerInterceptor(test.serverOpts...)},
					register: func(server *connectrpc.Server) {
						server.Register(connectrpc.Method{Spec: unarySpec, Handler: func(ctx context.Context, _ connectrpc.Spec, stream connectrpc.ServerStream) error {
							var request wrapperspb.StringValue
							if err := stream.Receive(&request); err != nil {
								return err
							}
							response, err := callUnary(ctx, upstreamClient, request.Value)
							if err != nil {
								return err
							}
							return stream.Send(response)
						}})
					},
				})
				_, err := callUnary(context.Background(), rig.client(NewClientInterceptor()), valueNotFound)
				require.Equal(t, connectrpc.CodeInternal, connectrpc.CodeOf(err), "%v", err)
				clientSpan, serverSpan := requireCallPair(t, mt, methodKindUnary)
				for _, span := range []*mocktracer.Span{clientSpan, serverSpan} {
					assertStatus(t, transport, span, connectrpc.CodeInternal)
				}
				assert.NotNil(t, clientSpan.Tag(ext.ErrorMsg))
				if test.wantServerError {
					assert.Contains(t, serverSpan.Tag(ext.ErrorMsg), "not found")
				} else {
					assert.Nil(t, serverSpan.Tag(ext.ErrorMsg))
				}
			})
		}
	}

	// connecthttp in connect v2.1.0 and later sends a remote error that a handler returns once its
	// context has ended with the code of the end: CodeCanceled once the client has gone, which the
	// server span doesn't record as an error.
	for _, transport := range testTransports {
		t.Run("remote error once the client canceled/"+transport.name, func(t *testing.T) {
			mt := startMockTracer(t)
			started := make(chan struct{})
			rig := newTestRig(t, transport, rigOptions{
				serverInterceptors: []connectrpc.ServerInterceptor{NewServerInterceptor()},
				register: func(server *connectrpc.Server) {
					server.Register(connectrpc.Method{Spec: unarySpec, Handler: func(ctx context.Context, _ connectrpc.Spec, _ connectrpc.ServerStream) error {
						close(started)
						<-ctx.Done()
						return connectrpc.NewError(connectrpc.CodeUnavailable, "upstream unavailable").WithRemote()
					}})
				},
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go func() {
				<-started
				cancel()
			}()
			_, err := callUnary(ctx, rig.client(), "hello")
			wantClientCode := connectrpc.CodeCanceled
			if transport.inProcess && connectV202OrEarlier {
				// connectinprocess runs a unary handler synchronously and returns its error.
				wantClientCode = connectrpc.CodeInternal
			}
			require.Equal(t, wantClientCode, connectrpc.CodeOf(err), "%v", err)

			require.Eventually(t, func() bool { return len(spansNamed(mt.FinishedSpans(), operationServer)) == 1 }, 5*time.Second, time.Millisecond)
			serverSpan := spansNamed(mt.FinishedSpans(), operationServer)[0]
			if connectV21OrLater && !transport.inProcess {
				assertStatus(t, transport, serverSpan, connectrpc.CodeCanceled)
				assert.Nil(t, serverSpan.Tag(ext.ErrorMsg))
			} else {
				assertStatus(t, transport, serverSpan, connectrpc.CodeInternal)
				assert.Contains(t, serverSpan.Tag(ext.ErrorMsg), "upstream unavailable")
			}
		})
	}
}

// TestAddedTraceHeaderValues checks that a traced stream sends its trace headers once, although
// the application added values to them once the stream was open, as a proxy that forwards the
// trace headers it received with Header.Add does. W3C baggage keeps the members it added.
func TestAddedTraceHeaderValues(t *testing.T) {
	const forwardedTraceparent = "00-00000000000000000000000000000001-0000000000000002-01"
	for _, transport := range testTransports {
		t.Run(transport.name, func(t *testing.T) {
			mt := startMockTracer(t)
			var (
				mu       sync.Mutex
				received *connectrpc.Header
			)
			record := func(next connectrpc.ServerFunc) connectrpc.ServerFunc {
				return func(ctx context.Context, spec connectrpc.Spec, stream connectrpc.ServerStream) error {
					info, _ := connectrpc.CallInfoForServerContext(ctx)
					mu.Lock()
					received = cloneHeader(info.RequestHeader())
					mu.Unlock()
					return next(ctx, spec, stream)
				}
			}
			rig := newTestRig(t, transport, rigOptions{serverInterceptors: []connectrpc.ServerInterceptor{record, NewServerInterceptor()}})
			parent, ctx := tracer.StartSpanFromContext(context.Background(), "parent")
			defer parent.Finish()
			parent.SetBaggageItem("user", "alice")
			ctx, info := connectrpc.NewClientContext(ctx)
			stream, err := rig.client(NewClientInterceptor()).CallClientStream(ctx, bidiSpec)
			require.NoError(t, err)
			header := info.RequestHeader()
			header.Add(tracer.DefaultTraceIDHeader, "1")
			header.Add(tracer.DefaultParentIDHeader, "2")
			header.Add("traceparent", forwardedTraceparent)
			header.Add("baggage", "tenant=acme")
			sendHello(stream)
			require.NoError(t, stream.CloseSend())
			require.NoError(t, stream.Receive(&wrapperspb.StringValue{}))
			require.ErrorIs(t, stream.Receive(&wrapperspb.StringValue{}), io.EOF)
			require.NoError(t, stream.Close())

			clientSpan, serverSpan := requireCallPair(t, mt, methodKindBidiStream)
			assert.Equal(t, clientSpan.TraceID(), serverSpan.TraceID())
			assert.Equal(t, clientSpan.SpanID(), serverSpan.ParentID())
			mu.Lock()
			defer mu.Unlock()
			require.NotNil(t, received)
			for _, key := range []string{tracer.DefaultTraceIDHeader, tracer.DefaultParentIDHeader, "traceparent"} {
				assert.Len(t, received.Values(key), 1, key)
			}
			assert.NotContains(t, received.Values("traceparent"), forwardedTraceparent)
			assert.Contains(t, strings.Join(received.Values("baggage"), ","), "user=alice")
			assert.Contains(t, strings.Join(received.Values("baggage"), ","), "tenant=acme")
		})
	}
}

// TestStreamTransportAfterNestedCall checks that a stream that the transport opened, which an
// interceptor within the tracing one returns after a call to the same procedure that it made
// sharing the CallInfo through another transport, which leaves the CallInfo's transport fields
// describing that call, has none of that call's tags, and that its request header is prepared
// before a CloseSend that sends it. connect.Client reset the fields of the stream for that call:
// connecthttp's stream has an unknown protocol, and connectinprocess's is still in-process.
func TestStreamTransportAfterNestedCall(t *testing.T) {
	for _, test := range []struct {
		stream, nested testTransport
		// system is the rpc.system tag of the stream, if any.
		system string
	}{
		{stream: grpcTransport, nested: inProcessTransport},
		{stream: connectTransport, nested: inProcessTransport},
		{stream: inProcessTransport, nested: grpcTransport, system: ext.RPCSystemConnectRPC},
	} {
		t.Run(test.stream.name+" stream after a nested "+test.nested.name+" call", func(t *testing.T) {
			mt := startMockTracer(t)
			var (
				mu       sync.Mutex
				received []string
			)
			record := func(next connectrpc.ServerFunc) connectrpc.ServerFunc {
				return func(ctx context.Context, spec connectrpc.Spec, stream connectrpc.ServerStream) error {
					info, _ := connectrpc.CallInfoForServerContext(ctx)
					mu.Lock()
					received = slices.Clone(info.RequestHeader().Values(tracer.DefaultTraceIDHeader))
					mu.Unlock()
					return next(ctx, spec, stream)
				}
			}
			rig := newTestRig(t, test.stream, rigOptions{serverInterceptors: []connectrpc.ServerInterceptor{record}})
			nested := newTestRig(t, test.nested, rigOptions{}).client()
			nestedCall := func(next connectrpc.ClientFunc) connectrpc.ClientFunc {
				return func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
					stream, err := next(ctx, spec)
					if err != nil {
						return nil, err
					}
					var other connectrpc.ClientStream
					if other, err = nested.CallClientStream(ctx, spec); err == nil {
						err = other.Close()
					}
					if err != nil {
						_ = stream.Close()
						return nil, err
					}
					return stream, nil
				}
			}
			client := rig.client(NewClientInterceptor(WithStreamMessages(false)), nestedCall)
			ctx, info := connectrpc.NewClientContext(context.Background())
			stream, err := client.CallClientStream(ctx, clientStreamSpec)
			require.NoError(t, err)
			info.RequestHeader().Add(tracer.DefaultTraceIDHeader, "1")
			require.NoError(t, stream.CloseSend())
			require.NoError(t, stream.Receive(&wrapperspb.StringValue{}))
			require.ErrorIs(t, stream.Receive(&wrapperspb.StringValue{}), io.EOF)
			require.NoError(t, stream.Close())

			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)
			if test.system == "" {
				assert.Nil(t, spans[0].Tag(ext.RPCSystem))
			} else {
				assert.Equal(t, test.system, spans[0].Tag(ext.RPCSystem))
			}
			assert.Nil(t, spans[0].Tag(ext.GRPCFullMethod))
			for _, key := range peerTagKeys {
				assert.Nil(t, spans[0].Tag(key), key)
			}
			mu.Lock()
			defer mu.Unlock()
			assert.Len(t, received, 1, "the trace ID that the application added is dropped")
		})
	}
}

// TestAddedBaggageKeptOnReinjection checks that the members that the application added to the W3C
// baggage of a stream are still sent, once, when the stream injects its trace headers again, after
// another call sharing the CallInfo, while the stream opened or once it was open: an untraced call,
// which removes the injected trace headers, or a call to the same procedure, passed through. With
// LLM Observability, the tracer merges the baggage header that it injects into with its own, which
// a later injection or write-back keeps.
func TestAddedBaggageKeptOnReinjection(t *testing.T) {
	for _, tracerMode := range []struct {
		name string
		// llmobs is whether LLM Observability is enabled: the tracer then merges the application's
		// baggage into the baggage that it injects.
		llmobs bool
		// reading is whether the tracer's propagator reads the carrier before it injects: the
		// tracer still replaces the application's baggage.
		reading bool
	}{
		{name: "replacing"},
		{name: "replacing, through a reading propagator", reading: true},
		{name: "merging", llmobs: true},
	} {
		for _, mode := range []struct {
			name string
			opts []Option
			// traced is whether the stream is wrapped, so that it injects its trace headers again
			// before it sends the request header.
			traced bool
			// span is whether the stream injects them from its call span, through the tracer,
			// rather than writing back the values it injected.
			span bool
		}{
			{name: "call span", traced: true, span: true},
			{name: "message spans", opts: []Option{WithStreamCalls(false)}, traced: true},
			{name: "no spans", opts: []Option{WithStreamCalls(false), WithStreamMessages(false)}},
		} {
			for _, other := range []struct {
				name string
				call func(ctx context.Context, opts []Option) (connectrpc.ClientStream, error)
			}{
				{
					name: "an untraced call",
					call: func(ctx context.Context, _ []Option) (connectrpc.ClientStream, error) {
						return traceFakeClient(ctx, unarySpec, &fakeClientStream{receive: returns(nil)}, WithUntracedMethods(unaryProcedure))
					},
				},
				{
					name: "a call passed through",
					call: func(ctx context.Context, opts []Option) (connectrpc.ClientStream, error) {
						return traceFakeClient(ctx, bidiSpec, &fakeClientStream{}, opts...)
					},
				},
			} {
				for _, opening := range []bool{true, false} {
					if !opening && !mode.traced && other.name == "an untraced call" {
						// Documented: nothing injects the trace headers again.
						continue
					}
					when := "once the stream is open"
					if opening {
						when = "while the stream opens"
					}
					t.Run(fmt.Sprintf("%s/%s/%s %s", tracerMode.name, mode.name, other.name, when), func(t *testing.T) {
						switch {
						case tracerMode.llmobs:
							bootstrapLLMObs(t)
						case tracerMode.reading:
							t.Setenv("DD_TRACE_PROPAGATION_STYLE", "datadog,tracecontext,baggage")
							_, _, err := tracertest.Bootstrap(t, tracer.WithPropagator(readingPropagator{tracer.NewPropagator(nil)}),
								tracer.WithLogStartup(false), tracer.WithLogger(testutils.DiscardLogger()))
							require.NoError(t, err)
						default:
							startMockTracer(t)
						}
						parent, ctx := tracer.StartSpanFromContext(context.Background(), "parent")
						defer parent.Finish()
						parent.SetBaggageItem("user", "alice")
						ctx, info := connectrpc.NewClientContext(ctx)
						header := info.RequestHeader()
						// addAndCall adds a member to the baggage, then makes the other call.
						addAndCall := func(ctx context.Context) {
							require.Contains(t, header.Get("baggage"), "user=alice")
							header.Add("baggage", "tenant=acme")
							header.Add("baggage", "llmobs.parent_id=stale")
							stream, err := other.call(ctx, mode.opts)
							require.NoError(t, err)
							require.NoError(t, stream.Close())
						}
						// The other call is made with the context that the tracing interceptor
						// gave the interceptors and transport that it wraps, as their stream
						// wrappers would.
						var nextCtx context.Context
						next := func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
							nextCtx = ctx
							if opening {
								addAndCall(ctx)
							}
							return fakeClientFunc(&fakeClientStream{}, connectrpc.ProtocolNameConnect, fakePeerAddr)(ctx, spec)
						}
						stream, err := NewClientInterceptor(mode.opts...)(next)(ctx, bidiSpec)
						require.NoError(t, err)
						defer func() { _ = stream.Close() }()
						if !opening {
							addAndCall(nextCtx)
						}

						sendHello(stream)
						baggage := strings.Join(header.Values("baggage"), ",")
						assert.Contains(t, baggage, "user=alice")
						assert.Equal(t, 1, strings.Count(baggage, "tenant=acme"), baggage)
						// Written back, the application's members are sent as it added them, as
						// they would be had no other call shared the CallInfo. Injected again from
						// the call span, with LLM Observability, they are merged by the tracer,
						// which drops the llmobs.* ones.
						wantStale := 1
						if tracerMode.llmobs && mode.span {
							wantStale = 0
						}
						assert.Equal(t, wantStale, strings.Count(baggage, "llmobs.parent_id=stale"), baggage)
					})
				}
			}
		}
	}
}

// TestWebSocketStreamTraceHeaders checks that a stream that connecthttp carries over a WebSocket,
// which sends the request header at its first operation, sends no trace headers, unless the client
// interceptor is configured with WithWebSocketTraceHeaders: the stream removes those that the call
// injected while it opened, and those that another call sharing the CallInfo injected once it was
// open, unless it has no spans and isn't wrapped. The application's W3C baggage, which it set
// before the call, or added after an earlier call injected its own, is sent as it was, whether the
// tracer replaced it or, with LLM Observability, merged it, and whether the client stacks tracing
// interceptors, as manual and automatic instrumentation do, unless a call to another procedure
// replaced it, as any injection does.
func TestWebSocketStreamTraceHeaders(t *testing.T) {
	for _, tracerMode := range []struct {
		name string
		// llmobs is whether LLM Observability is enabled: the tracer then merges the application's
		// baggage into the baggage that it injects.
		llmobs bool
	}{
		{name: "replacing"},
		{name: "merging", llmobs: true},
	} {
		for _, mode := range []struct {
			name string
			opts []Option
			// traced is whether the stream is wrapped, so that it removes the trace headers that a
			// call sharing the CallInfo injected once it was open.
			traced bool
		}{
			{name: "call span", traced: true},
			{name: "message spans", opts: []Option{WithStreamCalls(false)}, traced: true},
			{name: "no spans", opts: []Option{WithStreamCalls(false), WithStreamMessages(false)}},
		} {
			for _, other := range []struct {
				name string
				// call makes the other call, if any, once the stream is open.
				call func(ctx context.Context, opts []Option) (connectrpc.ClientStream, error)
				// replacesBaggage is whether the call replaces the application's baggage.
				replacesBaggage bool
			}{
				{name: "no other call"},
				{
					name: "a call to another procedure",
					call: func(ctx context.Context, opts []Option) (connectrpc.ClientStream, error) {
						return traceFakeClient(ctx, unarySpec, &fakeClientStream{receive: returns(nil)}, opts...)
					},
					replacesBaggage: true,
				},
				{
					name: "a call passed through",
					call: func(ctx context.Context, opts []Option) (connectrpc.ClientStream, error) {
						return traceFakeClient(ctx, bidiSpec, &fakeClientStream{}, opts...)
					},
				},
			} {
				for _, setup := range []struct{ earlierCall, stacked bool }{{}, {earlierCall: true}, {stacked: true}, {earlierCall: true, stacked: true}} {
					earlierCall, stacked := setup.earlierCall, setup.stacked
					for _, sendTraceHeaders := range []bool{false, true} {
						if !mode.traced && other.replacesBaggage && !sendTraceHeaders {
							// Documented: the stream isn't wrapped, so nothing removes the trace
							// headers that the other call injected.
							continue
						}
						name := fmt.Sprintf("%s/%s/%s/earlier call %t/stacked %t/WithWebSocketTraceHeaders %t", tracerMode.name, mode.name, other.name, earlierCall, stacked, sendTraceHeaders)
						t.Run(name, func(t *testing.T) {
							if tracerMode.llmobs {
								bootstrapLLMObs(t)
							} else {
								startMockTracer(t)
							}
							useFakeWebSocketStream(t)
							opts := mode.opts
							if sendTraceHeaders {
								opts = append(slices.Clone(opts), WithWebSocketTraceHeaders())
							}
							parent, ctx := tracer.StartSpanFromContext(context.Background(), "parent")
							defer parent.Finish()
							parent.SetBaggageItem("user", "alice")
							ctx, info := connectrpc.NewClientContext(ctx)
							header := info.RequestHeader()
							if earlierCall {
								stream, err := traceFakeClient(ctx, unarySpec, &fakeClientStream{receive: returns(nil)}, opts...)
								require.NoError(t, err)
								require.NoError(t, stream.Close())
								require.NotEmpty(t, injectedSlices(header))
							}
							header.Add("baggage", "tenant=acme")
							header.Add("baggage", "plan=pro")
							// The stream records the request header when it sends it.
							var (
								sent     *connectrpc.Header
								injected []injectedSlice
							)
							webSocket := &fakeWebSocketStream{fakeClientStream{send: func() error {
								sent, injected = cloneHeader(header), injectedSlices(header)
								return nil
							}}}
							// The other call is made with the context that the tracing interceptor
							// gave the interceptors and transport that it wraps, as their stream
							// wrappers would.
							var nextCtx context.Context
							next := func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
								nextCtx = ctx
								return fakeClientFunc(webSocket, connectrpc.ProtocolNameConnect, fakePeerAddr)(ctx, spec)
							}
							if stacked {
								next = NewClientInterceptor(opts...)(next)
							}
							stream, err := NewClientInterceptor(opts...)(next)(ctx, bidiSpec)
							require.NoError(t, err)
							defer func() { _ = stream.Close() }()
							if other.call != nil {
								otherStream, err := other.call(nextCtx, opts)
								require.NoError(t, err)
								require.NoError(t, otherStream.Close())
							}
							require.NoError(t, stream.Send(wrapperspb.String("hello")))
							require.NotNil(t, sent)

							if sendTraceHeaders {
								assert.NotEmpty(t, injected)
								assert.NotEmpty(t, sent.Values(tracer.DefaultTraceIDHeader))
								return
							}
							assert.Empty(t, injected)
							assert.Empty(t, sent.Values(tracer.DefaultTraceIDHeader))
							// Merged, the application's baggage is given back as the tracer read it, in
							// one value.
							wantBaggage := "tenant=acme,plan=pro"
							if other.replacesBaggage && !tracerMode.llmobs {
								wantBaggage = ""
							}
							assert.Equal(t, wantBaggage, strings.Join(sent.Values("baggage"), ","), sent.Values("baggage"))
						})
					}
				}
			}
		}
	}
}

// TestWebSocketStreamPassedThrough checks that a stream that connecthttp carries over a WebSocket,
// opened for a call passed through to a traced call, sends no trace headers, unless the client
// interceptor is configured with WithWebSocketTraceHeaders.
func TestWebSocketStreamPassedThrough(t *testing.T) {
	for _, mode := range []struct {
		name string
		opts []Option
	}{
		{name: "call span"},
		{name: "message spans", opts: []Option{WithStreamCalls(false)}},
		{name: "no spans", opts: []Option{WithStreamCalls(false), WithStreamMessages(false)}},
	} {
		for _, sendTraceHeaders := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/WithWebSocketTraceHeaders %t", mode.name, sendTraceHeaders), func(t *testing.T) {
				startMockTracer(t)
				useFakeWebSocketStream(t)
				opts := mode.opts
				if sendTraceHeaders {
					opts = append(slices.Clone(opts), WithWebSocketTraceHeaders())
				}
				parent, ctx := tracer.StartSpanFromContext(context.Background(), "parent")
				defer parent.Finish()
				ctx, info := connectrpc.NewClientContext(ctx)
				header := info.RequestHeader()
				var nextCtx context.Context
				next := func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
					nextCtx = ctx
					return fakeClientFunc(&fakeClientStream{}, connectrpc.ProtocolNameConnect, fakePeerAddr)(ctx, spec)
				}
				stream, err := NewClientInterceptor(opts...)(next)(ctx, bidiSpec)
				require.NoError(t, err)
				defer func() { _ = stream.Close() }()

				var injected []injectedSlice
				webSocket := &fakeWebSocketStream{fakeClientStream{send: func() error {
					injected = injectedSlices(header)
					return nil
				}}}
				passedThrough, err := traceFakeClient(nextCtx, bidiSpec, webSocket, opts...)
				require.NoError(t, err)
				defer func() { _ = passedThrough.Close() }()
				require.NoError(t, passedThrough.Send(wrapperspb.String("hello")))
				if sendTraceHeaders {
					assert.NotEmpty(t, injected)
				} else {
					assert.Empty(t, injected)
				}
			})
		}
	}
}

// TestWebSocketStreamBaggageThatTheTracerDeletes checks that a stream that connecthttp carries over a
// WebSocket, which sends no trace headers, sends the application's W3C baggage as it set it when
// the tracer, with LLM Observability, deleted it, as it does when it would merge none of its
// members, whether the client stacks tracing interceptors or not.
func TestWebSocketStreamBaggageThatTheTracerDeletes(t *testing.T) {
	for _, caller := range []string{"llmobs.parent_id=stale", "a=" + strings.Repeat("x", 8192) + ",b=1"} {
		for _, interceptors := range []int{1, 2} {
			t.Run(fmt.Sprintf("%.20s/%d interceptors", caller, interceptors), func(t *testing.T) {
				bootstrapLLMObs(t)
				useFakeWebSocketStream(t)
				parent, ctx := tracer.StartSpanFromContext(context.Background(), "parent")
				defer parent.Finish()
				ctx, info := connectrpc.NewClientContext(ctx)
				header := info.RequestHeader()
				header.Set("baggage", caller)
				var sent []string
				next := fakeClientFunc(&fakeWebSocketStream{fakeClientStream{send: func() error {
					sent = slices.Clone(header.Values("baggage"))
					return nil
				}}}, connectrpc.ProtocolNameConnect, fakePeerAddr)
				for range interceptors {
					next = NewClientInterceptor()(next)
				}
				stream, err := next(ctx, bidiSpec)
				require.NoError(t, err)
				defer func() { _ = stream.Close() }()
				require.NoError(t, stream.Send(wrapperspb.String("hello")))
				assert.Equal(t, []string{caller}, sent)
			})
		}
	}
}

// TestCloseDuringRejectedWebSocketUpgrade checks that the call span records connecthttp's error for
// a WebSocket upgrade that the server rejects with an HTTP status, which the first Receive returns
// while Close runs. connect v2.2.0 marks it remote, but with a cause, so it isn't taken for a
// server's verdict: its message tells it from the teardown, local or remote, even if an
// interceptor within the tracing one wraps it in or joins it with an error of its own, as it may a
// verdict.
func TestCloseDuringRejectedWebSocketUpgrade(t *testing.T) {
	wraps := []struct {
		name string
		wrap func(rejection *connectrpc.Error) error
	}{
		{"unwrapped", func(rejection *connectrpc.Error) error { return rejection }},
		{"behind an interceptor's connect error", func(rejection *connectrpc.Error) error {
			return connectrpc.NewError(connectrpc.CodeOf(rejection), "inner interceptor").WithCause(rejection)
		}},
		{"wrapped", func(rejection *connectrpc.Error) error { return fmt.Errorf("inner interceptor: %w", rejection) }},
		{"joined", func(rejection *connectrpc.Error) error {
			return errors.Join(errors.New("inner interceptor"), rejection)
		}},
		{"adapted", func(rejection *connectrpc.Error) error { return connectErrorAs{err: rejection} }},
	}
	for _, remote := range []bool{true, false} {
		for _, wrap := range wraps {
			t.Run(fmt.Sprintf("remote %t/%s", remote, wrap.name), func(t *testing.T) {
				testCloseDuringRejectedWebSocketUpgrade(t, remote, wrap.wrap)
			})
		}
	}
}

func testCloseDuringRejectedWebSocketUpgrade(t *testing.T, remote bool, wrap func(*connectrpc.Error) error) {
	mt := startMockTracer(t)
	// As connecthttp's dialError builds it, before Receive marks it remote.
	rejection := connectrpc.Errorf(connectrpc.CodeUnavailable, "dial WebSocket: HTTP status %d", http.StatusServiceUnavailable).
		WithCause(errors.New("failed to WebSocket dial: expected handshake response status code 101 but got 503"))
	if remote {
		rejection = rejection.WithRemote()
	}
	returned := wrap(rejection)
	receiving, closing := make(chan struct{}), make(chan struct{})
	stream, err := traceFakeClient(context.Background(), bidiSpec, &fakeClientStream{
		receive: func() error {
			close(receiving)
			<-closing
			return returned
		},
		close: func() error {
			close(closing)
			return nil
		},
	})
	require.NoError(t, err)
	received := make(chan error, 1)
	go func() { received <- stream.Receive(&wrapperspb.StringValue{}) }()
	<-receiving
	require.NoError(t, stream.Close())
	var receiveErr error
	requireReturns(t, "Receive", func() { receiveErr = <-received })
	require.Equal(t, returned, receiveErr)

	clients := spansNamed(mt.FinishedSpans(), operationClient)
	require.Len(t, clients, 1)
	assertStatus(t, connectTransport, clients[0], connectrpc.CodeUnavailable)
}

// TestDropTraceHeadersKeepsCallerBaggageOnce checks that dropTraceHeaders gives back the
// application's W3C baggage that the injected baggage replaced once, even if a re-injection added
// it back (see keepAddedBaggage), followed by the other values added since.
func TestDropTraceHeadersKeepsCallerBaggageOnce(t *testing.T) {
	header := new(connectrpc.Header)
	setInjected(header, tracer.DefaultTraceIDHeader, "1", "")
	setInjected(header, baggageKey, "user=alice", "")
	header.Add(baggageKey, "tenant=acme")
	header.Add(baggageKey, "added=1")
	dropTraceHeaders(header, []string{"tenant=acme"})
	assert.Empty(t, header.Values(tracer.DefaultTraceIDHeader))
	assert.Equal(t, []string{"tenant=acme", "added=1"}, header.Values(baggageKey))
}

// TestMergedInto checks how the carrier tells the tracer's merge of the application's W3C baggage
// from a replacement by the value that the tracer injects.
func TestMergedInto(t *testing.T) {
	long := func(key string, size int) string { return key + "=" + strings.Repeat("x", size) }
	for _, test := range []struct {
		name        string
		read, value string
		// span is the span's baggage, which the tracer injects before it merges read.
		span   map[string]string
		merged bool
	}{
		{name: "merged", read: "a=1,b=2", value: "user=alice,a=1,b=2", merged: true},
		{name: "replaced", read: "a=1,b=2", value: "user=alice"},
		{name: "span's key wins", read: "user=bob,b=2", value: "user=alice,b=2", merged: true},
		{name: "span's repeated key wins", read: "user=alice,user=bob,b=2", value: "user=alice,b=2", merged: true},
		{name: "stopped at the byte limit", read: "a=1," + long("b", 8190), value: "user=alice,a=1", merged: true},
		{name: "stopped at a repeated key past the byte limit", read: "a=1," + long("a", 8190) + ",b=1", value: "a=1", merged: true},
		{
			name: "stopped at a repeated member past the byte limit", read: strings.Repeat(long("a", 3000)+",", 3) + "b=1",
			value: long("a", 3000) + "," + long("a", 3000), merged: true,
		},
		{name: "replaced with the application's member", read: "a=1,b=2", value: "a=1"},
		{name: "replaced with members of other keys", read: "a=1,b=2", value: "user=alice,c=3"},
		{
			name: "replaced by a span's key past the byte limit", read: long("a", 300) + ",b=1",
			value: long("a", 4000) + "," + long("c", 4000),
		},
		{name: "stopped at the member limit", read: baggageOf(70), value: baggageOf(baggageMaxMembers), merged: true},
		{
			name: "span's key of an item past the byte limit wins", read: "large=small,tenant=acme", value: "tenant=acme",
			span: map[string]string{"large": strings.Repeat("x", 8192)}, merged: true,
		},
		{name: "span's key of an empty item doesn't win", read: "a=1,b=2", value: "b=2", span: map[string]string{"a": ""}},
		{name: "merged after the span's empty item", read: "a=1,b=2", value: "a=,a=1,b=2", span: map[string]string{"a": ""}, merged: true},
		// Without LLM Observability, through a propagator that reads the carrier.
		{name: "replaced with the span's empty item", read: "a=1", value: "a=", span: map[string]string{"a": ""}},
	} {
		t.Run(test.name, func(t *testing.T) {
			spanBaggage := func(handler func(key, value string) bool) {
				for key, value := range test.span {
					if !handler(key, value) {
						return
					}
				}
			}
			assert.Equal(t, test.merged, mergedInto(test.read, test.value, spanBaggage))
		})
	}
}

// TestCallerBaggageWithLLMObs checks the W3C baggage header that the application sets before a
// call with LLM Observability, which makes the tracer merge it with the span's, dropping its
// llmobs.* members and deleting it if none is left: the call sends the merged members, whether the
// client stacks tracing interceptors, as manual and automatic instrumentation do, or the CallInfo
// is reused.
func TestCallerBaggageWithLLMObs(t *testing.T) {
	// longValue is a baggage value of which two fit within the tracer's limit of 8192 bytes, but
	// not three.
	longValue := strings.Repeat("x", 3000)
	for _, test := range []struct {
		name string
		// caller is the baggage header that the application sets before the calls.
		caller string
		// spanBaggage is whether the application's span has a baggage item, user=alice.
		spanBaggage bool
		// largeSpanItem is whether the application's span has a baggage item, large, past the
		// tracer's byte limit, which the tracer doesn't inject.
		largeSpanItem bool
		// interceptors is the number of tracing interceptors that the client stacks.
		interceptors int
		// calls is the number of calls through the CallInfo.
		calls int
		opts  []Option
		// untracedWhileOpening is whether an untraced call sharing the CallInfo, which removes the
		// injected trace headers, is made while each call opens its stream.
		untracedWhileOpening bool
		// want is the baggage that every call sends, as a set of members.
		want []string
	}{
		{name: "one interceptor", caller: "tenant=acme", spanBaggage: true, interceptors: 1, calls: 1, want: []string{"user=alice", "tenant=acme"}},
		{name: "stacked interceptors", caller: "tenant=acme", spanBaggage: true, interceptors: 2, calls: 1, want: []string{"user=alice", "tenant=acme"}},
		{name: "reused CallInfo", caller: "tenant=acme", spanBaggage: true, interceptors: 1, calls: 2, want: []string{"user=alice", "tenant=acme"}},
		{name: "stale llmobs member", caller: "llmobs.parent_id=stale,tenant=acme", spanBaggage: true, interceptors: 2, calls: 2, want: []string{"user=alice", "tenant=acme"}},
		{
			name: "untraced call while a stream without a call span opens", caller: "tenant=acme", spanBaggage: true, interceptors: 1, calls: 2,
			opts: []Option{WithStreamCalls(false)}, untracedWhileOpening: true, want: []string{"user=alice", "tenant=acme"},
		},
		{
			name: "untraced call while a stream with a call span opens", caller: "tenant=acme", spanBaggage: true, interceptors: 1, calls: 2,
			untracedWhileOpening: true, want: []string{"user=alice", "tenant=acme"},
		},
		{
			name: "members past the tracer's limits", caller: baggageOf(70), spanBaggage: true, interceptors: 2, calls: 2,
			want: append([]string{"user=alice"}, strings.Split(baggageOf(baggageMaxMembers-1), ",")...),
		},
		{
			name: "members past the tracer's limits, without span baggage", caller: baggageOf(70), interceptors: 2, calls: 2,
			want: strings.Split(baggageOf(baggageMaxMembers), ","),
		},
		{
			name: "members past the tracer's byte limit", caller: "a=" + longValue + ",b=" + longValue + ",c=" + longValue, interceptors: 2, calls: 2,
			want: []string{"a=" + longValue, "b=" + longValue},
		},
		{
			name: "repeated key past the tracer's byte limit", caller: "a=" + longValue + ",a=" + longValue + ",a=" + longValue + ",b=1", interceptors: 2, calls: 2,
			want: []string{"a=" + longValue, "a=" + longValue},
		},
		{name: "first member past the tracer's byte limit", caller: "a=" + strings.Repeat("x", 8192) + ",b=1", interceptors: 2, calls: 2},
		{
			name: "span's item past the tracer's byte limit", caller: "large=small,tenant=acme", largeSpanItem: true, interceptors: 2, calls: 2,
			want: []string{"tenant=acme"},
		},
		// The tracer injects no baggage, and skips the member whose key is the span's item.
		{name: "only the key of the span's item past the tracer's byte limit", caller: "large=small", largeSpanItem: true, interceptors: 1, calls: 1},
		{
			name: "only the key of the span's item past the tracer's byte limit, stacked interceptors", caller: "large=small,llmobs.parent_id=stale",
			largeSpanItem: true, interceptors: 2, calls: 2,
		},
		{name: "only stale llmobs members", caller: "llmobs.parent_id=stale", interceptors: 1, calls: 1},
		{name: "only stale llmobs members, stacked interceptors", caller: "llmobs.parent_id=stale", interceptors: 2, calls: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			bootstrapLLMObs(t)
			parent, ctx := tracer.StartSpanFromContext(context.Background(), "parent")
			defer parent.Finish()
			if test.spanBaggage {
				parent.SetBaggageItem("user", "alice")
			}
			if test.largeSpanItem {
				parent.SetBaggageItem("large", strings.Repeat("x", 8192))
			}
			var sent [][]string
			client := connectrpc.ClientFunc(func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
				info, _ := connectrpc.CallInfoForClientContext(ctx)
				stream := &fakeClientStream{send: func() error {
					sent = append(sent, baggageMembers(info.RequestHeader()))
					return nil
				}}
				if test.untracedWhileOpening {
					untraced, err := traceFakeClient(ctx, unarySpec, &fakeClientStream{receive: returns(nil)}, WithUntracedMethods(unaryProcedure))
					require.NoError(t, err)
					require.NoError(t, untraced.Close())
				}
				return fakeClientFunc(stream, connectrpc.ProtocolNameConnect, fakePeerAddr)(ctx, spec)
			})
			for range test.interceptors {
				client = NewClientInterceptor(test.opts...)(client)
			}
			ctx, info := connectrpc.NewClientContext(ctx)
			info.RequestHeader().Set("baggage", test.caller)
			for range test.calls {
				stream, err := client(ctx, bidiSpec)
				require.NoError(t, err)
				sendHello(stream)
				require.NoError(t, stream.Close())
			}
			require.Len(t, sent, test.calls)
			for i, members := range sent {
				assert.ElementsMatch(t, test.want, members, "call %d", i)
			}
		})
	}

	// An untraced call through the CallInfo sends the application's baggage as it set it, which a
	// traced call's tracer merged.
	t.Run("untraced call after a traced one", func(t *testing.T) {
		bootstrapLLMObs(t)
		parent, ctx := tracer.StartSpanFromContext(context.Background(), "parent")
		defer parent.Finish()
		parent.SetBaggageItem("user", "alice")
		ctx, info := connectrpc.NewClientContext(ctx)
		info.RequestHeader().Set("baggage", "tenant=acme")
		traced, err := traceFakeClient(ctx, bidiSpec, &fakeClientStream{})
		require.NoError(t, err)
		require.Contains(t, info.RequestHeader().Get("baggage"), "user=alice")
		require.NoError(t, traced.Close())
		untraced, err := traceFakeClient(ctx, bidiSpec, &fakeClientStream{}, WithUntracedMethods(bidiSpec.Procedure))
		require.NoError(t, err)
		assert.Equal(t, []string{"tenant=acme"}, info.RequestHeader().Values("baggage"))
		require.NoError(t, untraced.Close())
	})

	// A stream without a call span writes back the trace headers that it injected, into which the
	// tracer merged the application's baggage, after a traced call sharing the CallInfo merged it
	// again with a member that the application added since: the stream sends that member once, and
	// the others as it merged them, as it would had no call shared the CallInfo.
	for _, opening := range []bool{true, false} {
		when := "once the stream is open"
		if opening {
			when = "while the stream opens"
		}
		t.Run("traced call merging an added member "+when, func(t *testing.T) {
			bootstrapLLMObs(t)
			parent, ctx := tracer.StartSpanFromContext(context.Background(), "parent")
			defer parent.Finish()
			parent.SetBaggageItem("user", "alice")
			ctx, info := connectrpc.NewClientContext(ctx)
			header := info.RequestHeader()
			header.Set("baggage", "llmobs.parent_id=stale,tenant=acme")
			addAndCall := func(ctx context.Context) {
				require.ElementsMatch(t, []string{"user=alice", "tenant=acme"}, baggageMembers(header))
				header.Add("baggage", "region=eu")
				other, err := traceFakeClient(ctx, unarySpec, &fakeClientStream{receive: returns(nil)})
				require.NoError(t, err)
				require.ElementsMatch(t, []string{"user=alice", "tenant=acme", "region=eu"}, baggageMembers(header))
				require.NoError(t, other.Close())
			}
			var (
				nextCtx context.Context
				sent    []string
			)
			next := func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
				nextCtx = ctx
				if opening {
					addAndCall(ctx)
				}
				stream := &fakeClientStream{send: func() error {
					sent = baggageMembers(header)
					return nil
				}}
				return fakeClientFunc(stream, connectrpc.ProtocolNameConnect, fakePeerAddr)(ctx, spec)
			}
			stream, err := NewClientInterceptor(WithStreamCalls(false))(next)(ctx, bidiSpec)
			require.NoError(t, err)
			defer func() { _ = stream.Close() }()
			if !opening {
				addAndCall(nextCtx)
			}
			sendHello(stream)
			assert.ElementsMatch(t, []string{"user=alice", "tenant=acme", "region=eu"}, sent)
		})
	}
}

// TestCallerBaggageReadByPropagator checks the W3C baggage header that the application sets before
// a call without LLM Observability, through a propagator that reads the carrier before it injects,
// as one that extracts through its delegate does: the tracer replaces it if the span has baggage
// items, as it does without such a propagator, and leaves it otherwise.
func TestCallerBaggageReadByPropagator(t *testing.T) {
	for _, test := range []struct {
		name        string
		caller      string
		spanBaggage bool
		want        []string
	}{
		{name: "span without baggage", caller: "tenant=acme", want: []string{"tenant=acme"}},
		{name: "span with baggage", caller: "tenant=acme", spanBaggage: true, want: []string{"user=alice"}},
		// The tracer doesn't inject llmobs.custom: it would merge it with LLM Observability.
		{name: "span without baggage, an llmobs.* member", caller: "llmobs.custom=example", want: []string{"llmobs.custom=example"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("DD_TRACE_PROPAGATION_STYLE", "datadog,tracecontext,baggage")
			_, _, err := tracertest.Bootstrap(t, tracer.WithPropagator(readingPropagator{tracer.NewPropagator(nil)}),
				tracer.WithLogStartup(false), tracer.WithLogger(testutils.DiscardLogger()))
			require.NoError(t, err)
			parent, ctx := tracer.StartSpanFromContext(context.Background(), "parent")
			defer parent.Finish()
			if test.spanBaggage {
				parent.SetBaggageItem("user", "alice")
			}
			ctx, info := connectrpc.NewClientContext(ctx)
			info.RequestHeader().Set("baggage", test.caller)
			for i := range 2 {
				stream, err := traceFakeClient(ctx, bidiSpec, &fakeClientStream{})
				require.NoError(t, err)
				assert.ElementsMatch(t, test.want, baggageMembers(info.RequestHeader()), "call %d", i)
				require.NoError(t, stream.Close())
			}
		})
	}
}

// readingPropagator is a propagator that reads the carrier before it injects, as one that extracts
// through its delegate does.
type readingPropagator struct {
	tracer.Propagator
}

func (p readingPropagator) Inject(ctx *tracer.SpanContext, carrier any) error {
	_, _ = p.Extract(carrier)
	return p.Propagator.Inject(ctx, carrier)
}

// bootstrapLLMObs starts a tracer with LLM Observability, which merges the application's W3C
// baggage into the baggage that it injects.
func bootstrapLLMObs(t *testing.T) {
	t.Setenv("DD_TRACE_PROPAGATION_STYLE", "datadog,tracecontext,baggage")
	collector := llmobstest.New(t)
	_, _, err := tracertest.Bootstrap(t, tracer.WithLLMObsEnabled(true), tracer.WithLLMObsMLApp("connect-test"),
		tracer.WithLogStartup(false), tracer.WithLogger(testutils.DiscardLogger()), collector.TracerOption())
	require.NoError(t, err)
}

// baggageOf returns a W3C baggage value of n members.
func baggageOf(n int) string {
	members := make([]string, n)
	for i := range members {
		members[i] = fmt.Sprintf("key%d=value", i)
	}
	return strings.Join(members, ",")
}

// baggageMembers returns the members of the W3C baggage values of header.
func baggageMembers(header *connectrpc.Header) []string {
	var members []string
	for _, value := range header.Values("baggage") {
		for member := range strings.SplitSeq(value, ",") {
			members = append(members, strings.TrimSpace(member))
		}
	}
	return members
}

// TestReusedCallInfo checks calls that share a CallInfo, attached with connect.NewClientContext:
// each call sends the application's headers and only its own trace headers.
func TestReusedCallInfo(t *testing.T) {
	propagationKeys := []string{tracer.DefaultTraceIDHeader, tracer.DefaultParentIDHeader, tracer.DefaultPriorityHeader, "traceparent", "tracestate"}
	for _, rpc := range testRPCs {
		for _, transport := range testTransports {
			t.Run(rpc.name+"/"+transport.name, func(t *testing.T) {
				mt := startMockTracer(t)
				var (
					mu       sync.Mutex
					received []*connectrpc.Header
				)
				record := func(next connectrpc.ServerFunc) connectrpc.ServerFunc {
					return func(ctx context.Context, spec connectrpc.Spec, stream connectrpc.ServerStream) error {
						info, _ := connectrpc.CallInfoForServerContext(ctx)
						mu.Lock()
						received = append(received, cloneHeader(info.RequestHeader()))
						mu.Unlock()
						return next(ctx, spec, stream)
					}
				}
				rig := newTestRig(t, transport, rigOptions{serverInterceptors: []connectrpc.ServerInterceptor{record, NewServerInterceptor()}})
				client := rig.client(NewClientInterceptor())
				ctx, info := connectrpc.NewClientContext(context.Background())
				for range 2 {
					values, err := rpc.call(ctx, client, "hello")
					require.NoError(t, err)
					assert.Equal(t, rpc.want, values)
				}

				require.Eventually(t, func() bool { return len(spansNamed(mt.FinishedSpans(), operationServer)) == 2 }, 5*time.Second, time.Millisecond)
				clientSpans, serverSpans := spansNamed(mt.FinishedSpans(), operationClient), spansNamed(mt.FinishedSpans(), operationServer)
				require.Len(t, clientSpans, 2)
				assert.NotEqual(t, clientSpans[0].TraceID(), clientSpans[1].TraceID())
				mu.Lock()
				defer mu.Unlock()
				require.Len(t, received, 2)
				for i, clientSpan := range clientSpans {
					assert.Zero(t, clientSpan.ParentID())
					children := childrenOf(serverSpans, clientSpan)
					require.Len(t, children, 1, "call %d", i)
					for _, key := range propagationKeys {
						assert.LessOrEqual(t, len(received[i].Values(key)), 1, "call %d %s", i, key)
					}
					assert.Equal(t, strconv.FormatUint(clientSpan.SpanID(), 10), received[i].Get(tracer.DefaultParentIDHeader), "call %d", i)
				}
				assert.Equal(t, []string{strconv.FormatUint(clientSpans[1].SpanID(), 10)}, info.RequestHeader().Values(tracer.DefaultParentIDHeader))
			})
		}
	}

	// serverCallView is what a server call span sees of a call.
	type serverCallView struct {
		header   *connectrpc.Header
		traceID  string
		parentID uint64
		origin   string
	}
	// The trace headers of the scenarios below, as connect canonicalizes them. The My-* headers are
	// those of the custom propagator.
	traceHeaders := []string{
		"X-Datadog-Trace-Id", "X-Datadog-Parent-Id", "X-Datadog-Sampling-Priority", "X-Datadog-Origin", "X-Datadog-Tags",
		"Traceparent", "Tracestate", "Baggage", "Ot-Baggage-User",
		"My-Trace-Id", "My-Parent-Id", "My-Priority", "My-Baggage-User",
	}
	// A synthetics test with a 128-bit trace ID and baggage, and an unrelated 64-bit trace.
	synthetics := tracer.TextMapCarrier{
		tracer.DefaultTraceIDHeader: "1111", tracer.DefaultParentIDHeader: "2222", tracer.DefaultPriorityHeader: "1",
		"x-datadog-origin": "synthetics", "x-datadog-tags": "_dd.p.tid=640cfd8d00000000", "baggage": "user=alice",
	}
	upstream := tracer.TextMapCarrier{tracer.DefaultTraceIDHeader: "3333", tracer.DefaultParentIDHeader: "4444", tracer.DefaultPriorityHeader: "1"}
	untraced := []Option{WithUntracedMethods(unaryProcedure)}
	setBaggage := func(header *connectrpc.Header) { header.Set("Baggage", "tenant=acme") }
	type reusedCall struct {
		client []Option
		rpc    testRPC
		// parent is the trace context that the caller continues; nil runs the call without an
		// active span.
		parent tracer.TextMapCarrier
		// before changes the request header before the call, as the application would.
		before func(*connectrpc.Header)
		// sent are the values of headers that the server receives; an empty value is not sent.
		sent map[string]string
		// propagated is set if the server span continues the caller's trace. Otherwise the server
		// receives none of traceHeaders but those in sent, and its span is a root.
		propagated bool
	}
	for _, test := range []struct {
		name string
		// propagator, if set, configures the tracer that replaces the mock tracer.
		propagator *tracer.PropagatorConfig
		calls      []reusedCall
	}{
		{
			name: "a traced call sends only its own trace headers",
			calls: []reusedCall{
				{rpc: unaryRPC, parent: synthetics, propagated: true, sent: map[string]string{"X-Datadog-Origin": "synthetics", "Baggage": "user=alice", "Ot-Baggage-User": "alice"}},
				{rpc: unaryRPC, parent: upstream, propagated: true, sent: map[string]string{"X-Datadog-Origin": "", "Baggage": "", "Ot-Baggage-User": ""}},
			},
		},
		{
			name: "an untraced call sends no trace headers",
			calls: []reusedCall{
				{rpc: unaryRPC, parent: synthetics, propagated: true},
				{client: untraced, rpc: unaryRPC},
			},
		},
		{
			name: "a stream without a span sends no trace headers",
			calls: []reusedCall{
				{rpc: unaryRPC, parent: synthetics, propagated: true},
				{client: []Option{WithStreamCalls(false)}, rpc: serverStreamRPC},
			},
		},
		{
			name: "the application's headers are kept",
			calls: []reusedCall{
				{rpc: unaryRPC, parent: synthetics, propagated: true, sent: map[string]string{"Baggage": "user=alice"}},
				{rpc: unaryRPC, parent: upstream, before: setBaggage, propagated: true, sent: map[string]string{"Baggage": "tenant=acme", "Ot-Baggage-User": ""}},
				{client: untraced, rpc: unaryRPC, sent: map[string]string{"Baggage": "tenant=acme"}},
			},
		},
		{
			name: "an added header does not retain earlier baggage",
			calls: []reusedCall{
				{rpc: unaryRPC, parent: synthetics, propagated: true, sent: map[string]string{"Baggage": "user=alice"}},
				{rpc: unaryRPC, parent: upstream, before: func(header *connectrpc.Header) {
					header.Add("Baggage", "tenant=acme")
				}, propagated: true, sent: map[string]string{"Baggage": "tenant=acme"}},
			},
		},
		{
			name:  "a fresh CallInfo sends the application's baggage",
			calls: []reusedCall{{rpc: unaryRPC, parent: upstream, before: setBaggage, propagated: true, sent: map[string]string{"Baggage": "tenant=acme"}}},
		},
		{
			name: "the headers of a custom propagator",
			propagator: &tracer.PropagatorConfig{
				TraceHeader: "my-trace-id", ParentHeader: "my-parent-id", PriorityHeader: "my-priority", BaggagePrefix: "my-baggage-",
			},
			calls: []reusedCall{
				{
					rpc: unaryRPC, parent: tracer.TextMapCarrier{"my-trace-id": "1111", "my-parent-id": "2222", "my-priority": "1", "my-baggage-user": "alice"},
					propagated: true, sent: map[string]string{"My-Baggage-User": "alice", "Baggage": "user=alice"},
				},
				{client: untraced, rpc: unaryRPC},
			},
		},
	} {
		for _, transport := range testTransports {
			t.Run(test.name+"/"+transport.name, func(t *testing.T) {
				if test.propagator == nil {
					startMockTracer(t)
				} else {
					_, _, err := tracertest.Bootstrap(t, tracer.WithPropagator(tracer.NewPropagator(test.propagator)), tracer.WithLogger(testutils.DiscardLogger()))
					require.NoError(t, err)
				}
				var (
					mu    sync.Mutex
					views []serverCallView
				)
				record := func(next connectrpc.ServerFunc) connectrpc.ServerFunc {
					return func(ctx context.Context, spec connectrpc.Spec, stream connectrpc.ServerStream) error {
						info, _ := connectrpc.CallInfoForServerContext(ctx)
						span, _ := tracer.SpanFromContext(ctx)
						tags := span.AsMap()
						view := serverCallView{header: cloneHeader(info.RequestHeader()), traceID: span.Context().TraceID()}
						view.parentID, _ = tags[ext.MapSpanParentID].(uint64)
						view.origin, _ = tags["_dd.origin"].(string)
						mu.Lock()
						views = append(views, view)
						mu.Unlock()
						return next(ctx, spec, stream)
					}
				}

				rig := newTestRig(t, transport, rigOptions{serverInterceptors: []connectrpc.ServerInterceptor{NewServerInterceptor(), record}})
				ctx, info := connectrpc.NewClientContext(context.Background())
				info.RequestHeader().Set("Authorization", "Bearer token")
				for i, call := range test.calls {
					if call.before != nil {
						call.before(info.RequestHeader())
					}
					callCtx := ctx
					var caller *tracer.Span
					if call.parent != nil {
						parent, err := tracer.Extract(call.parent)
						require.NoError(t, err)
						caller = tracer.StartSpan("caller", tracer.ChildOf(parent))
						callCtx = tracer.ContextWithSpan(ctx, caller)
					}
					values, err := call.rpc.call(callCtx, rig.client(NewClientInterceptor(call.client...)), "hello")
					require.NoError(t, err)
					assert.Equal(t, call.rpc.want, values)
					caller.Finish()

					mu.Lock()
					require.Len(t, views, i+1)
					view := views[i]
					mu.Unlock()
					assert.Equal(t, []string{"Bearer token"}, view.header.Values("Authorization"), "call %d", i+1)
					for key, value := range call.sent {
						var want []string
						if value != "" {
							want = []string{value}
						}
						assert.Equal(t, want, view.header.Values(key), "call %d: %s", i+1, key)
					}
					if call.propagated {
						assert.Equal(t, caller.Context().TraceID(), view.traceID, "call %d", i+1)
						assert.NotZero(t, view.parentID, "call %d", i+1)
						// Only a server span that continues propagated headers is tagged with their
						// origin: in process, it continues the client's span from the context.
						if _, ok := call.parent["x-datadog-origin"]; !ok {
							assert.Empty(t, view.origin, "call %d", i+1)
						}
						continue
					}
					for _, key := range traceHeaders {
						if _, ok := call.sent[key]; !ok {
							assert.Empty(t, view.header.Values(key), "call %d: %s", i+1, key)
						}
					}
					assert.Zero(t, view.parentID, "call %d", i+1)
				}
			})
		}
	}

	// Inner interceptors see this call's trace headers, never those of an earlier call.
	for _, transport := range testTransports {
		t.Run("an inner interceptor opens the stream with current trace headers/"+transport.name, func(t *testing.T) {
			mt := startMockTracer(t)
			var opened []map[string][]string
			inner := func(next connectrpc.ClientFunc) connectrpc.ClientFunc {
				return func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
					info, _ := connectrpc.CallInfoForClientContext(ctx)
					opened = append(opened, headerSnapshot(info.RequestHeader()))
					return next(ctx, spec)
				}
			}
			client := newTestRig(t, transport, rigOptions{}).client(NewClientInterceptor(), inner)
			ctx, info := connectrpc.NewClientContext(context.Background())
			info.RequestHeader().Set("Authorization", "Bearer token")
			for _, parent := range []tracer.TextMapCarrier{synthetics, upstream} {
				spanContext, err := tracer.Extract(parent)
				require.NoError(t, err)
				caller := tracer.StartSpan("caller", tracer.ChildOf(spanContext))
				values, err := unaryRPC.call(tracer.ContextWithSpan(ctx, caller), client, "hello")
				require.NoError(t, err)
				assert.Equal(t, unaryRPC.want, values)
				caller.Finish()
			}
			require.Len(t, opened, 2)
			clients := spansNamed(mt.FinishedSpans(), operationClient)
			require.Len(t, clients, 2)
			for i, header := range opened {
				assert.Equal(t, []string{"Bearer token"}, header["Authorization"], "call %d", i+1)
				assert.Equal(t, []string{strconv.FormatUint(clients[i].SpanID(), 10)}, header[http.CanonicalHeaderKey(tracer.DefaultParentIDHeader)], "call %d", i+1)
			}
			assert.Empty(t, opened[1]["X-Datadog-Origin"])
		})
	}
}

// failFirstReceiveStream fails its first Receive without calling the stream that it wraps.
type failFirstReceiveStream struct {
	connectrpc.ClientStream
	received bool
}

func (s *failFirstReceiveStream) Receive(message any) error {
	if !s.received {
		s.received = true
		return connectrpc.NewError(connectrpc.CodeUnavailable, "failed by an interceptor")
	}
	return s.ClientStream.Receive(message)
}

// TestInjectionAfterCallSpanFinished checks that once a call span's finish has been claimed, the
// trace headers that its stream injects again are the values that it injected when it opened: the
// span pool may have recycled the span (see connecttrace.ClientCall.Begin). So are those of a
// stream without a call span, which injected the application's span: the application may finish
// it while the stream is open. In the mock tracer tests, a baggage item set on the finished span
// stands in for its reuse by another trace.
func TestInjectionAfterCallSpanFinished(t *testing.T) {
	reusedHeader := tracer.DefaultBaggageHeaderPrefix + "reused"
	// open returns a ClientFunc that opens stream like fakeClientFunc, and stores the call span,
	// the active span of the context that it is given, in span.
	open := func(stream connectrpc.ClientStream, protocol string, span **tracer.Span) connectrpc.ClientFunc {
		opened := fakeClientFunc(stream, protocol, fakePeerAddr)
		return func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
			*span, _ = tracer.SpanFromContext(ctx)
			return opened(ctx, spec)
		}
	}
	// openPassingThrough opens a bidi stream whose interceptor within the tracing one, configured
	// with opts, opens, on Send, a call to the same procedure through another traced client with
	// the context that it was given, as failover and mirroring interceptors do. That call's
	// transport removes the trace headers of the CallInfo that it shares.
	openPassingThrough := func(ctx context.Context, header *connectrpc.Header, span **tracer.Span, opts ...Option) (connectrpc.ClientStream, error) {
		passedThrough := func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
			clearInjected(header)
			return fakeClientFunc(&fakeClientStream{}, connectrpc.ProtocolNameConnect, fakePeerAddr)(ctx, spec)
		}
		inner := func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
			send := func() error {
				_, err := NewClientInterceptor(opts...)(passedThrough)(ctx, spec)
				return err
			}
			return open(&fakeClientStream{send: send}, connectrpc.ProtocolNameConnect, span)(ctx, spec)
		}
		return NewClientInterceptor(opts...)(inner)(ctx, bidiSpec)
	}
	// withoutCallSpan are the configurations of streams without a call span, which inject the
	// application's span. wrapped is set if the interceptor wraps the stream.
	withoutCallSpan := []struct {
		name    string
		opts    []Option
		wrapped bool
	}{
		{name: "without a call span", opts: []Option{WithStreamCalls(false)}, wrapped: true},
		{name: "without spans", opts: []Option{WithStreamCalls(false), WithStreamMessages(false)}},
	}
	spanID := func(span *tracer.Span) string { return strconv.FormatUint(span.Context().SpanID(), 10) }
	type ending struct {
		name string
		end  func(connectrpc.ClientStream, context.CancelFunc) error
	}
	endings := []ending{
		{name: "Close", end: func(stream connectrpc.ClientStream, _ context.CancelFunc) error { return stream.Close() }},
		{name: "context canceled", end: func(_ connectrpc.ClientStream, cancel context.CancelFunc) error {
			cancel()
			return nil
		}},
	}

	for _, write := range []struct {
		name     string
		protocol string
		write    func(connectrpc.ClientStream) error
	}{
		{name: "SendHeaders", protocol: connectrpc.ProtocolNameConnect, write: connectrpc.ClientStream.SendHeaders},
		{name: "Send", protocol: connectrpc.ProtocolNameConnect, write: func(stream connectrpc.ClientStream) error {
			return stream.Send(wrapperspb.String("late"))
		}},
		{name: "CloseSend", protocol: connectrpc.ProtocolNameConnect, write: connectrpc.ClientStream.CloseSend},
		// connectinprocess dispatches the request on the first Receive.
		{name: "in-process Receive", write: func(stream connectrpc.ClientStream) error {
			return stream.Receive(&wrapperspb.StringValue{})
		}},
	} {
		replacings := []struct {
			name string
			opts []Option
		}{
			{name: "a traced call"},
			{name: "an untraced call", opts: []Option{WithUntracedMethods(unaryProcedure)}},
		}
		for _, ending := range endings {
			for _, replacing := range replacings {
				t.Run(write.name+" after "+ending.name+" and "+replacing.name, func(t *testing.T) {
					mt := startMockTracer(t)
					base, info := connectrpc.NewClientContext(context.Background())
					ctx, cancel := context.WithCancel(base)
					defer cancel()
					header := info.RequestHeader()
					var span *tracer.Span
					stream, err := NewClientInterceptor()(open(&fakeClientStream{}, write.protocol, &span))(ctx, bidiSpec)
					require.NoError(t, err)
					callID := spanID(span)
					// A call sharing the CallInfo replaces the trace headers.
					other, err := traceFakeClient(base, unarySpec, &fakeClientStream{receive: returns(nil)}, replacing.opts...)
					require.NoError(t, err)
					require.NotEqual(t, callID, header.Get(tracer.DefaultParentIDHeader))
					require.NoError(t, ending.end(stream, cancel))
					require.Eventually(t, func() bool { return len(mt.FinishedSpans()) == 1 }, 5*time.Second, time.Millisecond)
					span.SetBaggageItem("reused", "true")

					_ = write.write(stream)
					assert.Equal(t, callID, header.Get(tracer.DefaultParentIDHeader))
					assert.Empty(t, header.Values(reusedHeader))
					require.NoError(t, other.Close())
				})
			}
		}
		// A stream without a call span injected the application's span, which the application
		// finishes while the stream is open. Without spans, the stream isn't wrapped and doesn't
		// inject again (see the package documentation).
		for _, replacing := range replacings {
			t.Run(write.name+" without a call span after the application's span finished and "+replacing.name, func(t *testing.T) {
				startMockTracer(t)
				base, info := connectrpc.NewClientContext(context.Background())
				header := info.RequestHeader()
				parent, ctx := tracer.StartSpanFromContext(base, "parent")
				var span *tracer.Span
				stream, err := NewClientInterceptor(WithStreamCalls(false))(open(&fakeClientStream{}, write.protocol, &span))(ctx, bidiSpec)
				require.NoError(t, err)
				require.Same(t, parent, span)
				parentID := spanID(parent)
				other, err := traceFakeClient(base, unarySpec, &fakeClientStream{receive: returns(nil)}, replacing.opts...)
				require.NoError(t, err)
				require.NotEqual(t, parentID, header.Get(tracer.DefaultParentIDHeader))
				parent.Finish()
				parent.SetBaggageItem("reused", "true")

				_ = write.write(stream)
				assert.Equal(t, parentID, header.Get(tracer.DefaultParentIDHeader))
				assert.Empty(t, header.Values(reusedHeader))
				require.NoError(t, other.Close())
				require.NoError(t, stream.Close())
			})
		}
	}

	for _, ending := range append([]ending{{name: "nothing"}}, endings...) {
		t.Run("call passed through after "+ending.name, func(t *testing.T) {
			mt := startMockTracer(t)
			base, info := connectrpc.NewClientContext(context.Background())
			ctx, cancel := context.WithCancel(base)
			defer cancel()
			header := info.RequestHeader()
			var span *tracer.Span
			stream, err := openPassingThrough(ctx, header, &span)
			require.NoError(t, err)
			callID := spanID(span)
			if ending.end != nil {
				require.NoError(t, ending.end(stream, cancel))
				require.Eventually(t, func() bool { return len(mt.FinishedSpans()) == 1 }, 5*time.Second, time.Millisecond)
				span.SetBaggageItem("reused", "true")
			}

			require.NoError(t, stream.Send(wrapperspb.String("hello")))
			assert.Equal(t, callID, header.Get(tracer.DefaultParentIDHeader))
			assert.Empty(t, header.Values(reusedHeader))
			require.NoError(t, stream.Close())
			assert.Len(t, spansNamed(mt.FinishedSpans(), operationClient), 1)
		})
	}
	for _, mode := range withoutCallSpan {
		t.Run("call passed through "+mode.name+" after the application's span finished", func(t *testing.T) {
			mt := startMockTracer(t)
			base, info := connectrpc.NewClientContext(context.Background())
			header := info.RequestHeader()
			parent, ctx := tracer.StartSpanFromContext(base, "parent")
			var span *tracer.Span
			stream, err := openPassingThrough(ctx, header, &span, mode.opts...)
			require.NoError(t, err)
			require.Same(t, parent, span)
			parentID := spanID(parent)
			parent.Finish()
			parent.SetBaggageItem("reused", "true")

			require.NoError(t, stream.Send(wrapperspb.String("hello")))
			assert.Equal(t, parentID, header.Get(tracer.DefaultParentIDHeader))
			assert.Empty(t, header.Values(reusedHeader))
			require.NoError(t, stream.Close())
			assert.Empty(t, spansNamed(mt.FinishedSpans(), operationClient))
		})

		// The injection once the stream is open restores the values injected before.
		t.Run("opening "+mode.name+" while the application's span finishes", func(t *testing.T) {
			startMockTracer(t)
			base, info := connectrpc.NewClientContext(context.Background())
			header := info.RequestHeader()
			parent, ctx := tracer.StartSpanFromContext(base, "parent")
			parentID := spanID(parent)
			next := func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
				// A call sharing the CallInfo replaces the trace headers.
				other, err := traceFakeClient(base, unarySpec, &fakeClientStream{receive: returns(nil)})
				if err != nil {
					return nil, err
				}
				_ = other.Close()
				parent.Finish()
				parent.SetBaggageItem("reused", "true")
				return fakeClientFunc(&fakeClientStream{}, connectrpc.ProtocolNameConnect, fakePeerAddr)(ctx, spec)
			}
			stream, err := NewClientInterceptor(mode.opts...)(next)(ctx, bidiSpec)
			require.NoError(t, err)
			assert.Equal(t, parentID, header.Get(tracer.DefaultParentIDHeader))
			assert.Empty(t, header.Values(reusedHeader))
			require.NoError(t, stream.Close())
		})
	}

	// aborts are the ways that a transport fails to open a stream.
	aborts := []struct {
		name string
		next connectrpc.ClientFunc
	}{
		{name: "error", next: func(context.Context, connectrpc.Spec) (connectrpc.ClientStream, error) {
			return nil, errors.New("open failed")
		}},
		{name: "panic", next: func(context.Context, connectrpc.Spec) (connectrpc.ClientStream, error) {
			panic("open failed")
		}},
		{name: "runtime.Goexit", next: func(context.Context, connectrpc.Spec) (connectrpc.ClientStream, error) {
			runtime.Goexit()
			return nil, nil
		}},
	}
	// openAborting opens a bidi stream through a tracing interceptor configured with opts, in its
	// own goroutine, with a transport that fails as abort does, and returns the context that the
	// transport was given.
	openAborting := func(ctx context.Context, abort connectrpc.ClientFunc, opts ...Option) (callCtx context.Context) {
		open := NewClientInterceptor(opts...)(func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
			callCtx = ctx
			return abort(ctx, spec)
		})
		opened := make(chan struct{})
		go func() {
			defer close(opened)
			defer func() { _ = recover() }()
			_, _ = open(ctx, bidiSpec)
		}()
		<-opened
		return callCtx
	}
	// The application finishes its span before a call opened with the context that the failed
	// opening saw is passed through to it.
	for _, mode := range withoutCallSpan {
		for _, abort := range aborts {
			t.Run("call passed through "+mode.name+" after a failed opening and the application's span finished/"+abort.name, func(t *testing.T) {
				startMockTracer(t)
				base, info := connectrpc.NewClientContext(context.Background())
				header := info.RequestHeader()
				parent, ctx := tracer.StartSpanFromContext(base, "parent")
				callCtx := openAborting(ctx, abort.next, mode.opts...)
				parentID := spanID(parent)
				require.Equal(t, parentID, header.Get(tracer.DefaultParentIDHeader))
				parent.Finish()
				parent.SetBaggageItem("reused", "true")
				// An untraced call sharing the CallInfo removes the trace headers.
				_, err := traceFakeClient(base, unarySpec, &fakeClientStream{}, WithUntracedMethods(unaryProcedure))
				require.NoError(t, err)
				require.Empty(t, header.Get(tracer.DefaultParentIDHeader))

				_, err = traceFakeClient(callCtx, bidiSpec, &fakeClientStream{}, mode.opts...)
				require.NoError(t, err)
				assert.Equal(t, parentID, header.Get(tracer.DefaultParentIDHeader))
				assert.Empty(t, header.Values(reusedHeader))
			})
		}
	}

	// An interceptor within the tracing one fails the first Receive before any write: the call span
	// finishes, but the stream is live, and the request that a later write sends continues its
	// trace rather than that of the call that replaced the trace headers.
	for _, transport := range []testTransport{connectTransport, grpcTransport} {
		t.Run("live stream/"+transport.name, func(t *testing.T) {
			mt := startMockTracer(t)
			rig := newTestRig(t, transport, rigOptions{serverInterceptors: []connectrpc.ServerInterceptor{NewServerInterceptor()}})
			failReceive := func(next connectrpc.ClientFunc) connectrpc.ClientFunc {
				return func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
					stream, err := next(ctx, spec)
					if err != nil || spec.Procedure != bidiProcedure {
						return stream, err
					}
					return &failFirstReceiveStream{ClientStream: stream}, nil
				}
			}
			client := rig.client(NewClientInterceptor(), failReceive)
			ctx, _ := connectrpc.NewClientContext(context.Background())
			stream, err := client.CallClientStream(ctx, bidiSpec)
			require.NoError(t, err)
			_, err = callUnary(ctx, client, "hello")
			require.NoError(t, err)
			require.Error(t, stream.Receive(&wrapperspb.StringValue{}))
			require.Len(t, spansNamed(mt.FinishedSpans(), operationClient), 2)

			require.NoError(t, stream.Send(wrapperspb.String("late")))
			require.NoError(t, stream.CloseSend())
			var response wrapperspb.StringValue
			require.NoError(t, stream.Receive(&response))
			assert.Equal(t, "late", response.Value)
			require.NoError(t, stream.Close())
			require.Eventually(t, func() bool { return len(spansNamed(mt.FinishedSpans(), operationServer)) == 2 }, 5*time.Second, time.Millisecond)
			clientSpan := spanByResource(t, spansNamed(mt.FinishedSpans(), operationClient), bidiProcedure)
			serverSpan := spanByResource(t, spansNamed(mt.FinishedSpans(), operationServer), bidiProcedure)
			assert.Equal(t, clientSpan.SpanID(), serverSpan.ParentID())
		})
	}

	// The tracer recycles a finished span once it has sent its trace, for the spans that another
	// goroutine starts: reading the span would race them, and inject their traces.
	t.Run("span pool", func(t *testing.T) {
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
		// finishParent finishes parent, if any, and lets the tracer recycle the spans of its trace.
		finishParent := func(parent *tracer.Span) {
			parent.Finish()
			tr.Flush()
			time.Sleep(time.Millisecond)
		}
		modes := append([]struct {
			name    string
			opts    []Option
			wrapped bool
		}{{name: "call span", wrapped: true}}, withoutCallSpan...)
		for _, mode := range modes {
			callSpan := newConfig(mode.opts...).core.StreamCalls()
			for _, test := range []struct {
				name string
				// injectsAgain is set if the stream must inject its trace headers again, which only
				// a wrapped stream does.
				injectsAgain bool
				open         func(ctx context.Context, header *connectrpc.Header, opts []Option) (connectrpc.ClientStream, error)
				// late runs once the span that the stream injected has finished.
				late func(context.Context, connectrpc.ClientStream) error
			}{
				{
					name:         "late write",
					injectsAgain: true,
					open: func(ctx context.Context, _ *connectrpc.Header, opts []Option) (connectrpc.ClientStream, error) {
						return traceFakeClient(ctx, bidiSpec, &fakeClientStream{}, opts...)
					},
					late: func(ctx context.Context, stream connectrpc.ClientStream) error {
						// An untraced call sharing the CallInfo removes the trace headers.
						if _, err := traceFakeClient(ctx, unarySpec, &fakeClientStream{}, WithUntracedMethods(unaryProcedure)); err != nil {
							return err
						}
						return stream.SendHeaders()
					},
				},
				{
					name: "call passed through",
					open: func(ctx context.Context, header *connectrpc.Header, opts []Option) (connectrpc.ClientStream, error) {
						var span *tracer.Span
						return openPassingThrough(ctx, header, &span, opts...)
					},
					// Send(nil) starts no message span. Without a call span, a message span is a child
					// of the application's span, which the tracer supports once that span has
					// finished, but the tracer reads the resource of a new span's local root for the
					// profiler's endpoint label, racing the root's reuse.
					late: func(_ context.Context, stream connectrpc.ClientStream) error {
						return stream.Send(nil)
					},
				},
			} {
				if test.injectsAgain && !mode.wrapped {
					continue
				}
				for _, withParent := range []bool{true, false} {
					name := mode.name + "/" + test.name
					if !withParent {
						// The call span is then the root of its trace, which its finish sends to be
						// recycled. Without a call span, the stream has no trace headers.
						if !callSpan {
							continue
						}
						name += " without parent"
					}
					t.Run(name, func(t *testing.T) {
						for range 100 {
							var parent *tracer.Span
							ctx := context.Background()
							if withParent {
								parent, ctx = tracer.StartSpanFromContext(ctx, "parent")
							}
							ctx, info := connectrpc.NewClientContext(ctx)
							header := info.RequestHeader()
							stream, err := test.open(ctx, header, mode.opts)
							require.NoError(t, err)
							traceID, parentID := header.Get(tracer.DefaultTraceIDHeader), header.Get(tracer.DefaultParentIDHeader)
							require.NotEmpty(t, parentID)
							require.NoError(t, stream.Close())
							finishParent(parent)
							require.NoError(t, test.late(ctx, stream))
							require.Equal(t, traceID, header.Get(tracer.DefaultTraceIDHeader))
							require.Equal(t, parentID, header.Get(tracer.DefaultParentIDHeader))
						}
					})
				}
			}
			// The call span of a call that fails to open its stream is finished, and the
			// application's may be too, before a call opened with the context that the failed
			// opening saw is passed through to it.
			for _, abort := range aborts {
				for _, withParent := range []bool{true, false} {
					name := mode.name + "/call passed through after a failed opening/" + abort.name
					if !withParent {
						if !callSpan {
							continue
						}
						name += " without parent"
					}
					t.Run(name, func(t *testing.T) {
						for range 100 {
							var parent *tracer.Span
							ctx := context.Background()
							if withParent {
								parent, ctx = tracer.StartSpanFromContext(ctx, "parent")
							}
							ctx, info := connectrpc.NewClientContext(ctx)
							header := info.RequestHeader()
							callCtx := openAborting(ctx, abort.next, mode.opts...)
							traceID, parentID := header.Get(tracer.DefaultTraceIDHeader), header.Get(tracer.DefaultParentIDHeader)
							require.NotEmpty(t, parentID)
							finishParent(parent)
							// An untraced call sharing the CallInfo removes the trace headers.
							_, err := traceFakeClient(ctx, unarySpec, &fakeClientStream{}, WithUntracedMethods(unaryProcedure))
							require.NoError(t, err)
							require.Empty(t, header.Get(tracer.DefaultTraceIDHeader))

							_, err = traceFakeClient(callCtx, bidiSpec, &fakeClientStream{}, mode.opts...)
							require.NoError(t, err)
							require.Equal(t, traceID, header.Get(tracer.DefaultTraceIDHeader))
							require.Equal(t, parentID, header.Get(tracer.DefaultParentIDHeader))
						}
					})
				}
			}
			// An interceptor within the tracing one may finish the application's span while the
			// stream opens, then make a call passed through to it: the call injects the span that the
			// opening started with, and so does the stream.
			t.Run(mode.name+"/call passed through after the application's span finished during the opening", func(t *testing.T) {
				for range 100 {
					parent, ctx := tracer.StartSpanFromContext(context.Background(), "parent")
					ctx, info := connectrpc.NewClientContext(ctx)
					header := info.RequestHeader()
					var traceID, parentID, passedTraceID, passedParentID string
					next := func(ctx context.Context, spec connectrpc.Spec) (connectrpc.ClientStream, error) {
						traceID, parentID = header.Get(tracer.DefaultTraceIDHeader), header.Get(tracer.DefaultParentIDHeader)
						finishParent(parent)
						if _, err := traceFakeClient(ctx, spec, &fakeClientStream{}, mode.opts...); err != nil {
							return nil, err
						}
						passedTraceID, passedParentID = header.Get(tracer.DefaultTraceIDHeader), header.Get(tracer.DefaultParentIDHeader)
						return fakeClientFunc(&fakeClientStream{}, connectrpc.ProtocolNameConnect, fakePeerAddr)(ctx, spec)
					}
					stream, err := NewClientInterceptor(mode.opts...)(next)(ctx, bidiSpec)
					require.NoError(t, err)
					require.NotEmpty(t, parentID)
					require.Equal(t, traceID, passedTraceID)
					require.Equal(t, parentID, passedParentID)
					require.Equal(t, traceID, header.Get(tracer.DefaultTraceIDHeader))
					require.Equal(t, parentID, header.Get(tracer.DefaultParentIDHeader))
					require.NoError(t, stream.Close())
				}
			})
		}
	})
}
