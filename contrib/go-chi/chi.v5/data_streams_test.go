// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package chi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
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
			r := chi.NewRouter()
			r.Use(Middleware())
			r.Get("/api/orders", func(_ http.ResponseWriter, r *http.Request) { produce(r.Context()) })
			return r
		}(),
		"mounted router": func() http.Handler {
			mounted := chi.NewRouter()
			mounted.Use(Middleware())
			mounted.Get("/orders", func(_ http.ResponseWriter, r *http.Request) { produce(r.Context()) })
			r := chi.NewRouter()
			r.Use(Middleware())
			r.Mount("/api", mounted)
			return r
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
