// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package redigo

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils"

	"github.com/gomodule/redigo/redis"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	_, ok := os.LookupEnv("INTEGRATION")
	if !ok {
		fmt.Println("--- SKIP: to enable integration test, set the INTEGRATION environment variable")
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestSkipRaw(t *testing.T) {
	runCmd := func(t *testing.T, opts ...interface{}) *mocktracer.Span {
		mt := mocktracer.Start()
		defer mt.Stop()
		c, err := Dial("tcp", "127.0.0.1:6379", opts...)
		assert.NoError(t, err)
		_, err = c.Do("SET", 1, "truck")
		assert.NoError(t, err)
		spans := mt.FinishedSpans()
		assert.Len(t, spans, 1)
		return spans[0]
	}

	t.Run("true", func(t *testing.T) {
		span := runCmd(t, WithSkipRawCommand(true))
		raw, ok := span.Tags()["redis.raw_command"]
		assert.False(t, ok)
		assert.Empty(t, raw)
	})

	t.Run("env-disabled", func(t *testing.T) {
		t.Setenv("DD_TRACE_REDIS_RAW_COMMAND", "false")
		span := runCmd(t)
		raw, ok := span.Tags()["redis.raw_command"]
		assert.False(t, ok)
		assert.Empty(t, raw)
	})
}

func TestClient(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()

	c, err := Dial("tcp", "127.0.0.1:6379", WithService("my-service"))
	assert.Nil(err)
	c.Do("SET", 1, "truck")

	spans := mt.FinishedSpans()
	assert.Len(spans, 1)

	span := spans[0]
	assert.Equal("redis.command", span.OperationName())
	assert.Equal(ext.SpanTypeRedis, span.Tag(ext.SpanType))
	assert.Equal("my-service", span.Tag(ext.ServiceName))
	assert.Equal("SET", span.Tag(ext.ResourceName))
	assert.Equal("127.0.0.1", span.Tag(ext.TargetHost))
	assert.Equal("6379", span.Tag(ext.TargetPort))
	assert.Equal("SET 1 truck", span.Tag("redis.raw_command"))
	assert.Equal("2", span.Tag("redis.args_length"))
	assert.Equal(ext.SpanKindClient, span.Tag(ext.SpanKind))
	assert.Equal("gomodule/redigo", span.Tag(ext.Component))
	assert.Equal(componentName, span.Integration())
	assert.Equal("redis", span.Tag(ext.DBSystem))
}

func TestCommandError(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()

	c, err := Dial("tcp", "127.0.0.1:6379", WithService("my-service"))
	assert.Nil(err)
	_, err = c.Do("NOT_A_COMMAND", context.Background())
	assert.NotNil(err)

	spans := mt.FinishedSpans()
	assert.Len(spans, 1)
	span := spans[0]

	assert.Equal(err.Error(), span.Tag(ext.ErrorMsg))
	assert.Equal("redis.command", span.OperationName())
	assert.Equal("my-service", span.Tag(ext.ServiceName))
	assert.Equal("NOT_A_COMMAND", span.Tag(ext.ResourceName))
	assert.Equal("127.0.0.1", span.Tag(ext.TargetHost))
	assert.Equal("6379", span.Tag(ext.TargetPort))
	assert.Equal("NOT_A_COMMAND", span.Tag("redis.raw_command"))
	assert.Equal(ext.SpanKindClient, span.Tag(ext.SpanKind))
	assert.Equal("gomodule/redigo", span.Tag(ext.Component))
	assert.Equal(componentName, span.Integration())
	assert.Equal("redis", span.Tag(ext.DBSystem))
}

func TestConnectionError(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()

	_, err := Dial("tcp", "127.0.0.1:1000", WithService("redis-service"))

	assert.NotNil(err)
	assert.Contains(err.Error(), "dial tcp 127.0.0.1:1000")
}

func TestInheritance(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()

	root, ctx := tracer.StartSpanFromContext(context.Background(), "parent.span")
	client, err := Dial("tcp", "127.0.0.1:6379", WithService("redis-service"))
	assert.Nil(err)
	client.Do("SET", "water", "bottle", ctx)
	root.Finish()

	spans := mt.FinishedSpans()
	assert.Len(spans, 2)

	var child, parent *mocktracer.Span
	for _, s := range spans {
		switch s.OperationName() {
		case "redis.command":
			child = s
		case "parent.span":
			parent = s
		}
	}
	assert.NotNil(child)
	assert.NotNil(parent)

	assert.Equal(child.ParentID(), parent.SpanID())
	assert.Equal(child.Tag(ext.TargetHost), "127.0.0.1")
	assert.Equal(child.Tag(ext.TargetPort), "6379")
	assert.Equal(ext.SpanKindClient, child.Tag(ext.SpanKind))
	assert.Equal("gomodule/redigo", child.Tag(ext.Component))
	assert.Equal(componentName, child.Integration())
	assert.Equal("redis", child.Tag(ext.DBSystem))
}

type stringifyTest struct{ A, B int }

func (ts stringifyTest) String() string { return fmt.Sprintf("[%d, %d]", ts.A, ts.B) }

func TestCommandsToSring(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()

	str := stringifyTest{A: 57, B: 8}
	c, err := Dial("tcp", "127.0.0.1:6379", WithService("my-service"))
	assert.Nil(err)
	c.Do("SADD", "testSet", "a", int(0), int32(1), int64(2), str, context.Background())

	spans := mt.FinishedSpans()
	assert.Len(spans, 1)
	span := spans[0]

	assert.Equal("redis.command", span.OperationName())
	assert.Equal("my-service", span.Tag(ext.ServiceName))
	assert.Equal("SADD", span.Tag(ext.ResourceName))
	assert.Equal("127.0.0.1", span.Tag(ext.TargetHost))
	assert.Equal("6379", span.Tag(ext.TargetPort))
	assert.Equal("SADD testSet a 0 1 2 [57, 8]", span.Tag("redis.raw_command"))
	assert.Equal(ext.SpanKindClient, span.Tag(ext.SpanKind))
	assert.Equal("gomodule/redigo", span.Tag(ext.Component))
	assert.Equal(componentName, span.Integration())
	assert.Equal("redis", span.Tag(ext.DBSystem))
}

func TestPool(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()

	pool := &redis.Pool{
		MaxIdle:     2,
		MaxActive:   3,
		IdleTimeout: 23,
		Wait:        true,
		Dial: func() (redis.Conn, error) {
			return Dial("tcp", "127.0.0.1:6379", WithService("my-service"))
		},
	}

	pc := pool.Get()
	pc.Do("SET", " whiskey", " glass", context.Background())

	spans := mt.FinishedSpans()
	assert.Len(spans, 1)
	span := spans[0]
	assert.Equal(span.Tag("out.network"), "tcp")
}

func TestTracingDialUrl(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()

	url := "redis://127.0.0.1:6379"
	client, err := DialURL(url, WithService("redis-service"))
	assert.Nil(err)
	client.Do("SET", "ONE", " TWO", context.Background())

	spans := mt.FinishedSpans()
	assert.True(len(spans) > 0)
}

func TestTracingDialUrlContext(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()

	ctx := context.Background()
	url := "redis://127.0.0.1:6379"
	client, err := DialURLContext(ctx, url, WithService("redis-service"))
	assert.Nil(err)
	client.Do("SET", "ONE", " TWO", context.Background())

	spans := mt.FinishedSpans()
	assert.True(len(spans) > 0)
}

func TestTracingDialContext(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()

	ctx := context.Background()
	client, err := DialContext(ctx, "tcp", "127.0.0.1:6379", WithService("my-service"))
	assert.Nil(err)

	_, _ = client.Do("SET", "ONE", " TWO", ctx)

	spans := mt.FinishedSpans()
	assert.True(len(spans) > 0)
}

func TestDialUnixSocket(t *testing.T) {
	for _, name := range []string{"redis.sock", "redis:6379.sock"} {
		t.Run(name, func(t *testing.T) {
			testDialUnixSocket(t, name)
		})
	}
}

func testDialUnixSocket(t *testing.T, name string) {
	// Unix socket paths are limited to about 100 bytes, which t.TempDir can
	// exceed on some systems, so use a short directory name.
	dir, err := os.MkdirTemp("", "redigo")
	require.NoError(t, err)
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, name)

	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		// Answer a single command, enough for the PING below.
		r := bufio.NewReader(conn)
		for range 3 { // *1, $4, PING
			if _, err := r.ReadString('\n'); err != nil {
				return
			}
		}
		conn.Write([]byte("+PONG\r\n"))
	}()

	mt := mocktracer.Start()
	defer mt.Stop()

	c, err := Dial("unix", sock)
	require.NoError(t, err)
	defer c.Close()

	res, err := c.Do("PING")
	require.NoError(t, err)
	assert.Equal(t, "PONG", res)

	spans := mt.FinishedSpans()
	require.Len(t, spans, 1)
	span := spans[0]
	assert.Equal(t, "unix", span.Tag("out.network"))
	assert.Equal(t, sock, span.Tag(ext.TargetHost))
	assert.Nil(t, span.Tag(ext.TargetPort))
}

func TestAnalyticsSettings(t *testing.T) {
	assertRate := func(t *testing.T, mt mocktracer.Tracer, rate interface{}, opts ...interface{}) {
		c, err := Dial("tcp", "127.0.0.1:6379", opts...)
		assert.Nil(t, err)
		c.Do("SET", 1, "truck")

		spans := mt.FinishedSpans()
		assert.Len(t, spans, 1)

		assert.Equal(t, rate, spans[0].Tag(ext.EventSampleRate))
	}

	t.Run("defaults", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		assertRate(t, mt, nil)
	})

	t.Run("global", func(t *testing.T) {
		t.Skip("global flag disabled")
		mt := mocktracer.Start()
		defer mt.Stop()

		testutils.SetGlobalAnalyticsRate(t, 0.4)

		assertRate(t, mt, 0.4)
	})

	t.Run("enabled", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		assertRate(t, mt, 1.0, WithAnalytics(true))
	})

	t.Run("disabled", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		assertRate(t, mt, nil, WithAnalytics(false))
	})

	t.Run("override", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		testutils.SetGlobalAnalyticsRate(t, 0.4)

		assertRate(t, mt, 0.23, WithAnalyticsRate(0.23))
	})

	t.Run("out of bounds", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		testutils.SetGlobalAnalyticsRate(t, 0.4)

		assertRate(t, mt, nil, WithAnalyticsRate(1.23))
	})
}

func TestDoWithTimeout(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()

	url := "redis://127.0.0.1:6379"
	client, err := DialURL(url, WithService("redis-service"), WithTimeoutConnection())
	assert.Nil(err)
	_, err = redis.DoWithTimeout(client, time.Second, "SET", "ONE", " TWO")
	assert.NoError(err)

	spans := mt.FinishedSpans()
	assert.True(len(spans) > 0)
}

func TestDo(t *testing.T) {

	t.Run("do", func(t *testing.T) {
		assert := assert.New(t)
		mt := mocktracer.Start()
		defer mt.Stop()

		client, err := Dial("tcp", "127.0.0.1:6379", WithService("my-service"), WithContextConnection())
		assert.Nil(err)
		_, err = client.Do("SET", "ONE", " TWO")
		assert.NoError(err)

		spans := mt.FinishedSpans()
		assert.True(len(spans) > 0)
	})

	t.Run("do", func(t *testing.T) {
		assert := assert.New(t)
		mt := mocktracer.Start()
		defer mt.Stop()

		client, err := Dial("tcp", "127.0.0.1:6379", WithService("my-service"), WithDefaultConnection())
		assert.Nil(err)
		_, err = client.Do("SET", "ONE", " TWO")
		assert.NoError(err)

		spans := mt.FinishedSpans()
		assert.True(len(spans) > 0)
	})
}

func TestDoContext(t *testing.T) {

	t.Run("do context", func(t *testing.T) {
		assert := assert.New(t)
		mt := mocktracer.Start()
		defer mt.Stop()

		client, err := Dial("tcp", "127.0.0.1:6379", WithService("my-service"), WithContextConnection())
		assert.Nil(err)
		_, err = redis.DoContext(client, context.Background(), "SET", "ONE", " TWO")
		assert.NoError(err)

		spans := mt.FinishedSpans()
		assert.True(len(spans) > 0)
	})

	t.Run("do context with parent", func(t *testing.T) {
		assert := assert.New(t)
		const parentSpanID = uint64(1)

		mt := mocktracer.Start()
		defer mt.Stop()

		span, ctx := tracer.StartSpanFromContext(context.Background(), "test", tracer.WithSpanID(parentSpanID))
		defer span.Finish()

		client, err := Dial("tcp", "127.0.0.1:6379", WithService("my-service"), WithContextConnection())
		assert.Nil(err)
		_, err = redis.DoContext(client, ctx, "SET", "ONE", " TWO")
		assert.NoError(err)

		spans := mt.FinishedSpans()
		if assert.True(len(spans) > 0) {
			assert.Equal(parentSpanID, spans[0].ParentID())
		}
	})

	t.Run("do context with timeout", func(t *testing.T) {
		assert := assert.New(t)
		mt := mocktracer.Start()
		defer mt.Stop()

		url := "redis://127.0.0.1:6379"
		client, err := DialURL(url, WithService("redis-service"), WithContextConnection())
		assert.Nil(err)

		ctx, cancel := context.WithTimeout(context.Background(), time.Second*5)
		defer cancel()

		// No cmd will trigger flush.
		_, err = redis.DoContext(client, ctx, "", "ONE", " TWO")
		assert.NoError(err)

		spans := mt.FinishedSpans()
		assert.True(len(spans) > 0)
	})

	t.Run("do context with timeout - canceled", func(t *testing.T) {
		assert := assert.New(t)
		mt := mocktracer.Start()
		defer mt.Stop()

		client, err := DialContext(context.Background(), "tcp", "127.0.0.1:6379", WithService("my-service"), WithContextConnection())
		assert.Nil(err)

		ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
		cancel()

		_, err = redis.DoContext(client, ctx, "SET", "ONE", " TWO")
		assert.Equal(context.Canceled, err)

		spans := mt.FinishedSpans()
		assert.True(len(spans) > 0)
	})

	t.Run("do context with timeout - deadline exceeded", func(t *testing.T) {
		assert := assert.New(t)
		mt := mocktracer.Start()
		defer mt.Stop()

		client, err := DialContext(context.Background(), "tcp", "127.0.0.1:6379", WithService("my-service"), WithContextConnection())
		assert.Nil(err)

		ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
		defer cancel()

		_, err = redis.DoContext(client, ctx, "SET", "ONE", " TWO")
		assert.Equal(context.DeadlineExceeded, err)

		spans := mt.FinishedSpans()
		assert.True(len(spans) > 0)
	})
}

// TestPoolDoContextDefaultConnection reproduces dialling through a redis.Pool
// with the default options, as Orchestrion and otelc do, and then using
// redis.DoContext.
func TestPoolDoContextDefaultConnection(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	pool := &redis.Pool{
		DialContext: func(ctx context.Context) (redis.Conn, error) {
			return DialContext(ctx, "tcp", "127.0.0.1:6379", WithService("my-service"))
		},
	}
	defer pool.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := pool.GetContext(ctx)
	require.NoError(t, err)
	defer conn.Close()

	_, err = redis.DoContext(conn, ctx, "SET", "ONE", "TWO")
	require.NoError(t, err)
	rctx, rcancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer rcancel()
	_, err = redis.ReceiveContext(conn, rctx)
	assert.Error(t, err) // Nothing pending; this only checks the call is forwarded.

	spans := mt.FinishedSpans()
	require.Len(t, spans, 1)
	assert.Equal(t, "SET", spans[0].Tag(ext.ResourceName))
}

func TestCrossConnectionTypes(t *testing.T) {
	t.Run("timeout connection supports DoContext", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		client, err := Dial("tcp", "127.0.0.1:6379", WithService("my-service"), WithTimeoutConnection())
		require.NoError(t, err)
		defer client.Close()
		require.IsType(t, ConnWithTimeout{}, client)

		root, ctx := tracer.StartSpanFromContext(context.Background(), "parent")
		_, err = redis.DoContext(client, ctx, "SET", "ONE", "TWO")
		require.NoError(t, err)
		root.Finish()

		spans := mt.FinishedSpans()
		require.Len(t, spans, 2)
		assert.Equal(t, "SET", spans[0].Tag(ext.ResourceName))
		assert.Equal(t, spans[1].SpanID(), spans[0].ParentID())
	})

	t.Run("context connection supports DoWithTimeout", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		client, err := Dial("tcp", "127.0.0.1:6379", WithService("my-service"), WithContextConnection())
		require.NoError(t, err)
		defer client.Close()
		require.IsType(t, ConnWithContext{}, client)

		_, err = redis.DoWithTimeout(client, time.Second, "SET", "ONE", "TWO")
		require.NoError(t, err)
		_, err = redis.ReceiveWithTimeout(client, 10*time.Millisecond)
		assert.Error(t, err) // Nothing pending; this only checks the call is forwarded.

		spans := mt.FinishedSpans()
		require.Len(t, spans, 1)
		assert.Equal(t, "SET", spans[0].Tag(ext.ResourceName))
	})

	t.Run("unsupported underlying connection", func(t *testing.T) {
		p := &params{config: &dialConfig{}}
		_, err := redis.DoContext(ConnWithTimeout{timeoutOnlyConn{}, p}, context.Background(), "GET", "k")
		assert.ErrorContains(t, err, "does not support ConnWithContext")
		_, err = redis.DoWithTimeout(ConnWithContext{contextOnlyConn{}, p}, time.Second, "GET", "k")
		assert.ErrorContains(t, err, "does not support ConnWithTimeout")
	})
}

type stubConn struct{}

func (stubConn) Close() error                   { return nil }
func (stubConn) Err() error                     { return nil }
func (stubConn) Do(string, ...any) (any, error) { return nil, nil }
func (stubConn) Send(string, ...any) error      { return nil }
func (stubConn) Flush() error                   { return nil }
func (stubConn) Receive() (any, error)          { return nil, nil }

type timeoutOnlyConn struct{ stubConn }

func (timeoutOnlyConn) DoWithTimeout(time.Duration, string, ...any) (any, error) {
	return nil, nil
}
func (timeoutOnlyConn) ReceiveWithTimeout(time.Duration) (any, error) { return nil, nil }

type contextOnlyConn struct{ stubConn }

func (contextOnlyConn) DoContext(context.Context, string, ...any) (any, error) {
	return nil, nil
}
func (contextOnlyConn) ReceiveContext(context.Context) (any, error) { return nil, nil }

func TestDialURLError(t *testing.T) {
	// Nothing listens here once the listener is closed.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	unreachable := "redis://" + listener.Addr().String()
	require.NoError(t, listener.Close())

	for name, url := range map[string]string{
		"unreachable": unreachable,
		"bad-url":     "redis://%",
		"bad-scheme":  "http://127.0.0.1",
	} {
		for _, opt := range []DialOption{WithTimeoutConnection(), WithContextConnection(), WithDefaultConnection()} {
			t.Run(name, func(t *testing.T) {
				conn, err := DialURL(url, opt)
				assert.Error(t, err)
				assert.Nil(t, conn)
			})
		}
	}
}
