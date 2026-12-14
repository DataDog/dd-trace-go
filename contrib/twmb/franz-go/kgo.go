// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package kgo

import (
	"context"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"

	kgo "github.com/twmb/franz-go/pkg/kgo"

	"github.com/DataDog/dd-trace-go/v2/datastreams"
	"github.com/DataDog/dd-trace-go/v2/datastreams/options"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"
)

// Compile-time checks that tracingHook satisfies the hook interfaces it implements.
var (
	_ kgo.HookNewClient               = (*tracingHook)(nil)
	_ kgo.HookClientClosed            = (*tracingHook)(nil)
	_ kgo.HookProduceRecordBuffered   = (*tracingHook)(nil)
	_ kgo.HookProduceRecordUnbuffered = (*tracingHook)(nil)
	_ kgo.HookFetchRecordUnbuffered   = (*tracingHook)(nil)
	_ kgo.HookPollStart               = (*tracingHook)(nil)
)

const componentName = "twmb/franz-go"

var instr *instrumentation.Instrumentation

func init() {
	instr = instrumentation.Load(instrumentation.PackageTwmbFranzGo)
}

type tracingHook struct {
	cfg config
	// group is set in OnNewClient and read by the record hooks, which may run
	// concurrently on another client when the hook is attached to several.
	group         atomic.Pointer[groupInfo]
	clientBound   atomic.Bool
	activeSpans   []*tracer.Span
	activeSpansMu sync.Mutex
	// consumerSpanCfg and producerSpanCfg hold the tags that are constant
	// for every record consumed/produced through this hook (component,
	// span kind, messaging system, service name, measured). They are built
	// once when the hook is created (see newConsumerSpanConfig/
	// newProducerSpanConfig) and merged into each record's span via
	// WithStartSpanConfig, instead of rebuilding a Tag() closure per tag on
	// every record.
	consumerSpanCfg *tracer.StartSpanConfig
	producerSpanCfg *tracer.StartSpanConfig

	// disabled is set when another tracing hook on the same client traces
	// its records (see shadowed).
	disabled atomic.Bool
	// bootstrapServers is set in OnNewClient from the client's seed brokers
	// and read by the record hooks, like group.
	bootstrapServers atomic.Pointer[string]
	// client is set in OnNewClient. The cluster ID is looked up with it on
	// the first produced or consumed record.
	client    atomic.Pointer[kgo.Client]
	clusterID clusterIDLookup
}

func newTracingHook(opts ...Option) *tracingHook {
	cfg := config{}
	defaults(&cfg)
	for _, o := range opts {
		o.apply(&cfg)
	}
	return &tracingHook{
		cfg:             cfg,
		consumerSpanCfg: newConsumerSpanConfig(&cfg),
		producerSpanCfg: newProducerSpanConfig(&cfg),
	}
}

// WithTracing returns a kgo.Opt that enables tracing on the client.
//
// The returned Opt holds per-client state. Pass it to a single
// kgo.NewClient call, and call WithTracing again for each client.
func WithTracing(opts ...Option) kgo.Opt {
	return kgo.WithHooks(newTracingHook(opts...))
}

func (h *tracingHook) finishAndClearActiveSpans() {
	h.activeSpansMu.Lock()
	for _, span := range h.activeSpans {
		span.Finish()
	}
	// clear zeroes out the backing array so finished spans aren't kept alive
	// by stale pointers past the truncated length (see issue #5192).
	clear(h.activeSpans)
	h.activeSpans = h.activeSpans[:0]
	h.activeSpansMu.Unlock()
}

// OnNewClient is a kgo hook called when the client is initialized
// before any client goroutines are started. It resolves the group name
// used for DSM and the bootstrap servers tagged on spans, and keeps the
// client to look up the cluster ID on the first produced or consumed record.
//
// The hook holds per-client state. Attach the Opt returned by WithTracing
// to one client only. A hook attached to two clients logs a warning and
// reports the group and the bootstrap servers of the client created last,
// and also looks the cluster ID up through the client created last when the
// first record is produced or consumed, for both clients.
func (h *tracingHook) OnNewClient(c *kgo.Client) {
	if shadowed(c, h) {
		h.disabled.Store(true)
		return
	}
	if !h.clientBound.CompareAndSwap(false, true) {
		instr.Logger().Warn("contrib/twmb/franz-go: the result of a single WithTracing call was passed to more than one kgo.NewClient call; call WithTracing separately for each client, otherwise spans and Data Streams Monitoring report the consumer group, bootstrap servers and cluster ID of another client")
	}
	h.client.Store(c)
	var g *groupInfo
	if name, isShareGroup := groupName(c); name != "" {
		g = &groupInfo{name: name, isShareGroup: isShareGroup}
	}
	h.group.Store(g)
	var bs *string
	if s := bootstrapServers(c); s != "" {
		bs = &s
	}
	h.bootstrapServers.Store(bs)
}

// defaultSeedBroker is the seed broker franz-go uses when the client is
// created without kgo.SeedBrokers.
const defaultSeedBroker = "127.0.0.1"

// bootstrapServers returns the client's seed brokers as configured, joined
// with ",". It does not include brokers discovered from the cluster metadata.
// It returns "" for the franz-go default, which names no cluster, also when
// the client sets it explicitly with kgo.SeedBrokers("127.0.0.1").
func bootstrapServers(c optValuer) string {
	seeds, _ := c.OptValue(kgo.SeedBrokers).([]string)
	if len(seeds) == 1 && seeds[0] == defaultSeedBroker {
		return ""
	}
	return strings.Join(seeds, ",")
}

// groupInfo is the consumer or share group a client was configured with.
type groupInfo struct {
	name         string
	isShareGroup bool
}

type optValuer interface {
	OptValue(opt any) any
}

var warnShareGroupUnsupported sync.Once

// groupName returns the consumer group or share group name the client was
// configured with, and whether it is a share group. It returns "" for direct
// (non-group) consumers and producers.
//
// Client.GroupMetadata is deliberately not used: it returns the
// broker-assigned member ID, not the group name.
func groupName(c optValuer) (name string, isShareGroup bool) {
	if g, _ := c.OptValue(kgo.ConsumerGroup).(string); g != "" {
		return g, false
	}
	// franz-go before v1.21.4 has no ShareGroup case in OptValue and returns nil.
	g, ok := c.OptValue(kgo.ShareGroup).(string)
	if !ok {
		// Share groups always subscribe with ConsumeTopics, so only warn for
		// clients that could be one. This excludes producers and
		// partition-assigned consumers, but cannot exclude direct consumers
		// that use ConsumeTopics.
		if topics, _ := c.OptValue(kgo.ConsumeTopics).(map[string]*regexp.Regexp); len(topics) > 0 {
			warnShareGroupUnsupported.Do(func() {
				instr.Logger().Warn("contrib/twmb/franz-go: this franz-go version does not report ShareGroup through OptValue; share group DSM tagging is disabled")
			})
		}
		return "", false
	}
	return g, g != ""
}

// OnPollStart is a kgo hook called at the start of every PollFetches or
// PollRecords call. It finishes the active consume spans from the previous poll
// before the new ones are created via OnFetchRecordUnbuffered.
func (h *tracingHook) OnPollStart(_ context.Context) {
	if h.disabled.Load() {
		return
	}
	h.finishAndClearActiveSpans()
}

// OnClientClosed is a kgo hook called when the client is closed.
// It stops the cluster ID lookup and finishes any remaining active consume
// spans.
func (h *tracingHook) OnClientClosed(*kgo.Client) {
	if h.disabled.Load() {
		return
	}
	h.clusterID.close()
	h.finishAndClearActiveSpans()
}

// startClusterIDLookup starts the cluster ID lookup with the client, if it is
// known and the lookup was not started yet.
func (h *tracingHook) startClusterIDLookup() {
	if h.clusterID.started.Load() {
		return
	}
	if cl := h.client.Load(); cl != nil {
		h.clusterID.start(cl)
	}
}

// OnProduceRecordBuffered is a kgo hook called when a produced record is added
// to the producer's buffer. It starts the produce span and injects it into the
// record's headers.
func (h *tracingHook) OnProduceRecordBuffered(r *kgo.Record) {
	if h.disabled.Load() {
		return
	}
	h.startClusterIDLookup()
	span := h.startProduceSpan(r.Context, r)
	r.Context = tracer.ContextWithSpan(r.Context, span)
	h.setProduceDSMCheckpoint(r)
}

// OnProduceRecordUnbuffered is a kgo hook called when a produced record is
// removed from the producer's buffer. It finishes the produce span.
func (h *tracingHook) OnProduceRecordUnbuffered(r *kgo.Record, err error) {
	if h.disabled.Load() {
		return
	}
	span, ok := tracer.SpanFromContext(r.Context)
	if !ok {
		return
	}
	span.SetTag(ext.MessagingKafkaPartition, r.Partition)
	span.SetTag("offset", r.Offset)
	span.Finish(tracer.WithError(err))
}

// OnFetchRecordUnbuffered is a kgo hook called when a fetched record is
// removed from the consumer's buffer. It starts the consume span.
func (h *tracingHook) OnFetchRecordUnbuffered(r *kgo.Record, polled bool) {
	// We shouldn't start a span if the record is not polled, because it
	// means it was discarded in some way before reaching user code.
	if !polled || h.disabled.Load() {
		return
	}

	if r.Context == nil {
		r.Context = context.Background()
	}

	h.startClusterIDLookup()
	span := h.startConsumeSpan(r.Context, r)
	r.Context = tracer.ContextWithSpan(r.Context, span)
	h.setConsumeDSMCheckpoint(r)

	h.activeSpansMu.Lock()
	h.activeSpans = append(h.activeSpans, span)
	h.activeSpansMu.Unlock()
}

// newConsumerSpanConfig builds the base StartSpanConfig holding the tags
// that stay constant for every record consumed through a hook with the
// given config, so per-record calls don't need to rebuild them.
func newConsumerSpanConfig(cfg *config) *tracer.StartSpanConfig {
	return tracer.NewStartSpanConfig(
		instrumentation.ServiceNameWithSource(cfg.consumerServiceName, cfg.serviceSource),
		tracer.SpanType(ext.SpanTypeMessageConsumer),
		tracer.Tag(ext.Component, componentName),
		tracer.Tag(ext.SpanKind, ext.SpanKindConsumer),
		tracer.Tag(ext.MessagingSystem, ext.MessagingSystemKafka),
		tracer.Measured(),
	)
}

func (h *tracingHook) startConsumeSpan(ctx context.Context, r *kgo.Record) *tracer.Span {
	tags := map[string]any{
		ext.ResourceName:             "Consume Topic " + r.Topic,
		ext.MessagingKafkaPartition:  r.Partition,
		"offset":                     r.Offset,
		ext.MessagingDestinationName: r.Topic,
	}
	if bs := h.bootstrapServers.Load(); bs != nil {
		tags[ext.KafkaBootstrapServers] = *bs
	}
	if id := h.clusterID.get(); id != "" {
		tags[ext.MessagingKafkaClusterID] = id
	}
	opts := []tracer.StartSpanOption{
		tracer.WithTags(tags),
		tracer.WithStartSpanConfig(h.consumerSpanCfg),
	}

	carrier := newKafkaHeadersCarrier(r)
	if spanctx, err := tracer.Extract(carrier); err == nil && spanctx != nil {
		if spanctx.SpanLinks() != nil {
			opts = append(opts, tracer.WithSpanLinks(spanctx.SpanLinks()))
		}
		opts = append(opts, tracer.ChildOf(spanctx))
	}
	span, _ := tracer.StartSpanFromContext(ctx, h.cfg.consumerSpanName, opts...)

	// Re-inject the span context so consumers can pick it up.
	if err := tracer.Inject(span.Context(), carrier); err != nil {
		instr.Logger().Debug("contrib/twmb/franz-go: Failed to inject span context into carrier for consume span, %s", err.Error())
	}
	return span
}

// newProducerSpanConfig builds the base StartSpanConfig holding the tags
// that stay constant for every record produced through a hook with the
// given config, so per-record calls don't need to rebuild them.
func newProducerSpanConfig(cfg *config) *tracer.StartSpanConfig {
	return tracer.NewStartSpanConfig(
		instrumentation.ServiceNameWithSource(cfg.producerServiceName, cfg.serviceSource),
		tracer.SpanType(ext.SpanTypeMessageProducer),
		tracer.Tag(ext.Component, componentName),
		tracer.Tag(ext.SpanKind, ext.SpanKindProducer),
		tracer.Tag(ext.MessagingSystem, ext.MessagingSystemKafka),
	)
}

func (h *tracingHook) startProduceSpan(ctx context.Context, r *kgo.Record) *tracer.Span {
	tags := map[string]any{
		ext.ResourceName:             "Produce Topic " + r.Topic,
		ext.MessagingDestinationName: r.Topic,
	}
	if bs := h.bootstrapServers.Load(); bs != nil {
		tags[ext.KafkaBootstrapServers] = *bs
	}
	if id := h.clusterID.get(); id != "" {
		tags[ext.MessagingKafkaClusterID] = id
	}
	opts := []tracer.StartSpanOption{
		tracer.WithTags(tags),
		tracer.WithStartSpanConfig(h.producerSpanCfg),
	}

	carrier := newKafkaHeadersCarrier(r)
	if spanctx, err := tracer.Extract(carrier); err == nil && spanctx != nil {
		if spanctx.SpanLinks() != nil {
			opts = append(opts, tracer.WithSpanLinks(spanctx.SpanLinks()))
		}
		opts = append(opts, tracer.ChildOf(spanctx))
	}
	span, _ := tracer.StartSpanFromContext(ctx, h.cfg.producerSpanName, opts...)
	if err := tracer.Inject(span.Context(), carrier); err != nil {
		instr.Logger().Debug("contrib/twmb/franz-go: Failed to inject span context into carrier for produce span, %s", err.Error())
	}
	return span
}

func (h *tracingHook) setConsumeDSMCheckpoint(r *kgo.Record) {
	if !h.cfg.dataStreamsEnabled {
		return
	}
	edges := []string{"direction:in", "topic:" + r.Topic, "type:kafka"}
	g := h.group.Load()
	if g != nil {
		edges = append(edges, "group:"+g.name)
	}

	carrier := newKafkaHeadersCarrier(r)
	ctx, ok := tracer.SetDataStreamsCheckpointWithParams(
		datastreams.ExtractFromBase64Carrier(r.Context, carrier),
		options.CheckpointParams{PayloadSize: msgSize(r)},
		edges...,
	)
	if !ok {
		return
	}
	// Handlers receive r.Context, so downstream checkpoints can continue the
	// pathway from it. ctx derives from r.Context and keeps the consume span.
	r.Context = ctx
	datastreams.InjectToBase64Carrier(ctx, carrier)
	// Share groups have no per-partition committed offset: the broker tracks
	// per-record acknowledgement and may deliver a partition's records to
	// several members, out of order and with redeliveries. Reporting consumed
	// offsets as commit offsets would produce a misleading consumer lag.
	if g != nil && !g.isShareGroup {
		tracer.TrackKafkaCommitOffset(g.name, r.Topic, r.Partition, r.Offset+1)
	}
}

func (h *tracingHook) setProduceDSMCheckpoint(r *kgo.Record) {
	if !h.cfg.dataStreamsEnabled {
		return
	}
	carrier := newKafkaHeadersCarrier(r)
	ctx, ok := tracer.SetDataStreamsCheckpointWithParams(
		datastreams.ExtractFromBase64Carrier(r.Context, carrier),
		options.CheckpointParams{PayloadSize: msgSize(r)},
		"direction:out", "topic:"+r.Topic, "type:kafka",
	)
	if !ok {
		return
	}
	datastreams.InjectToBase64Carrier(ctx, carrier)
}

func msgSize(r *kgo.Record) int64 {
	var size int64
	for _, h := range r.Headers {
		size += int64(len(h.Key) + len(h.Value))
	}
	return size + int64(len(r.Value)+len(r.Key))
}
