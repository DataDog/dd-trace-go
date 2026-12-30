// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package grpc

import (
	"context"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/dsm"
)

func dsmServer(ctx context.Context, span *tracer.Span, method string) context.Context {
	if !dsm.Enabled() {
		return ctx
	}
	return dsm.ServerGRPC(ctx, span, method, first(metadata.ValueFromIncomingContext(ctx, dsm.PathwayKey)))
}

func dsmClient(ctx context.Context, span *tracer.Span, cc *grpc.ClientConn, method string) (context.Context, func()) {
	if !dsm.Enabled() {
		return ctx, func() {}
	}
	md, _ := metadata.FromOutgoingContext(ctx)
	values := md.Get(dsm.PathwayKey)
	ctx, header, done := dsm.ClientGRPC(ctx, span, dsmTarget(cc), method, first(values))
	return withPathwayHeader(ctx, md, values, header), done
}

func dsmUntracedClient(ctx context.Context, cc *grpc.ClientConn, method string) context.Context {
	if !dsm.Enabled() {
		return ctx
	}
	md, _ := metadata.FromOutgoingContext(ctx)
	values := md.Get(dsm.PathwayKey)
	return withPathwayHeader(ctx, md, values, dsm.UntracedGRPC(ctx, dsmTarget(cc), method, first(values)))
}

func dsmTarget(cc *grpc.ClientConn) any {
	if cc == nil {
		return nil
	}
	return cc
}

func withPathwayHeader(ctx context.Context, md metadata.MD, values []string, header string) context.Context {
	if len(values) <= 1 && header == first(values) {
		return ctx
	}
	if header == "" {
		md.Delete(dsm.PathwayKey)
		return metadata.NewOutgoingContext(ctx, md)
	}
	if md == nil {
		md = metadata.MD{}
	}
	md.Set(dsm.PathwayKey, header)
	return metadata.NewOutgoingContext(ctx, md)
}

func first(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[0]
}
