// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package httptrace

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/internal/goruntimetest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const pkgPath = "github.com/DataDog/dd-trace-go/v2/instrumentation/httptrace"

type savedCart struct{ quantities map[string]int }

//go:noinline
func (c *savedCart) addItem(sku string) { c.quantities[sku]++ }

//go:noinline
func sortedColumn(columns []string, idx int) string { return columns[idx] }

//go:noinline
func seatLimit(plan string, account int) int {
	panic(fmt.Sprintf("unknown plan %q for account %d", plan, account))
}

type charger struct{ gateway *savedCart }

//go:noinline
func (c *charger) charge() { c.gateway.addItem("fee") }

func traced(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rw, rt, afterHandle, _ := BeforeHandle(&ServeConfig{}, w, r)
		defer afterHandle()
		h(rw, rt)
	}
}

func serveTraced(h http.HandlerFunc) (recovered any) {
	defer func() { recovered = recover() }()
	traced(h)(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/carts/cart_000301/items", nil))
	return nil
}

// serveTracedCfg serves h traced with cfg and reports whether it returned
// normally. A panic that nothing recovers makes it return false, including
// panic(nil) with GODEBUG=panicnil=1, whose recover is also nil.
func serveTracedCfg(cfg *ServeConfig, h http.HandlerFunc) (completed bool) {
	defer func() { _ = recover() }()
	rw, rt, afterHandle, _ := BeforeHandle(cfg, httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/carts/cart_000301/items", nil))
	defer afterHandle()
	h(rw, rt)
	return true
}

func TestBeforeHandleRecordsPanic(t *testing.T) {
	ResetCfg()
	for _, tt := range []struct {
		name      string
		handler   http.HandlerFunc
		errorType string
		errorMsg  string
		recovered string
		topFrame  string
		// windowsException marks a case whose recovered panic was raised by
		// the Windows exception mechanism.
		windowsException bool
	}{
		{
			name:      "nil map",
			handler:   func(http.ResponseWriter, *http.Request) { (&savedCart{}).addItem("sku_TEST01") },
			errorType: "runtime.plainError",
			errorMsg:  "assignment to entry in nil map",
			topFrame:  pkgPath + ".(*savedCart).addItem",
		},
		{
			name:      "index out of range",
			handler:   func(http.ResponseWriter, *http.Request) { sortedColumn([]string{"id", "name", "total"}, 5) },
			errorType: "runtime.boundsError",
			errorMsg:  "runtime error: index out of range [5] with length 3",
			topFrame:  pkgPath + ".sortedColumn",
		},
		{
			name:      "string",
			handler:   func(http.ResponseWriter, *http.Request) { seatLimit("enterprise-plus", 1001) },
			errorType: "string",
			errorMsg:  "handler panicked",
			recovered: `unknown plan "enterprise-plus" for account 1001`,
			topFrame:  pkgPath + ".seatLimit",
		},
		{
			name:      "secret string",
			handler:   func(http.ResponseWriter, *http.Request) { panic("secret-token-123") },
			errorType: "string",
			errorMsg:  "handler panicked",
			recovered: "secret-token-123",
		},
		{
			name:      "error",
			handler:   func(http.ResponseWriter, *http.Request) { panic(errors.New("cart not loaded")) },
			errorType: "*errors.errorString",
			errorMsg:  "handler panicked",
			recovered: "cart not loaded",
		},
		{
			name:             "nil pointer",
			handler:          func(http.ResponseWriter, *http.Request) { (&charger{}).charge() },
			errorType:        "runtime.errorString",
			errorMsg:         "runtime error: invalid memory address or nil pointer dereference",
			topFrame:         pkgPath + ".(*savedCart).addItem",
			windowsException: true,
		},
		{
			name: "after a handler error",
			handler: func(_ http.ResponseWriter, r *http.Request) {
				span, _ := tracer.SpanFromContext(r.Context())
				span.SetTag(ext.Error, errors.New("cart not loaded"))
				(&savedCart{}).addItem("sku_TEST01")
			},
			errorType: "runtime.plainError",
			errorMsg:  "assignment to entry in nil map",
			topFrame:  pkgPath + ".(*savedCart).addItem",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.windowsException {
				goruntimetest.SkipIfWindowsExceptionRecoveryBroken(t)
			}
			mt := mocktracer.Start()
			defer mt.Stop()

			wantRecovered := tt.recovered
			if wantRecovered == "" {
				wantRecovered = tt.errorMsg
			}
			recovered := serveTraced(tt.handler)
			require.NotNil(t, recovered, "the panic must reach the caller")
			assert.Equal(t, wantRecovered, fmt.Sprint(recovered))

			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)
			span := spans[0]
			assert.Equal(t, "500", span.Tag(ext.HTTPCode))
			assert.Equal(t, tt.errorType, span.Tag(ext.ErrorType))
			assert.Equal(t, tt.errorMsg, span.Tag(ext.ErrorMsg))
			for key, v := range span.Tags() {
				if s, ok := v.(string); ok {
					assert.NotContains(t, s, "secret-token-123", "tag %s", key)
				}
			}
			stack, _ := span.Tag(ext.ErrorStack).(string)
			if tt.topFrame != "" {
				assert.True(t, strings.HasPrefix(stack, tt.topFrame+"\n"), "error.stack starts with %s:\n%s", tt.topFrame, stack)
			}
			assert.NotContains(t, stack, "runtime.gopanic")
			assert.Equal(t, stack, span.Tag(ext.ErrorHandlingStack))
		})
	}

	t.Run("http.ErrAbortHandler", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		recovered := serveTraced(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
		assert.Equal(t, http.ErrAbortHandler, recovered)

		spans := mt.FinishedSpans()
		require.Len(t, spans, 1)
		assert.Equal(t, "200", spans[0].Tag(ext.HTTPCode))
		assert.Nil(t, spans[0].Tag(ext.ErrorMsg))
		assert.Nil(t, spans[0].Tag(ext.ErrorStack))
	})

	t.Run("status already written", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		recovered := serveTraced(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusAccepted)
			seatLimit("starter-legacy", 1002)
		})
		require.NotNil(t, recovered)

		spans := mt.FinishedSpans()
		require.Len(t, spans, 1)
		assert.Equal(t, "202", spans[0].Tag(ext.HTTPCode))
		assert.Equal(t, "handler panicked", spans[0].Tag(ext.ErrorMsg))
	})

	t.Run("after a successful hijack", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		w := pipeHijacker{httptest.NewRecorder()}
		var hijackErr error
		recovered := func() (recovered any) {
			defer func() { recovered = recover() }()
			traced(func(w http.ResponseWriter, _ *http.Request) {
				var conn net.Conn
				conn, _, hijackErr = w.(http.Hijacker).Hijack()
				if conn != nil {
					_ = conn.Close()
				}
				seatLimit("starter-legacy", 1002)
			})(w, httptest.NewRequest(http.MethodGet, "/ws", nil))
			return nil
		}()
		require.NoError(t, hijackErr)
		require.NotNil(t, recovered)

		spans := mt.FinishedSpans()
		require.Len(t, spans, 1)
		assert.NotEqual(t, "500", spans[0].Tag(ext.HTTPCode), "the client already got the hijacked response")
		assert.Equal(t, "handler panicked", spans[0].Tag(ext.ErrorMsg))
	})

	t.Run("runtime.Goexit", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		done := make(chan any)
		go func() {
			defer func() { done <- recover() }()
			serveTraced(func(http.ResponseWriter, *http.Request) { runtime.Goexit() })
		}()
		assert.Nil(t, <-done)

		spans := mt.FinishedSpans()
		require.Len(t, spans, 1)
		assert.Equal(t, "200", spans[0].Tag(ext.HTTPCode))
		assert.Nil(t, spans[0].Tag(ext.ErrorMsg))
	})

	t.Run("raised again on the way", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		repanic := func(h http.HandlerFunc) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				defer func() { panic(recover()) }()
				h(w, r)
			}
		}
		recovered := serveTraced(repanic(traced(func(http.ResponseWriter, *http.Request) {
			(&savedCart{}).addItem("sku_TEST01")
		})))
		require.NotNil(t, recovered)

		spans := mt.FinishedSpans()
		require.Len(t, spans, 2)
		for _, s := range spans {
			stack, _ := s.Tag(ext.ErrorHandlingStack).(string)
			assert.True(t, strings.HasPrefix(stack, pkgPath+".(*savedCart).addItem\n"), stack)
		}
	})

	t.Run("recover hides nil panics", func(t *testing.T) {
		old := recoverHidesNilPanics
		recoverHidesNilPanics = func() bool { return true }
		defer func() { recoverHidesNilPanics = old }()
		mt := mocktracer.Start()
		defer mt.Stop()

		recovered := serveTraced(func(http.ResponseWriter, *http.Request) { seatLimit("starter-legacy", 1002) })
		require.NotNil(t, recovered)

		spans := mt.FinishedSpans()
		require.Len(t, spans, 1)
		assert.Equal(t, "200", spans[0].Tag(ext.HTTPCode))
		assert.Nil(t, spans[0].Tag(ext.ErrorMsg))
	})
}

func TestNoDebugStackFinishOpts(t *testing.T) {
	assert.False(t, noDebugStackFinishOpts(nil))
	assert.False(t, noDebugStackFinishOpts([]tracer.FinishOption{nil}))
	assert.False(t, noDebugStackFinishOpts([]tracer.FinishOption{tracer.WithError(errors.New("x"))}))
	assert.True(t, noDebugStackFinishOpts([]tracer.FinishOption{tracer.NoDebugStack()}))
}

// NoDebugStack must suppress both stack tags of a recorded panic: afterHandle
// reads the finish option before recording, so the capture never happens.
func TestBeforeHandlePanicNoDebugStack(t *testing.T) {
	ResetCfg()
	mt := mocktracer.Start()
	defer mt.Stop()

	completed := serveTracedCfg(&ServeConfig{
		FinishOpts: []tracer.FinishOption{tracer.NoDebugStack()},
	}, func(http.ResponseWriter, *http.Request) { seatLimit("starter-legacy", 1002) })
	assert.False(t, completed, "the panic must unwind")

	spans := mt.FinishedSpans()
	require.Len(t, spans, 1)
	span := spans[0]
	assert.Equal(t, "500", span.Tag(ext.HTTPCode))
	assert.Equal(t, "string", span.Tag(ext.ErrorType))
	assert.Equal(t, "handler panicked", span.Tag(ext.ErrorMsg))
	assert.Empty(t, span.Tag(ext.ErrorStack))
	assert.Empty(t, span.Tag(ext.ErrorHandlingStack))
}

// Enabling GODEBUG=panicnil at runtime, after a request already cached the
// answer, must stop afterHandle from swallowing the panic(nil) that follows.
func TestBeforeHandlePanicnilEnabledAtRuntime(t *testing.T) {
	ResetCfg()
	mt := mocktracer.Start()
	defer mt.Stop()

	// A first request caches the answer for GODEBUG's current value.
	completed := serveTracedCfg(&ServeConfig{}, func(http.ResponseWriter, *http.Request) { seatLimit("starter-legacy", 1002) })
	assert.False(t, completed, "the panic must unwind")

	old, had := os.LookupEnv("GODEBUG")
	require.NoError(t, os.Setenv("GODEBUG", "panicnil=1"))
	defer func() {
		if had {
			os.Setenv("GODEBUG", old)
		} else {
			os.Unsetenv("GODEBUG")
		}
		// Refresh the cache for the restored setting, for the other tests.
		recoverHidesNilPanics()
	}()
	assert.True(t, recoverHidesNilPanics(), "recover must hide panic(nil) under panicnil=1")

	// The nil panic is not recorded, but it must keep unwinding: afterHandle
	// does not recover it, so the handler does not return normally.
	completed = serveTracedCfg(&ServeConfig{}, func(http.ResponseWriter, *http.Request) {
		panic(nil) //nolint:govet // the nil panic is the case under test
	})
	assert.False(t, completed, "the nil panic must not be swallowed")

	spans := mt.FinishedSpans()
	require.Len(t, spans, 2)
	last := spans[1]
	assert.Equal(t, "200", last.Tag(ext.HTTPCode))
	assert.Nil(t, last.Tag(ext.ErrorMsg))
}

// pipeHijacker is a writer whose Hijack succeeds, with one end of a pipe.
type pipeHijacker struct{ *httptest.ResponseRecorder }

func (pipeHijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	server, client := net.Pipe()
	_ = client.Close()
	return server, bufio.NewReadWriter(bufio.NewReader(server), bufio.NewWriter(server)), nil
}
