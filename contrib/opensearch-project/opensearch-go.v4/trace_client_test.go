// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package opensearch

import (
	"context"
	"net/http"
	"testing"

	"github.com/opensearch-project/opensearch-go/v4"
	"github.com/opensearch-project/opensearch-go/v4/opensearchapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
)

func TestTraceClientTwice(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	srv := newTestServer(t, http.StatusOK, "{}")
	client, err := NewClient(opensearch.Config{Addresses: []string{srv.URL}}, WithService("first"))
	require.NoError(t, err)
	origin := client.Transport.(*transport).origin

	TraceClient(client, WithService("second"))
	require.Same(t, origin, client.Transport.(*transport).origin)

	_, err = opensearch.Do(context.Background(), client, http.MethodPut, opensearchapi.IndicesCreateReq{Index: "index"}, (*opensearch.NoBody)(nil))
	require.NoError(t, err)
	spans := mt.FinishedSpans()
	require.Len(t, spans, 1)
	assert.Equal(t, "second", spans[0].Tag(ext.ServiceName))
}
