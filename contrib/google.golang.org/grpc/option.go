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

type resolvedService struct {
	name string
	opt  tracer.StartSpanOption
}

type cachedServiceName struct {
	// value is read and published by concurrent interceptor calls. It must be
	// atomic: a plain string can be observed half-written on weakly ordered CPUs
	// (non-zero length, nil data), which crashes when the tracer compares it.
	value    atomic.Pointer[resolvedService]
	getValue func() string
	source   string
}

func newCachedServiceName(getValue func() string, source string) *cachedServiceName {
	c := &cachedServiceName{getValue: getValue, source: source}
	// warmup cache
	_ = c.resolve()
	return c
}

func (cs *cachedServiceName) resolve() resolvedService {
	if v := cs.value.Load(); v != nil {
		return *v
	}
	svc := cs.getValue()
	resolved := resolvedService{
		name: svc,
		opt:  instrumentation.ServiceNameWithSource(svc, cs.source),
	}
	// Cache the value only after the tracer starts. Do not cache an empty
	// string. tracer.Start resolves the tracer configuration (env variables and
	// tracer options), so a value cached before tracer.Start runs can be
	// wrong. The Load above returns a stored empty string for all later calls.
	// The service name can become non-empty after the tracer starts.
	if svc != "" && instr.TracerInitialized() {
		cs.value.Store(&resolved)
	}
	return resolved
}

func (cs *cachedServiceName) String() string {
	return cs.resolve().name
}

func (cs *cachedServiceName) startSpanOption() tracer.StartSpanOption {
	return cs.resolve().opt
}

type config struct {
	serviceName         *cachedServiceName
	spanName            string
	nonErrorCodes       map[codes.Code]bool
	errCheck            func(method string, err error) bool
	traceStreamCalls    bool
	traceStreamMessages bool
	noDebugStack        bool
	untracedMethods     map[string]struct{}
	withMetadataTags    bool
	ignoredMetadata     map[string]struct{}
	withRequestTags     bool
	withErrorDetailTags bool
	spanOpts            []tracer.StartSpanOption
	tags                map[string]interface{}
	customTagsOpt       tracer.StartSpanOption
}

func (cfg *config) finalize() {
	if len(cfg.tags) > 0 {
		cfg.customTagsOpt = tracer.WithTags(cfg.tags)
	}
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
	}, string(instrumentation.PackageGRPC))
	cfg.spanName = instr.OperationName(instrumentation.ComponentClient, nil)
	defaults(cfg)
}

func serverDefaults(cfg *config) {
	cfg.serviceName = newCachedServiceName(func() string {
		return instr.ServiceName(instrumentation.ComponentServer, nil)
	}, string(instrumentation.PackageGRPC))
	cfg.spanName = instr.OperationName(instrumentation.ComponentServer, nil)
	defaults(cfg)
}

// WithService sets the given service name for the intercepted client.
func WithService(name string) OptionFn {
	return func(cfg *config) {
		cs := &cachedServiceName{
			getValue: func() string { return name },
			source:   instrumentation.ServiceSourceWithServiceOption,
		}
		cs.value.Store(&resolvedService{
			name: name,
			opt:  instrumentation.ServiceNameWithSource(name, instrumentation.ServiceSourceWithServiceOption),
		})
		cfg.serviceName = cs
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
