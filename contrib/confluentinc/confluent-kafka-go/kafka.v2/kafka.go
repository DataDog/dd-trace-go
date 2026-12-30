// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

// Package kafka provides functions to trace the confluentinc/confluent-kafka-go package (https://github.com/confluentinc/confluent-kafka-go).
package kafka // import "github.com/DataDog/dd-trace-go/contrib/confluentinc/confluent-kafka-go/kafka.v2/v2"

import (
	"context"
	"time"

	"github.com/confluentinc/confluent-kafka-go/v2/kafka"

	"github.com/DataDog/dd-trace-go/v2/contrib/confluentinc/confluent-kafka-go/kafkatrace"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"
)

const (
	componentName = instrumentation.PackageConfluentKafkaGoV2
	pkgPath       = "contrib/confluentinc/confluent-kafka-go/kafka.v2"
)

var instr *instrumentation.Instrumentation

func init() {
	instr = instrumentation.Load(componentName)
}

func newKafkaTracer(opts ...Option) *kafkatrace.Tracer {
	v, _ := kafka.LibraryVersion()
	return kafkatrace.NewKafkaTracer(instr, kafkatrace.CKGoVersion2, v, opts...)
}

// NewConsumer calls kafka.NewConsumer and wraps the resulting Consumer.
func NewConsumer(conf *kafka.ConfigMap, opts ...Option) (*Consumer, error) {
	c, err := kafka.NewConsumer(conf)
	if err != nil {
		return nil, err
	}
	opts = append(opts, WithConfig(conf))
	return WrapConsumer(c, opts...), nil
}

// NewProducer calls kafka.NewProducer and wraps the resulting Producer.
func NewProducer(conf *kafka.ConfigMap, opts ...Option) (*Producer, error) {
	p, err := kafka.NewProducer(conf)
	if err != nil {
		return nil, err
	}
	opts = append(opts, WithConfig(conf))
	return WrapProducer(p, opts...), nil
}

// A Consumer wraps a kafka.Consumer.
type Consumer struct {
	*kafka.Consumer
	tracer    *kafkatrace.Tracer
	events    chan kafka.Event
	clusterID *kafkatrace.ClusterIDFetch
}

// WrapConsumer wraps a kafka.Consumer so that any consumed events are traced.
//
// The consumer configuration is not readable from a kafka.Consumer. Pass
// WithConfig with the ConfigMap the consumer was created with to tag the
// consumer group and the bootstrap servers. NewConsumer does this.
func WrapConsumer(c *kafka.Consumer, opts ...Option) *Consumer {
	wrapped := &Consumer{
		Consumer: c,
		tracer:   newKafkaTracer(opts...),
	}
	instr.Logger().Debug("%s: Wrapping Consumer: %#v", pkgPath, wrapped.tracer)
	// The cluster ID is fetched asynchronously for the span tags and data
	// streams monitoring. Close cancels the fetch and waits for it, up to the
	// 2s lookup timeout, because the librdkafka call ignores cancellation.
	wrapped.clusterID = kafkatrace.NewClusterIDFetch(wrapped.tracer, func() (kafkatrace.ClusterIDClient, error) {
		// The admin client is created from the consumer handle, so it reuses
		// the consumer's connections and configuration.
		admin, err := kafka.NewAdminClientFromConsumer(c)
		if err != nil {
			return nil, err
		}
		return clusterIDClient{AdminClient: admin, closed: c.IsClosed}, nil
	})
	wrapped.events = kafkatrace.WrapConsumeEventsChannel(wrapped.tracer, c.Events(), c, func(evt kafka.Event) kafkatrace.Event {
		if _, ok := evt.(*kafka.Message); ok {
			wrapped.clusterID.Start()
		}
		return wrapEvent(evt)
	})
	// Data streams monitoring uses the cluster ID in its checkpoints and
	// backlogs, so fetch it right away to have it as early as possible.
	if wrapped.tracer.DSMEnabled() {
		wrapped.clusterID.Start()
	}
	return wrapped
}

// Close calls the underlying Consumer.Close and if polling is enabled, finishes
// any remaining span.
func (c *Consumer) Close() error {
	c.BeforeClose()
	err := c.Consumer.Close()
	c.AfterClose()
	return err
}

// BeforeClose stops the cluster ID fetch if it is still running. The otelc
// hooks call it before kafka.Consumer.Close.
func (c *Consumer) BeforeClose() {
	c.clusterID.Close()
}

// AfterClose finishes the remaining span when c does not consume through the
// events channel. The otelc hooks call it after kafka.Consumer.Close.
func (c *Consumer) AfterClose() {
	// we only close the previous span if consuming via the events channel is
	// not enabled, because otherwise there would be a data race from the
	// consuming goroutine.
	if c.events == nil && c.tracer.PrevSpan != nil {
		c.tracer.PrevSpan.Finish()
		c.tracer.PrevSpan = nil
	}
}

// Events returns the kafka Events channel (if enabled). msg events will be
// traced.
func (c *Consumer) Events() chan kafka.Event {
	return c.events
}

// Poll polls the consumer for messages or events. msg will be
// traced.
func (c *Consumer) Poll(timeoutMS int) (event kafka.Event) {
	c.BeforePoll()
	evt := c.Consumer.Poll(timeoutMS)
	c.AfterPoll(evt)
	return evt
}

// BeforePoll finishes the span of the previous message. The otelc hooks call
// it before kafka.Consumer.Poll.
func (c *Consumer) BeforePoll() {
	if c.tracer.PrevSpan != nil {
		c.tracer.PrevSpan.Finish()
		c.tracer.PrevSpan = nil
	}
}

// AfterPoll starts a span when evt is a message, and tracks the committed
// offsets when it is an OffsetsCommitted event. The otelc hooks call it after
// kafka.Consumer.Poll.
func (c *Consumer) AfterPoll(evt kafka.Event) {
	if msg, ok := evt.(*kafka.Message); ok {
		c.clusterID.Start()
		tMsg := wrapMessage(msg)
		c.tracer.SetConsumeCheckpoint(tMsg)
		c.tracer.PrevSpan = c.tracer.StartConsumeSpan(tMsg)
	} else if offset, ok := evt.(kafka.OffsetsCommitted); ok {
		tOffsets := wrapTopicPartitions(offset.Offsets)
		c.tracer.TrackCommitOffsets(tOffsets, offset.Error)
		c.tracer.TrackHighWatermarkOffset(tOffsets, c.Consumer)
	}
}

// ReadMessage polls the consumer for a message. msg will be traced.
func (c *Consumer) ReadMessage(timeout time.Duration) (*kafka.Message, error) {
	c.BeforePoll()
	msg, err := c.Consumer.ReadMessage(timeout)
	if err != nil {
		return nil, err
	}
	c.clusterID.Start()
	tMsg := wrapMessage(msg)
	c.tracer.SetConsumeCheckpoint(tMsg)
	c.tracer.PrevSpan = c.tracer.StartConsumeSpan(tMsg)
	return msg, nil
}

// Commit commits current offsets and tracks the commit offsets if data streams is enabled.
func (c *Consumer) Commit() ([]kafka.TopicPartition, error) {
	tps, err := c.Consumer.Commit()
	c.AfterCommit(tps, err)
	return tps, err
}

// CommitMessage commits a message and tracks the commit offsets if data streams is enabled.
func (c *Consumer) CommitMessage(msg *kafka.Message) ([]kafka.TopicPartition, error) {
	tps, err := c.Consumer.CommitMessage(msg)
	c.AfterCommit(tps, err)
	return tps, err
}

// CommitOffsets commits provided offsets and tracks the commit offsets if data streams is enabled.
func (c *Consumer) CommitOffsets(offsets []kafka.TopicPartition) ([]kafka.TopicPartition, error) {
	tps, err := c.Consumer.CommitOffsets(offsets)
	c.AfterCommit(tps, err)
	return tps, err
}

// AfterCommit tracks the offsets a commit returned, if data streams is
// enabled. The otelc hooks call it after kafka.Consumer.Commit,
// kafka.Consumer.CommitMessage and kafka.Consumer.CommitOffsets.
func (c *Consumer) AfterCommit(tps []kafka.TopicPartition, err error) {
	tOffsets := wrapTopicPartitions(tps)
	c.tracer.TrackCommitOffsets(tOffsets, err)
	c.tracer.TrackHighWatermarkOffset(tOffsets, c.Consumer)
}

// A Producer wraps a kafka.Producer.
type Producer struct {
	*kafka.Producer
	tracer         *kafkatrace.Tracer
	produceChannel chan *kafka.Message
	produceDone    <-chan struct{} // closed when produceChannel is drained
	events         chan kafka.Event
	clusterID      *kafkatrace.ClusterIDFetch
	deliveryGuard  *kafkatrace.DeliveryGuard
}

// WrapProducer wraps a kafka.Producer so requests are traced.
//
// The producer configuration is not readable from a kafka.Producer. Pass
// WithConfig with the ConfigMap the producer was created with to tag the
// bootstrap servers. NewProducer does this.
func WrapProducer(p *kafka.Producer, opts ...Option) *Producer {
	wrapped := &Producer{
		Producer:      p,
		tracer:        newKafkaTracer(opts...),
		events:        p.Events(),
		deliveryGuard: kafkatrace.NewDeliveryGuard(),
	}
	instr.Logger().Debug("%s: Wrapping Producer: %#v", pkgPath, wrapped.tracer)
	// The cluster ID is fetched asynchronously for the span tags and data
	// streams monitoring. Close cancels the fetch and waits for it, up to the
	// 2s lookup timeout, because the librdkafka call ignores cancellation.
	wrapped.clusterID = kafkatrace.NewClusterIDFetch(wrapped.tracer, func() (kafkatrace.ClusterIDClient, error) {
		// The admin client is created from the producer handle, so it reuses
		// the producer's connections and configuration.
		admin, err := kafka.NewAdminClientFromProducer(p)
		if err != nil {
			return nil, err
		}
		return clusterIDClient{AdminClient: admin, closed: p.IsClosed}, nil
	})
	wrapped.produceChannel, wrapped.produceDone = kafkatrace.WrapProduceChannelWithDone(wrapped.tracer, p.ProduceChannel(), func(msg *kafka.Message) kafkatrace.Message {
		wrapped.clusterID.Start()
		return wrapMessage(msg)
	})
	if wrapped.tracer.DSMEnabled() {
		wrapped.events = kafkatrace.WrapProduceEventsChannel(wrapped.tracer, p.Events(), wrapEvent)
		// Data streams monitoring uses the cluster ID in its checkpoints and
		// backlogs, so fetch it right away to have it as early as possible.
		wrapped.clusterID.Start()
	}
	return wrapped
}

// Events returns the kafka Events channel (if enabled). msg events will be monitored
// with data streams monitoring (if enabled)
func (p *Producer) Events() chan kafka.Event {
	return p.events
}

// Close calls the underlying Producer.Close and also closes the internal
// wrapping producer channel.
func (p *Producer) Close() {
	p.BeforeClose()
	p.Producer.Close()
}

// BeforeClose closes the channel [Producer.ProduceChannel] returns, waits until
// the messages already sent on it are forwarded, stops the forwarding of
// delivery reports to the events channel, and stops the cluster ID fetch if it
// is still running. The otelc hooks call it before kafka.Producer.Close.
func (p *Producer) BeforeClose() {
	// Wait until the messages already sent on the produce channel are
	// forwarded, so the producer does not close its own produce channel while
	// they are still being sent on it.
	close(p.produceChannel)
	<-p.produceDone
	// Stop the forwarders that send delivery reports to the events channel:
	// kafka.Producer.Close closes that channel, so a send still in flight
	// would panic.
	p.deliveryGuard.Close()
	// Stop the cluster ID fetch if it is still running
	p.clusterID.Close()
}

// Produce calls the underlying Producer.Produce and traces the request.
func (p *Producer) Produce(msg *kafka.Message, deliveryChan chan kafka.Event) error {
	deliveryChan, afterProduce := p.BeforeProduce(msg, deliveryChan)
	err := p.Producer.Produce(msg, deliveryChan)
	afterProduce(err)
	return err
}

// BeforeProduce starts the span for msg. It returns the delivery channel to
// pass on to the underlying Produce, and a function to call with the error
// Produce returns. The otelc hooks call it around kafka.Producer.Produce.
func (p *Producer) BeforeProduce(msg *kafka.Message, deliveryChan chan kafka.Event) (chan kafka.Event, func(error)) {
	p.clusterID.Start()
	tMsg := wrapMessage(msg)
	span := p.tracer.StartProduceSpan(tMsg)

	var errChan chan error

	if deliveryChan == nil {
		deliveryChan = p.events
	}
	// The events channels are closed by Close, so forwarding to them is guarded.
	// p.events covers the nil redirect and Events(). With data streams enabled,
	// p.events is a wrapped channel, so the raw channel handed out by the
	// embedded Producer.Events() needs a separate check.
	var guard *kafkatrace.DeliveryGuard
	if deliveryChan == p.events || deliveryChan == p.Producer.Events() {
		guard = p.deliveryGuard
	}

	deliveryChan, errChan = kafkatrace.WrapDeliveryChannelGuarded(p.tracer, deliveryChan, guard, span, wrapEvent)

	p.tracer.SetProduceCheckpoint(tMsg)

	return deliveryChan, func(err error) {
		if err == nil {
			return
		}
		if errChan != nil {
			errChan <- err
		} else {
			// with no delivery channel or enqueue error, finish immediately
			span.Finish(tracer.WithError(err))
		}
	}
}

// ProduceChannel returns a channel which can receive kafka Messages and will
// send them to the underlying producer channel.
func (p *Producer) ProduceChannel() chan *kafka.Message {
	return p.produceChannel
}

// clusterIDClient is an AdminClient derived from a consumer or producer. The
// derived client shares the native handle of that client, which Close on the
// embedded kafka.Consumer or kafka.Producer destroys without the wrapper
// knowing. Each attempt checks the client first and stops the lookup once it
// is closed. An attempt that is running when the client is closed is not
// covered: close the wrapper, not the embedded client.
type clusterIDClient struct {
	*kafka.AdminClient
	closed func() bool
}

func (c clusterIDClient) ClusterID(ctx context.Context) (string, error) {
	if c.closed() {
		return "", kafkatrace.ErrClientClosed
	}
	return c.AdminClient.ClusterID(ctx)
}
