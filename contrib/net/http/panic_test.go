// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package http

import (
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
)

type cart struct{ quantities map[string]int }

//go:noinline
func (c *cart) addItem(sku string) { c.quantities[sku]++ }

//go:noinline
func sortColumn(columns []string, idx int) string { return columns[idx] }

func TestServeMuxPanics(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	mux := NewServeMux(WithService("shop"))
	mux.HandleFunc("POST /carts/{id}/items", func(http.ResponseWriter, *http.Request) {
		(&cart{}).addItem("sku_TEST01")
	})
	mux.HandleFunc("GET /tables/sort-column", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, sortColumn(strings.Split(r.URL.Query().Get("columns"), ","), 5))
	})
	srv := httptest.NewUnstartedServer(mux)
	// net/http logs the panics it recovers.
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.Start()
	defer srv.Close()

	for _, req := range []struct{ method, path string }{
		{http.MethodPost, "/carts/cart_000301/items"},
		{http.MethodGet, "/tables/sort-column?columns=id,name,total"},
	} {
		r, err := http.NewRequest(req.method, srv.URL+req.path, nil)
		require.NoError(t, err)
		// net/http aborts the connection of a handler that panicked.
		resp, err := srv.Client().Do(r)
		if err == nil {
			resp.Body.Close()
		}
		require.Error(t, err)
	}

	spans := mt.FinishedSpans()
	require.Len(t, spans, 2)
	for i, want := range []struct{ resource, errorType, errorMsg, topFrame string }{
		{
			resource:  "POST /carts/{id}/items",
			errorType: "runtime.plainError",
			errorMsg:  "assignment to entry in nil map",
			topFrame:  "github.com/DataDog/dd-trace-go/contrib/net/http/v2.(*cart).addItem",
		},
		{
			resource:  "GET /tables/sort-column",
			errorType: "runtime.boundsError",
			errorMsg:  "runtime error: index out of range [5] with length 3",
			topFrame:  "github.com/DataDog/dd-trace-go/contrib/net/http/v2.sortColumn",
		},
	} {
		s := spans[i]
		assert.Equal(t, want.resource, s.Tag(ext.ResourceName))
		assert.Equal(t, "500", s.Tag(ext.HTTPCode))
		assert.Equal(t, want.errorType, s.Tag(ext.ErrorType))
		assert.Equal(t, want.errorMsg, s.Tag(ext.ErrorMsg))
		stack, _ := s.Tag(ext.ErrorHandlingStack).(string)
		assert.True(t, strings.HasPrefix(stack, want.topFrame+"\n"), "error.handling_stack starts with %s:\n%s", want.topFrame, stack)
	}
}
