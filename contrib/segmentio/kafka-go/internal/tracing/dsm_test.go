// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package tracing

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/datastreams"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/httptrace"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils/dsmtest"
)

func TestSetConsumeDSMCheckpointCommitOffset(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	tr := NewTracer(KafkaConfig{ConsumerGroupID: "group-1"}, WithDataStreams())
	tr.SetConsumeDSMCheckpoint(&simpleMessage{topic: "notify", partition: 0, offset: 79})

	var commits []int64
	for _, b := range mt.SentDSMBacklogs() {
		if slices.Contains(b.Tags, "type:kafka_commit") {
			commits = append(commits, b.Value)
		}
	}
	assert.Equal(t, []int64{80}, commits)
}

type topicWriter string

func (w topicWriter) GetTopic() string { return string(w) }

func TestSetProduceDSMCheckpointParent(t *testing.T) {
	const produced = "direction:out,topic:orders,type:kafka"
	request := func(t *testing.T) context.Context {
		t.Helper()
		_, ctx, finish := httptrace.StartRequestSpan(httptest.NewRequest(http.MethodGet, "/", nil))
		t.Cleanup(func() { finish(http.StatusOK, nil) })
		return ctx
	}
	produce := func(ctx context.Context, msg *simpleMessage) {
		NewTracer(KafkaConfig{}, WithDataStreams()).SetProduceDSMCheckpoint(ctx, msg, topicWriter("orders"))
	}

	t.Run("in a request", func(t *testing.T) {
		mt := dsmtest.Start(t)
		ctx := request(t)
		msg := &simpleMessage{}
		produce(ctx, msg)
		produce(ctx, &simpleMessage{})
		out := mt.Only(produced)
		assert.Equal(t, 2, out.Count)
		assert.Equal(t, mt.Only(dsmtest.HTTPIn).Hash, out.Parent)
		p, ok := datastreams.PathwayFromContext(datastreams.ExtractFromBase64Carrier(context.Background(), NewMessageCarrier(msg)))
		require.True(t, ok)
		assert.Equal(t, out.Hash, p.GetHash())
	})

	t.Run("pathway in the message", func(t *testing.T) {
		mt := dsmtest.Start(t)
		consumed, _ := tracer.SetDataStreamsCheckpoint(context.Background(), "direction:in", "topic:t", "type:kafka")
		msg := &simpleMessage{}
		datastreams.InjectToBase64Carrier(consumed, NewMessageCarrier(msg))
		produce(request(t), msg)
		assert.Equal(t, mt.Only("direction:in,topic:t,type:kafka").Hash, mt.Only(produced).Parent)
	})

	t.Run("without a request", func(t *testing.T) {
		mt := dsmtest.Start(t)
		consumed, _ := tracer.SetDataStreamsCheckpoint(context.Background(), "direction:in", "topic:t", "type:kafka")
		produce(consumed, &simpleMessage{})
		produce(context.Background(), &simpleMessage{})
		produce(nil, &simpleMessage{}) //nolint:staticcheck
		assert.Equal(t, 3, mt.Only(produced).Count)
		assert.Zero(t, mt.Only(produced).Parent)
	})

	t.Run("http off", func(t *testing.T) {
		t.Setenv("DD_DATA_STREAMS_HTTP_ENABLED", "false")
		mt := dsmtest.Start(t)
		produce(request(t), &simpleMessage{})
		assert.Equal(t, map[string]int{produced: 1}, mt.Counts())
		assert.Zero(t, mt.Only(produced).Parent)
	})
}
