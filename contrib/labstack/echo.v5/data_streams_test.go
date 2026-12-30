// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package echo

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils/dsmtest"
)

func TestDataStreams(t *testing.T) {
	produce := func(ctx context.Context) {
		tracer.SetDataStreamsCheckpoint(ctx, "direction:out", "type:kafka", "topic:orders")
	}
	for name, handler := range map[string]http.Handler{
		"one router": func() http.Handler {
			e := echo.New()
			e.Use(Middleware())
			e.GET("/api/orders", func(c *echo.Context) error { produce(c.Request().Context()); return nil })
			return e
		}(),
		"group with its own middleware": func() http.Handler {
			e := echo.New()
			e.Use(Middleware())
			e.Group("/api", Middleware()).GET("/orders", func(c *echo.Context) error { produce(c.Request().Context()); return nil })
			return e
		}(),
		"app inside an app": func() http.Handler {
			inner := echo.New()
			inner.Use(Middleware())
			inner.GET("/api/orders", func(c *echo.Context) error { produce(c.Request().Context()); return nil })
			e := echo.New()
			e.Use(Middleware())
			e.GET("/*", echo.WrapHandler(inner))
			return e
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			mt := dsmtest.Start(t)
			handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/orders", nil))
			in := mt.Only(dsmtest.HTTPIn)
			assert.Equal(t, 1, in.Count)
			assert.Zero(t, in.Parent)
			assert.Equal(t, in.Hash, mt.Only("direction:out,topic:orders,type:kafka").Parent)
			for _, hash := range mt.SpanHashes("server") {
				assert.Equal(t, in.SpanTag(), hash)
			}
		})
	}
}
