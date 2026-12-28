// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package connect

import (
	"context"
	"errors"
	"slices"

	connectrpc "connectrpc.com/connect"

	"github.com/DataDog/dd-trace-go/v2/contrib/connectrpc.com/connecttrace"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"
)

var instr *instrumentation.Instrumentation

func init() {
	instr = instrumentation.Load(instrumentation.PackageConnectRPC)
}

// NewInterceptor returns an interceptor that traces both clients and handlers.
func NewInterceptor(opts ...Option) connectrpc.Interceptor {
	return newInterceptor(true, true, opts...)
}

// NewClientInterceptor returns an interceptor that traces clients.
func NewClientInterceptor(opts ...Option) connectrpc.Interceptor {
	return newInterceptor(true, false, opts...)
}

// NewServerInterceptor returns an interceptor that traces handlers.
func NewServerInterceptor(opts ...Option) connectrpc.Interceptor {
	return newInterceptor(false, true, opts...)
}

// OrchestrionHandlerArguments adds tracing to a multi-value handler constructor call.
// It is used by Orchestrion, not by applications directly.
func OrchestrionHandlerArguments[H any](procedure string, handler H, opts ...connectrpc.HandlerOption) (string, H, connectrpc.HandlerOption) {
	return procedure, handler, connectrpc.WithHandlerOptions(
		connectrpc.WithHandlerOptions(opts...),
		connectrpc.WithInterceptors(NewServerInterceptor()),
	)
}

type interceptor struct {
	cfg         *config
	traceClient bool
	traceServer bool
}

func newInterceptor(traceClient, traceServer bool, opts ...Option) *interceptor {
	cfg := newConfig(opts...)
	instr.Logger().Debug("contrib/connectrpc.com/connect: configuring interceptor: %#v", cfg.core)
	return &interceptor{cfg: cfg, traceClient: traceClient, traceServer: traceServer}
}

func (i *interceptor) WrapUnary(next connectrpc.UnaryFunc) connectrpc.UnaryFunc {
	return func(ctx context.Context, request connectrpc.AnyRequest) (connectrpc.AnyResponse, error) {
		spec := request.Spec()
		if spec.IsClient {
			if !i.traceClient {
				return next(ctx, request)
			}
			ctx, traced := i.cfg.core.ClaimCall(ctx, instrumentation.ComponentClient, spec.Procedure, request)
			if !traced {
				return next(ctx, request)
			}
			return i.cfg.traceUnaryClient(ctx, spec, request, next)
		}
		if !i.traceServer {
			return next(ctx, request)
		}
		ctx, traced := i.cfg.core.ClaimCall(ctx, instrumentation.ComponentServer, spec.Procedure, request)
		if !traced {
			return next(ctx, request)
		}
		return i.cfg.traceUnaryHandler(ctx, spec, request, next)
	}
}

func (i *interceptor) WrapStreamingClient(next connectrpc.StreamingClientFunc) connectrpc.StreamingClientFunc {
	if !i.traceClient {
		return next
	}
	return func(ctx context.Context, spec connectrpc.Spec) connectrpc.StreamingClientConn {
		ctx, traced := i.cfg.core.ClaimCall(ctx, instrumentation.ComponentClient, spec.Procedure, nil)
		if !traced {
			conn := next(ctx, spec)
			// Streams have no per-call identity, so a stream to the same procedure opened through
			// another client within a traced call is passed through too: keep it in the trace.
			if i.cfg.core.PassedThroughTraced(ctx, instrumentation.ComponentClient, spec.Procedure, nil) {
				conn = i.cfg.passThrough(ctx, spec.Procedure, conn)
			}
			return conn
		}
		return i.cfg.traceStreamingClient(ctx, spec, next)
	}
}

func (i *interceptor) WrapStreamingHandler(next connectrpc.StreamingHandlerFunc) connectrpc.StreamingHandlerFunc {
	if !i.traceServer {
		return next
	}
	return func(ctx context.Context, conn connectrpc.StreamingHandlerConn) error {
		spec := conn.Spec()
		ctx, traced := i.cfg.core.ClaimCall(ctx, instrumentation.ComponentServer, spec.Procedure, nil)
		if !traced {
			return next(ctx, conn)
		}
		return i.cfg.traceStreamingHandler(ctx, spec, conn, next)
	}
}

// sharedSpec returns the part of spec that spans are tagged with.
func sharedSpec(spec connectrpc.Spec) connecttrace.Spec {
	return connecttrace.Spec{Procedure: spec.Procedure, StreamType: connecttrace.StreamType(spec.StreamType)}
}

var messageFinishMode = connecttrace.FinishMode{AllowEOF: true}

// library describes connect's errors. Before connect v1.21.1, every method of a nil
// *connectrpc.Error dereferences its receiver, Code included; Details, AddDetail and Meta still
// do. connect's servers send the code of the *connectrpc.Error that a handler returns, whichever
// call it comes from, so no error is remote; a wire error, which a client decoded from the
// response, is still the server's verdict, even wrapped in another *connectrpc.Error.
var library = connecttrace.Library{
	InspectError: func(err error) connecttrace.ErrorInfo {
		connectErr, ok := errors.AsType[*connectrpc.Error](err)
		switch {
		case !ok:
			return connecttrace.ErrorInfo{}
		case connectErr == nil:
			return connecttrace.ErrorInfo{Coded: true, Nil: true}
		default:
			return connecttrace.ErrorInfo{Coded: true, Code: connecttrace.Code(connectErr.Code())}
		}
	},
	IsNotModified: connectrpc.IsNotModifiedError,
	HoldsVerdict:  isWireError,
	ErrorDetails: func(err error, tags connecttrace.ErrorDetailTags) {
		if connectErr, ok := errors.AsType[*connectrpc.Error](err); ok && connectErr != nil {
			connecttrace.TagErrorDetails(tags, connectErr.Details(), (*connectrpc.ErrorDetail).Value)
		}
	},
}

// isWireError reports whether err's tree holds a wire error, even behind another
// *connectrpc.Error, as an interceptor that adds context to the server's error with
// connectrpc.NewError(connectrpc.CodeOf(err), err) returns, or beside other errors, as an
// interceptor that joins them with errors.Join returns.
func isWireError(err error) bool {
	for err != nil {
		if connectErr, ok := err.(*connectrpc.Error); ok {
			if connectErr == nil {
				return false
			}
			if connectrpc.IsWireError(connectErr) {
				return true
			}
			err = connectErr.Unwrap()
			continue
		}
		if connectErr := adaptedConnectError(err); connectErr != nil && connectrpc.IsWireError(connectErr) {
			return true
		}
		switch wrapper := err.(type) {
		case interface{ Unwrap() error }:
			err = wrapper.Unwrap()
		case interface{ Unwrap() []error }:
			return slices.ContainsFunc(wrapper.Unwrap(), isWireError)
		default:
			return false
		}
	}
	return false
}

// adaptedConnectError returns the *connectrpc.Error that err's As method yields, if any, which
// errors.As checks as it checks err. Like errors.As, isWireError then goes on with err's own
// chain, not with the yielded error's causes: an error that adapts itself with
// connectrpc.NewError(code, err) is one of them, so they may lead back to err.
func adaptedConnectError(err error) *connectrpc.Error {
	as, ok := err.(interface{ As(any) bool })
	if !ok {
		return nil
	}
	var connectErr *connectrpc.Error
	if !as.As(&connectErr) {
		return nil
	}
	return connectErr
}
