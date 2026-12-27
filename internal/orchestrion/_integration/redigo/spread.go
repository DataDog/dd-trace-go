// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux || !githubci

package redigo

import (
	"bufio"
	"context"
	"net"
	"testing"

	"github.com/gomodule/redigo/redis"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

// TestCaseSpread checks calls that spread their dial options. It needs no
// container: a local listener answers the PING that each connection sends.
type TestCaseSpread struct {
	addr string
}

type dialConfig struct {
	network string
	addr    string
	options []redis.DialOption
}

// The parameter is named opts on purpose: the woven call must still resolve it.
func dialWithConfig(opts dialConfig) (redis.Conn, error) {
	return redis.Dial(opts.network, opts.addr, opts.options...)
}

// The parameters are named after predeclared identifiers and a package on
// purpose, see dialWithConfig.
func dialWithShadowedNames(append int, string bool, context []byte, addr dialConfig) (redis.Conn, error) {
	return redis.Dial(addr.network, addr.addr)
}

// The parameter is named len on purpose, see dialWithConfig.
func dialContextWithShadowedLen(ctx context.Context, len string, options []redis.DialOption) (redis.Conn, error) {
	return redis.DialContext(ctx, "tcp", len, options...)
}

func (tc *TestCaseSpread) Setup(_ context.Context, t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, listener.Close()) })
	tc.addr = listener.Addr().String()

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go answerPing(conn)
		}
	}()
}

// answerPing reads one PING, sent as the three lines "*1", "$4" and "PING".
func answerPing(conn net.Conn) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	for range 3 {
		if _, err := reader.ReadString('\n'); err != nil {
			return
		}
	}
	_, _ = conn.Write([]byte("+PONG\r\n"))
}

func (tc *TestCaseSpread) Run(ctx context.Context, t *testing.T) {
	span, ctx := tracer.StartSpanFromContext(ctx, "test.root")
	defer span.Finish()

	var evaluated []string
	arg := func(name, value string) string {
		evaluated = append(evaluated, name)
		return value
	}
	options := func() []redis.DialOption {
		evaluated = append(evaluated, "options")
		return []redis.DialOption{redis.DialDatabase(0)}
	}

	ping := func(conn redis.Conn, err error) {
		require.NoError(t, err)
		defer func() { assert.NoError(t, conn.Close()) }()
		_, err = redis.DoContext(conn, ctx, "PING")
		require.NoError(t, err)
	}

	ping(dialWithConfig(dialConfig{network: "tcp", addr: tc.addr}))
	ping(dialContextWithShadowedLen(ctx, tc.addr, nil))
	ping(dialWithShadowedNames(0, false, nil, dialConfig{network: "tcp", addr: tc.addr}))

	// Arguments are evaluated left to right, as in the call that was written.
	ping(redis.Dial(arg("network", "tcp"), arg("address", tc.addr), options()...))
	assert.Equal(t, []string{"network", "address", "options"}, evaluated)

	evaluated = nil
	ping(redis.DialURL(arg("url", "redis://"+tc.addr), options()...))
	assert.Equal(t, []string{"url", "options"}, evaluated)
}

func (*TestCaseSpread) ExpectedSpanCount() int {
	// test.root and one PING per connection.
	return 6
}

func (*TestCaseSpread) ExpectedTraces() trace.Traces {
	ping := func() *trace.Trace {
		return &trace.Trace{
			Tags: map[string]any{"name": "redis.command", "resource": "PING"},
			Meta: map[string]string{"component": "gomodule/redigo"},
		}
	}
	return trace.Traces{
		{
			Tags:     map[string]any{"name": "test.root"},
			Children: trace.Traces{ping(), ping(), ping(), ping(), ping()},
		},
	}
}
