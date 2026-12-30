// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux || !githubci

package segmentio_kafka_v0

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/DataDog/orchestrion/runtime/built"
	"github.com/segmentio/kafka-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils/dsmtest"
	"github.com/DataDog/dd-trace-go/v2/internal/otelc"
)

func TestDataStreamsProduceInRequest(t *testing.T) {
	require.True(t, built.WithOrchestrion || otelc.Enabled(),
		"this test must be run with either orchestrion or otelc enabled")
	mt := dsmtest.Start(t)
	w := &kafka.Writer{Addr: kafka.TCP("127.0.0.1:1"), Topic: "orders", MaxAttempts: 1, BatchTimeout: time.Millisecond}
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		assert.Error(t, w.WriteMessages(ctx, kafka.Message{Value: []byte("value")}))
	}))
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	require.NoError(t, err)
	resp.Body.Close()
	require.NoError(t, w.Close())

	out := mt.Only("direction:out,topic:orders,type:kafka")
	assert.Equal(t, 1, out.Count)
	assert.Equal(t, mt.Only(dsmtest.HTTPIn).Hash, out.Parent)
}
