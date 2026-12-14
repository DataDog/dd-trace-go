// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package sarama

import (
	"context"

	"github.com/IBM/sarama"

	"github.com/DataDog/dd-trace-go/v2/datastreams"
	"github.com/DataDog/dd-trace-go/v2/datastreams/options"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
)

type partitionConsumer struct {
	sarama.PartitionConsumer
	dispatcher dispatcher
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
	return pc.dispatcher.Messages()
}

// WrapPartitionConsumer wraps a sarama.PartitionConsumer causing each received
// message to be traced.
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
	instr.Logger().Debug("contrib/IBM/sarama: Wrapping Partition Consumer: %#v", cfg)

	d := wrapDispatcher(pc, cfg)
	go d.Run()

	return &partitionConsumer{
		PartitionConsumer: pc,
		dispatcher:        d,
	}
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

func getConsumerMsgSize(msg *sarama.ConsumerMessage) (size int64) {
	for _, header := range msg.Headers {
		size += int64(len(header.Key) + len(header.Value))
	}
	return size + int64(len(msg.Value)+len(msg.Key))
}
