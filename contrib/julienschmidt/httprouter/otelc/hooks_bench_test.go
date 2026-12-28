// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package otelc

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/julienschmidt/httprouter"
	"go.opentelemetry.io/otelc/pkg/hook/hooktest"
)

func BenchmarkBeforeServeHTTP(b *testing.B) {
	router := httprouter.New()
	router.GET("/users/:id", func(w http.ResponseWriter, _ *http.Request, _ httprouter.Params) {
		w.WriteHeader(http.StatusOK)
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/users/42", nil)
	ictx := hooktest.NewMockHookContext(router, rec, req)

	BeforeServeHTTP(ictx, router, rec, req)
	AfterServeHTTP(ictx)

	b.ReportAllocs()
	for b.Loop() {
		BeforeServeHTTP(ictx, router, rec, req)
		AfterServeHTTP(ictx)
	}
}
