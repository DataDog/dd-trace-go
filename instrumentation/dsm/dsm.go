// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package dsm

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/internal/datastreams"
	"github.com/DataDog/dd-trace-go/v2/internal/dsmhttp"
)

const (
	PathwayKey = datastreams.PropagationKeyBase64

	pathwayHeader       = "Dd-Pathway-Ctx-Base64"
	pathwayHashTag      = "pathway.hash"
	http2SettingsHeader = "Http2-Settings"
)

var (
	httpIn  = []string{"direction:in", "type:http"}
	httpOut = []string{"direction:out", "type:http"}
	grpcIn  = []string{"direction:in", "type:grpc"}
	grpcOut = []string{"direction:out", "type:grpc"}
)

var pubsubMethods = map[string]struct{}{
	"/google.pubsub.v1.Publisher/Publish":            {},
	"/google.pubsub.v1.Subscriber/Pull":              {},
	"/google.pubsub.v1.Subscriber/StreamingPull":     {},
	"/google.pubsub.v1.Subscriber/Acknowledge":       {},
	"/google.pubsub.v1.Subscriber/ModifyAckDeadline": {},
}

type serverKey struct{}

type serverMark struct {
	grpc       bool
	grpcWeb    bool
	protoMajor int
	pathway    datastreams.Pathway
}

type clientKey struct{}

type clientMark struct {
	off    bool
	header string
	hash   uint64
	method string
	target any
	used   atomic.Bool
}

func (m *clientMark) isForHTTP(header string) bool {
	return m.method == "" && m.header == header
}

func (m *clientMark) isForGRPC(target any, method string) bool {
	return m.method == method && (m.target == nil || target == nil || m.target == target)
}

func (m *clientMark) done() {
	m.used.Store(true)
}

func noop() {}

func Enabled() bool {
	return dsmhttp.Enabled()
}

func ServerHTTP(ctx context.Context, span *tracer.Span, method string, protoMajor int, h http.Header) context.Context {
	if !dsmhttp.Allowed(ctx) || method == "PRI" || isGRPC(h) || isWebSocket(h) {
		return ctx
	}
	header := h.Get(pathwayHeader)
	if m, ok := ctx.Value(serverKey{}).(*serverMark); ok && !m.grpc && !sentInProcess(ctx, header) {
		if m.protoMajor >= 2 || protoMajor < 2 || h[http2SettingsHeader] != nil {
			return rejoin(ctx, span, m)
		}
	}
	return enter(ctx, span, &serverMark{protoMajor: protoMajor, grpcWeb: isGRPCWeb(h)}, header, httpIn)
}

func ServerGRPC(ctx context.Context, span *tracer.Span, fullMethod, header string) context.Context {
	if !dsmhttp.Allowed(ctx) || isPubSub(fullMethod) {
		return ctx
	}
	if m, ok := ctx.Value(serverKey{}).(*serverMark); ok && (m.grpc || m.grpcWeb) && !sentInProcess(ctx, header) {
		return rejoin(ctx, span, m)
	}
	return enter(ctx, span, &serverMark{grpc: true}, header, grpcIn)
}

func ServerMark(ctx context.Context) (key, mark any) {
	return serverKey{}, ctx.Value(serverKey{})
}

func RequestContext(ctx context.Context) context.Context {
	if ctx == nil || ctx.Value(serverKey{}) == nil {
		return context.Background()
	}
	return withRequestPathway(ctx)
}

func ClientHTTP(span *tracer.Span, req *http.Request, propagate bool) (out *http.Request, done func()) {
	ctx := req.Context()
	if !dsmhttp.Allowed(ctx) {
		return req, noop
	}
	seen, _ := ctx.Value(clientKey{}).(*clientMark)
	if seen != nil && seen.off {
		return req, noop
	}
	if !propagate || !dsmhttp.Propagation() {
		if !isAWS(req.Header) {
			deletePathwayHeader(req.Header)
		}
		return withClientMark(req, &clientMark{off: true}), noop
	}
	if isAWS(req.Header) || isGRPC(req.Header) || isWebSocket(req.Header) {
		return req, noop
	}
	m := leave(ctx, span, seen, seen != nil && seen.isForHTTP(req.Header.Get(pathwayHeader)), httpOut)
	if m == nil {
		return req, noop
	}
	deletePathwayHeader(req.Header)
	if req.Header == nil {
		req.Header = make(http.Header, 1)
	}
	req.Header[pathwayHeader] = []string{m.header}
	return withClientMark(req, m), m.done
}

func ClientGRPC(ctx context.Context, span *tracer.Span, target any, fullMethod, current string) (outCtx context.Context, header string, done func()) {
	if !dsmhttp.Allowed(ctx) {
		return ctx, current, noop
	}
	if isPubSub(fullMethod) || !dsmhttp.Propagation() {
		return ctx, "", noop
	}
	seen, _ := ctx.Value(clientKey{}).(*clientMark)
	m := leave(ctx, span, seen, seen != nil && seen.isForGRPC(target, fullMethod), grpcOut)
	if m == nil {
		return ctx, current, noop
	}
	m.target, m.method = target, fullMethod
	return context.WithValue(ctx, clientKey{}, m), m.header, m.done
}

func UntracedGRPC(ctx context.Context, target any, fullMethod, current string) (header string) {
	m, ok := ctx.Value(clientKey{}).(*clientMark)
	if ok && m.isForGRPC(target, fullMethod) && !m.used.Load() {
		return m.header
	}
	if ok && m.header == current {
		return ""
	}
	return current
}

func enter(ctx context.Context, span *tracer.Span, m *serverMark, header string, tags []string) context.Context {
	in, ok := tracer.SetDataStreamsCheckpoint(datastreams.ContextWithRequestPathway(header), tags...)
	if !ok {
		return ctx
	}
	m.pathway, _ = datastreams.PathwayFromContext(in)
	tagSpan(span, m.pathway.GetHash())
	return datastreams.ContextWithPathway(context.WithValue(withoutClientMark(ctx), serverKey{}, m), m.pathway)
}

func rejoin(ctx context.Context, span *tracer.Span, m *serverMark) context.Context {
	tagSpan(span, m.pathway.GetHash())
	return withRequestPathway(withoutClientMark(ctx))
}

func withRequestPathway(ctx context.Context) context.Context {
	m, ok := ctx.Value(serverKey{}).(*serverMark)
	if !ok {
		return ctx
	}
	if _, ok := datastreams.PathwayFromContext(ctx); ok {
		return ctx
	}
	return datastreams.ContextWithPathway(ctx, m.pathway)
}

func leave(ctx context.Context, span *tracer.Span, seen *clientMark, sameCall bool, tags []string) *clientMark {
	if sameCall && seen.used.CompareAndSwap(false, true) {
		tagSpan(span, seen.hash)
		return &clientMark{header: seen.header, hash: seen.hash}
	}
	outCtx, ok := tracer.SetDataStreamsCheckpoint(withRequestPathway(ctx), tags...)
	if !ok {
		return nil
	}
	out, _ := datastreams.PathwayFromContext(outCtx)
	tagSpan(span, out.GetHash())
	return &clientMark{header: out.EncodeBase64(), hash: out.GetHash()}
}

func sentInProcess(ctx context.Context, header string) bool {
	m, ok := ctx.Value(clientKey{}).(*clientMark)
	return ok && m.header == header
}

func withClientMark(req *http.Request, m *clientMark) *http.Request {
	return req.WithContext(context.WithValue(req.Context(), clientKey{}, m))
}

func withoutClientMark(ctx context.Context) context.Context {
	if ctx.Value(clientKey{}) == nil {
		return ctx
	}
	return context.WithValue(ctx, clientKey{}, nil)
}

func tagSpan(span *tracer.Span, hash uint64) {
	span.SetTag(pathwayHashTag, strconv.FormatUint(hash, 10))
}

func deletePathwayHeader(h http.Header) {
	for k := range h {
		if len(k) == len(pathwayHeader) && strings.EqualFold(k, pathwayHeader) {
			delete(h, k)
		}
	}
}

func isPubSub(fullMethod string) bool {
	_, ok := pubsubMethods[fullMethod]
	return ok
}

func isGRPC(h http.Header) bool {
	contentType, _, _ := strings.Cut(h.Get("Content-Type"), ";")
	contentType = strings.TrimSpace(contentType)
	return contentType == "application/grpc" || strings.HasPrefix(contentType, "application/grpc+")
}

func isGRPCWeb(h http.Header) bool {
	return strings.HasPrefix(h.Get("Content-Type"), "application/grpc-web")
}

func isWebSocket(h http.Header) bool {
	return strings.EqualFold(h.Get("Upgrade"), "websocket")
}

func isAWS(h http.Header) bool {
	return h.Get("Amz-Sdk-Invocation-Id") != "" ||
		strings.HasPrefix(h.Get("Authorization"), "AWS4-") ||
		strings.HasPrefix(h.Get("User-Agent"), "aws-sdk-go")
}
