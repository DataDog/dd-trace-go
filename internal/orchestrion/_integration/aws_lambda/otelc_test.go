// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package aws_lambda

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/x/agenttest"
	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/maintest"
	"github.com/DataDog/dd-trace-go/v2/internal/otelc"
)

// skipUnderOtelc skips the tests that build an app with Orchestrion in the
// otelc lane. The Orchestrion lane runs them, and each build takes minutes.
func skipUnderOtelc(t *testing.T) {
	t.Helper()
	if otelc.Enabled() {
		t.Skip("builds the app with Orchestrion, so it only runs under orchestrion go test")
	}
}

// skipUnlessOtelc skips the tests that build an app with otelc outside the
// otelc lane.
func skipUnlessOtelc(t *testing.T) {
	t.Helper()
	skipUnlessLinux(t)
	if !otelc.Enabled() {
		t.Skip("builds the app with otelc, so it only runs under otelc go test")
	}
}

// TestLambdaOtelc runs mainapp built with otelc. Each variant reaches the
// rules through a different aws-lambda-go entry point or option. One build
// serves every case: the extension counts as running only once its marker
// file exists, which the Extension case creates after the variants are done.
func TestLambdaOtelc(t *testing.T) {
	skipUnlessOtelc(t)
	ext := newFakeExtension(t)
	marker := filepath.Join(t.TempDir(), "datadog-agent")

	const extPkg = "github.com/DataDog/dd-trace-go/contrib/aws/datadog-lambda-go/v2/internal/extension"
	bin := maintest.Build(t, "./aws_lambda/mainapp", true,
		"-ldflags=-X "+extPkg+".extensionURL="+ext.url+" -X "+extPkg+".extensionPath="+marker)

	okTwice := []invocation{{event: `{}`, body: `"ok"`}, {event: `{}`, body: `"ok"`}}
	tests := []struct {
		variant      string
		invokes      []invocation
		skipsHandler bool
	}{
		{variant: "Start", invokes: okTwice},
		{variant: "StartWithContext", invokes: []invocation{{event: `{}`, body: `"from-context"`}}},
		{variant: "StartHandler", invokes: []invocation{{event: `{}`, body: "handler-ok"}}},
		{variant: "StartHandlerWithContext", invokes: []invocation{{event: `{}`, body: "from-context"}}},
		{variant: "StartHandlerFunc", invokes: []invocation{{event: `{}`, body: `"ok"`}}},
		{variant: "StartHandlerFuncTypeArgs", invokes: []invocation{{event: `{}`, body: `"ok"`}}},
		{variant: "NewHandler", invokes: []invocation{{event: `{}`, body: `"ok"`}}},
		{variant: "NewHandlerWithOptions", invokes: []invocation{{event: `{"n":1}`, body: `"json.Number"`}}},
		{variant: "UseNumber", invokes: []invocation{{event: `{"n":1}`, body: `"json.Number"`}}},
		{variant: "SpreadOptions", invokes: []invocation{{event: `{"n":1}`, body: `"from-context json.Number"`}}},
		{variant: "WithContext", invokes: []invocation{{event: `{}`, body: `"from-context"`}}},
		{variant: "DisallowUnknownFields", invokes: []invocation{{event: `{"Other":1}`, err: true}}, skipsHandler: true},
		{variant: "ResponseFormat", invokes: []invocation{{event: `{}`, body: "{\n \"html\": \"\\u003cb\\u003e\"\n}\n"}}},
		{variant: "Stream", invokes: []invocation{{event: `{}`, body: "streamed-body"}}},
		{variant: "Error", invokes: []invocation{{event: `{}`, err: true}}},
		{variant: "DecodeError", invokes: []invocation{{event: `{"N":"not a number"}`, err: true}}, skipsHandler: true},
		{variant: "ErrorThenOK", invokes: []invocation{{event: `{}`, err: true}, {event: `{}`, body: `"ok"`}}},
	}
	t.Run("Variants", func(t *testing.T) {
		for _, tc := range tests {
			t.Run(tc.variant, func(t *testing.T) {
				t.Parallel()
				run := runLambda(t, bin, tc.variant, tc.invokes)
				require.False(t, run.exited, "the app exited:\n%s", run.output)
				requireInvocations(t, run, tc.variant, tc.invokes, !tc.skipsHandler)
				assert.Len(t, run.spans, len(tc.invokes)+run.downstreamRequests, run.output)
			})
		}
	})

	t.Run("Extension", func(t *testing.T) {
		require.NoError(t, os.WriteFile(marker, nil, 0o600))
		runExtension(t, bin, ext)
	})
}

// TestLambdaOtelcManualWrap runs manualapp built with otelc. The handler is
// already wrapped with ddlambda, so the rules must not wrap it again.
func TestLambdaOtelcManualWrap(t *testing.T) {
	skipUnlessOtelc(t)
	bin := maintest.Build(t, "./aws_lambda/manualapp", true)

	tests := []struct {
		variant string
		invokes []invocation
	}{
		{variant: "ManualWrapFunction", invokes: []invocation{{event: `{}`, body: `"ok"`}, {event: `{}`, body: `"ok"`}}},
		{variant: "ManualWrapHandler", invokes: []invocation{{event: `{}`, body: "handler-ok"}}},
	}
	for _, tc := range tests {
		t.Run(tc.variant, func(t *testing.T) {
			t.Parallel()
			run := runLambda(t, bin, tc.variant, tc.invokes)
			require.False(t, run.exited, "the app exited:\n%s", run.output)
			requireInvocations(t, run, tc.variant, tc.invokes, true)
			assert.Len(t, run.spans, len(tc.invokes)+run.downstreamRequests, run.output)
		})
	}
}

// runExtension is TestLambdaExtension against bin, built with otelc.
// ddlambda's requests to the extension and aws-lambda-go's requests to the
// Runtime API must not be traced.
func runExtension(t *testing.T, bin string, ext *fakeExtension) {
	agent := maintest.NewAgent(t)
	downstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(downstream.Close)
	invokes := []invocation{{event: `{}`, body: `"ok"`}}
	rt := newFakeRuntime("Start", invokes)
	srv := httptest.NewServer(rt)
	t.Cleanup(srv.Close)

	lambdaSpans := func() []*agenttest.Span {
		var out []*agenttest.Span
		for _, s := range agent.Spans() {
			if s.Operation == "aws.lambda" {
				out = append(out, s)
			}
		}
		return out
	}
	stdout, stderr, exited := maintest.ExecUntil(t, bin, []string{
		"AWS_LAMBDA_RUNTIME_API=" + strings.TrimPrefix(srv.URL, "http://"),
		"AWS_LAMBDA_FUNCTION_NAME=" + functionName,
		"LAMBDA_VARIANT=Start",
		"LAMBDA_HTTP_URL=" + downstream.URL,
		"DD_SERVICE=" + serviceName,
		"DD_TRACE_STARTUP_LOGS=false",
		"DD_TRACE_AGENT_URL=" + agent.URL(),
	}, func([]byte, []byte) bool {
		return len(rt.snapshot()) == len(invokes) && len(ext.requests(endInvocationPath)) == 1 && len(lambdaSpans()) == 1
	}, 45*time.Second)
	output := "stdout:\n" + string(stdout) + "\nstderr:\n" + string(stderr)
	require.False(t, exited, "the app exited:\n%s", output)

	starts := ext.requests(startInvocationPath)
	require.Len(t, starts, 1)
	for _, h := range []string{"x-datadog-trace-id", "x-datadog-parent-id", "traceparent"} {
		assert.Empty(t, starts[0].Get(h), "start-invocation carries an injected %s header", h)
	}

	root := lambdaSpans()[0]
	assert.Equal(t, uint64(extTraceID), root.TraceID, "aws.lambda continues the extension's trace")
	assert.Equal(t, uint64(extParentID), root.ParentID)

	end := ext.requests(endInvocationPath)[0]
	assert.Equal(t, strconv.Itoa(extTraceID), end.Get("x-datadog-trace-id"))
	assert.Equal(t, strconv.FormatUint(root.SpanID, 10), end.Get("x-datadog-span-id"))

	var children int
	for _, s := range agent.Spans() {
		assert.NotContains(t, s.Meta["http.url"], ext.url, "a request to the extension was traced")
		assert.NotContains(t, s.Meta["http.url"], srv.URL, "a request to the Runtime API was traced")
		if s.Operation == "http.request" && s.ParentID == root.SpanID && s.Meta["http.url"] == downstream.URL {
			children++
		}
	}
	assert.Equal(t, 1, children, "the handler's own request is still traced")
	assert.Len(t, agent.Spans(), 2, "want only the aws.lambda span and the handler's request:\n%s", output)
}
