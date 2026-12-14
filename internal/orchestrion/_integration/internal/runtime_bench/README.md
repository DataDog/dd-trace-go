# Runtime Parity Benchmarks

This directory holds self-contained runtime benchmarks comparing plain Go builds,
Orchestrion builds, and `otelc` builds across representative instrumentation paths.

All packages use the `runtimebench` build tag so they do not run as part of normal
integration test suites while remaining checked by `golangci-lint` (configured in
`internal/orchestrion/_integration/.golangci.yml`).

## Packages

- `dbmsg`: `database/sql`, `redigo`, `go-redis/v9`, `kafka-go`, and `grpc`.
- `ddspan`: `//dd:span` directive overhead.
- `httpbench`: `net/http` server and client, `gorilla/mux`, `julienschmidt/httprouter`,
  `gin`, `chi/v5`, `echo/v4`, `fasthttp`, and AppSec-enabled variants.
- `logcore`: `zap`, `log/slog`, `zerolog`, `logrus`, and `os.Open`.
- `otelbridge`: OpenTelemetry tracer bridge (`DD_TRACE_OTEL_ENABLED=true`).

## Running

From `internal/orchestrion/_integration`:

```bash
# Verify instrumentation tests (plain build)
go test -race -tags=runtimebench ./internal/runtime_bench/...

# Verify instrumentation tests under Orchestrion (asserts spans automatically)
orchestrion go test -race -tags=runtimebench ./internal/runtime_bench/...

# Run benchmarks
go test -tags=runtimebench -run='^$' -bench=. -benchmem -count=5 ./internal/runtime_bench/...
```

`TestVerifyInstrumented` automatically asserts span emission and log correlation
when built with Orchestrion or `otelc`, or when `TEST_EXPECT_SPANS=1` is set.
