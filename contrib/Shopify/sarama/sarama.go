// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

// Package sarama provides functions to trace the Shopify/sarama package (https://github.com/Shopify/sarama).
//
// Deprecated: github.com/Shopify/sarama is no longer maintained. Please migrate to github.com/IBM/sarama
// and use the corresponding integration. This integration will be removed in a future release.
package sarama // import "github.com/DataDog/dd-trace-go/contrib/Shopify/sarama/v2"

import (
	"context"
	"math"
	"strings"

	"github.com/DataDog/dd-trace-go/v2/datastreams"
	"github.com/DataDog/dd-trace-go/v2/datastreams/options"
	"github.com/DataDog/dd-trace-go/v2/ddtrace"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"

	"github.com/Shopify/sarama"
)

var instr *instrumentation.Instrumentation

func init() {
	instr = instrumentation.Load(instrumentation.PackageShopifySarama)
}

type partitionConsumer struct {
	sarama.PartitionConsumer
	messages   chan *sarama.ConsumerMessage
	closeAsync []func()
}

// Close shuts down the partition consumer and cancels any in-flight async jobs.
func (pc *partitionConsumer) Close() error {
	for _, stop := range pc.closeAsync {
		stop()
	}
	return pc.PartitionConsumer.Close()
}

// Messages returns the read channel for the messages that are returned by
// the broker.
func (pc *partitionConsumer) Messages() <-chan *sarama.ConsumerMessage {
	return pc.messages
}

// newConsumerSpanConfig builds the base StartSpanConfig holding the tags
// that stay constant for every message consumed through a consumer with the
// given config, so per-message calls don't need to rebuild them.
func newConsumerSpanConfig(cfg *config) *tracer.StartSpanConfig {
	opts := []tracer.StartSpanOption{
		instrumentation.ServiceNameWithSource(cfg.consumerServiceName, cfg.serviceSource),
		tracer.SpanType(ext.SpanTypeMessageConsumer),
		tracer.Tag(ext.Component, instrumentation.PackageShopifySarama),
		tracer.Tag(ext.SpanKind, ext.SpanKindConsumer),
		tracer.Tag(ext.MessagingSystem, ext.MessagingSystemKafka),
		tracer.Measured(),
	}
	if !math.IsNaN(cfg.analyticsRate) {
		opts = append(opts, tracer.Tag(ext.EventSampleRate, cfg.analyticsRate))
	}
	if len(cfg.brokerAddrs) > 0 {
		opts = append(opts, tracer.Tag(ext.KafkaBootstrapServers, strings.Join(cfg.brokerAddrs, ",")))
	}
	return tracer.NewStartSpanConfig(opts...)
}

// WrapPartitionConsumer wraps a sarama.PartitionConsumer causing each received
// message to be traced.
// Deprecated: use `IBM/sarama` instead.
func WrapPartitionConsumer(pc sarama.PartitionConsumer, opts ...Option) sarama.PartitionConsumer {
	cfg := new(config)
	defaults(cfg)
	for _, opt := range opts {
		opt.apply(cfg)
	}
	wrapped := wrapPartitionConsumer(pc, cfg)
	// Each call starts a fetch of its own, so wrapping N partition consumers
	// starts N fetches. Wrap the consumer instead to share one fetch.
	if cfg.dataStreamsEnabled && len(cfg.brokerAddrs) > 0 {
		wrapped.closeAsync = append(wrapped.closeAsync, startClusterIDFetch(cfg))
	}
	return wrapped
}

// wrapPartitionConsumer wraps pc with the given config. It does not start a
// cluster ID fetch: the owner of cfg is responsible for it.
func wrapPartitionConsumer(pc sarama.PartitionConsumer, cfg *config) *partitionConsumer {
	instr.Logger().Debug("contrib/Shopify/sarama: Wrapping Partition Consumer: %#v", cfg)
	wrapped := &partitionConsumer{
		PartitionConsumer: pc,
		messages:          make(chan *sarama.ConsumerMessage),
	}
	spanCfg := newConsumerSpanConfig(cfg)
	go func() {
		msgs := pc.Messages()
		var prev *tracer.Span
		for msg := range msgs {
			// create the next span from the message. Partition/offset/topic
			// and the cluster ID (fetched asynchronously in the background
			// after the consumer is wrapped, see startClusterIDFetch) are
			// genuinely per-message/mutable, so they stay dynamic instead of
			// moving into the static spanCfg base.
			tags := map[string]any{
				ext.ResourceName:            "Consume Topic " + msg.Topic,
				ext.MessagingKafkaPartition: msg.Partition,
				"offset":                    msg.Offset,
			}
			if clusterID := cfg.ClusterID(); clusterID != "" {
				tags[ext.MessagingKafkaClusterID] = clusterID
			}
			opts := []tracer.StartSpanOption{
				tracer.WithTags(tags),
				tracer.WithStartSpanConfig(spanCfg),
			}
			// kafka supports headers, so try to extract a span context
			carrier := NewConsumerMessageCarrier(msg)
			if spanctx, err := tracer.Extract(carrier); err == nil {
				// If there are span links as a result of context extraction, add them as a StartSpanOption
				if spanctx != nil && spanctx.SpanLinks() != nil {
					opts = append(opts, tracer.WithSpanLinks(spanctx.SpanLinks()))
				}
				opts = append(opts, tracer.ChildOf(spanctx))
			}
			next := tracer.StartSpan(cfg.consumerSpanName, opts...)
			// reinject the span context so consumers can pick it up
			tracer.Inject(next.Context(), carrier)
			setConsumeCheckpoint(cfg.dataStreamsEnabled, cfg.groupID, cfg.ClusterID(), msg)

			wrapped.messages <- msg

			// if the next message was received, finish the previous span
			if prev != nil {
				prev.Finish()
			}
			prev = next
		}
		// finish any remaining span
		if prev != nil {
			prev.Finish()
		}
		close(wrapped.messages)
	}()
	return wrapped
}

type consumer struct {
	sarama.Consumer
	cfg        *config
	closeAsync []func()
}

// ConsumePartition invokes Consumer.ConsumePartition and wraps the resulting
// PartitionConsumer. The PartitionConsumer shares the consumer's config, so it
// reports the cluster ID fetched by the consumer without fetching it again.
func (c *consumer) ConsumePartition(topic string, partition int32, offset int64) (sarama.PartitionConsumer, error) {
	pc, err := c.Consumer.ConsumePartition(topic, partition, offset)
	if err != nil {
		return pc, err
	}
	return wrapPartitionConsumer(pc, c.cfg), nil
}

// Close shuts down the consumer and cancels any in-flight async jobs.
func (c *consumer) Close() error {
	for _, stop := range c.closeAsync {
		stop()
	}
	return c.Consumer.Close()
}

// WrapConsumer wraps a sarama.Consumer wrapping any PartitionConsumer created
// via Consumer.ConsumePartition.
// Deprecated: use `IBM/sarama` instead.
func WrapConsumer(c sarama.Consumer, opts ...Option) sarama.Consumer {
	cfg := new(config)
	defaults(cfg)
	for _, opt := range opts {
		opt.apply(cfg)
	}
	wrapped := &consumer{
		Consumer: c,
		cfg:      cfg,
	}
	if cfg.dataStreamsEnabled && len(cfg.brokerAddrs) > 0 {
		wrapped.closeAsync = append(wrapped.closeAsync, startClusterIDFetch(cfg))
	}
	return wrapped
}

type syncProducer struct {
	sarama.SyncProducer
	version    sarama.KafkaVersion
	cfg        *config
	closeAsync []func() // async jobs to cancel and wait for on Close
	// spanCfg holds the tags that are constant for every message produced
	// through this producer (component, span kind, messaging system, service
	// name, any static analytics rate, and the bootstrap servers set with
	// WithBrokers). It is built once when the producer is wrapped (see
	// newProducerSpanConfig) and merged into each message span via
	// WithStartSpanConfig, instead of rebuilding a Tag() closure per tag on
	// every message.
	spanCfg *tracer.StartSpanConfig
}

// Close shuts down the producer and cancels any in-flight async jobs.
func (p *syncProducer) Close() error {
	for _, stop := range p.closeAsync {
		stop()
	}
	return p.SyncProducer.Close()
}

// SendMessage calls sarama.SyncProducer.SendMessage and traces the request.
func (p *syncProducer) SendMessage(msg *sarama.ProducerMessage) (partition int32, offset int64, err error) {
	span := startProducerSpan(p.cfg, p.spanCfg, p.version, msg)
	setProduceCheckpoint(p.cfg.dataStreamsEnabled, p.cfg.ClusterID(), msg, p.version)
	partition, offset, err = p.SyncProducer.SendMessage(msg)
	finishProducerSpan(span, partition, offset, err)
	if err == nil && p.cfg.dataStreamsEnabled {
		tracer.TrackKafkaProduceOffsetWithCluster(p.cfg.ClusterID(), msg.Topic, partition, offset)
	}
	return partition, offset, err
}

// SendMessages calls sarama.SyncProducer.SendMessages and traces the requests.
func (p *syncProducer) SendMessages(msgs []*sarama.ProducerMessage) error {
	// although there's only one call made to the SyncProducer, the messages are
	// treated individually, so we create a span for each one
	spans := make([]*tracer.Span, len(msgs))
	for i, msg := range msgs {
		setProduceCheckpoint(p.cfg.dataStreamsEnabled, p.cfg.ClusterID(), msg, p.version)
		spans[i] = startProducerSpan(p.cfg, p.spanCfg, p.version, msg)
	}
	err := p.SyncProducer.SendMessages(msgs)
	for i, span := range spans {
		finishProducerSpan(span, msgs[i].Partition, msgs[i].Offset, err)
	}
	if err == nil && p.cfg.dataStreamsEnabled {
		// we only track Kafka lag if messages have been sent successfully. Otherwise, we have no way to know to which partition data was sent to.
		for _, msg := range msgs {
			tracer.TrackKafkaProduceOffsetWithCluster(p.cfg.ClusterID(), msg.Topic, msg.Partition, msg.Offset)
		}
	}
	return err
}

// WrapSyncProducer wraps a sarama.SyncProducer so that all produced messages
// are traced.
// Deprecated: use `IBM/sarama` instead.
func WrapSyncProducer(saramaConfig *sarama.Config, producer sarama.SyncProducer, opts ...Option) sarama.SyncProducer {
	cfg := new(config)
	defaults(cfg)
	for _, opt := range opts {
		opt.apply(cfg)
	}
	instr.Logger().Debug("contrib/Shopify/sarama: Wrapping Sync Producer: %#v", cfg)
	if saramaConfig == nil {
		saramaConfig = sarama.NewConfig()
	}
	cfg.saramaConfig = saramaConfig
	wrapped := &syncProducer{
		SyncProducer: producer,
		version:      saramaConfig.Version,
		cfg:          cfg,
		spanCfg:      newProducerSpanConfig(cfg),
	}
	if cfg.dataStreamsEnabled && len(cfg.brokerAddrs) > 0 {
		wrapped.closeAsync = append(wrapped.closeAsync, startClusterIDFetch(cfg))
	}
	return wrapped
}

type asyncProducer struct {
	sarama.AsyncProducer
	input     chan *sarama.ProducerMessage
	successes chan *sarama.ProducerMessage
	errors    chan *sarama.ProducerError
	// flush carries waitForInput requests to the forwarding goroutine, which
	// closes the request channel once no earlier message is waiting for Sarama.
	flush chan chan struct{}
	// closing carries Close's request for the errors the caller has not read.
	// See Close.
	closing chan chan *sarama.ProducerError
	// done is closed when the forwarding goroutine exits.
	done       chan struct{}
	closeAsync []func() // async jobs to cancel and wait for on Close
}

// waitForInput returns once every message the caller sent on Input before
// this call has been handed to the underlying producer's Input channel, or
// once the forwarding goroutine has exited.
//
// A send on the wrapper's Input completes as soon as the forwarding goroutine
// receives the message, before it is passed to Sarama. Without this barrier a
// Close, AsyncClose, CommitTxn or AbortTxn issued right after a send can reach
// Sarama before the message does. Sarama orders these operations after
// earlier messages because they go through its own input channel.
//
// While a caller waits here, the forwarding goroutine keeps reading Sarama's
// successes and errors, so the wait never depends on the caller reading them.
func (p *asyncProducer) waitForInput() {
	ready := make(chan struct{})
	select {
	case p.flush <- ready:
	case <-p.done:
		return
	}
	select {
	case <-ready:
	case <-p.done:
	}
}

// CommitTxn commits the current transaction, including every message sent
// on Input before the call.
func (p *asyncProducer) CommitTxn() error {
	p.waitForInput()
	return p.AsyncProducer.CommitTxn()
}

// AbortTxn aborts the current transaction, including every message sent on
// Input before the call.
func (p *asyncProducer) AbortTxn() error {
	p.waitForInput()
	return p.AsyncProducer.AbortTxn()
}

// Close shuts down the async producer after every message sent on Input
// before the call has been handed to it, and cancels any in-flight async jobs.
//
// Like Sarama's Close, it returns the errors that the caller has not read from
// Errors as sarama.ProducerErrors, in order, and discards the successes that
// the caller has not read. That includes the errors that the wrapper has
// already taken from Sarama, for example while waiting for earlier input. A
// caller that reads Errors during Close gets each error either from Errors or
// in the returned error, not both.
func (p *asyncProducer) Close() error {
	p.waitForInput()
	for _, stop := range p.closeAsync {
		stop()
	}
	unread := make(chan *sarama.ProducerError)
	select {
	case p.closing <- unread:
	case <-p.done:
		// The forwarding goroutine has stopped because Sarama's result
		// channels are closed, so there is nothing left to collect.
		return p.AsyncProducer.Close()
	}
	// Sarama's Close would compete with the forwarding goroutine for the
	// remaining errors, so shut Sarama down without it and let the forwarding
	// goroutine hand over every error the caller doesn't read.
	p.AsyncProducer.AsyncClose()
	var errs sarama.ProducerErrors
	for err := range unread {
		errs = append(errs, err)
	}
	if len(errs) > 0 {
		return errs
	}
	return nil
}

// AsyncClose triggers a shutdown of the producer and cancels any in-flight
// async jobs. It stops the async jobs before it returns, and does not wait for
// earlier input: the shutdown reaches the underlying producer in the
// background, after every message sent on Input before the call, while the
// caller drains Successes and Errors.
func (p *asyncProducer) AsyncClose() {
	for _, stop := range p.closeAsync {
		stop()
	}
	go func() {
		p.waitForInput()
		p.AsyncProducer.AsyncClose()
	}()
}

// Input returns the input channel.
func (p *asyncProducer) Input() chan<- *sarama.ProducerMessage {
	return p.input
}

// Successes returns the successes channel.
func (p *asyncProducer) Successes() <-chan *sarama.ProducerMessage {
	return p.successes
}

// Errors returns the errors channel.
func (p *asyncProducer) Errors() <-chan *sarama.ProducerError {
	return p.errors
}

// WrapAsyncProducer wraps a sarama.AsyncProducer so that all produced messages
// are traced. It requires the underlying sarama Config so we can know whether
// or not successes will be returned. Tracing requires at least sarama.V0_11_0_0
// version which is the first version that supports headers. Only spans of
// successfully published messages have partition and offset tags set.
// Deprecated: use `IBM/sarama` instead.
func WrapAsyncProducer(saramaConfig *sarama.Config, p sarama.AsyncProducer, opts ...Option) sarama.AsyncProducer {
	cfg := new(config)
	defaults(cfg)
	for _, opt := range opts {
		opt.apply(cfg)
	}
	instr.Logger().Debug("contrib/Shopify/sarama: Wrapping Async Producer: %#v", cfg)
	if saramaConfig == nil {
		saramaConfig = sarama.NewConfig()
		saramaConfig.Version = sarama.V0_11_0_0
	} else if !saramaConfig.Version.IsAtLeast(sarama.V0_11_0_0) {
		instr.Logger().Error("Tracing Sarama async producer requires at least sarama.V0_11_0_0 version")
	}
	cfg.saramaConfig = saramaConfig
	spanCfg := newProducerSpanConfig(cfg)
	wrapped := &asyncProducer{
		AsyncProducer: p,
		input:         make(chan *sarama.ProducerMessage),
		successes:     make(chan *sarama.ProducerMessage),
		errors:        make(chan *sarama.ProducerError),
		flush:         make(chan chan struct{}),
		closing:       make(chan chan *sarama.ProducerError),
		done:          make(chan struct{}),
	}
	go func() {
		spans := make(map[uint64]*tracer.Span)
		var pendingMsg *sarama.ProducerMessage
		var pendingSpan *tracer.Span
		// Results read from Sarama that the caller has not received yet, in
		// order. A new result is normally read only when its queue is empty,
		// which keeps Sarama's backpressure on callers that don't read
		// results. While waitForInput callers wait, every result is read, so
		// Sarama can always make room to accept pendingMsg.
		var successQueue []*sarama.ProducerMessage
		var errorQueue []*sarama.ProducerError
		// waitForInput requests waiting for pendingMsg to reach Sarama.
		var waiters []chan struct{}
		// unreadForClose is set once Close is collecting the errors that the
		// caller doesn't read. From then on, every result is read from Sarama
		// and each queued error goes to the caller or to Close, whichever
		// takes it first, as when Sarama's Close and the caller both read
		// Sarama's error channel.
		var unreadForClose chan *sarama.ProducerError
		// Sarama closes its errors channel before its successes channel, and
		// results can still be buffered in the one that is open, so both are
		// read until they are closed. Once either is closed, Sarama is
		// shutting down and accepts no more input.
		var successesClosed, errorsClosed bool
		defer func() {
			if unreadForClose != nil {
				close(unreadForClose)
			}
		}()
		defer close(wrapped.input)
		defer close(wrapped.successes)
		defer close(wrapped.errors)
		// shutdown finishes the span of a message Sarama never accepted,
		// releases waitForInput callers and hands over the results that were
		// already read from Sarama: to Close if it is collecting them, which
		// discards the successes as Sarama's Close does, or else to the caller.
		shutdown := func() {
			if pendingSpan != nil {
				pendingSpan.Finish(tracer.WithError(sarama.ErrShuttingDown))
			}
			close(wrapped.done)
			if unreadForClose != nil {
				for _, err := range errorQueue {
					unreadForClose <- err
				}
				return
			}
			for len(successQueue) > 0 || len(errorQueue) > 0 {
				var successesToCaller chan<- *sarama.ProducerMessage
				var nextSuccess *sarama.ProducerMessage
				if len(successQueue) > 0 {
					successesToCaller, nextSuccess = wrapped.successes, successQueue[0]
				}
				var errorsToCaller chan<- *sarama.ProducerError
				var nextError *sarama.ProducerError
				if len(errorQueue) > 0 {
					errorsToCaller, nextError = wrapped.errors, errorQueue[0]
				}
				select {
				case successesToCaller <- nextSuccess:
					successQueue = successQueue[1:]
				case errorsToCaller <- nextError:
					errorQueue = errorQueue[1:]
				}
			}
		}
		for {
			// Nil channels disable select cases. Every send stays in this
			// select so that no single blocked channel stalls the others.
			var inputFromCaller <-chan *sarama.ProducerMessage
			var inputToSarama chan<- *sarama.ProducerMessage
			if !successesClosed && !errorsClosed {
				if pendingMsg == nil {
					inputFromCaller = wrapped.input
				} else {
					inputToSarama = p.Input()
				}
			}
			// Read every result while a waitForInput caller or Close waits,
			// so neither depends on the caller reading results.
			waiting := len(waiters) > 0 || unreadForClose != nil
			var successesFromSarama <-chan *sarama.ProducerMessage
			var successesToCaller chan<- *sarama.ProducerMessage
			var nextSuccess *sarama.ProducerMessage
			if !successesClosed && (len(successQueue) == 0 || waiting) {
				successesFromSarama = p.Successes()
			}
			if len(successQueue) > 0 {
				successesToCaller, nextSuccess = wrapped.successes, successQueue[0]
			}
			var errorsFromSarama <-chan *sarama.ProducerError
			var errorsToCaller chan<- *sarama.ProducerError
			var nextError *sarama.ProducerError
			if !errorsClosed && (len(errorQueue) == 0 || waiting) {
				errorsFromSarama = p.Errors()
			}
			var errorsToClose chan<- *sarama.ProducerError
			if len(errorQueue) > 0 {
				errorsToCaller, nextError = wrapped.errors, errorQueue[0]
				errorsToClose = unreadForClose
			}
			select {
			case unread := <-wrapped.closing:
				if unreadForClose != nil {
					// Close was called twice; the first call collects the errors.
					close(unread)
				} else {
					unreadForClose = unread
				}
			case ready := <-wrapped.flush:
				// Every message received from the caller before this request
				// is either pendingMsg or already with Sarama.
				if pendingMsg == nil {
					close(ready)
				} else {
					waiters = append(waiters, ready)
				}
			case msg := <-inputFromCaller:
				// Sarama ignores a nil message.
				if msg == nil {
					continue
				}
				span := startProducerSpan(cfg, spanCfg, saramaConfig.Version, msg)
				setProduceCheckpoint(cfg.dataStreamsEnabled, cfg.ClusterID(), msg, saramaConfig.Version)
				if saramaConfig.Producer.Return.Successes {
					spanID := span.Context().SpanID()
					spans[spanID] = span
				}
				pendingMsg = msg
				pendingSpan = span
			case inputToSarama <- pendingMsg:
				if !saramaConfig.Producer.Return.Successes {
					// if returning successes isn't enabled, we just finish the
					// span right away because there's no way to know when it will
					// be done
					pendingSpan.Finish()
				}
				pendingMsg = nil
				pendingSpan = nil
				for _, ready := range waiters {
					close(ready)
				}
				waiters = nil
			case msg, ok := <-successesFromSarama:
				if !ok {
					successesClosed = true
					if errorsClosed {
						shutdown()
						return
					}
					continue
				}
				if cfg.dataStreamsEnabled {
					// we only track Kafka lag if returning successes is enabled. Otherwise, we have no way to know to which partition data was sent to.
					tracer.TrackKafkaProduceOffsetWithCluster(cfg.ClusterID(), msg.Topic, msg.Partition, msg.Offset)
				}
				if spanctx, spanFound := getSpanContext(msg); spanFound {
					spanID := spanctx.SpanID()
					if span, ok := spans[spanID]; ok {
						delete(spans, spanID)
						finishProducerSpan(span, msg.Partition, msg.Offset, nil)
					}
				}
				successQueue = append(successQueue, msg)
			case successesToCaller <- nextSuccess:
				successQueue[0] = nil
				successQueue = successQueue[1:]
			case err, ok := <-errorsFromSarama:
				if !ok {
					errorsClosed = true
					if successesClosed {
						shutdown()
						return
					}
					continue
				}
				if spanctx, spanFound := getSpanContext(err.Msg); spanFound {
					spanID := spanctx.SpanID()
					if span, ok := spans[spanID]; ok {
						delete(spans, spanID)
						span.Finish(tracer.WithError(err))
					}
				}
				errorQueue = append(errorQueue, err)
			case errorsToCaller <- nextError:
				errorQueue[0] = nil
				errorQueue = errorQueue[1:]
			case errorsToClose <- nextError:
				errorQueue[0] = nil
				errorQueue = errorQueue[1:]
			}
		}
	}()
	if cfg.dataStreamsEnabled && len(cfg.brokerAddrs) > 0 {
		wrapped.closeAsync = append(wrapped.closeAsync, startClusterIDFetch(cfg))
	}
	return wrapped
}

// newProducerSpanConfig builds the base StartSpanConfig holding the tags
// that stay constant for every message produced through a producer with the
// given config, so per-message calls don't need to rebuild them.
func newProducerSpanConfig(cfg *config) *tracer.StartSpanConfig {
	opts := []tracer.StartSpanOption{
		instrumentation.ServiceNameWithSource(cfg.producerServiceName, cfg.serviceSource),
		tracer.SpanType(ext.SpanTypeMessageProducer),
		tracer.Tag(ext.Component, instrumentation.PackageShopifySarama),
		tracer.Tag(ext.SpanKind, ext.SpanKindProducer),
		tracer.Tag(ext.MessagingSystem, ext.MessagingSystemKafka),
	}
	if !math.IsNaN(cfg.analyticsRate) {
		opts = append(opts, tracer.Tag(ext.EventSampleRate, cfg.analyticsRate))
	}
	if len(cfg.brokerAddrs) > 0 {
		opts = append(opts, tracer.Tag(ext.KafkaBootstrapServers, strings.Join(cfg.brokerAddrs, ",")))
	}
	return tracer.NewStartSpanConfig(opts...)
}

func startProducerSpan(cfg *config, spanCfg *tracer.StartSpanConfig, version sarama.KafkaVersion, msg *sarama.ProducerMessage) *tracer.Span {
	carrier := NewProducerMessageCarrier(msg)
	// Topic and the cluster ID (fetched asynchronously in the background
	// after the producer is wrapped, see startClusterIDFetch) are genuinely
	// per-message/mutable, so they stay dynamic instead of moving into the
	// static spanCfg base.
	tags := map[string]any{
		ext.ResourceName:             "Produce Topic " + msg.Topic,
		ext.MessagingDestinationName: msg.Topic,
	}
	if clusterID := cfg.ClusterID(); clusterID != "" {
		tags[ext.MessagingKafkaClusterID] = clusterID
	}
	opts := []tracer.StartSpanOption{
		tracer.WithTags(tags),
		tracer.WithStartSpanConfig(spanCfg),
	}
	// if there's a span context in the headers, use that as the parent
	if spanctx, err := tracer.Extract(carrier); err == nil {
		// If there are span links as a result of context extraction, add them as a StartSpanOption
		if spanctx != nil && spanctx.SpanLinks() != nil {
			opts = append(opts, tracer.WithSpanLinks(spanctx.SpanLinks()))
		}
		opts = append(opts, tracer.ChildOf(spanctx))
	}
	span := tracer.StartSpan(cfg.producerSpanName, opts...)
	if version.IsAtLeast(sarama.V0_11_0_0) {
		// re-inject the span context so consumers can pick it up
		tracer.Inject(span.Context(), carrier)
	}
	return span
}

func finishProducerSpan(span *tracer.Span, partition int32, offset int64, err error) {
	span.SetTag(ext.MessagingKafkaPartition, partition)
	span.SetTag("offset", offset)
	span.Finish(tracer.WithError(err))
}

func getSpanContext(msg *sarama.ProducerMessage) (ddtrace.SpanContext, bool) {
	carrier := NewProducerMessageCarrier(msg)
	spanctx, err := tracer.Extract(carrier)
	if err != nil {
		return nil, false
	}

	return spanctx, true
}

func setProduceCheckpoint(enabled bool, clusterID string, msg *sarama.ProducerMessage, version sarama.KafkaVersion) {
	if !enabled || msg == nil {
		return
	}
	edges := []string{"direction:out", "topic:" + msg.Topic, "type:kafka"}
	if clusterID != "" {
		edges = append(edges, "kafka_cluster_id:"+clusterID)
	}
	carrier := NewProducerMessageCarrier(msg)
	ctx, ok := tracer.SetDataStreamsCheckpointWithParams(datastreams.ExtractFromBase64Carrier(context.Background(), carrier), options.CheckpointParams{PayloadSize: getProducerMsgSize(msg)}, edges...)
	if !ok || !version.IsAtLeast(sarama.V0_11_0_0) {
		return
	}
	datastreams.InjectToBase64Carrier(ctx, carrier)
}

func setConsumeCheckpoint(enabled bool, groupID string, clusterID string, msg *sarama.ConsumerMessage) {
	if !enabled || msg == nil {
		return
	}
	edges := []string{"direction:in", "topic:" + msg.Topic, "type:kafka"}
	if groupID != "" {
		edges = append(edges, "group:"+groupID)
	}
	if clusterID != "" {
		edges = append(edges, "kafka_cluster_id:"+clusterID)
	}
	carrier := NewConsumerMessageCarrier(msg)
	ctx, ok := tracer.SetDataStreamsCheckpointWithParams(datastreams.ExtractFromBase64Carrier(context.Background(), carrier), options.CheckpointParams{PayloadSize: getConsumerMsgSize(msg)}, edges...)
	if !ok {
		return
	}
	datastreams.InjectToBase64Carrier(ctx, carrier)
	if groupID != "" {
		// only track Kafka lag if a consumer group is set.
		// since there is no ack mechanism, we consider that messages read are committed right away.
		tracer.TrackKafkaCommitOffsetWithCluster(clusterID, groupID, msg.Topic, msg.Partition, msg.Offset+1)
	}
}

func getProducerMsgSize(msg *sarama.ProducerMessage) (size int64) {
	for _, header := range msg.Headers {
		size += int64(len(header.Key) + len(header.Value))
	}
	if msg.Value != nil {
		size += int64(msg.Value.Length())
	}
	if msg.Key != nil {
		size += int64(msg.Key.Length())
	}
	return size
}

func getConsumerMsgSize(msg *sarama.ConsumerMessage) (size int64) {
	for _, header := range msg.Headers {
		size += int64(len(header.Key) + len(header.Value))
	}
	return size + int64(len(msg.Value)+len(msg.Key))
}
