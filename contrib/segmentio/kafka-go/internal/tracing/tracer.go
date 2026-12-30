// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package tracing

import (
	"context"
	"math"
	"sync/atomic"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"
)

var instr *instrumentation.Instrumentation

func init() {
	instr = instrumentation.Load(instrumentation.PackageSegmentioKafkaGo)
}

// SpanContextFromContext returns the pool-safe SpanContext for ctx.
func SpanContextFromContext(ctx context.Context) (*tracer.SpanContext, bool) {
	return instr.SpanContextFromContext(ctx)
}

type Tracer struct {
	consumerServiceName string
	producerServiceName string
	serviceSource       string
	consumerSpanName    string
	producerSpanName    string
	analyticsRate       float64
	dataStreamsEnabled  bool
	kafkaCfg            KafkaConfig
	clusterID           atomic.Value // +checkatomic
	// consumerSpanCfg and producerSpanCfg hold the tags that are constant
	// for every message consumed/produced through this Tracer (component,
	// span kind, messaging system, service name, bootstrap servers, and any
	// static analytics rate). They are built once the options have been
	// applied (see newConsumerSpanConfig/newProducerSpanConfig) and merged
	// into each message span via WithStartSpanConfig, instead of rebuilding
	// a Tag() closure per tag on every message.
	consumerSpanCfg *tracer.StartSpanConfig
	producerSpanCfg *tracer.StartSpanConfig
}

// Option describes options for the Kafka integration.
type Option interface {
	apply(*Tracer)
}

func NewTracer(kafkaCfg KafkaConfig, opts ...Option) *Tracer {
	tr := &Tracer{
		consumerServiceName: instr.ServiceName(instrumentation.ComponentConsumer, nil),
		producerServiceName: instr.ServiceName(instrumentation.ComponentProducer, nil),
		serviceSource:       string(instrumentation.PackageSegmentioKafkaGo),
		consumerSpanName:    instr.OperationName(instrumentation.ComponentConsumer, nil),
		producerSpanName:    instr.OperationName(instrumentation.ComponentProducer, nil),
		analyticsRate:       instr.AnalyticsRate(false),
		dataStreamsEnabled:  instr.DataStreamsEnabled(),
		kafkaCfg:            kafkaCfg,
	}
	for _, opt := range opts {
		opt.apply(tr)
	}
	tr.consumerSpanCfg = newConsumerSpanConfig(tr)
	tr.producerSpanCfg = newProducerSpanConfig(tr)
	return tr
}

// OptionFn represents options applicable to NewReader, NewWriter, WrapReader and WrapWriter.
type OptionFn func(*Tracer)

func (fn OptionFn) apply(cfg *Tracer) {
	fn(cfg)
}

// WithService sets the Tracer service name to serviceName.
func WithService(serviceName string) Option {
	return OptionFn(func(tr *Tracer) {
		tr.consumerServiceName = serviceName
		tr.producerServiceName = serviceName
		tr.serviceSource = instrumentation.ServiceSourceWithServiceOption
	})
}

// WithAnalytics enables Trace Analytics for all started spans.
func WithAnalytics(on bool) Option {
	return OptionFn(func(tr *Tracer) {
		if on {
			tr.analyticsRate = 1.0
		} else {
			tr.analyticsRate = math.NaN()
		}
	})
}

// WithAnalyticsRate sets the sampling rate for Trace Analytics events
// correlated to started spans.
func WithAnalyticsRate(rate float64) Option {
	return OptionFn(func(tr *Tracer) {
		if rate >= 0.0 && rate <= 1.0 {
			tr.analyticsRate = rate
		} else {
			tr.analyticsRate = math.NaN()
		}
	})
}

// WithDataStreams enables the Data Streams monitoring product features: https://www.datadoghq.com/product/data-streams-monitoring/
func WithDataStreams() Option {
	return OptionFn(func(tr *Tracer) {
		tr.dataStreamsEnabled = true
	})
}

func (tr *Tracer) DSMEnabled() bool {
	return tr.dataStreamsEnabled
}

func (tr *Tracer) ClusterID() string {
	v, _ := tr.clusterID.Load().(string)
	return v
}

func (tr *Tracer) SetClusterID(id string) {
	tr.clusterID.Store(id)
}

func Logger() instrumentation.Logger {
	return instr.Logger()
}
