// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package grpc

import (
	"context"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"

	"google.golang.org/grpc/stats"
)

// NewServerStatsHandler returns a gRPC server stats.Handler to trace RPC calls.
func NewServerStatsHandler(opts ...Option) stats.Handler {
	cfg := new(config)
	serverDefaults(cfg)
	for _, fn := range opts {
		fn.apply(cfg)
	}
	handler := &serverStatsHandler{cfg: cfg}
	if cfg.serviceInfo != nil {
		handler.registeredMethods = registeredMethodsFunc(cfg.serviceInfo)
	}
	return handler
}

type serverStatsHandler struct {
	cfg *config
	// registeredMethods is set when WithServiceInfo is used. Unlike the stream
	// interceptor, the stats handler never sees the handler gRPC picked, so this
	// is the only way to tell a registered method from one served by
	// grpc.UnknownServiceHandler.
	registeredMethods func() map[string]struct{}
}

// TagRPC starts a new span for the initiated RPC request.
func (h *serverStatsHandler) TagRPC(ctx context.Context, rti *stats.RPCTagInfo) context.Context {
	spanOpts := append([]tracer.StartSpanOption{
		tracer.Measured(),
		tracer.Tag(ext.SpanKind, ext.SpanKindServer)},
		h.cfg.spanOpts...,
	)
	// A method the client chose must not become the resource name when
	// grpc.UnknownServiceHandler serves the call (#5813). The handler runs
	// before gRPC routes the call, so the registered methods are the only
	// signal available here.
	resource := rti.FullMethodName
	unknown := false
	if h.registeredMethods != nil {
		_, registered := h.registeredMethods()[rti.FullMethodName]
		unknown = !registered
		if unknown {
			resource = resourceUnknownMethod
		}
	}
	span, ctx := startSpanWithResource(
		ctx,
		rti.FullMethodName,
		resource,
		h.cfg.spanName,
		h.cfg.serviceName.String(),
		h.cfg.serviceSource,
		spanOpts...,
	)
	if unknown {
		span.SetTag(tagMethodOriginal, rti.FullMethodName)
	}
	ctx = context.WithValue(ctx, fullMethodNameKey{}, rti.FullMethodName)
	return ctx
}

// HandleRPC processes the RPC ending event by finishing the span from the context.
func (h *serverStatsHandler) HandleRPC(ctx context.Context, rs stats.RPCStats) {
	span, ok := tracer.SpanFromContext(ctx)
	if !ok {
		return
	}

	fullMethod, _ := ctx.Value(fullMethodNameKey{}).(string)
	if v, ok := rs.(*stats.End); ok {
		finishWithError(span, v.Error, fullMethod, h.cfg)
	}
}

// TagConn implements stats.Handler.
func (h *serverStatsHandler) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context {
	return ctx
}

// HandleConn implements stats.Handler.
func (h *serverStatsHandler) HandleConn(_ context.Context, _ stats.ConnStats) {}
