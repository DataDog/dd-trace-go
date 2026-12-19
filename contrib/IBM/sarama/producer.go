// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package sarama

import (
	"context"
	"errors"
	"math"
	"strings"

	"github.com/IBM/sarama"

	"github.com/DataDog/dd-trace-go/v2/datastreams"
	"github.com/DataDog/dd-trace-go/v2/datastreams/options"
	"github.com/DataDog/dd-trace-go/v2/ddtrace"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"
)

type syncProducer struct {
	sarama.SyncProducer
	version    sarama.KafkaVersion
	cfg        *config
	closeAsync []func() // async jobs to cancel on Close
	// spanCfg holds the tags that are constant for every message produced
	// through this producer (component, span kind, messaging system, service
	// name, any static analytics rate, and the bootstrap servers set with
	// WithBrokers). It is built once when the producer is wrapped (see
	// newProducerSpanConfig) and merged into each message span via
	// WithStartSpanConfig, instead of rebuilding a Tag() closure per tag on
	// every message.
	spanCfg *tracer.StartSpanConfig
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
	errs := messageErrors(msgs, err)
	for i, span := range spans {
		finishProducerSpan(span, msgs[i].Partition, msgs[i].Offset, errs[i])
	}
	if p.cfg.dataStreamsEnabled {
		// we only track Kafka lag for the messages that were sent successfully. Otherwise, we have no way to know to which partition data was sent to.
		for i, msg := range msgs {
			if errs[i] == nil {
				tracer.TrackKafkaProduceOffsetWithCluster(p.cfg.ClusterID(), msg.Topic, msg.Partition, msg.Offset)
			}
		}
	}
	return err
}

// messageErrors returns the error of each message in msgs, given the error
// that SendMessages returned for the whole batch. Sarama reports a partial
// failure as sarama.ProducerErrors that lists only the messages that failed,
// so the other messages of the batch have no error.
func messageErrors(msgs []*sarama.ProducerMessage, err error) []error {
	errs := make([]error, len(msgs))
	if err == nil {
		return errs
	}
	var perrs sarama.ProducerErrors
	if !errors.As(err, &perrs) || len(perrs) == 0 {
		for i := range errs {
			errs[i] = err
		}
		return errs
	}
	failed := make(map[*sarama.ProducerMessage]error, len(perrs))
	for _, pe := range perrs {
		if pe != nil {
			failed[pe.Msg] = pe.Err
		}
	}
	for i, msg := range msgs {
		errs[i] = failed[msg]
	}
	return errs
}

// Close shuts down the producer and cancels any in-flight async jobs.
func (p *syncProducer) Close() error {
	for _, stop := range p.closeAsync {
		stop()
	}
	return p.SyncProducer.Close()
}

// WrapSyncProducer wraps a sarama.SyncProducer so that all produced messages
// are traced.
func WrapSyncProducer(saramaConfig *sarama.Config, producer sarama.SyncProducer, opts ...Option) sarama.SyncProducer {
	cfg := new(config)
	defaults(cfg)
	for _, opt := range opts {
		opt.apply(cfg)
	}
	instr.Logger().Debug("contrib/IBM/sarama: Wrapping Sync Producer: %#v", cfg)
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
	input      chan *sarama.ProducerMessage
	successes  chan *sarama.ProducerMessage
	errors     chan *sarama.ProducerError
	closeAsync []func() // async jobs to cancel on Close
	// cancelAsync cancels the async jobs without waiting for them, for
	// AsyncClose.
	cancelAsync []func()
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

// Close shuts down the async producer and cancels any in-flight async jobs.
func (p *asyncProducer) Close() error {
	for _, stop := range p.closeAsync {
		stop()
	}
	return p.AsyncProducer.Close()
}

// AsyncClose triggers a shutdown of the producer and cancels any in-flight
// async jobs. It does not wait for them, so it returns at once, as sarama's
// AsyncClose does: the cluster ID fetch uses a connection of its own, so it
// can finish later.
func (p *asyncProducer) AsyncClose() {
	for _, cancel := range p.cancelAsync {
		cancel()
	}
	p.AsyncProducer.AsyncClose()
}

// WrapAsyncProducer wraps a sarama.AsyncProducer so that all produced messages
// are traced. It requires the underlying sarama Config so we can know whether
// or not successes will be returned. Tracing requires at least sarama.V0_11_0_0
// version which is the first version that supports headers. Only spans of
// successfully published messages have partition and offset tags set.
func WrapAsyncProducer(saramaConfig *sarama.Config, p sarama.AsyncProducer, opts ...Option) sarama.AsyncProducer {
	cfg := new(config)
	defaults(cfg)
	for _, opt := range opts {
		opt.apply(cfg)
	}
	instr.Logger().Debug("contrib/IBM/sarama: Wrapping Async Producer: %#v", cfg)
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
	}
	go func() {
		spans := make(map[uint64]*tracer.Span)
		var pendingMsg *sarama.ProducerMessage
		var pendingSpan *tracer.Span
		defer close(wrapped.input)
		defer close(wrapped.successes)
		defer close(wrapped.errors)
		for {
			var inputFromCaller <-chan *sarama.ProducerMessage
			var inputToSarama chan<- *sarama.ProducerMessage
			// Nil channels disable select cases. Keep pending sends in this select so
			// result handling can unblock Sarama instead of deadlocking the wrapper.
			if pendingMsg == nil {
				inputFromCaller = wrapped.input
			} else {
				inputToSarama = p.Input()
			}
			select {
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
			// Send the pending message without blocking result handling.
			case inputToSarama <- pendingMsg:
				if !saramaConfig.Producer.Return.Successes {
					// if returning successes isn't enabled, we just finish the
					// span right away because there's no way to know when it will
					// be done
					pendingSpan.Finish()
				}
				pendingMsg = nil
				pendingSpan = nil
			case msg, ok := <-p.Successes():
				if !ok {
					// The producer closed before it accepted the pending message.
					if pendingSpan != nil {
						pendingSpan.Finish(tracer.WithError(sarama.ErrShuttingDown))
					}
					return
				}
				if cfg.dataStreamsEnabled {
					// we only track Kafka lag if returning successes is enabled. Otherwise, we have no way to know to which partition data was sent to.
					tracer.TrackKafkaProduceOffsetWithCluster(cfg.ClusterID(), msg.Topic, msg.Partition, msg.Offset)
				}
				if spanctx, spanFound := getProducerSpanContext(msg); spanFound {
					spanID := spanctx.SpanID()
					if span, ok := spans[spanID]; ok {
						delete(spans, spanID)
						finishProducerSpan(span, msg.Partition, msg.Offset, nil)
					}
				}
				wrapped.successes <- msg
			case err, ok := <-p.Errors():
				if !ok {
					// The producer closed before it accepted the pending message.
					if pendingSpan != nil {
						pendingSpan.Finish(tracer.WithError(sarama.ErrShuttingDown))
					}
					return
				}
				if spanctx, spanFound := getProducerSpanContext(err.Msg); spanFound {
					spanID := spanctx.SpanID()
					if span, ok := spans[spanID]; ok {
						delete(spans, spanID)
						span.Finish(tracer.WithError(err))
					}
				}
				wrapped.errors <- err
			}
		}
	}()
	if cfg.dataStreamsEnabled && len(cfg.brokerAddrs) > 0 {
		cancel := startClusterIDFetch(cfg)
		wrapped.cancelAsync = append(wrapped.cancelAsync, cancel)
		wrapped.closeAsync = append(wrapped.closeAsync, cancel)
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
		tracer.Tag(ext.Component, instrumentation.PackageIBMSarama),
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
	if len(cfg.producerCustomTags) > 0 {
		customTags := make(map[string]any, len(cfg.producerCustomTags))
		for tag, tagValueFn := range cfg.producerCustomTags {
			customTags[tag] = tagValueFn(msg)
		}
		// Applied last so a custom tag wins over both the cached static
		// base and the tags above on key collision, matching pre-migration
		// behavior where custom-tag options were appended last.
		opts = append(opts, tracer.WithTags(customTags))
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

func getProducerSpanContext(msg *sarama.ProducerMessage) (ddtrace.SpanContext, bool) {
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
