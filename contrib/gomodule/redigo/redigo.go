// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

// Package redigo provides functions to trace the gomodule/redigo package (https://github.com/gomodule/redigo).
package redigo

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"net"
	"net/url"
	"strconv"
	"time"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"

	"github.com/gomodule/redigo/redis"
)

const componentName = "gomodule/redigo"

var instr *instrumentation.Instrumentation

func init() {
	instr = instrumentation.Load(instrumentation.PackageRedigo)
}

// Conn is a traced [redis.Conn]. It is returned when dialling with [WithDefaultConnection], or
// when the underlying connection does not implement the interface the other options ask for.
type Conn struct {
	redis.Conn
	*params
}

// ConnWithTimeout is a traced [redis.ConnWithTimeout]. It is returned by default, and when
// dialling with [WithTimeoutConnection]. It also implements [redis.ConnWithContext]; see
// [ConnWithTimeout.DoContext].
type ConnWithTimeout struct {
	redis.ConnWithTimeout
	*params
}

// ConnWithContext is a traced [redis.ConnWithContext]. It is returned when dialling with
// [WithContextConnection]. It also implements [redis.ConnWithTimeout]; see
// [ConnWithContext.DoWithTimeout].
type ConnWithContext struct {
	redis.ConnWithContext
	*params
}

// params contains fields and metadata useful for command tracing
type params struct {
	config  *dialConfig
	network string
	host    string
	port    string
	// spanCfg holds the tags that are constant for every command issued
	// through this connection (component, span kind, db system, service
	// name, analytics rate, and the network/host/port of the dialled
	// address). It is built once per connection (in DialContext/
	// DialURLContext) and merged into each request via WithStartSpanConfig,
	// instead of rebuilding a Tag() closure per tag and re-setting the same
	// three tags via SetTag on every call.
	spanCfg *tracer.StartSpanConfig
}

// newSpanConfig builds the base StartSpanConfig holding the tags that stay
// constant for every command issued through a connection with the given
// dial config and network/host/port, so per-command calls don't need to
// rebuild them.
func newSpanConfig(cfg *dialConfig, network, host, port string) *tracer.StartSpanConfig {
	opts := []tracer.StartSpanOption{
		tracer.SpanType(ext.SpanTypeRedis),
		instrumentation.ServiceNameWithSource(cfg.serviceName, cfg.serviceSource),
		tracer.Tag(ext.Component, componentName),
		tracer.Tag(ext.SpanKind, ext.SpanKindClient),
		tracer.Tag(ext.DBSystem, ext.DBSystemRedis),
		tracer.Tag("out.network", network),
		tracer.Tag(ext.TargetHost, host),
	}
	if port != "" {
		opts = append(opts, tracer.Tag(ext.TargetPort, port))
	}
	if !math.IsNaN(cfg.analyticsRate) {
		opts = append(opts, tracer.Tag(ext.EventSampleRate, cfg.analyticsRate))
	}
	return tracer.NewStartSpanConfig(opts...)
}

// parseOptions parses a set of arbitrary options (which can be of type redis.DialOption
// or the local DialOption) and returns the corresponding redis.DialOption set as well as
// a configured dialConfig.
func parseOptions(options ...interface{}) ([]redis.DialOption, *dialConfig) {
	dialOpts := []redis.DialOption{}
	cfg := new(dialConfig)
	defaults(cfg)
	for _, opt := range options {
		switch o := opt.(type) {
		case redis.DialOption:
			dialOpts = append(dialOpts, o)
		case DialOption:
			o.apply(cfg)
		}
	}
	return dialOpts, cfg
}

func wrapConn(c redis.Conn, p *params) redis.Conn {
	switch p.config.connectionType {
	case connectionTypeWithTimeout:
		if connWithTimeout, ok := c.(redis.ConnWithTimeout); ok {
			return ConnWithTimeout{connWithTimeout, p}
		}
	case connectionTypeWithContext:
		if connWithContext, ok := c.(redis.ConnWithContext); ok {
			return ConnWithContext{connWithContext, p}
		}
	case connectionTypeDefault:
		// Fall through.
	}

	return Conn{c, p}
}

// Dial dials into the network address using [redis.DialContext] and returns a traced [redis.Conn].
// Each option must be either a [redis.DialOption] or a [DialOption].
func Dial(network, address string, options ...interface{}) (redis.Conn, error) {
	return DialContext(context.Background(), network, address, options...)
}

// DialContext dials into the network address using [redis.DialContext] and returns a traced [redis.Conn].
// Each option must be either a [redis.DialOption] or a [DialOption].
func DialContext(ctx context.Context, network, address string, options ...interface{}) (redis.Conn, error) {
	dialOpts, cfg := parseOptions(options...)
	instr.Logger().Debug("contrib/gomodule/redigo: Dialing with context %s %s, %#v", network, address, cfg)
	// Marked so the otelc hook on redis.DialContext leaves this dial alone; see
	// TraceMark. No effect without otelc.
	c, err := redis.DialContext(TraceMark(ctx), network, address, dialOpts...)
	if err != nil {
		return nil, err
	}
	// A unix socket path is the whole host, even when it contains a colon.
	host, port := address, ""
	if network != "unix" && network != "unixpacket" {
		if h, p, err := net.SplitHostPort(address); err == nil {
			host, port = h, p
		}
	}
	p := &params{config: cfg, network: network, host: host, port: port}
	p.spanCfg = newSpanConfig(cfg, network, host, port)
	tc := wrapConn(c, p)
	return tc, nil
}

// DialURL connects to a Redis server at the given URL using the Redis
// URI scheme. URLs should follow the [draft IANA specification] for the
// scheme. The returned [redis.Conn] is traced. Each option must be either a
// [redis.DialOption] or a [DialOption].
//
// [draft IANA specification]: https://www.iana.org/assignments/uri-schemes/prov/redis
func DialURL(rawurl string, options ...interface{}) (redis.Conn, error) {
	return DialURLContext(context.Background(), rawurl, options...)
}

// DialURLContext connects to a Redis server at the given URL using the Redis
// URI scheme. URLs should follow the [draft IANA specification] for the
// scheme. The returned [redis.Conn] is traced. Each option must be either a
// [redis.DialOption] or a [DialOption].
//
// [draft IANA specification]: https://www.iana.org/assignments/uri-schemes/prov/redis
func DialURLContext(ctx context.Context, rawurl string, options ...interface{}) (redis.Conn, error) {
	dialOpts, cfg := parseOptions(options...)
	instr.Logger().Debug("contrib/gomodule/redigo: Dialing %s, %#v", rawurl, cfg)
	u, err := url.Parse(rawurl)
	if err != nil {
		return nil, err
	}
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil {
		host = u.Host
		port = "6379"
	}
	if host == "" {
		host = "localhost"
	}
	network := "tcp"
	// Marked so the otelc hook on redis.DialContext, which DialURLContext
	// calls, leaves this dial alone; see TraceMark. No effect without otelc.
	c, err := redis.DialURLContext(TraceMark(ctx), rawurl, dialOpts...)
	if err != nil {
		return nil, err
	}
	p := &params{config: cfg, network: network, host: host, port: port}
	p.spanCfg = newSpanConfig(cfg, network, host, port)
	tc := wrapConn(c, p)
	return tc, nil
}

// newChildSpan creates a span inheriting from the given context. Every tag it
// sets (component, span kind, db system, service name, analytics rate,
// network/host/port) is constant for the lifetime of the connection, so the
// span starts directly from p.spanCfg with no per-call tag map.
func newChildSpan(ctx context.Context, p *params) *tracer.Span {
	span, _ := tracer.StartSpanFromContext(ctx, p.config.spanName, tracer.WithStartSpanConfig(p.spanCfg))
	return span
}

func withSpan(ctx context.Context, do func(commandName string, args ...interface{}) (interface{}, error), p *params, commandName string, args ...interface{}) (reply interface{}, err error) {
	// When a context exists in the args, it takes precedence over the passed ctx.
	if n := len(args); n > 0 {
		if argCtx, ok := args[n-1].(context.Context); ok {
			ctx = argCtx
			args = args[:n-1]
		}
	}

	span := newChildSpan(ctx, p)
	defer func() {
		span.Finish(tracer.WithError(err))
	}()

	span.SetTag("redis.args_length", strconv.Itoa(len(args)))

	if len(commandName) > 0 {
		span.SetTag(ext.ResourceName, commandName)
	} else {
		// When the command argument to the Do method is "", then the Do method will flush the output buffer
		// See https://pkg.go.dev/github.com/gomodule/redigo/redis#hdr-Pipelining
		span.SetTag(ext.ResourceName, "redigo.Conn.Flush")
	}
	var b bytes.Buffer
	b.WriteString(commandName)
	for _, arg := range args {
		b.WriteString(" ")
		switch arg := arg.(type) {
		case string:
			b.WriteString(arg)
		case int:
			b.WriteString(strconv.Itoa(arg))
		case int32:
			b.WriteString(strconv.FormatInt(int64(arg), 10))
		case int64:
			b.WriteString(strconv.FormatInt(arg, 10))
		case fmt.Stringer:
			b.WriteString(arg.String())
		}
	}
	if !p.config.skipRaw {
		span.SetTag("redis.raw_command", b.String())
	}
	return do(commandName, args...)
}

// Do wraps [redis.Conn.Do]. It sends a command to the Redis server and returns the received reply.
// In the process it emits a span containing key information about the command sent.
// When passed a [context.Context] as the final argument, Do will ensure that any span created
// inherits from this context. The rest of the arguments are passed through to the Redis server unchanged.
func (tc Conn) Do(commandName string, args ...interface{}) (reply interface{}, err error) {
	return withSpan(
		context.Background(),
		tc.Conn.Do,
		tc.params,
		commandName,
		args...,
	)
}

// Do wraps [redis.Conn.Do]. It sends a command to the Redis server and returns the received reply.
// In the process it emits a span containing key information about the command sent.
// When passed a [context.Context] as the final argument, Do will ensure that any span created
// inherits from this context. The rest of the arguments are passed through to the Redis server unchanged.
func (tc ConnWithTimeout) Do(commandName string, args ...interface{}) (reply interface{}, err error) {
	return withSpan(
		context.Background(),
		tc.ConnWithTimeout.Do,
		tc.params,
		commandName,
		args...,
	)
}

// DoWithTimeout wraps [redis.ConnWithTimeout.DoWithTimeout]. It sends a command to the Redis server
// and returns the received reply. In the process it emits a span containing key information about the
// command sent. When passed a [context.Context] as the final argument, DoWithTimeout will ensure that
// any span created inherits from this context. The rest of the arguments are passed through to the
// Redis server unchanged.
func (tc ConnWithTimeout) DoWithTimeout(readTimeout time.Duration, commandName string, args ...interface{}) (reply interface{}, err error) {
	return withSpan(
		context.Background(),
		func(commandName string, args ...interface{}) (interface{}, error) {
			return tc.ConnWithTimeout.DoWithTimeout(readTimeout, commandName, args...)
		},
		tc.params,
		commandName,
		args...,
	)
}

// DoContext behaves like [ConnWithContext.DoContext] when the underlying connection implements
// [redis.ConnWithContext]. This keeps [redis.DoContext] working, including on connections from
// [redis.Pool.GetContext], when they were dialled without [WithContextConnection], which is how
// Orchestrion and otelc dial them. When the underlying connection does not implement [redis.ConnWithContext], DoContext
// returns the same error as [redis.DoContext] and emits no span.
func (tc ConnWithTimeout) DoContext(ctx context.Context, commandName string, args ...any) (reply any, err error) {
	cwc, ok := tc.ConnWithTimeout.(redis.ConnWithContext)
	if !ok {
		return redis.DoContext(tc.ConnWithTimeout, ctx, commandName, args...)
	}
	return ConnWithContext{cwc, tc.params}.DoContext(ctx, commandName, args...)
}

// ReceiveContext calls [redis.ReceiveContext] on the underlying connection. It emits no span.
func (tc ConnWithTimeout) ReceiveContext(ctx context.Context) (reply any, err error) {
	return redis.ReceiveContext(tc.ConnWithTimeout, ctx)
}

// Do wraps [redis.Conn.Do]. It sends a command to the Redis server and returns the received reply.
// In the process it emits a span containing key information about the command sent.
// When passed a [context.Context] as the final argument, Do will ensure that any span created
// inherits from this context. The rest of the arguments are passed through to the Redis server unchanged.
func (tc ConnWithContext) Do(commandName string, args ...interface{}) (reply interface{}, err error) {
	return withSpan(
		context.Background(),
		tc.ConnWithContext.Do,
		tc.params,
		commandName,
		args...,
	)
}

// DoContext wraps [redis.ConnWithContext.DoContext]. It sends a command to the Redis server and
// returns the received reply. In the process it emits a span containing key information about the
// command sent. DoContext will ensure that any span created inherits from ctx, unless a
// [context.Context] is passed as the final argument, in which case that one is used. The rest of the
// arguments are passed through to the Redis server unchanged.
func (tc ConnWithContext) DoContext(ctx context.Context, commandName string, args ...interface{}) (reply interface{}, err error) {
	return withSpan(
		ctx,
		func(commandName string, args ...interface{}) (interface{}, error) {
			return tc.ConnWithContext.DoContext(ctx, commandName, args...)
		},
		tc.params,
		commandName,
		args...,
	)
}

// DoWithTimeout behaves like [ConnWithTimeout.DoWithTimeout] when the underlying connection
// implements [redis.ConnWithTimeout]. This keeps [redis.DoWithTimeout] working on connections dialled
// with [WithContextConnection]. When the underlying connection does not implement
// [redis.ConnWithTimeout], DoWithTimeout returns the same error as [redis.DoWithTimeout] and emits
// no span.
func (tc ConnWithContext) DoWithTimeout(readTimeout time.Duration, commandName string, args ...any) (reply any, err error) {
	cwt, ok := tc.ConnWithContext.(redis.ConnWithTimeout)
	if !ok {
		return redis.DoWithTimeout(tc.ConnWithContext, readTimeout, commandName, args...)
	}
	return ConnWithTimeout{cwt, tc.params}.DoWithTimeout(readTimeout, commandName, args...)
}

// ReceiveWithTimeout calls [redis.ReceiveWithTimeout] on the underlying connection. It emits no span.
func (tc ConnWithContext) ReceiveWithTimeout(timeout time.Duration) (reply any, err error) {
	return redis.ReceiveWithTimeout(tc.ConnWithContext, timeout)
}
