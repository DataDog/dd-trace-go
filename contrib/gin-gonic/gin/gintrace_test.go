// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package gin

import (
	"errors"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/x/agenttest"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/x/tracertest"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/httptrace"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils"
)

func init() {
	gin.SetMode(gin.ReleaseMode) // silence annoying log msgs
}

func TestChildSpan(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()

	router := gin.New()
	router.Use(Middleware("foobar"))
	router.GET("/user/:id", func(c *gin.Context) {
		_, ok := tracer.SpanFromContext(c.Request.Context())
		assert.True(ok)
	})

	r := httptest.NewRequest("GET", "/user/123", nil)
	w := httptest.NewRecorder()

	router.ServeHTTP(w, r)
}

func TestTrace200(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()

	router := gin.New()
	router.Use(Middleware("foobar"))
	router.GET("/user/:id", func(c *gin.Context) {
		span, ok := tracer.SpanFromContext(c.Request.Context())
		assert.True(ok)
		assert.Equal(mocktracer.MockSpan(span).Tag(ext.ServiceName), "foobar")
		id := c.Param("id")
		c.Writer.Write([]byte(id))
	})

	r := httptest.NewRequest("GET", "/user/123", nil)
	w := httptest.NewRecorder()

	// do and verify the request
	router.ServeHTTP(w, r)
	response := w.Result()
	defer response.Body.Close()
	assert.Equal(response.StatusCode, 200)

	// verify traces look good
	spans := mt.FinishedSpans()
	assert.Len(spans, 1)
	if len(spans) < 1 {
		t.Fatalf("no spans")
	}
	span := spans[0]
	assert.Equal("http.request", span.OperationName())
	assert.Equal(ext.SpanTypeWeb, span.Tag(ext.SpanType))
	assert.Equal("foobar", span.Tag(ext.ServiceName))
	assert.Contains(span.Tag(ext.ResourceName), "GET /user/:id")
	assert.Equal("200", span.Tag(ext.HTTPCode))
	assert.Equal("GET", span.Tag(ext.HTTPMethod))
	assert.Equal("http://example.com/user/123", span.Tag(ext.HTTPURL))
	assert.Equal(ext.SpanKindServer, span.Tag(ext.SpanKind))
	assert.Equal("gin-gonic/gin", span.Tag(ext.Component))
	assert.Equal(componentName, span.Integration())
}

func TestTraceDefaultResponse(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()

	router := gin.New()
	router.Use(Middleware("foobar"))
	router.GET("/user/:id", func(c *gin.Context) {
		_, ok := tracer.SpanFromContext(c.Request.Context())
		assert.True(ok)
	})

	r := httptest.NewRequest("GET", "/user/123", nil)
	w := httptest.NewRecorder()

	// do and verify the request
	router.ServeHTTP(w, r)
	response := w.Result()
	defer response.Body.Close()
	assert.Equal(response.StatusCode, 200)

	// verify traces look good
	spans := mt.FinishedSpans()
	assert.Len(spans, 1)
	if len(spans) < 1 {
		t.Fatalf("no spans")
	}
	span := spans[0]
	assert.Equal("http.request", span.OperationName())
	assert.Equal(ext.SpanTypeWeb, span.Tag(ext.SpanType))
	assert.Equal("foobar", span.Tag(ext.ServiceName))
	assert.Contains(span.Tag(ext.ResourceName), "GET /user/:id")
	assert.Equal("200", span.Tag(ext.HTTPCode))
	assert.Equal("GET", span.Tag(ext.HTTPMethod))
	assert.Equal("http://example.com/user/123", span.Tag(ext.HTTPURL))
	assert.Equal(ext.SpanKindServer, span.Tag(ext.SpanKind))
	assert.Equal("gin-gonic/gin", span.Tag(ext.Component))
	assert.Equal(componentName, span.Integration())
}

func TestTraceMultipleResponses(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()

	router := gin.New()
	router.Use(Middleware("foobar"))
	router.GET("/user/:id", func(c *gin.Context) {
		_, ok := tracer.SpanFromContext(c.Request.Context())
		assert.True(ok)
		c.Status(142)
		c.Writer.WriteString("test")
		c.Status(133)
	})

	r := httptest.NewRequest("GET", "/user/123", nil)
	w := httptest.NewRecorder()

	// do and verify the request
	router.ServeHTTP(w, r)
	response := w.Result()
	defer response.Body.Close()
	assert.Equal(response.StatusCode, 142)

	// verify traces look good
	spans := mt.FinishedSpans()
	assert.Len(spans, 1)
	if len(spans) < 1 {
		t.Fatalf("no spans")
	}
	span := spans[0]
	assert.Equal("http.request", span.OperationName())
	assert.Equal(ext.SpanTypeWeb, span.Tag(ext.SpanType))
	assert.Equal("foobar", span.Tag(ext.ServiceName))
	assert.Contains(span.Tag(ext.ResourceName), "GET /user/:id")
	assert.Equal("142", span.Tag(ext.HTTPCode))
	assert.Equal("GET", span.Tag(ext.HTTPMethod))
	assert.Equal("http://example.com/user/123", span.Tag(ext.HTTPURL))
	assert.Equal(ext.SpanKindServer, span.Tag(ext.SpanKind))
	assert.Equal("gin-gonic/gin", span.Tag(ext.Component))
	assert.Equal(componentName, span.Integration())
}

func TestError(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()

	responseErr := errors.New("oh no")

	t.Run("server error - with error propagation", func(*testing.T) {
		defer mt.Reset()

		router := gin.New()
		router.Use(Middleware("foobar", WithUseGinErrors()))

		// configure a handler that returns an error and 5xx status code
		router.GET("/server_err", func(c *gin.Context) {
			c.AbortWithError(500, responseErr)
		})
		r := httptest.NewRequest("GET", "/server_err", nil)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		response := w.Result()
		defer response.Body.Close()
		assert.Equal(response.StatusCode, 500)

		// verify the errors and status are correct
		spans := mt.FinishedSpans()
		assert.Len(spans, 1)
		if len(spans) < 1 {
			t.Fatalf("no spans")
		}
		span := spans[0]
		assert.Equal("http.request", span.OperationName())
		assert.Equal("foobar", span.Tag(ext.ServiceName))
		assert.Equal("500", span.Tag(ext.HTTPCode))
		assert.Equal(fmt.Sprintf("Error #01: %s\n", responseErr), span.Tag("gin.errors"))
		// server errors set the ext.ErrorMsg tag
		assert.Equal(fmt.Sprintf("Error #01: %s\n", responseErr), span.Tag(ext.ErrorMsg))
		assert.Equal(ext.SpanKindServer, span.Tag(ext.SpanKind))
		assert.Equal("gin-gonic/gin", span.Tag(ext.Component))
		assert.Equal(componentName, span.Integration())
	})

	t.Run("server error - with error propagation - nil Errors in gin context", func(*testing.T) {
		defer mt.Reset()

		router := gin.New()
		router.Use(Middleware("foobar", WithUseGinErrors()))

		// configure a handler that returns an error and 5xx status code
		router.GET("/server_err", func(c *gin.Context) {
			c.AbortWithStatus(500)
		})
		r := httptest.NewRequest("GET", "/server_err", nil)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		response := w.Result()
		defer response.Body.Close()
		assert.Equal(response.StatusCode, 500)

		// verify the errors and status are correct
		spans := mt.FinishedSpans()
		assert.Len(spans, 1)
		if len(spans) < 1 {
			t.Fatalf("no spans")
		}
		span := spans[0]
		assert.Equal("http.request", span.OperationName())
		assert.Equal("foobar", span.Tag(ext.ServiceName))
		assert.Equal("500", span.Tag(ext.HTTPCode))
		assert.Empty(span.Tag("gin.errors"))
		// server errors set the ext.ErrorMsg tag
		assert.Equal("500: Internal Server Error", span.Tag(ext.ErrorMsg))
		assert.Equal(ext.SpanKindServer, span.Tag(ext.SpanKind))
		assert.Equal("gin-gonic/gin", span.Tag(ext.Component))
		assert.Equal(componentName, span.Integration())
	})

	t.Run("server error - without error propagation", func(*testing.T) {
		defer mt.Reset()

		router := gin.New()
		router.Use(Middleware("foobar"))

		// configure a handler that returns an error and 5xx status code
		router.GET("/server_err", func(c *gin.Context) {
			c.AbortWithError(500, responseErr)
		})
		r := httptest.NewRequest("GET", "/server_err", nil)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		response := w.Result()
		defer response.Body.Close()
		assert.Equal(response.StatusCode, 500)

		// verify the errors and status are correct
		spans := mt.FinishedSpans()
		assert.Len(spans, 1)
		if len(spans) < 1 {
			t.Fatalf("no spans")
		}
		span := spans[0]
		assert.Equal("http.request", span.OperationName())
		assert.Equal("foobar", span.Tag(ext.ServiceName))
		assert.Equal("500", span.Tag(ext.HTTPCode))
		assert.Equal(fmt.Sprintf("Error #01: %s\n", responseErr), span.Tag("gin.errors"))
		// server errors set the ext.ErrorMsg tag
		assert.Equal("500: Internal Server Error", span.Tag(ext.ErrorMsg))
		assert.Equal(ext.SpanKindServer, span.Tag(ext.SpanKind))
		assert.Equal("gin-gonic/gin", span.Tag(ext.Component))
		assert.Equal(componentName, span.Integration())
	})

	t.Run("client error", func(*testing.T) {
		defer mt.Reset()

		router := gin.New()
		router.Use(Middleware("foobar"))

		// configure a handler that returns an error and 4xx status code
		router.GET("/client_err", func(c *gin.Context) {
			c.AbortWithError(418, responseErr)
		})
		r := httptest.NewRequest("GET", "/client_err", nil)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		response := w.Result()
		defer response.Body.Close()
		assert.Equal(response.StatusCode, 418)

		// verify the errors and status are correct
		spans := mt.FinishedSpans()
		assert.Len(spans, 1)
		if len(spans) < 1 {
			t.Fatalf("no spans")
		}
		span := spans[0]
		assert.Equal("http.request", span.OperationName())
		assert.Equal("foobar", span.Tag(ext.ServiceName))
		assert.Equal("418", span.Tag(ext.HTTPCode))
		assert.Equal(fmt.Sprintf("Error #01: %s\n", responseErr), span.Tag("gin.errors"))
		// client errors do not set the ext.ErrorMsg tag
		assert.Zero(span.Tag(ext.ErrorMsg))
		assert.Equal(ext.SpanKindServer, span.Tag(ext.SpanKind))
		assert.Equal("gin-gonic/gin", span.Tag(ext.Component))
		assert.Equal(componentName, span.Integration())
	})
}

// panicWith panics with v. It keeps the nilness analyzer quiet about the
// deliberate panic(nil) in the panicnil=1 test.
func panicWith(v any) { panic(v) }

type savedCart struct{ quantities map[string]int }

//go:noinline
func (c *savedCart) addItem(sku string) { c.quantities[sku]++ }

//go:noinline
func sortedColumn(columns []string, idx int) string { return columns[idx] }

func TestPanicsAreDistinct(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	router := gin.New()
	router.Use(gin.Recovery())
	router.Use(Middleware("shop"))
	router.POST("/carts/:id/items", func(*gin.Context) {
		(&savedCart{}).addItem("sku_TEST01")
	})
	router.GET("/tables/sort-column", func(c *gin.Context) {
		c.String(http.StatusOK, sortedColumn(strings.Split(c.Query("columns"), ","), 5))
	})
	router.POST("/charges", func(c *gin.Context) {
		span, _ := tracer.SpanFromContext(c.Request.Context())
		span.SetTag(ext.Error, errors.New("charge declined for account 1001"))
		c.Status(http.StatusInternalServerError)
	})

	for _, r := range []*http.Request{
		httptest.NewRequest(http.MethodPost, "/carts/cart_000301/items", nil),
		httptest.NewRequest(http.MethodGet, "/tables/sort-column?columns=id,name,total", nil),
		httptest.NewRequest(http.MethodPost, "/charges", nil),
	} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		assert.Equal(t, http.StatusInternalServerError, w.Code)
	}

	spans := mt.FinishedSpans()
	require.Len(t, spans, 3)
	const pkg = "github.com/DataDog/dd-trace-go/contrib/gin-gonic/gin/v2"
	for i, want := range []struct{ errorType, errorMsg, topFrame string }{
		{"runtime.plainError", "assignment to entry in nil map", pkg + ".(*savedCart).addItem"},
		{"runtime.boundsError", "runtime error: index out of range [5] with length 3", pkg + ".sortedColumn"},
	} {
		s := spans[i]
		assert.Equal(t, "500", s.Tag(ext.HTTPCode))
		assert.Equal(t, want.errorType, s.Tag(ext.ErrorType))
		assert.Equal(t, want.errorMsg, s.Tag(ext.ErrorMsg))
		stack, _ := s.Tag(ext.ErrorHandlingStack).(string)
		assert.True(t, strings.HasPrefix(stack, want.topFrame+"\n"), "error.handling_stack starts with %s:\n%s", want.topFrame, stack)
	}
	// The 500 status doesn't replace the error the handler set.
	assert.Equal(t, "500", spans[2].Tag(ext.HTTPCode))
	assert.Equal(t, "*errors.errorString", spans[2].Tag(ext.ErrorType))
	assert.Equal(t, "charge declined for account 1001", spans[2].Tag(ext.ErrorMsg))
	assert.Contains(t, spans[2].Tag(ext.ErrorHandlingStack), pkg+".TestPanicsAreDistinct.func3")
}

func TestPanicWithRecoveryMiddleware(t *testing.T) {
	t.Run("recovery registered before the tracer", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		router := gin.New()
		router.Use(gin.Recovery())
		router.Use(Middleware("foobar"))
		router.GET("/boom", func(*gin.Context) {
			panic("boom")
		})

		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest("GET", "/boom", nil))
		assert.Equal(t, http.StatusInternalServerError, w.Code)

		spans := mt.FinishedSpans()
		require.Len(t, spans, 1)
		span := spans[0]
		assert.Equal(t, "500", span.Tag(ext.HTTPCode))
		assert.Equal(t, "string", span.Tag(ext.ErrorType))
		assert.Equal(t, "handler panicked", span.Tag(ext.ErrorMsg))
		assert.Equal(t, "GET /boom", span.Tag(ext.ResourceName))
	})

	// The #5920 policy: a panic value can carry request data or credentials,
	// so a non-error value never reaches a span tag.
	t.Run("secret string value is not recorded", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		const secret = "secret-token-123"
		router := gin.New()
		router.Use(gin.Recovery())
		router.Use(Middleware("foobar"))
		router.GET("/secret", func(*gin.Context) {
			panic(secret)
		})

		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest("GET", "/secret", nil))
		assert.Equal(t, http.StatusInternalServerError, w.Code)

		spans := mt.FinishedSpans()
		require.Len(t, spans, 1)
		assert.Equal(t, "500", spans[0].Tag(ext.HTTPCode))
		assert.Equal(t, "handler panicked", spans[0].Tag(ext.ErrorMsg))
		for key, v := range spans[0].Tags() {
			if sv, ok := v.(string); ok {
				assert.NotContains(t, sv, secret, "tag %s", key)
			}
		}
	})

	t.Run("panic with an error value", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		router := gin.New()
		router.Use(gin.Recovery())
		router.Use(Middleware("foobar"))
		router.GET("/boom", func(*gin.Context) {
			panic(errors.New("kaboom"))
		})

		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest("GET", "/boom", nil))

		spans := mt.FinishedSpans()
		require.Len(t, spans, 1)
		assert.Equal(t, "500", spans[0].Tag(ext.HTTPCode))
		assert.Equal(t, "*errors.errorString", spans[0].Tag(ext.ErrorType))
		assert.Equal(t, "handler panicked", spans[0].Tag(ext.ErrorMsg), "only a runtime.Error keeps its message")
	})

	t.Run("broken connection keeps the staged status", func(t *testing.T) {
		for name, errno := range map[string]syscall.Errno{
			"broken pipe":      syscall.EPIPE,
			"connection reset": syscall.ECONNRESET,
		} {
			t.Run(name, func(t *testing.T) {
				mt := mocktracer.Start()
				defer mt.Stop()

				router := gin.New()
				router.Use(gin.Recovery())
				router.Use(Middleware("foobar"))
				router.GET("/gone", func(c *gin.Context) {
					c.Status(http.StatusNoContent)
					panic(&net.OpError{Op: "write", Net: "tcp", Err: os.NewSyscallError("write", errno)})
				})

				w := httptest.NewRecorder()
				router.ServeHTTP(w, httptest.NewRequest("GET", "/gone", nil))

				spans := mt.FinishedSpans()
				require.Len(t, spans, 1)
				assert.Equal(t, "204", spans[0].Tag(ext.HTTPCode))
				assert.Equal(t, http.StatusNoContent, w.Code, "gin.Recovery sends no 500 for a broken connection")
			})
		}
	})

	t.Run("wrapped broken connection keeps the staged status", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		router := gin.New()
		router.Use(gin.Recovery())
		router.Use(Middleware("foobar"))
		router.GET("/gone", func(c *gin.Context) {
			c.Status(http.StatusNoContent)
			opErr := &net.OpError{Op: "write", Net: "tcp", Err: os.NewSyscallError("write", syscall.EPIPE)}
			panic(fmt.Errorf("render: %w", opErr))
		})

		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest("GET", "/gone", nil))

		spans := mt.FinishedSpans()
		require.Len(t, spans, 1)
		assert.Equal(t, "204", spans[0].Tag(ext.HTTPCode))
		// Before gin v1.12, gin.Recovery recognizes only an unwrapped
		// *net.OpError, so it answers this wrapped one with a 500.
		wantCode := http.StatusNoContent
		if ginBefore112 {
			wantCode = http.StatusInternalServerError
		}
		assert.Equal(t, wantCode, w.Code)
	})

	t.Run("http.ErrAbortHandler keeps the status and records no error", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		router := gin.New()
		router.Use(gin.Recovery())
		router.Use(Middleware("foobar"))
		router.GET("/abort", func(c *gin.Context) {
			c.Status(http.StatusNoContent)
			panic(http.ErrAbortHandler)
		})

		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest("GET", "/abort", nil))

		spans := mt.FinishedSpans()
		require.Len(t, spans, 1)
		assert.Equal(t, "204", spans[0].Tag(ext.HTTPCode))
		assert.Nil(t, spans[0].Tag(ext.ErrorMsg))
		assert.Nil(t, spans[0].Tag(ext.ErrorType))
	})

	t.Run("other network errors still report 500", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		router := gin.New()
		router.Use(gin.Recovery())
		router.Use(Middleware("foobar"))
		router.GET("/net", func(c *gin.Context) {
			c.Status(http.StatusNoContent)
			panic(&net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)})
		})

		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest("GET", "/net", nil))

		spans := mt.FinishedSpans()
		require.Len(t, spans, 1)
		assert.Equal(t, "500", spans[0].Tag(ext.HTTPCode))
	})

	t.Run("gin errors are kept when WithUseGinErrors is set", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		router := gin.New()
		router.Use(gin.Recovery())
		router.Use(Middleware("foobar", WithUseGinErrors()))
		router.GET("/boom", func(c *gin.Context) {
			_ = c.Error(errors.New("db down"))
			panic("boom")
		})

		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest("GET", "/boom", nil))

		spans := mt.FinishedSpans()
		require.Len(t, spans, 1)
		assert.Equal(t, "500", spans[0].Tag(ext.HTTPCode))
		assert.Contains(t, spans[0].Tag(ext.ErrorMsg), "db down")
		assert.Nil(t, spans[0].Tag(ext.ErrorStack))
	})

	t.Run("gin errors are not tagged on a panic without WithUseGinErrors", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		router := gin.New()
		router.Use(gin.Recovery())
		router.Use(Middleware("foobar"))
		router.GET("/boom", func(c *gin.Context) {
			_ = c.Error(errors.New("db down"))
			panic("boom")
		})

		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest("GET", "/boom", nil))

		spans := mt.FinishedSpans()
		require.Len(t, spans, 1)
		assert.Nil(t, spans[0].Tag("gin.errors"))
		assert.Equal(t, "handler panicked", spans[0].Tag(ext.ErrorMsg))
	})

	t.Run("nil panic is propagated with panicnil=1", func(t *testing.T) {
		t.Setenv("GODEBUG", "panicnil=1")
		mt := mocktracer.Start()
		defer mt.Stop()

		router := gin.New()
		router.Use(Middleware("foobar"))
		router.GET("/nil", func(*gin.Context) {
			panicWith(nil)
		})

		w := httptest.NewRecorder()
		assert.Panics(t, func() {
			router.ServeHTTP(w, httptest.NewRequest("GET", "/nil", nil))
		})
		spans := mt.FinishedSpans()
		require.Len(t, spans, 1)
		assert.Equal(t, "500", spans[0].Tag(ext.HTTPCode))
		assert.Equal(t, "*runtime.PanicNilError", spans[0].Tag(ext.ErrorType))
		assert.True(t, strings.HasPrefix(spans[0].Tag(ext.ErrorStack).(string), "github.com/DataDog/dd-trace-go/contrib/gin-gonic/gin/v2.Middleware"))
	})

	t.Run("gin errors are kept on a nil panic with panicnil=1", func(t *testing.T) {
		t.Setenv("GODEBUG", "panicnil=1")
		mt := mocktracer.Start()
		defer mt.Stop()

		router := gin.New()
		router.Use(Middleware("foobar", WithUseGinErrors()))
		router.GET("/nil", func(c *gin.Context) {
			_ = c.Error(errors.New("db down"))
			panicWith(nil)
		})

		// recover() is nil for the re-raised panic(nil) under panicnil=1, so
		// completion is the only sign of whether the panic kept unwinding.
		completed := func() (completed bool) {
			defer func() { _ = recover() }()
			router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/nil", nil))
			return true
		}()
		assert.False(t, completed, "the nil panic must keep unwinding")
		spans := mt.FinishedSpans()
		require.Len(t, spans, 1)
		assert.Equal(t, "500", spans[0].Tag(ext.HTTPCode))
		assert.Contains(t, spans[0].Tag(ext.ErrorMsg), "db down")
		assert.NotEqual(t, "*runtime.PanicNilError", spans[0].Tag(ext.ErrorType))
		assert.Nil(t, spans[0].Tag(ext.ErrorStack))
	})

	t.Run("panic seen by an outer traced handler", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		router := gin.New()
		router.Use(Middleware("shop"))
		router.POST("/carts/:id/items", func(*gin.Context) {
			(&savedCart{}).addItem("sku_TEST01")
		})
		serve := func(w http.ResponseWriter, r *http.Request) {
			tw, tr, afterHandle, _ := httptrace.BeforeHandle(nil, w, r)
			defer afterHandle()
			router.ServeHTTP(tw, tr)
		}

		assert.Panics(t, func() {
			serve(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/carts/cart_000301/items", nil))
		})
		spans := mt.FinishedSpans()
		require.Len(t, spans, 2)
		for _, s := range spans {
			stack, _ := s.Tag(ext.ErrorHandlingStack).(string)
			assert.True(t, strings.HasPrefix(stack, "github.com/DataDog/dd-trace-go/contrib/gin-gonic/gin/v2.(*savedCart).addItem\n"), stack)
		}
	})

	t.Run("runtime.Goexit is not turned into a panic", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		router := gin.New()
		router.Use(Middleware("foobar"))
		router.GET("/exit", func(*gin.Context) {
			runtime.Goexit()
		})

		var panicked any
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer func() { panicked = recover() }()
			router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/exit", nil))
			t.Error("ServeHTTP returned after Goexit")
		}()
		<-done
		assert.Nil(t, panicked)
		spans := mt.FinishedSpans()
		require.Len(t, spans, 1)
		assert.Equal(t, "200", spans[0].Tag(ext.HTTPCode))
	})

	t.Run("gin errors are kept with WithStatusCheck(nil)", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		router := gin.New()
		router.Use(gin.Recovery())
		router.Use(Middleware("foobar", WithStatusCheck(nil), WithUseGinErrors()))
		router.GET("/boom", func(c *gin.Context) {
			_ = c.Error(errors.New("db down"))
			panic("boom")
		})

		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest("GET", "/boom", nil))

		spans := mt.FinishedSpans()
		require.Len(t, spans, 1)
		assert.Contains(t, spans[0].Tag(ext.ErrorMsg), "db down")
	})

	t.Run("typed nil net.OpError does not replace the panic", func(t *testing.T) {
		testutils.SkipIfWindowsExceptionRecoveryBroken(t)
		mt := mocktracer.Start()
		defer mt.Stop()

		var nilOpErr *net.OpError
		router := gin.New()
		router.Use(Middleware("foobar"))
		router.GET("/nil", func(*gin.Context) {
			panic(nilOpErr)
		})

		assert.PanicsWithValue(t, nilOpErr, func() {
			router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/nil", nil))
		})
		spans := mt.FinishedSpans()
		require.Len(t, spans, 1)
		assert.Equal(t, "500", spans[0].Tag(ext.HTTPCode))
	})

	t.Run("response already sent", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		router := gin.New()
		router.Use(gin.Recovery())
		router.Use(Middleware("foobar"))
		router.GET("/late", func(c *gin.Context) {
			c.String(http.StatusAccepted, "ok")
			panic("late")
		})

		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest("GET", "/late", nil))

		spans := mt.FinishedSpans()
		require.Len(t, spans, 1)
		assert.Equal(t, "202", spans[0].Tag(ext.HTTPCode))
		assert.Equal(t, "handler panicked", spans[0].Tag(ext.ErrorMsg))
	})

	t.Run("panic is propagated", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		router := gin.New()
		router.Use(Middleware("foobar"))
		router.GET("/boom", func(*gin.Context) {
			panic("boom")
		})

		w := httptest.NewRecorder()
		assert.PanicsWithValue(t, "boom", func() {
			router.ServeHTTP(w, httptest.NewRequest("GET", "/boom", nil))
		})
		spans := mt.FinishedSpans()
		require.Len(t, spans, 1)
		assert.Equal(t, "500", spans[0].Tag(ext.HTTPCode))
	})
}

func TestHTML(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()

	// setup
	router := gin.New()
	router.Use(Middleware("foobar"))

	// add a template
	tmpl := template.Must(template.New("hello").Parse("hello {{.}}"))
	router.SetHTMLTemplate(tmpl)

	// a handler with an error and make the requests
	router.GET("/hello", func(c *gin.Context) {
		HTML(c, 200, "hello", "world")
	})
	r := httptest.NewRequest("GET", "/hello", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	response := w.Result()
	defer response.Body.Close()
	assert.Equal(response.StatusCode, 200)
	assert.Equal("hello world", w.Body.String())

	// verify the errors and status are correct
	spans := mt.FinishedSpans()
	assert.Len(spans, 2)
	for _, s := range spans {
		assert.Equal("foobar", s.Tag(ext.ServiceName), s.String())
		assert.Equal("gin-gonic/gin", s.Tag(ext.Component))
		assert.Equal(componentName, s.Integration())
	}

	var tspan *mocktracer.Span
	for _, s := range spans {
		// we need to pick up the span we're searching for, as the
		// order is not garanteed within the buffer
		if s.OperationName() == "gin.render.html" {
			tspan = s
		}
	}
	assert.NotNil(tspan)
	assert.Equal("hello", tspan.Tag("go.template"))

	_, ok := tspan.Tags()[ext.SpanKind]
	assert.Equal(false, ok)
}

func TestGetSpanNotInstrumented(t *testing.T) {
	assert := assert.New(t)
	router := gin.New()
	router.GET("/ping", func(c *gin.Context) {
		// Assert we don't have a span on the context.
		_, ok := tracer.SpanFromContext(c.Request.Context())
		assert.False(ok)
		c.Writer.Write([]byte("ok"))
	})
	r := httptest.NewRequest("GET", "/ping", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	response := w.Result()
	defer response.Body.Close()
	assert.Equal(response.StatusCode, 200)
}

func TestPropagation(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()

	r := httptest.NewRequest("GET", "/user/123", nil)
	w := httptest.NewRecorder()

	pspan := tracer.StartSpan("test")
	err := tracer.Inject(pspan.Context(), tracer.HTTPHeadersCarrier(r.Header))
	require.NoError(t, err)

	router := gin.New()
	router.Use(Middleware("foobar"))
	router.GET("/user/:id", func(c *gin.Context) {
		span, ok := tracer.SpanFromContext(c.Request.Context())
		assert.True(ok)
		assert.Equal(mocktracer.MockSpan(span).ParentID(), mocktracer.MockSpan(pspan).SpanID())
	})

	router.ServeHTTP(w, r)
}

func TestAnalyticsSettings(t *testing.T) {
	assertRate := func(t *testing.T, mt mocktracer.Tracer, rate interface{}, opts ...Option) {
		router := gin.New()
		router.Use(Middleware("foobar", opts...))
		router.GET("/user/:id", func(_ *gin.Context) {})

		r := httptest.NewRequest("GET", "/user/123", nil)
		w := httptest.NewRecorder()

		router.ServeHTTP(w, r)

		spans := mt.FinishedSpans()
		assert.Len(t, spans, 1)
		s := spans[0]
		assert.Equal(t, rate, s.Tag(ext.EventSampleRate))
	}

	t.Run("defaults", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		assertRate(t, mt, nil)
	})

	t.Run("global", func(t *testing.T) {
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
}

func TestResourceNamerSettings(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	staticName := "foo"
	staticNamer := func(_ *gin.Context) string {
		return staticName
	}

	t.Run("default", func(t *testing.T) {
		assert := assert.New(t)
		defer mt.Reset()

		router := gin.New()
		router.Use(Middleware("foobar"))

		router.GET("/test", func(c *gin.Context) {
			span, ok := tracer.SpanFromContext(c.Request.Context())
			assert.True(ok)
			assert.Equal(mocktracer.MockSpan(span).Tag(ext.ResourceName), "GET /test")
		})

		r := httptest.NewRequest("GET", "/test", nil)
		w := httptest.NewRecorder()

		router.ServeHTTP(w, r)
	})

	t.Run("custom", func(t *testing.T) {
		assert := assert.New(t)
		defer mt.Reset()

		router := gin.New()
		router.Use(Middleware("foobar", WithResourceNamer(staticNamer)))

		router.GET("/test", func(c *gin.Context) {
			span, ok := tracer.SpanFromContext(c.Request.Context())
			assert.True(ok)
			assert.Equal(mocktracer.MockSpan(span).Tag(ext.ResourceName), staticName)
		})

		r := httptest.NewRequest("GET", "/test", nil)
		w := httptest.NewRecorder()

		router.ServeHTTP(w, r)
	})
}

func TestWithHeaderTags(t *testing.T) {
	setupReq := func(opts ...Option) *http.Request {
		router := gin.New()
		router.Use(Middleware("gin", opts...))

		router.GET("/test", func(c *gin.Context) {
			c.Writer.Write([]byte("test"))
		})
		r := httptest.NewRequest("GET", "/test", nil)
		r.Header.Set("h!e@a-d.e*r", "val")
		r.Header.Add("h!e@a-d.e*r", "val2")
		r.Header.Set("2header", "2val")
		r.Header.Set("3header", "3val")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return r
	}
	t.Run("default-off", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()
		htArgs := []string{"h!e@a-d.e*r", "2header", "3header"}
		setupReq()
		spans := mt.FinishedSpans()
		assert := assert.New(t)
		assert.Equal(len(spans), 1)
		s := spans[0]

		instrumentation.NewHeaderTags(htArgs).Iter(func(_ string, tag string) {
			assert.NotContains(s.Tags(), tag)
		})
	})
	t.Run("integration", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		htArgs := []string{"h!e@a-d.e*r", "2header:tag"}
		_ = setupReq(WithHeaderTags(htArgs))
		spans := mt.FinishedSpans()
		assert := assert.New(t)
		assert.Equal(len(spans), 1)
		s := spans[0]

		assert.Equal("val,val2", s.Tags()["http.request.headers.h_e_a-d_e_r"])
		assert.Equal("2val", s.Tags()["tag"])
		assert.NotContains(s.Tags(), "http.headers.x-datadog-header")
	})
	t.Run("global", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		testutils.SetGlobalHeaderTags(t, "3header")

		_ = setupReq()
		spans := mt.FinishedSpans()
		assert := assert.New(t)
		assert.Equal(len(spans), 1)
		s := spans[0]

		assert.Equal("3val", s.Tags()["http.request.headers.3header"])
		assert.NotContains(s.Tags(), "http.request.headers.other")
		assert.NotContains(s.Tags(), "http.headers.x-datadog-header")
	})
	t.Run("override", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		testutils.SetGlobalHeaderTags(t, "3header")

		htArgs := []string{"h!e@a-d.e*r", "2header:tag"}
		_ = setupReq(WithHeaderTags(htArgs))
		spans := mt.FinishedSpans()
		assert := assert.New(t)
		assert.Equal(len(spans), 1)
		s := spans[0]

		assert.Equal("val,val2", s.Tags()["http.request.headers.h_e_a-d_e_r"])
		assert.Equal("2val", s.Tags()["tag"])
		assert.NotContains(s.Tags(), "http.headers.x-datadog-header")
		assert.NotContains(s.Tags(), "http.request.headers.3header")
	})
}

func TestIgnoreRequestSettings(t *testing.T) {
	router := gin.New()
	router.Use(Middleware("foobar", WithIgnoreRequest(func(c *gin.Context) bool {
		return strings.HasPrefix(c.Request.URL.Path, "/skip")
	})))

	router.GET("/OK", func(c *gin.Context) {
		c.Writer.Write([]byte("OK"))
	})

	router.GET("/skip", func(c *gin.Context) {
		c.Writer.Write([]byte("Skip"))
	})

	for path, shouldSkip := range map[string]bool{
		"/OK":      false,
		"/skip":    true,
		"/skipfoo": true,
	} {
		mt := mocktracer.Start()
		r := httptest.NewRequest("GET", "http://localhost"+path, nil)
		router.ServeHTTP(httptest.NewRecorder(), r)
		assert.Equal(t, shouldSkip, len(mt.FinishedSpans()) == 0)
		mt.Stop()
	}
}

func TestServiceName(t *testing.T) {
	t.Run("default", func(t *testing.T) {
		assert := assert.New(t)
		mt := mocktracer.Start()
		defer mt.Stop()

		router := gin.New()
		router.Use(Middleware(""))
		router.GET("/ping", func(c *gin.Context) {
			span, ok := tracer.SpanFromContext(c.Request.Context())
			assert.True(ok)
			assert.Equal(mocktracer.MockSpan(span).Tag(ext.ServiceName), "gin.router")
			c.Status(200)
		})

		r := httptest.NewRequest("GET", "/ping", nil)
		w := httptest.NewRecorder()

		// do and verify the request
		router.ServeHTTP(w, r)
		response := w.Result()
		defer response.Body.Close()
		assert.Equal(response.StatusCode, 200)

		// verify traces look good
		spans := mt.FinishedSpans()
		assert.Len(spans, 1)
		span := spans[0]
		assert.Equal("gin.router", span.Tag(ext.ServiceName))
		assert.Equal(string(instrumentation.PackageGin), span.Tag(ext.KeyServiceSource))
	})

	t.Run("global", func(t *testing.T) {
		testutils.SetGlobalServiceName(t, "global-service")

		assert := assert.New(t)
		mt := mocktracer.Start()
		defer mt.Stop()

		router := gin.New()
		router.Use(Middleware(""))
		router.GET("/ping", func(c *gin.Context) {
			span, ok := tracer.SpanFromContext(c.Request.Context())
			assert.True(ok)
			assert.Equal(mocktracer.MockSpan(span).Tag(ext.ServiceName), "global-service")
			c.Status(200)
		})

		r := httptest.NewRequest("GET", "/ping", nil)
		w := httptest.NewRecorder()

		// do and verify the request
		router.ServeHTTP(w, r)
		response := w.Result()
		defer response.Body.Close()
		assert.Equal(response.StatusCode, 200)

		// verify traces look good
		spans := mt.FinishedSpans()
		assert.Len(spans, 1)
		span := spans[0]
		assert.Equal("global-service", span.Tag(ext.ServiceName))
		assert.Nil(span.Tag(ext.KeyServiceSource), "service source should not be set when service matches global service")
	})

	t.Run("custom", func(t *testing.T) {
		assert := assert.New(t)
		mt := mocktracer.Start()
		defer mt.Stop()

		router := gin.New()
		router.Use(Middleware("my-service"))
		router.GET("/ping", func(c *gin.Context) {
			span, ok := tracer.SpanFromContext(c.Request.Context())
			assert.True(ok)
			assert.Equal(mocktracer.MockSpan(span).Tag(ext.ServiceName), "my-service")
			c.Status(200)
		})

		r := httptest.NewRequest("GET", "/ping", nil)
		w := httptest.NewRecorder()

		// do and verify the request
		router.ServeHTTP(w, r)
		response := w.Result()
		defer response.Body.Close()
		assert.Equal(response.StatusCode, 200)

		// verify traces look good
		spans := mt.FinishedSpans()
		assert.Len(spans, 1)
		span := spans[0]
		assert.Equal("my-service", span.Tag(ext.ServiceName))
		assert.Equal(serviceSourceGinMiddleware, span.Tag(ext.KeyServiceSource))
	})
}

// TestTracerStartedMultipleTimes tests a v2 regression where the global service name was being set to an empty string
// when the tracer is started more than once.
func TestTracerStartedMultipleTimes(t *testing.T) {
	assert := assert.New(t)
	_, _, err := tracertest.Bootstrap(t)
	require.NoError(t, err)
	tr, agent, err := tracertest.Bootstrap(t, tracer.WithService("global_service"))
	require.NoError(t, err)

	router := gin.New()
	router.Use(Middleware(""))
	router.GET("/ping", func(c *gin.Context) {
		c.Status(200)
	})

	r := httptest.NewRequest("GET", "/ping", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	response := w.Result()
	defer response.Body.Close()
	assert.Equal(response.StatusCode, 200)

	tr.Flush()
	assert.Equal(1, agent.CountSpans())
	span := agent.RequireSpan(t, agenttest.With().Service("global_service"))
	assert.NotNil(span)
}

// ginBefore112 tells if the gin under test is older than v1.12, whose
// gin.Recovery started to find a broken connection anywhere in the error chain.
var ginBefore112 = func() bool {
	var major, minor int
	if _, err := fmt.Sscanf(gin.Version, "v%d.%d", &major, &minor); err != nil {
		return false
	}
	return major < 1 || (major == 1 && minor < 12)
}()
