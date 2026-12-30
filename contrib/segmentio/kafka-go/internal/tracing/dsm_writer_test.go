// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package tracing_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/segmentio/kafka-go"
	"github.com/stretchr/testify/assert"

	kafkatrace "github.com/DataDog/dd-trace-go/contrib/segmentio/kafka-go/v2"

	"github.com/DataDog/dd-trace-go/v2/instrumentation/httptrace"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils/dsmtest"
)

func TestWritersPassTheRequest(t *testing.T) {
	for name, write := range map[string]func(ctx context.Context, w *kafka.Writer){
		"wrapped writer": func(ctx context.Context, w *kafka.Writer) {
			wrapped := kafkatrace.WrapWriter(w, kafkatrace.WithDataStreams())
			assert.Error(t, wrapped.WriteMessages(ctx, kafka.Message{Value: []byte("value")}))
			assert.NoError(t, wrapped.Close())
		},
		"writer tracer": func(ctx context.Context, w *kafka.Writer) {
			msgs := []kafka.Message{{Value: []byte("value")}}
			kafkatrace.NewWriterTracer(w, kafkatrace.WithDataStreams()).StartProduceSpans(ctx, w, msgs)(nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			mt := dsmtest.Start(t)
			_, ctx, finish := httptrace.StartRequestSpan(httptest.NewRequest(http.MethodPost, "/", nil))
			defer finish(http.StatusOK, nil)
			ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			write(ctx, &kafka.Writer{Addr: kafka.TCP("127.0.0.1:1"), Topic: "orders", MaxAttempts: 1, BatchTimeout: time.Millisecond})
			out := mt.Only("direction:out,topic:orders,type:kafka")
			assert.Equal(t, 1, out.Count)
			assert.Equal(t, mt.Only(dsmtest.HTTPIn).Hash, out.Parent)
		})
	}
}
