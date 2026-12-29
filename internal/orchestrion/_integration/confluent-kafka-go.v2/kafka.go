// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

//go:build (linux || !githubci) && !windows

package kafka

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/confluentinc/confluent-kafka-go/v2/kafka"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kafkatest "github.com/testcontainers/testcontainers-go/modules/kafka"

	"github.com/DataDog/dd-trace-go/instrumentation/testutils/containers/v2"

	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/kafkaclusterid"
	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion/_integration/internal/trace"
)

var (
	topic         = "confluent_kafka_v2_default_test"
	consumerGroup = "confluent_kafka_v2_default_test"
	partition     = int32(0)
)

type TestCase struct {
	container *kafkatest.KafkaContainer
	addr      []string
	clusterID string
}

func (tc *TestCase) Setup(_ context.Context, t *testing.T) {
	containers.SkipIfProviderIsNotHealthy(t)
	container, addr := containers.StartKafkaTestContainer(t, []string{topic})
	tc.container = container
	tc.addr = []string{addr}
}

func (tc *TestCase) Run(ctx context.Context, t *testing.T) {
	tc.produceMessage(t)
	tc.consumeMessage(ctx, t)
	tc.produceMessageWithNilDeliveryChannel(t)
	tc.consumeMessageFromNilDeliveryChannel(ctx, t)
	// The previous steps leave a produce span active in the goroutine-local
	// context Orchestrion keeps, which would become the parent of the spans
	// of this step. Run it as a subtest, in a new goroutine, so its spans
	// start their own trace.
	t.Run("cluster-id", func(t *testing.T) {
		tc.produceAndConsumeWithClusterID(ctx, t)
	})
	if t.Failed() {
		t.FailNow()
	}
	// Runs last: it leaves unread messages on the topic that the steps above
	// would consume.
	tc.closeProducerWithBlockedDeliveryForwarder(t)
}

func (tc *TestCase) kafkaBootstrapServers() string {
	return strings.Join(tc.addr, ",")
}

func (tc *TestCase) produceMessage(t *testing.T) {
	t.Helper()

	cfg := &kafka.ConfigMap{
		"bootstrap.servers":   tc.kafkaBootstrapServers(),
		"go.delivery.reports": true,
	}
	delivery := make(chan kafka.Event, 1)

	producer, err := kafka.NewProducer(cfg)
	require.NoError(t, err, "failed to create producer")
	defer func() {
		<-delivery
		producer.Close()
	}()

	err = producer.Produce(&kafka.Message{
		TopicPartition: kafka.TopicPartition{
			Topic:     &topic,
			Partition: partition,
		},
		Key:   []byte("key2"),
		Value: []byte("value2"),
	}, delivery)
	require.NoError(t, err, "failed to send message")
}

func (tc *TestCase) produceMessageWithNilDeliveryChannel(t *testing.T) {
	t.Helper()

	cfg := &kafka.ConfigMap{
		"bootstrap.servers":   tc.kafkaBootstrapServers(),
		"go.delivery.reports": true,
	}

	producer, err := kafka.NewProducer(cfg)
	require.NoError(t, err, "failed to create producer")
	defer func() {
		// Close always runs, even if the wait fails: assert does not stop
		// the goroutine like require does.
		defer producer.Close()
		// Wait until the delivery report is in Events(), but do not read it,
		// so Close runs with the report unread. Flush cannot be used for
		// this: it counts unread events and would wait for its full timeout.
		assert.Eventually(t, func() bool { return len(producer.Events()) > 0 },
			15*time.Second, 10*time.Millisecond, "no delivery report in Events()")
	}()

	err = producer.Produce(&kafka.Message{
		TopicPartition: kafka.TopicPartition{
			Topic:     &topic,
			Partition: partition,
		},
		Key:   []byte("key3"),
		Value: []byte("value3"),
	}, nil)
	require.NoError(t, err, "failed to send message")
}

// closeProducerWithBlockedDeliveryForwarder closes a producer while a delivery
// report forwarder is blocked sending to a full Events() channel. Without
// coordination between Close and the forwarder, the send panics with "send on
// closed channel" and crashes the test binary (#5806).
func (tc *TestCase) closeProducerWithBlockedDeliveryForwarder(t *testing.T) {
	t.Helper()

	cfg := &kafka.ConfigMap{
		"bootstrap.servers":      tc.kafkaBootstrapServers(),
		"go.delivery.reports":    true,
		"go.events.channel.size": 1,
	}
	producer, err := kafka.NewProducer(cfg)
	require.NoError(t, err, "failed to create producer")
	defer producer.Close()

	// With a nil delivery channel, the instrumentation forwards each delivery
	// report to Events(). Nothing reads Events(), so the first report fills
	// its one slot and the next forwarder blocks on its send.
	for i := range 3 {
		err = producer.Produce(&kafka.Message{
			TopicPartition: kafka.TopicPartition{Topic: &topic, Partition: partition},
			Key:            fmt.Appendf(nil, "close-key%d", i),
			Value:          []byte("close-value"),
		}, nil)
		require.NoError(t, err, "failed to send message")
	}
	// Producer.Len counts unsent messages, undelivered reports and unread
	// Events(). It drops to 1 once the broker has acked all messages and only
	// the report in Events() is unread: the other reports are then held by
	// forwarders that cannot send them, because Events() is full.
	require.Eventually(t, func() bool {
		return len(producer.Events()) == 1 && producer.Len() == 1
	}, 15*time.Second, 10*time.Millisecond, "delivery forwarders not blocked on a full Events() channel")
}

func (tc *TestCase) consumeMessage(_ context.Context, t *testing.T) {
	t.Helper()

	cfg := &kafka.ConfigMap{
		"group.id":                 consumerGroup,
		"bootstrap.servers":        tc.kafkaBootstrapServers(),
		"fetch.wait.max.ms":        500,
		"socket.timeout.ms":        1500,
		"session.timeout.ms":       1500,
		"enable.auto.offset.store": false,
	}
	c, err := kafka.NewConsumer(cfg)
	require.NoError(t, err, "failed to create consumer")
	defer c.Close()

	err = c.Assign([]kafka.TopicPartition{
		{Topic: &topic, Partition: 0},
	})
	require.NoError(t, err)

	m, err := backoff.RetryWithData(
		func() (*kafka.Message, error) { return c.ReadMessage(3 * time.Second) },
		backoff.NewExponentialBackOff(),
	)
	require.NoError(t, err)

	_, err = c.CommitMessage(m)
	require.NoError(t, err)

	require.Equal(t, "key2", string(m.Key))
}

func (tc *TestCase) consumeMessageFromNilDeliveryChannel(_ context.Context, t *testing.T) {
	t.Helper()

	cfg := &kafka.ConfigMap{
		"group.id":                 consumerGroup,
		"bootstrap.servers":        tc.kafkaBootstrapServers(),
		"fetch.wait.max.ms":        500,
		"socket.timeout.ms":        1500,
		"session.timeout.ms":       1500,
		"enable.auto.offset.store": false,
	}
	c, err := kafka.NewConsumer(cfg)
	require.NoError(t, err, "failed to create consumer")
	defer c.Close()

	err = c.Assign([]kafka.TopicPartition{
		{Topic: &topic, Partition: 0, Offset: kafka.OffsetStored},
	})
	require.NoError(t, err)

	m, err := backoff.RetryWithData(
		func() (*kafka.Message, error) { return c.ReadMessage(3 * time.Second) },
		backoff.NewExponentialBackOff(),
	)
	require.NoError(t, err)

	_, err = c.CommitMessage(m)
	require.NoError(t, err)

	require.Equal(t, "key3", string(m.Key))
}

// produceAndConsumeWithClusterID produces and consumes two messages with a
// new producer and consumer. The first message starts the cluster ID lookup,
// so the second one is tagged with the cluster ID.
func (tc *TestCase) produceAndConsumeWithClusterID(ctx context.Context, t *testing.T) {
	t.Helper()

	admin, err := kafka.NewAdminClient(&kafka.ConfigMap{"bootstrap.servers": tc.kafkaBootstrapServers()})
	require.NoError(t, err)
	tc.clusterID, err = admin.ClusterID(ctx)
	admin.Close()
	require.NoError(t, err)
	require.NotEmpty(t, tc.clusterID)

	producer, err := kafka.NewProducer(&kafka.ConfigMap{
		"bootstrap.servers":   tc.kafkaBootstrapServers(),
		"go.delivery.reports": true,
	})
	require.NoError(t, err, "failed to create producer")
	var first kafka.TopicPartition
	found := kafkaclusterid.Found()
	for i, key := range []string{"cluster-id-1", "cluster-id-2"} {
		if i > 0 {
			// Wait for the lookup started by the first message.
			kafkaclusterid.Wait(t, found)
		}
		delivery := make(chan kafka.Event, 1)
		err = producer.Produce(&kafka.Message{
			TopicPartition: kafka.TopicPartition{Topic: &topic, Partition: partition},
			Key:            []byte(key),
			Value:          []byte(key),
		}, delivery)
		require.NoError(t, err, "failed to send message")
		msg := (<-delivery).(*kafka.Message)
		require.NoError(t, msg.TopicPartition.Error)
		if i == 0 {
			first = msg.TopicPartition
		}
	}
	producer.Close()

	c, err := kafka.NewConsumer(&kafka.ConfigMap{
		"group.id":                 consumerGroup + "_cluster_id",
		"bootstrap.servers":        tc.kafkaBootstrapServers(),
		"fetch.wait.max.ms":        500,
		"socket.timeout.ms":        1500,
		"session.timeout.ms":       1500,
		"enable.auto.offset.store": false,
	})
	require.NoError(t, err, "failed to create consumer")
	defer c.Close()
	require.NoError(t, c.Assign([]kafka.TopicPartition{first}))
	found = kafkaclusterid.Found()
	for i, key := range []string{"cluster-id-1", "cluster-id-2"} {
		if i > 0 {
			// Wait for the lookup started by the first message.
			kafkaclusterid.Wait(t, found)
		}
		m, err := backoff.RetryWithData(
			func() (*kafka.Message, error) { return c.ReadMessage(3 * time.Second) },
			backoff.NewExponentialBackOff(),
		)
		require.NoError(t, err)
		require.Equal(t, key, string(m.Key))
	}
}

func (tc *TestCase) ExpectedTraces() trace.Traces {
	return trace.Traces{
		{
			Tags: map[string]any{
				"name":     "kafka.produce",
				"resource": "Produce Topic " + topic,
			},
			Meta: map[string]string{
				"span.kind":                         "producer",
				"component":                         "confluentinc/confluent-kafka-go/kafka.v2",
				"messaging.kafka.bootstrap.servers": "localhost",
				"messaging.kafka.cluster_id":        tc.clusterID,
			},
			Children: trace.Traces{
				{
					Tags: map[string]any{
						"name":     "kafka.consume",
						"resource": "Consume Topic " + topic,
					},
					Meta: map[string]string{
						"span.kind":                  "consumer",
						"component":                  "confluentinc/confluent-kafka-go/kafka.v2",
						"messaging.kafka.cluster_id": tc.clusterID,
					},
				},
			},
		},
		{
			Tags: map[string]any{
				"name":     "kafka.produce",
				"type":     "queue",
				"service":  "kafka",
				"resource": "Produce Topic " + topic,
			},
			Meta: map[string]string{
				"span.kind":        "producer",
				"component":        "confluentinc/confluent-kafka-go/kafka.v2",
				"messaging.system": "kafka",
			},
			Children: trace.Traces{
				{
					Tags: map[string]any{
						"name":     "kafka.consume",
						"type":     "queue",
						"service":  "kafka",
						"resource": "Consume Topic " + topic,
					},
					Meta: map[string]string{
						"span.kind":                         "consumer",
						"component":                         "confluentinc/confluent-kafka-go/kafka.v2",
						"messaging.system":                  "kafka",
						"messaging.kafka.bootstrap.servers": "localhost",
					},
				},
			},
		}, {
			Tags: map[string]any{
				"name":     "kafka.produce",
				"type":     "queue",
				"service":  "kafka",
				"resource": "Produce Topic " + topic,
			},
			Meta: map[string]string{
				"span.kind":        "producer",
				"component":        "confluentinc/confluent-kafka-go/kafka.v2",
				"messaging.system": "kafka",
			},
			Children: trace.Traces{
				{
					Tags: map[string]any{
						"name":     "kafka.consume",
						"type":     "queue",
						"service":  "kafka",
						"resource": "Consume Topic " + topic,
					},
					Meta: map[string]string{
						"span.kind":                         "consumer",
						"component":                         "confluentinc/confluent-kafka-go/kafka.v2",
						"messaging.system":                  "kafka",
						"messaging.kafka.bootstrap.servers": "localhost",
					},
				},
			},
		},
	}
}
