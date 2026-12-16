// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package sarama

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/IBM/sarama"
	"github.com/IBM/sarama/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/datastreams"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
)

func TestSyncProducer(t *testing.T) {
	cfg := newIntegrationTestConfig(t)
	topic := topicName(t)

	mt := mocktracer.Start()
	defer mt.Stop()

	producer, err := sarama.NewSyncProducer(kafkaBrokers, cfg)
	require.NoError(t, err)
	producer = WrapSyncProducer(cfg, producer, WithDataStreams())
	defer func() {
		assert.NoError(t, producer.Close())
	}()

	msg1 := &sarama.ProducerMessage{
		Topic:    topic,
		Value:    sarama.StringEncoder("test 1"),
		Metadata: "test",
	}
	_, _, err = producer.SendMessage(msg1)
	require.NoError(t, err)

	spans := mt.FinishedSpans()
	require.Len(t, spans, 1)
	{
		s := spans[0]
		assert.Equal(t, "kafka", s.Tag(ext.ServiceName))
		assert.Equal(t, "queue", s.Tag(ext.SpanType))
		assert.Equal(t, "Produce Topic "+topic, s.Tag(ext.ResourceName))
		assert.Equal(t, "kafka.produce", s.OperationName())
		assert.Equal(t, float64(0), s.Tag(ext.MessagingKafkaPartition))
		assert.NotNil(t, s.Tag("offset"))
		assert.Equal(t, "IBM/sarama", s.Tag(ext.Component))
		assert.Equal(t, ext.SpanKindProducer, s.Tag(ext.SpanKind))
		assert.Equal(t, "kafka", s.Tag(ext.MessagingSystem))
		assert.Equal(t, topic, s.Tag("messaging.destination.name"))

		assertDSMProducerPathway(t, topic, msg1)
	}
}

func TestSyncProducerSendMessages(t *testing.T) {
	cfg := newIntegrationTestConfig(t)
	topic := topicName(t)

	mt := mocktracer.Start()
	defer mt.Stop()

	producer, err := sarama.NewSyncProducer(kafkaBrokers, cfg)
	require.NoError(t, err)
	producer = WrapSyncProducer(cfg, producer, WithDataStreams())
	defer func() {
		assert.NoError(t, producer.Close())
	}()

	msg1 := &sarama.ProducerMessage{
		Topic:    topic,
		Value:    sarama.StringEncoder("test 1"),
		Metadata: "test",
	}
	msg2 := &sarama.ProducerMessage{
		Topic:    topic,
		Value:    sarama.StringEncoder("test 2"),
		Metadata: "test",
	}
	err = producer.SendMessages([]*sarama.ProducerMessage{msg1, msg2})
	require.NoError(t, err)

	spans := mt.FinishedSpans()
	require.Len(t, spans, 2)
	for _, s := range spans {
		assert.Equal(t, "kafka", s.Tag(ext.ServiceName))
		assert.Equal(t, "queue", s.Tag(ext.SpanType))
		assert.Equal(t, "Produce Topic "+topic, s.Tag(ext.ResourceName))
		assert.Equal(t, "kafka.produce", s.OperationName())
		assert.Equal(t, float64(0), s.Tag(ext.MessagingKafkaPartition))
		assert.Equal(t, "IBM/sarama", s.Tag(ext.Component))
		assert.Equal(t, ext.SpanKindProducer, s.Tag(ext.SpanKind))
		assert.Equal(t, "kafka", s.Tag(ext.MessagingSystem))
		assert.Equal(t, topic, s.Tag("messaging.destination.name"))
	}

	for _, msg := range []*sarama.ProducerMessage{msg1, msg2} {
		assertDSMProducerPathway(t, topic, msg)
	}
}

// partialFailureProducer is a sarama.SyncProducer whose SendMessages fails
// only for the messages in failed, as sarama does: it returns
// sarama.ProducerErrors that lists just those messages.
type partialFailureProducer struct {
	sarama.SyncProducer
	failed map[*sarama.ProducerMessage]error
}

func (p *partialFailureProducer) SendMessages(msgs []*sarama.ProducerMessage) error {
	var perrs sarama.ProducerErrors
	for i, msg := range msgs {
		if err, ok := p.failed[msg]; ok {
			perrs = append(perrs, &sarama.ProducerError{Msg: msg, Err: err})
			continue
		}
		msg.Offset = int64(i)
	}
	if len(perrs) > 0 {
		return perrs
	}
	return nil
}

func TestSyncProducerSendMessagesPartialFailure(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	ok1 := &sarama.ProducerMessage{Topic: "ok-topic", Value: sarama.StringEncoder("ok 1")}
	bad := &sarama.ProducerMessage{Topic: "bad-topic", Value: sarama.StringEncoder("bad")}
	ok2 := &sarama.ProducerMessage{Topic: "ok-topic", Value: sarama.StringEncoder("ok 2")}
	inner := &partialFailureProducer{failed: map[*sarama.ProducerMessage]error{bad: sarama.ErrMessageSizeTooLarge}}

	cfg := sarama.NewConfig()
	cfg.Version = sarama.V0_11_0_0
	producer := WrapSyncProducer(cfg, inner, WithDataStreams())
	err := producer.SendMessages([]*sarama.ProducerMessage{ok1, bad, ok2})
	require.Error(t, err)

	spans := mt.FinishedSpans()
	require.Len(t, spans, 3)
	for _, s := range spans {
		switch s.Tag(ext.ResourceName) {
		case "Produce Topic ok-topic":
			assert.Nil(t, s.Tag(ext.ErrorMsg), "a message that was sent must not be marked as failed")
		case "Produce Topic bad-topic":
			assert.Equal(t, sarama.ErrMessageSizeTooLarge.Error(), s.Tag(ext.ErrorMsg))
		default:
			t.Fatalf("unexpected span %v", s.Tag(ext.ResourceName))
		}
	}

	// Only the messages that were sent get a produce offset backlog. The
	// failed message must not produce one.
	backlogs := mt.SentDSMBacklogs()
	tags := make([]string, 0, len(backlogs))
	for _, b := range backlogs {
		tags = append(tags, strings.Join(b.Tags, ","))
	}
	assert.Contains(t, tags, "partition:0,topic:ok-topic,type:kafka_produce")
	for _, tg := range tags {
		assert.NotContains(t, tg, "bad-topic")
	}
}

func TestSyncProducerWithCustomSpanOptions(t *testing.T) {
	cfg := newIntegrationTestConfig(t)
	topic := topicName(t)

	mt := mocktracer.Start()
	defer mt.Stop()

	producer, err := sarama.NewSyncProducer(kafkaBrokers, cfg)
	require.NoError(t, err)
	producer = WrapSyncProducer(
		cfg,
		producer,
		WithDataStreams(),
		WithProducerCustomTag(
			"messaging.kafka.key",
			func(msg *sarama.ProducerMessage) any {
				key, err := msg.Key.Encode()
				assert.NoError(t, err)

				return string(key)
			},
		),
	)
	defer func() {
		assert.NoError(t, producer.Close())
	}()

	msg1 := &sarama.ProducerMessage{
		Topic:    topic,
		Key:      sarama.StringEncoder("test key"),
		Value:    sarama.StringEncoder("test 1"),
		Metadata: "test",
	}
	_, _, err = producer.SendMessage(msg1)
	require.NoError(t, err)

	spans := mt.FinishedSpans()
	require.Len(t, spans, 1)
	{
		s := spans[0]
		assert.Equal(t, "kafka", s.Tag(ext.ServiceName))
		assert.Equal(t, "queue", s.Tag(ext.SpanType))
		assert.Equal(t, "Produce Topic "+topic, s.Tag(ext.ResourceName))
		assert.Equal(t, "kafka.produce", s.OperationName())
		assert.Equal(t, float64(0), s.Tag(ext.MessagingKafkaPartition))
		assert.NotNil(t, s.Tag("offset"))
		assert.Equal(t, "IBM/sarama", s.Tag(ext.Component))
		assert.Equal(t, ext.SpanKindProducer, s.Tag(ext.SpanKind))
		assert.Equal(t, "kafka", s.Tag(ext.MessagingSystem))
		assert.Equal(t, topic, s.Tag("messaging.destination.name"))
		assert.Equal(t, "test key", s.Tag("messaging.kafka.key"))

		assertDSMProducerPathway(t, topic, msg1)
	}
}

func TestWrapAsyncProducer(t *testing.T) {
	// the default for producers is a fire-and-forget model that doesn't return
	// successes
	t.Run("Without Successes", func(t *testing.T) {
		cfg := newIntegrationTestConfig(t)
		cfg.Producer.Return.Successes = false
		topic := topicName(t)

		mt := mocktracer.Start()
		defer mt.Stop()

		producer, err := sarama.NewAsyncProducer(kafkaBrokers, cfg)
		require.NoError(t, err)
		producer = WrapAsyncProducer(cfg, producer, WithDataStreams())
		defer func() {
			assert.NoError(t, producer.Close())
		}()

		msg1 := &sarama.ProducerMessage{
			Topic: topic,
			Value: sarama.StringEncoder("test 1"),
		}
		producer.Input() <- msg1

		waitForSpans(t, mt, 1, 5*time.Second)

		spans := mt.FinishedSpans()
		require.Len(t, spans, 1)
		{
			s := spans[0]
			assert.Equal(t, "kafka", s.Tag(ext.ServiceName))
			assert.Equal(t, "queue", s.Tag(ext.SpanType))
			assert.Equal(t, "Produce Topic "+topic, s.Tag(ext.ResourceName))
			assert.Equal(t, "kafka.produce", s.OperationName())

			// these tags are set in the finishProducerSpan function, but in this case it's never used, and instead we
			// automatically finish spans after being started because we don't have a way to know when they are finished.
			assert.Nil(t, s.Tag(ext.MessagingKafkaPartition))
			assert.Nil(t, s.Tag("offset"))

			assert.Equal(t, "IBM/sarama", s.Tag(ext.Component))
			assert.Equal(t, ext.SpanKindProducer, s.Tag(ext.SpanKind))
			assert.Equal(t, "kafka", s.Tag(ext.MessagingSystem))
			assert.Equal(t, topic, s.Tag("messaging.destination.name"))

			assertDSMProducerPathway(t, topic, msg1)
		}
	})

	t.Run("With Successes", func(t *testing.T) {
		cfg := newIntegrationTestConfig(t)
		cfg.Producer.Return.Successes = true
		topic := topicName(t)

		mt := mocktracer.Start()
		defer mt.Stop()

		producer, err := sarama.NewAsyncProducer(kafkaBrokers, cfg)
		require.NoError(t, err)
		producer = WrapAsyncProducer(cfg, producer, WithDataStreams())
		defer func() {
			assert.NoError(t, producer.Close())
		}()

		msg1 := &sarama.ProducerMessage{
			Topic: topic,
			Value: sarama.StringEncoder("test 1"),
		}
		producer.Input() <- msg1
		<-producer.Successes()

		spans := mt.FinishedSpans()
		require.Len(t, spans, 1)
		{
			s := spans[0]
			assert.Equal(t, "kafka", s.Tag(ext.ServiceName))
			assert.Equal(t, "queue", s.Tag(ext.SpanType))
			assert.Equal(t, "Produce Topic "+topic, s.Tag(ext.ResourceName))
			assert.Equal(t, "kafka.produce", s.OperationName())
			assert.Equal(t, float64(0), s.Tag(ext.MessagingKafkaPartition))
			assert.NotNil(t, s.Tag("offset"))
			assert.Equal(t, "IBM/sarama", s.Tag(ext.Component))
			assert.Equal(t, ext.SpanKindProducer, s.Tag(ext.SpanKind))
			assert.Equal(t, "kafka", s.Tag(ext.MessagingSystem))
			assert.Equal(t, topic, s.Tag("messaging.destination.name"))

			assertDSMProducerPathway(t, topic, msg1)
		}
	})
}

func TestWrapAsyncProducerDrainsSuccessesWhileInputIsBlocked(t *testing.T) {
	cfg := sarama.NewConfig()
	cfg.Version = sarama.V0_11_0_0
	cfg.Producer.Return.Successes = true
	raw := &blockedAsyncProducer{
		input:     make(chan *sarama.ProducerMessage),
		successes: make(chan *sarama.ProducerMessage),
		errors:    make(chan *sarama.ProducerError),
	}
	producer := WrapAsyncProducer(cfg, raw)

	blocked := &sarama.ProducerMessage{Topic: "blocked"}
	producer.Input() <- blocked

	completed := &sarama.ProducerMessage{Topic: "completed"}
	go func() {
		raw.successes <- completed
	}()

	select {
	case msg := <-producer.Successes():
		require.Same(t, completed, msg)
	case <-time.After(time.Second):
		t.Fatal("wrapped producer did not drain the underlying success")
	}

	select {
	case msg := <-raw.input:
		require.Same(t, blocked, msg)
	case <-time.After(time.Second):
		t.Fatal("wrapped producer did not forward the pending input")
	}

	go func() {
		raw.successes <- blocked
	}()

	select {
	case msg := <-producer.Successes():
		require.Same(t, blocked, msg)
	case <-time.After(time.Second):
		t.Fatal("wrapped producer did not return the pending input success")
	}

	close(raw.successes)
	select {
	case _, ok := <-producer.Successes():
		require.False(t, ok)
	case <-time.After(time.Second):
		t.Fatal("wrapped producer did not shut down after the underlying producer closed")
	}
}

func TestWrapAsyncProducerFinishesSpanOnDeliveryNotIntake(t *testing.T) {
	cfg := sarama.NewConfig()
	cfg.Version = sarama.V0_11_0_0
	raw := newBlockedAsyncProducer()

	mt := mocktracer.Start()
	defer mt.Stop()

	producer := WrapAsyncProducer(cfg, raw)
	blocked := &sarama.ProducerMessage{Topic: "blocked"}
	producer.Input() <- blocked

	require.Never(t, func() bool {
		return len(mt.FinishedSpans()) > 0
	}, 250*time.Millisecond, 25*time.Millisecond)

	select {
	case msg := <-raw.input:
		require.Same(t, blocked, msg)
	case <-time.After(time.Second):
		t.Fatal("wrapped producer did not forward the pending input")
	}

	require.Eventually(t, func() bool {
		return len(mt.FinishedSpans()) == 1
	}, time.Second, 10*time.Millisecond)
	span := mt.FinishedSpans()[0]
	assert.Equal(t, "kafka.produce", span.OperationName())
	assert.Nil(t, span.Tag(ext.MessagingKafkaPartition))
	assert.Nil(t, span.Tag("offset"))
	assert.Nil(t, span.Tag(ext.ErrorMsg))

	close(raw.successes)
	assertWrappedSuccessesClosed(t, producer)
}

func TestWrapAsyncProducerDrainsErrorsWhileInputIsBlocked(t *testing.T) {
	cfg := sarama.NewConfig()
	cfg.Version = sarama.V0_11_0_0
	cfg.Producer.Return.Successes = true
	raw := newBlockedAsyncProducer()

	mt := mocktracer.Start()
	defer mt.Stop()

	producer := WrapAsyncProducer(cfg, raw)
	first := &sarama.ProducerMessage{Topic: "first"}
	producer.Input() <- first
	select {
	case msg := <-raw.input:
		require.Same(t, first, msg)
	case <-time.After(time.Second):
		t.Fatal("wrapped producer did not forward the first message")
	}

	blocked := &sarama.ProducerMessage{Topic: "blocked"}
	producer.Input() <- blocked
	producerError := &sarama.ProducerError{Msg: first, Err: context.Canceled}
	go func() {
		raw.errors <- producerError
	}()

	select {
	case err := <-producer.Errors():
		require.Same(t, producerError, err)
	case <-time.After(time.Second):
		t.Fatal("wrapped producer did not drain the underlying error")
	}

	require.Eventually(t, func() bool {
		return len(mt.FinishedSpans()) == 1
	}, time.Second, 10*time.Millisecond)
	span := mt.FinishedSpans()[0]
	assert.Equal(t, "kafka.produce", span.OperationName())
	assert.Equal(t, producerError.Error(), span.Tag(ext.ErrorMsg))

	select {
	case msg := <-raw.input:
		require.Same(t, blocked, msg)
	case <-time.After(time.Second):
		t.Fatal("wrapped producer did not forward the pending input after the error")
	}

	close(raw.errors)
	close(raw.successes)
	assertWrappedSuccessesClosed(t, producer)
}

func TestWrapAsyncProducerFinishesPendingSpanOnClose(t *testing.T) {
	for _, exit := range []struct {
		name  string
		close func(*blockedAsyncProducer)
	}{
		{"successes closed", func(raw *blockedAsyncProducer) { close(raw.successes) }},
		{"errors closed", func(raw *blockedAsyncProducer) { close(raw.errors) }},
	} {
		t.Run(exit.name, func(t *testing.T) {
			cfg := sarama.NewConfig()
			cfg.Version = sarama.V0_11_0_0
			cfg.Producer.Return.Successes = true
			raw := newBlockedAsyncProducer()

			mt := mocktracer.Start()
			defer mt.Stop()

			producer := WrapAsyncProducer(cfg, raw)
			producer.Input() <- &sarama.ProducerMessage{Topic: "blocked"}
			exit.close(raw)
			assertWrappedSuccessesClosed(t, producer)

			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)
			assert.Equal(t, sarama.ErrShuttingDown.Error(), spans[0].Tag(ext.ErrorMsg))
		})
	}
}

type blockedAsyncProducer struct {
	sarama.AsyncProducer
	input     chan *sarama.ProducerMessage
	successes chan *sarama.ProducerMessage
	errors    chan *sarama.ProducerError
}

func newBlockedAsyncProducer() *blockedAsyncProducer {
	return &blockedAsyncProducer{
		input:     make(chan *sarama.ProducerMessage),
		successes: make(chan *sarama.ProducerMessage),
		errors:    make(chan *sarama.ProducerError),
	}
}

func assertWrappedSuccessesClosed(t *testing.T, producer sarama.AsyncProducer) {
	t.Helper()
	select {
	case _, ok := <-producer.Successes():
		require.False(t, ok)
	case <-time.After(time.Second):
		t.Fatal("wrapped producer did not shut down after the underlying producer closed")
	}
}

func TestWrapAsyncProducerIgnoresNilMessage(t *testing.T) {
	cfg := sarama.NewConfig()
	cfg.Version = sarama.V0_11_0_0
	raw := newBlockedAsyncProducer()

	mt := mocktracer.Start()
	defer mt.Stop()

	producer := WrapAsyncProducer(cfg, raw)
	producer.Input() <- nil
	msg := &sarama.ProducerMessage{Topic: "topic"}
	producer.Input() <- msg

	select {
	case got := <-raw.input:
		require.Same(t, msg, got)
	case <-time.After(time.Second):
		t.Fatal("wrapped producer did not forward the message after the nil one")
	}
	require.Eventually(t, func() bool {
		return len(mt.FinishedSpans()) == 1
	}, time.Second, 10*time.Millisecond)

	close(raw.successes)
	assertWrappedSuccessesClosed(t, producer)
}

func (p *blockedAsyncProducer) Input() chan<- *sarama.ProducerMessage {
	return p.input
}

func (p *blockedAsyncProducer) Successes() <-chan *sarama.ProducerMessage {
	return p.successes
}

func (p *blockedAsyncProducer) Errors() <-chan *sarama.ProducerError {
	return p.errors
}

func TestSyncProducerWithClusterID(t *testing.T) {
	cfg := newIntegrationTestConfig(t)
	topic := topicName(t)

	mt := mocktracer.Start()
	defer mt.Stop()

	producer, err := sarama.NewSyncProducer(kafkaBrokers, cfg)
	require.NoError(t, err)

	wrapped := WrapSyncProducer(cfg, producer, WithDataStreams(), WithBrokers(kafkaBrokers))

	// Wait for the async cluster ID fetch to complete
	require.Eventually(t, func() bool {
		return wrapped.(*syncProducer).cfg.ClusterID() != ""
	}, 5*time.Second, 10*time.Millisecond)

	clusterID := wrapped.(*syncProducer).cfg.ClusterID()

	msg1 := &sarama.ProducerMessage{
		Topic:    topic,
		Value:    sarama.StringEncoder("test 1"),
		Metadata: "test",
	}
	_, _, err = wrapped.SendMessage(msg1)
	require.NoError(t, err)

	spans := mt.FinishedSpans()
	require.Len(t, spans, 1)
	s := spans[0]

	// Verify cluster ID is set as a span tag
	assert.Equal(t, clusterID, s.Tag(ext.MessagingKafkaClusterID))
	assert.NotEmpty(t, clusterID)

	// Verify DSM pathway hash includes kafka_cluster_id in edge tags
	p, ok := datastreams.PathwayFromContext(datastreams.ExtractFromBase64Carrier(
		context.Background(), NewProducerMessageCarrier(msg1),
	))
	require.True(t, ok, "pathway not found in kafka message")

	expectedCtx, _ := tracer.SetDataStreamsCheckpoint(
		context.Background(),
		"direction:out", "topic:"+topic, "type:kafka", "kafka_cluster_id:"+clusterID,
	)
	expected, _ := datastreams.PathwayFromContext(expectedCtx)
	assert.NotEqual(t, expected.GetHash(), 0)
	assert.Equal(t, expected.GetHash(), p.GetHash())

	assert.NoError(t, wrapped.Close())
}

// TestStartProducerSpanCustomTagPrecedence is a regression test for a Codex
// review finding on PR #5007: WithProducerCustomTag lets a caller override a
// tag also set by the cached spanCfg base (e.g. component, span.kind).
// Custom tags must win on key collision, matching pre-migration behavior
// where custom-tag options were appended last in the option list. Uses
// startProducerSpan directly, no live broker needed.
func TestStartProducerSpanCustomTagPrecedence(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	cfg := new(config)
	defaults(cfg)
	cfg.producerCustomTags[ext.Component] = func(*sarama.ProducerMessage) any {
		return "custom-component"
	}
	spanCfg := newProducerSpanConfig(cfg)
	msg := &sarama.ProducerMessage{Topic: "test-topic"}

	span := startProducerSpan(cfg, spanCfg, sarama.MinVersion, msg)
	span.Finish()

	spans := mt.FinishedSpans()
	require.Len(t, spans, 1)
	assert.Equal(t, "custom-component", spans[0].Tag(ext.Component))
}

func TestSyncProducerBootstrapServers(t *testing.T) {
	for _, tt := range []struct {
		name     string
		opts     []Option
		expected any
	}{
		{name: "without brokers", expected: nil},
		{name: "with brokers", opts: []Option{WithBrokers([]string{"broker-1:9092", "broker-2:9092"})}, expected: "broker-1:9092,broker-2:9092"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()

			mp := mocks.NewSyncProducer(t, nil)
			mp.ExpectSendMessageAndSucceed()
			// Data streams is disabled, so no cluster ID fetch is started.
			p := WrapSyncProducer(nil, mp, tt.opts...)
			assert.Empty(t, p.(*syncProducer).closeAsync)

			_, _, err := p.SendMessage(&sarama.ProducerMessage{Topic: "test-topic", Value: sarama.StringEncoder("test")})
			require.NoError(t, err)
			require.NoError(t, p.Close())

			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)
			assert.Equal(t, tt.expected, spans[0].Tag(ext.KafkaBootstrapServers))
		})
	}
}

// TestAsyncProducerAsyncCloseDoesNotWaitForClusterIDFetch checks that
// AsyncClose returns at once while the cluster ID fetch waits for a stalled
// broker.
func TestAsyncProducerAsyncCloseDoesNotWaitForClusterIDFetch(t *testing.T) {
	addr, waitForFetch := newStalledBroker(t)
	cfg := sarama.NewConfig()
	cfg.Version = sarama.V0_11_0_0
	p := WrapAsyncProducer(cfg, mocks.NewAsyncProducer(t, cfg), WithDataStreams(), WithBrokers([]string{addr}))
	waitForFetch()

	start := time.Now()
	p.AsyncClose()
	assert.Less(t, time.Since(start), 5*time.Second, "AsyncClose must not wait for the broker's network timeout")
	for range p.Errors() {
	}
}

// TestCloseDoesNotWaitForClusterIDFetch checks that the synchronous Close of
// the producers and the consumer returns at once while the cluster ID fetch
// waits for a stalled broker.
func TestCloseDoesNotWaitForClusterIDFetch(t *testing.T) {
	cfg := sarama.NewConfig()
	cfg.Version = sarama.V0_11_0_0
	for name, newClient := range map[string]func(t *testing.T, addr string) interface{ Close() error }{
		"sync producer": func(t *testing.T, addr string) interface{ Close() error } {
			return WrapSyncProducer(cfg, mocks.NewSyncProducer(t, cfg), WithDataStreams(), WithBrokers([]string{addr}))
		},
		"async producer": func(t *testing.T, addr string) interface{ Close() error } {
			return WrapAsyncProducer(cfg, mocks.NewAsyncProducer(t, cfg), WithDataStreams(), WithBrokers([]string{addr}))
		},
		"consumer": func(t *testing.T, addr string) interface{ Close() error } {
			return WrapConsumer(mocks.NewConsumer(t, cfg), WithDataStreams(), WithBrokers([]string{addr}))
		},
	} {
		t.Run(name, func(t *testing.T) {
			addr, waitForFetch := newStalledBroker(t)
			c := newClient(t, addr)
			waitForFetch()

			start := time.Now()
			assert.NoError(t, c.Close())
			assert.Less(t, time.Since(start), 5*time.Second, "Close must not wait for the broker's network timeout")
		})
	}
}

func TestMessageErrors(t *testing.T) {
	m1, m2, m3 := &sarama.ProducerMessage{}, &sarama.ProducerMessage{}, &sarama.ProducerMessage{}
	msgs := []*sarama.ProducerMessage{m1, m2, m3}
	plain := errors.New("broker down")
	perr := errors.New("message too large")

	for _, tc := range []struct {
		name string
		err  error
		want []error
	}{
		{name: "nil", err: nil, want: []error{nil, nil, nil}},
		{name: "plain error applies to every message", err: plain, want: []error{plain, plain, plain}},
		{name: "empty producer errors apply to every message", err: sarama.ProducerErrors{}, want: nil},
		{
			name: "partial failure",
			err:  sarama.ProducerErrors{{Msg: m2, Err: perr}},
			want: []error{nil, perr, nil},
		},
		{
			name: "wrapped partial failure",
			err:  fmt.Errorf("send: %w", sarama.ProducerErrors{{Msg: m3, Err: perr}, nil}),
			want: []error{nil, nil, perr},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := messageErrors(msgs, tc.err)
			if tc.want == nil {
				// An empty ProducerErrors carries no per message detail, so the
				// batch error is applied to every message.
				tc.want = []error{tc.err, tc.err, tc.err}
			}
			assert.Equal(t, tc.want, got)
		})
	}
}
