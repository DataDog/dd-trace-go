// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package grpc

import (
	"math"
	"sync/atomic"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

// Option describes options for the gRPC integration.
type Option interface {
	apply(*config)
}

// OptionFn represents options applicable to StreamClientInterceptor, UnaryClientInterceptor, StreamServerInterceptor,
// UnaryServerInterceptor, NewClientStatsHandler and NewServerStatsHandler.
type OptionFn func(*config)

func (fn OptionFn) apply(cfg *config) {
	fn(cfg)
}

type cachedServiceName struct {
	// value is read and published by concurrent interceptor calls. It must be
	// atomic: a plain string can be observed half-written on weakly ordered CPUs
	// (non-zero length, nil data), which crashes when the tracer compares it.
	value    atomic.Pointer[string]
	getValue func() string
}

func newCachedServiceName(getValue func() string) *cachedServiceName {
	c := &cachedServiceName{getValue: getValue}
	// warmup cache
	_ = c.String()
	return c
}

func (cs *cachedServiceName) String() string {
	if v := cs.value.Load(); v != nil {
		return *v
	}
	svc := cs.getValue()
	// Cache the value only after the tracer starts. Do not cache an empty
	// string. tracer.Start resolves the tracer configuration (env variables and
	// tracer options), so a value cached before tracer.Start runs can be
	// wrong. The Load above returns a stored empty string for all later calls.
	// The service name can become non-empty after the tracer starts.
	if svc != "" && instr.TracerInitialized() {
		cs.value.Store(&svc)
	}
	return svc
}

type config struct {
	serviceName         *cachedServiceName
	serviceSource       string
	spanName            string
	nonErrorCodes       map[codes.Code]bool
	errCheck            func(method string, err error) bool
	traceStreamCalls    bool
	traceStreamMessages bool
	noDebugStack        bool
	untracedMethods     map[string]struct{}
	serviceInfo         func() map[string]grpc.ServiceInfo
	withMetadataTags    bool
	ignoredMetadata     map[string]struct{}
	withRequestTags     bool
	withErrorDetailTags bool
	spanOpts            []tracer.StartSpanOption
	tags                map[string]interface{}
}

func defaults(cfg *config) {
	cfg.traceStreamCalls = true
	cfg.traceStreamMessages = true
	cfg.nonErrorCodes = map[codes.Code]bool{codes.Canceled: true}
	if rate := instr.AnalyticsRate(false); !math.IsNaN(rate) {
		cfg.spanOpts = append(cfg.spanOpts, tracer.AnalyticsRate(rate))
	}
	cfg.ignoredMetadata = map[string]struct{}{
		"x-datadog-trace-id":          {},
		"x-datadog-parent-id":         {},
		"x-datadog-sampling-priority": {},
		// Credential-bearing headers
		"authorization":       {},
		"proxy-authorization": {},
		"cookie":              {},
		"set-cookie":          {},
		"x-api-key":           {},
		"x-auth-token":        {},
	}
}

func clientDefaults(cfg *config) {
	cfg.serviceName = newCachedServiceName(func() string {
		return instr.ServiceName(instrumentation.ComponentClient, nil)
	})
	cfg.serviceSource = string(instrumentation.PackageGRPC)
	cfg.spanName = instr.OperationName(instrumentation.ComponentClient, nil)
	defaults(cfg)
}

func serverDefaults(cfg *config) {
	cfg.serviceName = newCachedServiceName(func() string {
		return instr.ServiceName(instrumentation.ComponentServer, nil)
	})
	cfg.serviceSource = string(instrumentation.PackageGRPC)
	cfg.spanName = instr.OperationName(instrumentation.ComponentServer, nil)
	defaults(cfg)
}

// WithService sets the given service name for the intercepted client.
func WithService(name string) OptionFn {
	return func(cfg *config) {
		cfg.serviceName = newCachedServiceName(func() string {
			return name
		})
		cfg.serviceSource = instrumentation.ServiceSourceWithServiceOption
	}
}

// WithStreamCalls enables or disables tracing of streaming calls. This option does not apply to the
// stats handler.
func WithStreamCalls(enabled bool) OptionFn {
	return func(cfg *config) {
		cfg.traceStreamCalls = enabled
	}
}

// WithStreamMessages enables or disables tracing of streaming messages. This option does not apply
// to the stats handler.
func WithStreamMessages(enabled bool) OptionFn {
	return func(cfg *config) {
		cfg.traceStreamMessages = enabled
	}
}

// NoDebugStack disables debug stacks for traces with errors. This is useful in situations
// where errors are frequent, and the overhead of calling debug.Stack may affect performance.
func NoDebugStack() OptionFn {
	return func(cfg *config) {
		cfg.noDebugStack = true
	}
}

// NonErrorCodes determines the list of codes that will not be considered errors in instrumentation.
// This call overrides the default handling of codes.Canceled as a non-error.
func NonErrorCodes(cs ...codes.Code) OptionFn {
	return func(cfg *config) {
		cfg.nonErrorCodes = make(map[codes.Code]bool, len(cs))
		for _, c := range cs {
			cfg.nonErrorCodes[c] = true
		}
	}
}

// WithErrorCheck sets a function fn which determines whether the passed error should be
// marked as an error. fn is called with the gRPC full method name and the error whenever
// an RPC finishes with a non-nil error. If fn returns false, the error is not recorded on
// the span.
func WithErrorCheck(fn func(method string, err error) (isError bool)) OptionFn {
	return func(cfg *config) {
		cfg.errCheck = fn
	}
}

// WithAnalytics enables Trace Analytics for all started spans.
func WithAnalytics(on bool) OptionFn {
	return func(cfg *config) {
		if on {
			WithSpanOptions(tracer.AnalyticsRate(1.0))(cfg)
		}
	}
}

// WithAnalyticsRate sets the sampling rate for Trace Analytics events
// correlated to started spans.
func WithAnalyticsRate(rate float64) OptionFn {
	return func(cfg *config) {
		if rate >= 0.0 && rate <= 1.0 {
			WithSpanOptions(tracer.AnalyticsRate(rate))(cfg)
		}
	}
}

// WithUntracedMethods specifies full methods to be ignored by the server side and client
// side interceptors. When a request's full method is in ms, no spans will be created.
func WithUntracedMethods(ms ...string) OptionFn {
	ums := make(map[string]struct{}, len(ms))
	for _, e := range ms {
		ums[e] = struct{}{}
	}
	return func(cfg *config) {
		cfg.untracedMethods = ums
	}
}

// WithServiceInfo gives StreamServerInterceptor and NewServerStatsHandler the
// services registered on the server, usually through
// (*grpc.Server).GetServiceInfo. The unary interceptor and the client
// interceptors ignore it.
//
// The stats handler never sees the handler gRPC picked, so it cannot use the
// nil-server rule below. With this option it looks the requested method up in
// the registered services instead, and a method that is not there gets the
// "_OTHER" resource with the requested method in the rpc.method_original tag,
// the same way the stream interceptor reports an unknown-service call (#5813).
//
// By default, StreamServerInterceptor treats a call as served by
// grpc.UnknownServiceHandler when grpc passes it a nil server and a bidi
// stream. Such a call gets the "_OTHER" resource. A registered bidi method
// whose service implementation is nil, as in RegisterService(desc, nil), gets
// the same arguments from grpc, so it gets "_OTHER" too. This happens whether
// or not the server has an UnknownServiceHandler. With WithServiceInfo, the
// interceptor looks up the method in the registered services, and only
// methods that are not registered get "_OTHER". You need this option only
// when a server registers a service with a nil implementation that has bidi
// stream methods.
//
// The function runs once on the first such call, after the server is built.
// The interceptor caches the result for its lifetime. The function can read the
// server through a closure:
//
//	var srv *grpc.Server
//	srv = grpc.NewServer(
//		grpc.StreamInterceptor(grpctrace.StreamServerInterceptor(
//			grpctrace.WithServiceInfo(func() map[string]grpc.ServiceInfo {
//				return srv.GetServiceInfo()
//			}),
//		)),
//	)
//	srv.RegisterService(&desc, nil)
func WithServiceInfo(fn func() map[string]grpc.ServiceInfo) OptionFn {
	return func(cfg *config) {
		cfg.serviceInfo = fn
	}
}

// WithMetadataTags specifies whether gRPC metadata should be added to spans as tags.
func WithMetadataTags() OptionFn {
	return func(cfg *config) {
		cfg.withMetadataTags = true
	}
}

// WithIgnoredMetadata specifies keys to be ignored while tracing the metadata. Must be used
// in conjunction with WithMetadataTags.
func WithIgnoredMetadata(ms ...string) OptionFn {
	return func(cfg *config) {
		for _, e := range ms {
			cfg.ignoredMetadata[e] = struct{}{}
		}
	}
}

// WithRequestTags specifies whether gRPC requests should be added to spans as tags.
func WithRequestTags() OptionFn {
	return func(cfg *config) {
		cfg.withRequestTags = true
	}
}

// WithErrorDetailTags specifies whether gRPC responses details contain should be added to spans as tags.
func WithErrorDetailTags() OptionFn {
	return func(cfg *config) {
		cfg.withErrorDetailTags = true
	}
}

// WithCustomTag will attach the value to the span tagged by the key.
func WithCustomTag(key string, value interface{}) OptionFn {
	return func(cfg *config) {
		if cfg.tags == nil {
			cfg.tags = make(map[string]interface{})
		}
		cfg.tags[key] = value
	}
}

// WithSpanOptions defines a set of additional tracer.StartSpanOption to be added
// to spans started by the integration.
func WithSpanOptions(opts ...tracer.StartSpanOption) OptionFn {
	return func(cfg *config) {
		cfg.spanOpts = append(cfg.spanOpts, opts...)
	}
}
