// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//generator:ignore-build-constraint
//go:build linux || !githubci

package crashtracker

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/maintest"
	"github.com/DataDog/dd-trace-go/v2/internal/otelc"
)

// TestOtelcCrashtrackerMainInjection checks the otelc rule in
// crashtracker/otelc.yaml on a real package main, which go test never builds.
// The victim does not import crashtracker, so a report arrives only if otelc
// injected the Start call. The plain build is the control.
func TestOtelcCrashtrackerMainInjection(t *testing.T) {
	requireOtelcBuild(t)

	workDir := t.TempDir()
	// Point go build at a fresh GOCACHE inside workDir so a warm shared cache
	// cannot skip compiling package main. When package main is served from the
	// cache, otelc toolexec does not run for it and the debug main.go file
	// read below is never written.
	freshCache := filepath.Join(workDir, ".otelc-build", "gocache")
	injectedBinary := otelcBuild(t, workDir, "./crashtracker/victim", "GOCACHE="+freshCache)

	t.Run("start runs before the tracer start", func(t *testing.T) {
		stmts := wovenMainStatements(t, filepath.Join(workDir, ".otelc-build", "debug", "main", "main.go"))
		if len(stmts) < 2 {
			t.Fatalf("woven main() has %d statements, want at least 2:\n%s", len(stmts), strings.Join(stmts, "\n"))
		}
		if !strings.Contains(stmts[0], "crashtracker.Start()") {
			t.Errorf("main()'s first statement is not crashtracker.Start(); got:\n%s", stmts[0])
		}
		if !strings.Contains(stmts[1], "tracer.Start()") {
			t.Errorf("main()'s second statement is not tracer.Start(); got:\n%s", stmts[1])
		}
	})

	received := make(chan []byte, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isCrashtrackerRequest(r) {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		body := decompressGzipBody(t, r)
		select {
		case received <- body:
		default:
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	t.Run("otelc build sends a report", func(t *testing.T) {
		out := runVictim(t, injectedBinary, srv.URL)
		select {
		case body := <-received:
			assertOtelcCrashReport(t, body)
		case <-time.After(15 * time.Second):
			t.Fatalf("timed out waiting for crash report from otelc-built victim\nvictim output:\n%s", out)
		}
		// A retried upload must not reach the plain build's check.
		select {
		case <-received:
		default:
		}
	})

	t.Run("plain build sends no report", func(t *testing.T) {
		plainBinary := maintest.Build(t, "./crashtracker/victim", false)
		runVictim(t, plainBinary, srv.URL)
		select {
		case body := <-received:
			t.Fatalf("plain victim posted crash report without otelc injection: %s", body)
		case <-time.After(3 * time.Second):
		}
	})
}

// TestOtelcCrashtrackerSupervisorDoesNotStartTracer builds idlevictim with
// otelc and counts the processes that start the tracer and the profiler. The
// tracer start rule injects its start into main, so it runs only if
// crashtracker.Start returns, which happens in the application and never in
// the supervisor.
func TestOtelcCrashtrackerSupervisorDoesNotStartTracer(t *testing.T) {
	requireOtelcBuild(t)

	binary := otelcBuild(t, t.TempDir(), "./crashtracker/idlevictim")

	var (
		mu       sync.Mutex
		started  = map[string]telemetryRequest{} // by runtime ID
		requests []string
	)
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer w.WriteHeader(http.StatusOK)
		mu.Lock()
		defer mu.Unlock()
		requests = append(requests, r.Method+" "+r.URL.Path)
		if !strings.HasSuffix(r.URL.Path, "/apmtelemetry") {
			return
		}
		var body io.Reader = r.Body
		if r.Header.Get("Content-Encoding") == "gzip" {
			gz, err := gzip.NewReader(r.Body)
			if err != nil {
				return
			}
			defer gz.Close()
			body = gz
		}
		var req telemetryRequest
		if err := json.NewDecoder(body).Decode(&req); err != nil {
			return
		}
		if req.RequestType == "app-started" {
			started[req.RuntimeID] = req
		}
	}))
	defer agent.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary) //nolint:gosec
	cmd.Env = append(filterInjectionEnv(os.Environ()),
		"DD_TRACE_AGENT_URL="+agent.URL,
		"DD_CRASHTRACKING_ENABLED=true",
		"DD_PROFILING_ENABLED=true",
		"DD_REMOTE_CONFIGURATION_ENABLED=false",
		"DD_SERVICE=crashtracker-supervisor-start-count",
	)
	out, err := runCrashtrackerCombinedOutput(t, cmd)
	if ctx.Err() == context.DeadlineExceeded {
		t.Fatalf("run idlevictim: timeout\n%s", out)
	}
	if execErr, ok := errors.AsType[*exec.Error](err); ok {
		t.Fatalf("run idlevictim: %v", execErr)
	}
	if err != nil {
		t.Fatalf("run idlevictim: %v\n%s", err, out)
	}

	victimPIDs := idleVictimPIDPattern.FindAllStringSubmatch(string(out), -1)
	if len(victimPIDs) != 1 {
		t.Fatalf("got %d idlevictim PID lines, want 1 (the application)\n%s", len(victimPIDs), out)
	}
	applicationPID := victimPIDs[0][1]

	// The profiler starts only when profiler rules are in the build, so this
	// accepts zero processes and rejects the supervisor.
	// TODO: expect exactly one process once profiler/otelc.yaml is on main.
	profilerPIDs := profilerStartedPattern.FindAllStringSubmatch(string(out), -1)
	if len(profilerPIDs) > 1 {
		t.Errorf("the profiler started in %d processes, want at most 1 (the application)\n%s", len(profilerPIDs), out)
	} else if len(profilerPIDs) == 1 && profilerPIDs[0][1] != applicationPID {
		t.Errorf("the profiler started in process %s, want the application, process %s", profilerPIDs[0][1], applicationPID)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(started) != 1 {
		t.Errorf("the tracer started in %d processes, want 1 (the application); app-started runtime IDs: %v\nagent requests: %v", len(started), runtimeIDs(started), requests)
	}
	for id, req := range started {
		if !req.Payload.Products["tracers"].Enabled {
			t.Errorf("app-started of runtime %s does not report the tracer as enabled: %+v", id, req.Payload.Products)
		}
	}
}

// requireOtelcBuild skips the test unless the test binary was built with
// otelc, the way the orchestrion tests of this package skip without
// orchestrion.
func requireOtelcBuild(t *testing.T) {
	t.Helper()
	if !otelc.Enabled() {
		t.Skip("requires an otelc-built test binary; run via otelc go test")
	}
	maintest.RequireOtelc(t)
}

// otelcBuild builds pkg, a path relative to the module root, with otelc and
// returns the binary. otelc keeps the files it rewrote under
// workDir/.otelc-build/debug. Any extraEnv entries are appended to the command
// environment.
func otelcBuild(t *testing.T, workDir, pkg string, extraEnv ...string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), filepath.Base(pkg))
	if runtime.GOOS == "windows" {
		bin += ".exe" // see TestCrashtrackerMainInjection
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "otelc", "--work-dir", workDir, "go", "build", "-o", bin, pkg)
	cmd.Dir = integrationModuleRoot(t)
	// Workspace mode resolves modules differently from the module graph otelc
	// analyzes.
	cmd.Env = append(os.Environ(), "GOWORK=off")
	cmd.Env = append(cmd.Env, extraEnv...)
	t.Log("building (slow with otelc: it recompiles the dependency closure)")
	out, err := runCrashtrackerCombinedOutput(t, cmd)
	if ctx.Err() == context.DeadlineExceeded {
		t.Fatalf("otelc build %s: timeout", pkg)
	}
	if err != nil {
		t.Fatalf("otelc build %s: %v\n%s", pkg, err, out)
	}
	return bin
}

// wovenMainStatements parses the file that holds main, as otelc rewrote it,
// and returns main()'s statements formatted as Go source.
func wovenMainStatements(t *testing.T, path string) []string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("parse woven source %s: %v", path, err)
	}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Name.Name != "main" {
			continue
		}
		stmts := make([]string, 0, len(fn.Body.List))
		for _, stmt := range fn.Body.List {
			var buf strings.Builder
			if err := format.Node(&buf, fset, stmt); err != nil {
				t.Fatalf("format a statement of main(): %v", err)
			}
			stmts = append(stmts, buf.String())
		}
		return stmts
	}
	t.Fatalf("no func main() found in woven source %s", path)
	return nil
}

// assertOtelcCrashReport checks the report of the otelc-built victim. It
// checks the same fields as assertInjectedCrashReport, except
// profiler_started.
func assertOtelcCrashReport(t *testing.T, body []byte) {
	t.Helper()
	var report map[string]any
	if err := json.Unmarshal(body, &report); err != nil {
		t.Fatalf("unmarshal crash report: %v\n%s", err, body)
	}
	if report["ddsource"] != "crashtracker" {
		t.Errorf("ddsource = %q, want crashtracker", report["ddsource"])
	}
	errObj, ok := report["error"].(map[string]any)
	if !ok {
		t.Fatalf("error field missing or not an object: %v", report["error"])
	}
	if errObj["is_crash"] != true {
		t.Errorf("error.is_crash = %v, want true", errObj["is_crash"])
	}
	if got, _ := errObj["type"].(string); got != "panic" {
		t.Errorf("error.type = %q, want panic", got)
	}
	msg, _ := errObj["message"].(string)
	if !strings.Contains(msg, "injection victim crash") {
		t.Errorf("error.message = %q, want injection victim crash", msg)
	}
	// The injected tracer start runs after crashtracker.Start returns in the
	// application, and before the victim's own code.
	if !strings.Contains(msg, "tracer_started=true") {
		t.Errorf("error.message = %q, want tracer_started=true: the injected tracer.Start() should have run before the victim's code", msg)
	}
}
