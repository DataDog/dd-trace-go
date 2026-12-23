// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build runtimebench

package dbmsg

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"net"
	"os"
	"strconv"
	"sync"
	"testing"

	"github.com/DataDog/orchestrion/runtime/built"
	redigo "github.com/gomodule/redigo/redis"
	goredis "github.com/redis/go-redis/v9"
	"github.com/segmentio/kafka-go"
	"github.com/segmentio/kafka-go/protocol/metadata"
	"github.com/segmentio/kafka-go/protocol/produce"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	pb "google.golang.org/grpc/examples/helloworld/helloworld"
	"google.golang.org/grpc/test/bufconn"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils"
	"github.com/DataDog/dd-trace-go/v2/internal/otelc"
)

func startBenchTracer(b *testing.B) {
	b.Helper()
	b.Setenv("DD_INSTRUMENTATION_TELEMETRY_ENABLED", "false")
	b.Setenv("DD_RUNTIME_METRICS_V2_ENABLED", "false")
	if err := tracer.Start(
		tracer.WithTestDefaults(nil),
		tracer.WithLogger(testutils.DiscardLogger()),
		tracer.WithLogStartup(false),
		tracer.WithAppSecEnabled(false),
	); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(tracer.Stop)
}

type noopDriver struct{}
type noopConn struct{}
type noopRows struct{ done bool }

func (noopDriver) Open(string) (driver.Conn, error) { return &noopConn{}, nil }
func (c *noopConn) Prepare(string) (driver.Stmt, error) {
	return nil, driver.ErrSkip
}
func (c *noopConn) Close() error              { return nil }
func (c *noopConn) Begin() (driver.Tx, error) { return nil, driver.ErrSkip }
func (c *noopConn) QueryContext(_ context.Context, _ string, _ []driver.NamedValue) (driver.Rows, error) {
	return &noopRows{}, nil
}
func (r *noopRows) Columns() []string { return []string{"id"} }
func (r *noopRows) Close() error      { return nil }
func (r *noopRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = int64(1)
	return nil
}

func init() {
	sql.Register("noopbench", noopDriver{})
}

var (
	respHelloErr = []byte("-ERR unknown command 'HELLO'\r\n")
	respPong     = []byte("+PONG\r\n")
	respOK       = []byte("+OK\r\n")
)

func serveFakeRedisConn(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	var scratch []byte
	var cmdBuf [16]byte
	for {
		line, err := br.ReadSlice('\n')
		if err != nil {
			return
		}
		if len(line) > 0 && line[0] == '*' {
			n, err := strconv.Atoi(string(bytes.TrimSpace(line[1:])))
			if err != nil || n < 0 {
				return
			}
			cmdLen := 0
			for i := range n {
				bulkHdr, err := br.ReadSlice('\n')
				if err != nil || len(bulkHdr) == 0 || bulkHdr[0] != '$' {
					return
				}
				sz, err := strconv.Atoi(string(bytes.TrimSpace(bulkHdr[1:])))
				if err != nil || sz < 0 {
					return
				}
				need := sz + 2
				if cap(scratch) < need {
					scratch = make([]byte, need)
				}
				buf := scratch[:need]
				if _, err := io.ReadFull(br, buf); err != nil {
					return
				}
				if i == 0 && sz <= len(cmdBuf) {
					cmdLen = sz
					for j := range sz {
						b := buf[j]
						if b >= 'a' && b <= 'z' {
							b -= 'a' - 'A'
						}
						cmdBuf[j] = b
					}
				}
			}
			var resp []byte
			switch string(cmdBuf[:cmdLen]) {
			case "HELLO":
				resp = respHelloErr
			case "PING":
				resp = respPong
			default:
				resp = respOK
			}
			if _, err := c.Write(resp); err != nil {
				return
			}
		} else {
			if _, err := c.Write(respOK); err != nil {
				return
			}
		}
	}
}

func startFakeRedisOn(ln net.Listener) func() {
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Go(func() {
				serveFakeRedisConn(conn)
			})
		}
	})
	return func() {
		_ = ln.Close()
		wg.Wait()
	}
}

func startFakeRedis(tb testing.TB) (string, func()) {
	tb.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	return ln.Addr().String(), startFakeRedisOn(ln)
}

func startFakeRedisBufconn(tb testing.TB) (*bufconn.Listener, func()) {
	tb.Helper()
	lis := bufconn.Listen(1 << 20)
	return lis, startFakeRedisOn(lis)
}

type noopKafkaTransport struct{}

func (noopKafkaTransport) RoundTrip(_ context.Context, _ net.Addr, req kafka.Request) (kafka.Response, error) {
	switch req.(type) {
	case *metadata.Request:
		return &metadata.Response{
			Brokers: []metadata.ResponseBroker{{NodeID: 1, Host: "127.0.0.1", Port: 9092}},
			Topics: []metadata.ResponseTopic{{
				Name: "bench-topic",
				Partitions: []metadata.ResponsePartition{{
					PartitionIndex: 0,
					LeaderID:       1,
				}},
			}},
		}, nil
	case *produce.Request:
		return &produce.Response{
			Topics: []produce.ResponseTopic{{
				Topic: "bench-topic",
				Partitions: []produce.ResponsePartition{{
					Partition:  0,
					BaseOffset: 1,
				}},
			}},
		}, nil
	default:
		return nil, nil
	}
}

type greeterSrv struct {
	pb.UnimplementedGreeterServer
}

func (greeterSrv) SayHello(_ context.Context, req *pb.HelloRequest) (*pb.HelloReply, error) {
	return &pb.HelloReply{Message: "hi " + req.GetName()}, nil
}

func setupGRPC(tb testing.TB) pb.GreeterClient {
	tb.Helper()
	lis := bufconn.Listen(1 << 20)
	s := grpc.NewServer()
	pb.RegisterGreeterServer(s, greeterSrv{})
	go func() { _ = s.Serve(lis) }()
	tb.Cleanup(func() {
		s.Stop()
		_ = lis.Close()
	})
	conn, err := grpc.NewClient(
		"passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = conn.Close() })
	return pb.NewGreeterClient(conn)
}

func TestVerifyInstrumented(t *testing.T) {
	expect := built.WithOrchestrion || otelc.Enabled() || os.Getenv("TEST_EXPECT_SPANS") == "1"
	mt := mocktracer.Start()
	defer mt.Stop()

	check := func(name string, fn func(t *testing.T)) {
		t.Run(name, func(t *testing.T) {
			mt.Reset()
			fn(t)
			spans := mt.FinishedSpans()
			ops := make([]string, len(spans))
			for i, s := range spans {
				ops[i] = s.OperationName()
			}
			t.Logf("%s: %d spans %v", name, len(spans), ops)
			if expect && len(spans) == 0 {
				t.Fatalf("%s: expected >=1 span, got 0", name)
			}
		})
	}

	check("DatabaseSQL", func(t *testing.T) {
		db, err := sql.Open("noopbench", "dsn")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		rows, err := db.QueryContext(t.Context(), "SELECT 1")
		if err != nil {
			t.Fatal(err)
		}
		rows.Close()
	})

	check("Redigo", func(t *testing.T) {
		addr, cleanup := startFakeRedis(t)
		defer cleanup()
		c, err := redigo.DialContext(t.Context(), "tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if _, err := c.Do("GET", "k"); err != nil {
			t.Fatal(err)
		}
	})

	check("KafkaGoWriter", func(t *testing.T) {
		w := &kafka.Writer{
			Addr:      kafka.TCP("127.0.0.1:9092"),
			Topic:     "bench-topic",
			BatchSize: 1,
			Transport: noopKafkaTransport{},
		}
		defer w.Close()
		if err := w.WriteMessages(t.Context(), kafka.Message{Key: []byte("k"), Value: []byte("v")}); err != nil {
			t.Fatal(err)
		}
	})

	check("GoRedisV9Control", func(t *testing.T) {
		addr, cleanup := startFakeRedis(t)
		defer cleanup()
		cl := goredis.NewClient(&goredis.Options{Addr: addr})
		defer cl.Close()
		if err := cl.Set(t.Context(), "k", "v", 0).Err(); err != nil {
			t.Fatal(err)
		}
	})

	check("GoRedisV9RingCustomNewClient", func(t *testing.T) {
		addr, cleanup := startFakeRedis(t)
		defer cleanup()
		cl := goredis.NewRing(&goredis.RingOptions{
			Addrs: map[string]string{"node": addr},
			NewClient: func(opt *goredis.Options) *goredis.Client {
				return goredis.NewClient(opt)
			},
		})
		defer cl.Close()
		if err := cl.Ping(t.Context()).Err(); err != nil {
			t.Fatal(err)
		}
		mt.Reset()
		if err := cl.Set(t.Context(), "k", "v", 0).Err(); err != nil {
			t.Fatal(err)
		}
		var cmdSpans int
		for _, s := range mt.FinishedSpans() {
			if s.OperationName() == "redis.command" {
				cmdSpans++
			}
		}
		if expect && cmdSpans != 1 {
			t.Fatalf("expected 1 redis.command span, got %d", cmdSpans)
		}
	})

	check("GRPCControl", func(t *testing.T) {
		cl := setupGRPC(t)
		if _, err := cl.SayHello(t.Context(), &pb.HelloRequest{Name: "bench"}); err != nil {
			t.Fatal(err)
		}
		if expect {
			ops := make(map[string]bool)
			for _, s := range mt.FinishedSpans() {
				ops[s.OperationName()] = true
			}
			if !ops["grpc.client"] || !ops["grpc.server"] {
				t.Fatalf("expected both grpc.client and grpc.server spans, got ops=%v", ops)
			}
		}
	})
}

func BenchmarkDatabaseSQLOpen(b *testing.B) {
	startBenchTracer(b)
	b.ReportAllocs()
	for b.Loop() {
		db, err := sql.Open("noopbench", "dsn")
		if err != nil {
			b.Fatal(err)
		}
		_ = db.Close()
	}
}

func BenchmarkDatabaseSQLQuery(b *testing.B) {
	startBenchTracer(b)
	db, err := sql.Open("noopbench", "dsn")
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		rows, err := db.QueryContext(ctx, "SELECT 1")
		if err != nil {
			b.Fatal(err)
		}
		_ = rows.Close()
	}
}

func BenchmarkRedigoDial(b *testing.B) {
	startBenchTracer(b)
	lis, cleanup := startFakeRedisBufconn(b)
	defer cleanup()
	ctx := context.Background()
	dialOpt := redigo.DialNetDial(func(string, string) (net.Conn, error) { return lis.Dial() })
	b.ReportAllocs()
	for b.Loop() {
		c, err := redigo.DialContext(ctx, "tcp", "bufnet", dialOpt)
		if err != nil {
			b.Fatal(err)
		}
		_ = c.Close()
	}
}

func BenchmarkRedigoDo(b *testing.B) {
	startBenchTracer(b)
	addr, cleanup := startFakeRedis(b)
	defer cleanup()
	c, err := redigo.DialContext(context.Background(), "tcp", addr)
	if err != nil {
		b.Fatal(err)
	}
	defer c.Close()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := c.Do("GET", "k"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkKafkaGoWriteMessages(b *testing.B) {
	startBenchTracer(b)
	w := &kafka.Writer{
		Addr:      kafka.TCP("127.0.0.1:9092"),
		Topic:     "bench-topic",
		BatchSize: 1,
		Transport: noopKafkaTransport{},
	}
	defer w.Close()
	ctx := context.Background()
	if err := w.WriteMessages(ctx, kafka.Message{Key: []byte("k"), Value: []byte("v")}); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if err := w.WriteMessages(ctx, kafka.Message{Key: []byte("k"), Value: []byte("v")}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkGoRedisV9Control(b *testing.B) {
	startBenchTracer(b)
	addr, cleanup := startFakeRedis(b)
	defer cleanup()
	cl := goredis.NewClient(&goredis.Options{Addr: addr, PoolSize: 1})
	defer cl.Close()
	ctx := context.Background()
	if err := cl.Set(ctx, "k", "v", 0).Err(); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if err := cl.Set(ctx, "k", "v", 0).Err(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkGRPCControl(b *testing.B) {
	startBenchTracer(b)
	cl := setupGRPC(b)
	ctx := context.Background()
	req := &pb.HelloRequest{Name: "bench"}
	if _, err := cl.SayHello(ctx, req); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := cl.SayHello(ctx, req); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkGoRedisV9RingCustomNewClient(b *testing.B) {
	startBenchTracer(b)
	addr, cleanup := startFakeRedis(b)
	defer cleanup()
	cl := goredis.NewRing(&goredis.RingOptions{
		Addrs: map[string]string{"node": addr},
		NewClient: func(opt *goredis.Options) *goredis.Client {
			return goredis.NewClient(opt)
		},
	})
	defer cl.Close()
	ctx := b.Context()
	if err := cl.Set(ctx, "k", "v", 0).Err(); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if err := cl.Set(ctx, "k", "v", 0).Err(); err != nil {
			b.Fatal(err)
		}
	}
}
