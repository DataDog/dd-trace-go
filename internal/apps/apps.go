// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023 Datadog, Inc.

package apps

import (
	"context"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"time"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/env"
	"github.com/DataDog/dd-trace-go/v2/profiler"
)

// Config is the configuration for a test app used by RunHTTP.
type Config struct {
	// DisableExecutionTracing disables execution tracing for the test app. By
	// default we configure non-stop execution tracing for the test apps unless
	// a DD_PROFILING_EXECUTION_TRACE_PERIOD env is set or this option is true.
	DisableExecutionTracing bool

	httpAddr net.Addr
}

func (c *Config) RunHTTP(handler func() http.Handler) {
	var (
		httpF   = flag.String("http", "localhost:8080", "HTTP addr to listen on.")
		periodF = flag.Duration("period", 60*time.Second, "Profiling period.")
	)
	flag.Parse()

	if v := env.Get("DD_PROFILING_EXECUTION_TRACE_PERIOD"); v == "" && !c.DisableExecutionTracing {
		os.Setenv("DD_PROFILING_EXECUTION_TRACE_PERIOD", "1s")
	}

	if v := env.Get("DD_RUNTIME_METRICS_V2_ENABLED"); v == "" {
		os.Setenv("DD_RUNTIME_METRICS_V2_ENABLED", "true")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	tracer.Start(tracer.WithRuntimeMetrics())
	defer tracer.Stop()

	if err := profiler.Start(
		profiler.WithPeriod(*periodF),
		profiler.WithProfileTypes(
			profiler.CPUProfile,
			profiler.HeapProfile,
			profiler.BlockProfile,
			profiler.MutexProfile,
			profiler.GoroutineProfile,
		),
	); err != nil {
		log.Fatalf("failed to start profiler: %s", err.Error())
	}
	defer profiler.Stop()

	l, err := net.Listen("tcp", *httpF)
	if err != nil {
		log.Fatalf("failed to listen: %s", err.Error())
	}
	defer l.Close()
	c.httpAddr = l.Addr()
	log.Printf("Listening on: http://%s", *httpF)
	// handler is a func, because if we create a traced handler before starting
	// the tracer, the service name will default to http.router.
	server := http.Server{Handler: handler()}
	go server.Serve(l)

	<-ctx.Done()
	log.Printf("Received interrupt, shutting down")
}

func (c Config) HTTPAddr() net.Addr {
	return c.httpAddr
}
