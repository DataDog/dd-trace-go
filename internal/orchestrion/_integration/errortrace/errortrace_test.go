// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux || !githubci

package errortrace

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/x/agenttest"
	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion"
	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/maintest"
	"github.com/DataDog/dd-trace-go/v2/internal/otelc"
)

// wantWrapped is what testdata/app prints when error tracking wraps the
// errors returned in the application. An error of a function outside the
// application ("dependency") and a result that is not of type error
// ("concrete") stay as they are.
const wantWrapped = `open: *errortrace.TracerError: empty name: stack names store.Open
get: *errortrace.TracerError: no rows: stack names store.DB.Get
close: *errortrace.TracerError: closed: stack names store.(*DB).Close
first: *errortrace.TracerError: no elements: stack names store.First
check: *errortrace.TracerError: check failed: stack names store.init
run: *errortrace.TracerError: inner failed: stack names store.Run.func
swapped: *errortrace.TracerError: swapped: stack names store.Swapped
typed: *errortrace.TracerError: typed: stack names store.Typed
concrete: *store.NotFoundError: not found: no stack
parse: *errortrace.TracerError: strconv.Atoi: parsing "x": invalid syntax: stack names store.Parse
local: *errortrace.TracerError: local failed: stack names main.local
closure: *errortrace.TracerError: closure failed: stack names main.main.func
nil: <nil>: <nil>: no stack
dependency: *strconv.NumError: strconv.Atoi: parsing "y": invalid syntax: no stack
span: *errortrace.TracerError: span failed: stack names main.failSpan
outer span: *errortrace.TracerError: empty name: stack names store.Open
ignored: *errors.errorString: ignored failed: no stack
ignored closure: *errors.errorString: ignored closure failed: no stack
`

// wantPlain is what testdata/app prints without error tracking.
const wantPlain = `open: *errors.errorString: empty name: no stack
get: *errors.errorString: no rows: no stack
close: *errors.errorString: closed: no stack
first: *errors.errorString: no elements: no stack
check: *errors.errorString: check failed: no stack
run: *errors.errorString: inner failed: no stack
swapped: *errors.errorString: swapped: no stack
typed: *errors.errorString: typed: no stack
concrete: *store.NotFoundError: not found: no stack
parse: *strconv.NumError: strconv.Atoi: parsing "x": invalid syntax: no stack
local: *errors.errorString: local failed: no stack
closure: *errors.errorString: closure failed: no stack
nil: <nil>: <nil>: no stack
dependency: *strconv.NumError: strconv.Atoi: parsing "y": invalid syntax: no stack
span: *errors.errorString: span failed: no stack
outer span: *errors.errorString: empty name: no stack
ignored: *errors.errorString: ignored failed: no stack
ignored closure: *errors.errorString: ignored closure failed: no stack
`

// TestErrorTracking checks the error tracking rule, which wraps the error
// returned by every function of the application. The rule rewrites every
// package of the module it is enabled for, so it is enabled in a copy of
// testdata/app, not in this module.
//
// The test builds the app with the tool that built the test binary, or with
// both under plain go test, so each CI lane does one slow build. The plain
// build is the control.
func TestErrorTracking(t *testing.T) {
	t.Run("otelc build", func(t *testing.T) {
		if orchestrion.Enabled() {
			t.Skip("the orchestrion lane checks the orchestrion build")
		}
		maintest.RequireOtelc(t)
		checkWrapped(t, maintest.BuildIn(t, appModule(t), ".", true))
	})

	t.Run("orchestrion build", func(t *testing.T) {
		if otelc.Enabled() {
			t.Skip("the otelc lane checks the otelc build")
		}
		checkWrapped(t, maintest.BuildWithOrchestrionIn(t, appModule(t), "."))
	})

	t.Run("plain build wraps nothing", func(t *testing.T) {
		bin := maintest.BuildIn(t, appModule(t), ".", false)
		out, err := exec.Command(bin).CombinedOutput()
		require.NoErrorf(t, err, "running the app failed:\n%s", out)
		assert.Equal(t, wantPlain, string(out))
	})
}

// checkWrapped runs bin, built with error tracking, and checks its output and
// the spans of its //dd:span functions.
func checkWrapped(t *testing.T, bin string) {
	t.Helper()
	agent := maintest.NewAgent(t)
	out := agent.Exec(t, bin)
	assert.Equal(t, wantWrapped, string(out))

	// The error of failSpan is wrapped after its span finishes, so the span
	// gets the error as failSpan returned it.
	span := agent.FindSpan(agenttest.With().Operation("failSpan"))
	require.NotNil(t, span, "no failSpan span")
	assert.Equal(t, "*errors.errorString", span.Meta["error.type"])
	assert.Empty(t, span.Meta["error.stack"])

	// The error that outerSpan returns is already wrapped by store.Open.
	span = agent.FindSpan(agenttest.With().Operation("outerSpan"))
	require.NotNil(t, span, "no outerSpan span")
	assert.Equal(t, "*errortrace.TracerError", span.Meta["error.type"])
	assert.NotEmpty(t, span.Meta["error.stack"])
}

// appModule copies testdata/app into a new module and returns its directory.
// The module uses the requirements and replacements of this module, so the
// build needs nothing that this module does not already have.
func appModule(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.CopyFS(dir, os.DirFS(filepath.Join("testdata", "app"))))

	integration, err := filepath.Abs("..")
	require.NoError(t, err)
	for _, name := range []string{"go.mod", "go.sum"} {
		data, err := os.ReadFile(filepath.Join(integration, name))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), data, 0o644))
	}

	cmd := exec.Command("go", "mod", "edit", "-json")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	data, err := cmd.Output()
	require.NoErrorf(t, err, "go mod edit -json failed:\n%s", &stderr)
	var mod struct {
		Replace []struct {
			Old struct{ Path string }
			New struct{ Path string }
		}
	}
	require.NoError(t, json.Unmarshal(data, &mod))

	args := []string{"mod", "edit", "-module=example.com/errortraceapp"}
	for _, r := range mod.Replace {
		if strings.HasPrefix(r.New.Path, ".") {
			args = append(args, "-replace="+r.Old.Path+"="+filepath.Join(integration, r.New.Path))
		}
	}
	cmd = exec.Command("go", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	out, err := cmd.CombinedOutput()
	require.NoErrorf(t, err, "go mod edit failed:\n%s", out)
	return dir
}
