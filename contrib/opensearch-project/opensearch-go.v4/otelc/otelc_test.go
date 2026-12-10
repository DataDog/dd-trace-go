// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package otelc

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/opensearch-project/opensearch-go/v4"
	"github.com/opensearch-project/opensearch-go/v4/opensearchapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
)

func TestTraceCopy(t *testing.T) {
	t.Run("nil", func(t *testing.T) {
		assert.Nil(t, TraceCopy(nil))
	})

	t.Run("copy", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, "{}")
		}))
		defer srv.Close()

		c, err := opensearch.NewClient(opensearch.Config{Addresses: []string{srv.URL}})
		require.NoError(t, err)
		origin := c.Transport

		traced := TraceCopy(c)
		require.NotSame(t, c, traced)
		assert.Same(t, origin, c.Transport)
		assert.NotEqual(t, origin, traced.Transport)

		_, err = opensearch.Do(context.Background(), traced, http.MethodPut, opensearchapi.IndicesCreateReq{Index: "index"}, (*opensearch.NoBody)(nil))
		require.NoError(t, err)
		spans := mt.FinishedSpans()
		require.Len(t, spans, 1)
		assert.Equal(t, "opensearch.query", spans[0].OperationName())
		assert.Equal(t, "PUT /index", spans[0].Tag("resource.name"))

		mt.Reset()
		_, err = opensearch.Do(context.Background(), c, http.MethodPut, opensearchapi.IndicesCreateReq{Index: "index"}, (*opensearch.NoBody)(nil))
		require.NoError(t, err)
		assert.Empty(t, mt.FinishedSpans())
	})
}
