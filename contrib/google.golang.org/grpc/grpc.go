// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

// Package grpc provides functions to trace the google.golang.org/grpc package v1.2.
package grpc // import "github.com/DataDog/dd-trace-go/contrib/google.golang.org/grpc/v2"

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/DataDog/dd-trace-go/contrib/google.golang.org/grpc/v2/internal/grpcutil"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/runtime/protoimpl"
)

const componentName = "google.golang.org/grpc"

var instr *instrumentation.Instrumentation

func init() {
	instr = instrumentation.Load(instrumentation.PackageGRPC)
}

// spanBase holds a prebuilt, read-only StartSpanConfig option for a fixed
// gRPC span category along with the pre-sized tag map capacity needed to hold
// its static tags plus the per-RPC dynamic tags without rehashing.
type spanBase struct {
	opt    tracer.StartSpanOption
	tagCap int
}

func newSpanBase(opts ...tracer.StartSpanOption) spanBase {
	base := tracer.NewStartSpanConfig(opts...)
	return spanBase{
		opt:    tracer.WithStartSpanConfig(base),
		tagCap: len(base.Tags) + 5, // 4 dynamic RPC tags + 1 service override tag
	}
}

var (
	spanTypeRPC = tracer.SpanType(ext.AppTypeRPC)
	rpcSystem   = tracer.Tag(ext.RPCSystem, ext.RPCSystemGRPC)
	component   = tracer.Tag(ext.Component, componentName)

	clientUnarySpanBase = newSpanBase(
		spanTypeRPC, rpcSystem, component,
		tracer.Tag(ext.SpanKind, ext.SpanKindClient),
		tracer.Tag(tagMethodKind, methodKindUnary),
	)
	clientStreamCallSpanBase = newSpanBase(
		spanTypeRPC, rpcSystem, component,
		tracer.Tag(ext.SpanKind, ext.SpanKindClient),
	)
	clientMessageSpanBase = newSpanBase(
		spanTypeRPC, rpcSystem, component,
	)
	serverUnarySpanBase = newSpanBase(
		spanTypeRPC, rpcSystem, tracer.Measured(), component,
		tracer.Tag(ext.SpanKind, ext.SpanKindServer),
		tracer.Tag(tagMethodKind, methodKindUnary),
	)
	serverStreamCallSpanBase = newSpanBase(
		spanTypeRPC, rpcSystem, tracer.Measured(), component,
		tracer.Tag(ext.SpanKind, ext.SpanKindServer),
	)
	serverMessageSpanBase = newSpanBase(
		spanTypeRPC, rpcSystem, tracer.Measured(), component,
	)
	clientStatsSpanBase = newSpanBase(
		spanTypeRPC, rpcSystem,
		tracer.Tag(ext.SpanKind, ext.SpanKindClient),
	)
	serverStatsSpanBase = newSpanBase(
		spanTypeRPC, rpcSystem, tracer.Measured(),
		tracer.Tag(ext.SpanKind, ext.SpanKindServer),
	)
)

var codeTagValues = func() [17]any {
	var vals [17]any
	for i := range vals {
		vals[i] = codes.Code(i).String()
	}
	return vals
}()

func codeTagValue(c codes.Code) any {
	if c < codes.Code(len(codeTagValues)) {
		return codeTagValues[c]
	}
	return c.String()
}

type fullMethodNameKey struct{}

func startSpanFromContext(
	ctx context.Context, cfg *config, method, operation string, base spanBase, includeCustomTags bool,
) (*tracer.Span, context.Context) {
	rpcService, _, _ := strings.Cut(strings.TrimPrefix(method, "/"), "/")
	tagCap := base.tagCap + len(cfg.spanOpts)
	if includeCustomTags {
		tagCap += len(cfg.tags)
	}
	var buf [8]tracer.StartSpanOption
	opts := append(buf[:0],
		// Must precede base.opt so c.Tags is freshly allocated and
		// WithStartSpanConfig copies base.Tags instead of aliasing it.
		func(c *tracer.StartSpanConfig) {
			if c.Tags == nil {
				c.Tags = make(map[string]any, tagCap)
			}
			// Box method once for the three tags that share the same string value.
			var methodAny any = method
			c.Tags[ext.ResourceName] = methodAny
			c.Tags[tagMethodName] = methodAny
			c.Tags[ext.GRPCFullMethod] = methodAny
			c.Tags[ext.RPCService] = rpcService
		},
		base.opt,
		cfg.serviceName.startSpanOption(),
	)
	if len(cfg.spanOpts) > 0 {
		opts = append(opts, cfg.spanOpts...)
	}
	if includeCustomTags && cfg.customTagsOpt != nil {
		opts = append(opts, cfg.customTagsOpt)
	}
	if md, ok := metadata.FromIncomingContext(ctx); ok && len(md) > 0 {
		if sctx, err := tracer.Extract(grpcutil.MDCarrier(md)); err == nil && sctx != nil {
			// If there are span links as a result of context extraction, add them as a StartSpanOption
			if links := sctx.SpanLinks(); len(links) > 0 {
				opts = append(opts, tracer.WithSpanLinks(links))
			}
			opts = append(opts, tracer.ChildOf(sctx))
		}
	}
	return tracer.StartSpanFromContext(ctx, operation, opts...)
}

// finishWithError applies finish option and a tag with gRPC status code, disregarding OK, EOF and Canceled errors,
// as well as any error that cfg.nonErrorCodes or cfg.errCheck classify as not being an error.
func finishWithError(span *tracer.Span, err error, method string, cfg *config) {
	if errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) {
		err = nil
	}
	errcode := status.Code(err)
	if errcode == codes.OK || cfg.nonErrorCodes[errcode] {
		err = nil
	} else if cfg.errCheck != nil && !cfg.errCheck(method, err) {
		// errCheck reports this is not an error, so it's not recorded on the span.
		err = nil
	}
	span.SetTag(tagCode, codeTagValue(errcode))
	if e, ok := status.FromError(err); ok && cfg.withErrorDetailTags {
		for i, d := range e.Details() {
			if d, ok := d.(proto.Message); ok {
				s := protoimpl.X.MessageStringOf(d)
				span.SetTag(tagStatusDetailsPrefix+fmt.Sprintf("_%d", i), s)
			}
		}
	}

	// only allocate finishOptions if needed, and allocate the exact right size
	var finishOptions []tracer.FinishOption
	if err != nil {
		if cfg.noDebugStack {
			finishOptions = []tracer.FinishOption{tracer.WithError(err), tracer.NoDebugStack()}
		} else {
			finishOptions = []tracer.FinishOption{tracer.WithError(err)}
		}
	}
	span.Finish(finishOptions...)
}
