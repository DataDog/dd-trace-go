// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package datastreams

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/DataDog/dd-trace-go/v2/datastreams/options"
	"github.com/DataDog/dd-trace-go/v2/internal"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
	"github.com/DataDog/dd-trace-go/v2/internal/processtags"
	telemetrylog "github.com/DataDog/dd-trace-go/v2/internal/telemetry/log"
	"github.com/DataDog/dd-trace-go/v2/internal/version"

	"github.com/DataDog/sketches-go/ddsketch"
	"github.com/DataDog/sketches-go/ddsketch/mapping"
	"github.com/DataDog/sketches-go/ddsketch/store"
	"google.golang.org/protobuf/proto"
)

const (
	bucketDuration     = time.Second * 10
	defaultServiceName = "unnamed-go-service"
)

// use the same gamma and index offset as the Datadog backend, to avoid doing any conversions in
// the backend that would lead to a loss of precision
var sketchMapping, _ = mapping.NewLogarithmicMappingWithGamma(1.015625, 1.8761281912861705)

type statsPoint struct {
	edgeTags       []string
	hash           uint64
	parentHash     uint64
	timestamp      int64
	pathwayLatency int64
	edgeLatency    int64
	payloadSize    int64
	serviceName    string
	processTags    []string
	upstream       upstreamHops
}

type statsGroup struct {
	service            string
	edgeTags           []string
	processTags        []string
	hash               uint64
	parentHash         uint64
	pathwayLatency     *ddsketch.DDSketch
	edgeLatency        *ddsketch.DDSketch
	payloadSize        *ddsketch.DDSketch
	upstreamHops       [maxUpstreamHops]*ddsketch.DDSketch
	upstreamCumulative [maxUpstreamHops]*ddsketch.DDSketch
}

type bucket struct {
	points                     map[uint64]statsGroup
	latestCommitOffsets        map[partitionConsumerKey]int64
	latestProduceOffsets       map[partitionKey]int64
	latestHighWatermarkOffsets map[partitionKey]int64
	start                      uint64
	duration                   uint64
}

func newBucket(start, duration uint64) bucket {
	return bucket{
		points:                     make(map[uint64]statsGroup),
		latestCommitOffsets:        make(map[partitionConsumerKey]int64),
		latestProduceOffsets:       make(map[partitionKey]int64),
		latestHighWatermarkOffsets: make(map[partitionKey]int64),
		start:                      start,
		duration:                   duration,
	}
}

type serializationErrors struct {
	pathwayLatency error
	edgeLatency    error
	payloadSize    error
}

func (e *serializationErrors) merge(other serializationErrors) {
	if e.pathwayLatency == nil {
		e.pathwayLatency = other.pathwayLatency
	}
	if e.edgeLatency == nil {
		e.edgeLatency = other.edgeLatency
	}
	if e.payloadSize == nil {
		e.payloadSize = other.payloadSize
	}
}

func (e serializationErrors) report() {
	if e.pathwayLatency != nil {
		telemetrylog.ReportError("can't serialize pathway latency. Ignoring", e.pathwayLatency)
	}
	if e.edgeLatency != nil {
		telemetrylog.ReportError("can't serialize edge latency. Ignoring", e.edgeLatency)
	}
	if e.payloadSize != nil {
		telemetrylog.ReportError("can't serialize payload size. Ignoring", e.payloadSize)
	}
}

func (b bucket) export(timestampType TimestampType) (StatsBucket, serializationErrors) {
	return b.exportWithMarshaler(timestampType, proto.Marshal)
}

func (b bucket) exportWithMarshaler(timestampType TimestampType, marshal func(proto.Message) ([]byte, error)) (StatsBucket, serializationErrors) {
	stats := make([]StatsPoint, 0, len(b.points))
	var errs serializationErrors
	for _, s := range b.points {
		pathwayLatency, err := marshal(s.pathwayLatency.ToProto())
		if err != nil {
			log.Error("can't serialize pathway latency. Ignoring: %s", err.Error())
			if errs.pathwayLatency == nil {
				errs.pathwayLatency = err
			}
			continue
		}
		edgeLatency, err := marshal(s.edgeLatency.ToProto())
		if err != nil {
			log.Error("can't serialize edge latency. Ignoring: %s", err.Error())
			if errs.edgeLatency == nil {
				errs.edgeLatency = err
			}
			continue
		}
		payloadSize, err := marshal(s.payloadSize.ToProto())
		if err != nil {
			log.Error("can't serialize payload size. Ignoring: %s", err.Error())
			if errs.payloadSize == nil {
				errs.payloadSize = err
			}
			continue
		}
		upstreamHops := exportUpstreamSketches(s.upstreamHops, marshal)
		upstreamCumulative := exportUpstreamSketches(s.upstreamCumulative, marshal)
		stats = append(stats, StatsPoint{
			PathwayLatency:     pathwayLatency,
			EdgeLatency:        edgeLatency,
			EdgeTags:           s.edgeTags,
			Hash:               s.hash,
			ParentHash:         s.parentHash,
			TimestampType:      timestampType,
			PayloadSize:        payloadSize,
			UpstreamHops:       upstreamHops,
			UpstreamCumulative: upstreamCumulative,
		})
	}
	// Transactions and TransactionCheckpointIds are intentionally left unset:
	// transaction tracking has been removed, so they always encode as empty.
	exported := StatsBucket{
		Start:    b.start,
		Duration: b.duration,
		Stats:    stats,
		Backlogs: make([]Backlog, 0, len(b.latestCommitOffsets)+len(b.latestProduceOffsets)+len(b.latestHighWatermarkOffsets)),
	}
	for key, offset := range b.latestProduceOffsets {
		tags := []string{fmt.Sprintf("partition:%d", key.partition), "topic:" + key.topic, "type:kafka_produce"}
		if key.cluster != "" {
			tags = append(tags, "kafka_cluster_id:"+key.cluster)
		}
		exported.Backlogs = append(exported.Backlogs, Backlog{Tags: tags, Value: offset})
	}
	for key, offset := range b.latestCommitOffsets {
		tags := []string{"consumer_group:" + key.group, fmt.Sprintf("partition:%d", key.partition), "topic:" + key.topic, "type:kafka_commit"}
		if key.cluster != "" {
			tags = append(tags, "kafka_cluster_id:"+key.cluster)
		}
		exported.Backlogs = append(exported.Backlogs, Backlog{Tags: tags, Value: offset})
	}
	for key, offset := range b.latestHighWatermarkOffsets {
		tags := []string{fmt.Sprintf("partition:%d", key.partition), "topic:" + key.topic, "type:kafka_high_watermark"}
		if key.cluster != "" {
			tags = append(tags, "kafka_cluster_id:"+key.cluster)
		}
		exported.Backlogs = append(exported.Backlogs, Backlog{Tags: tags, Value: offset})
	}
	return exported, errs
}

type pointType int

const (
	pointTypeStats pointType = iota
	pointTypeKafkaOffset
)

type processorInput struct {
	point       statsPoint
	kafkaOffset kafkaOffset
	typ         pointType
	queuePos    int64
}

type processorStats struct {
	payloadsIn      atomic.Int64
	flushedPayloads atomic.Int64
	flushedBuckets  atomic.Int64
	flushErrors     atomic.Int64
	dropped         atomic.Int64
	// droppedAgentStall and droppedPollStall are subsets of dropped, tracking
	// (approximately, since the reader's state can change between the sample
	// and the actual drop) which reader-loop stall coincided with the drop.
	droppedAgentStall atomic.Int64
	droppedPollStall  atomic.Int64
}

// readerState describes what the fastQueue reader goroutine (Processor.run)
// is doing right now, so a dropped payload can be attributed to why the
// reader wasn't draining the queue.
type readerState int32

const (
	readerProcessing readerState = iota
	readerStalledOnAgent
	readerStalledOnEmptyQueue
)

type partitionKey struct {
	partition int32
	topic     string
	cluster   string
}

type partitionConsumerKey struct {
	partition int32
	topic     string
	group     string
	cluster   string
}

type offsetType int

const (
	produceOffset offsetType = iota
	commitOffset
	highWatermarkOffset
)

type kafkaOffset struct {
	offset     int64
	topic      string
	group      string
	partition  int32
	offsetType offsetType
	timestamp  int64
	cluster    string
}

type bucketKey struct {
	serviceName string
	btime       int64
}

type Processor struct {
	in                   *fastQueue
	hashCache            *hashCache
	inKafka              chan kafkaOffset
	tsTypeCurrentBuckets map[bucketKey]bucket
	tsTypeOriginBuckets  map[bucketKey]bucket
	wg                   sync.WaitGroup
	stopped              uint64
	stop                 chan struct{} // closing this channel triggers shutdown
	flushRequest         chan chan<- struct{}
	readerState          atomic.Int32
	stats                processorStats
	transport            *httpTransport
	statsd               internal.StatsdClient
	env                  string
	primaryTag           string
	service              string
	version              string
	upstreamHopsEnabled  bool
	// used for tests
	timeSource func() time.Time
}

func (p *Processor) time() time.Time {
	if p.timeSource != nil {
		return p.timeSource()
	}
	return time.Now()
}

// ProcessorOption configures optional Processor behavior.
type ProcessorOption func(*Processor)

// WithQueueSize overrides the number of slots in the processor's input ring
// buffer. Sizes <= 0 are ignored and the default is kept.
func WithQueueSize(size int) ProcessorOption {
	return func(p *Processor) {
		if size > 0 {
			p.in = newFastQueue(size)
		}
	}
}

// WithUpstreamHops enables propagating recent hop latencies in the pathway context and reporting
// their distributions at each downstream checkpoint.
func WithUpstreamHops(enabled bool) ProcessorOption {
	return func(p *Processor) {
		p.upstreamHopsEnabled = enabled
	}
}

func NewProcessor(statsd internal.StatsdClient, env, service, version string, agentURL *url.URL, httpClient *http.Client, opts ...ProcessorOption) *Processor {
	if service == "" {
		service = defaultServiceName
	}
	p := &Processor{
		tsTypeCurrentBuckets: make(map[bucketKey]bucket),
		tsTypeOriginBuckets:  make(map[bucketKey]bucket),
		hashCache:            newHashCache(),
		in:                   newFastQueue(defaultQueueSize),
		stopped:              1,
		statsd:               statsd,
		env:                  env,
		service:              service,
		version:              version,
		transport:            newHTTPTransport(agentURL, httpClient),
		timeSource:           time.Now,
	}
	for _, opt := range opts {
		opt(p)
	}
	return p
}

// alignTs returns the provided timestamp truncated to the bucket size.
// It gives us the start time of the time bucket in which such timestamp falls.
func alignTs(ts, bucketSize int64) int64 { return ts - ts%bucketSize }

func (p *Processor) getBucket(btime int64, service string, buckets map[bucketKey]bucket) bucket {
	k := bucketKey{serviceName: service, btime: btime}
	b, ok := buckets[k]
	if !ok {
		b = newBucket(uint64(btime), uint64(bucketDuration.Nanoseconds()))
		buckets[k] = b
	}
	return b
}
func (p *Processor) addToBuckets(point statsPoint, btime int64, buckets map[bucketKey]bucket, withUpstream bool) {
	b := p.getBucket(btime, point.serviceName, buckets)
	group, ok := b.points[point.hash]
	if !ok {
		group = statsGroup{
			edgeTags:       point.edgeTags,
			parentHash:     point.parentHash,
			hash:           point.hash,
			pathwayLatency: ddsketch.NewDDSketch(sketchMapping, store.DenseStoreConstructor(), store.DenseStoreConstructor()),
			edgeLatency:    ddsketch.NewDDSketch(sketchMapping, store.DenseStoreConstructor(), store.DenseStoreConstructor()),
			payloadSize:    ddsketch.NewDDSketch(sketchMapping, store.DenseStoreConstructor(), store.DenseStoreConstructor()),
		}
		b.points[point.hash] = group
	}
	if err := group.pathwayLatency.Add(math.Max(float64(point.pathwayLatency)/float64(time.Second), 0)); err != nil {
		log.Error("failed to add pathway latency. Ignoring %v.", err.Error()) //errtrack:ignore per-checkpoint customer data; reporting here would be per-request
	}
	if err := group.edgeLatency.Add(math.Max(float64(point.edgeLatency)/float64(time.Second), 0)); err != nil {
		log.Error("failed to add edge latency. Ignoring %v.", err.Error()) //errtrack:ignore per-checkpoint customer data; reporting here would be per-request
	}
	if err := group.payloadSize.Add(float64(point.payloadSize)); err != nil {
		log.Error("failed to add payload size. Ignoring %v.", err.Error()) //errtrack:ignore per-checkpoint customer data; reporting here would be per-request
	}
	if !withUpstream {
		return
	}
	cumulative := math.Max(float64(point.edgeLatency)/float64(time.Second), 0)
	for i := range int(point.upstream.count) {
		hop := hopLatencySeconds[point.upstream.latencies[i]]
		cumulative += hop
		if group.upstreamHops[i] == nil {
			group.upstreamHops[i] = ddsketch.NewDDSketch(sketchMapping, store.DenseStoreConstructor(), store.DenseStoreConstructor())
			group.upstreamCumulative[i] = ddsketch.NewDDSketch(sketchMapping, store.DenseStoreConstructor(), store.DenseStoreConstructor())
			b.points[point.hash] = group
		}
		if err := group.upstreamHops[i].Add(hop); err != nil {
			log.Error("failed to add upstream hop latency. Ignoring %v.", err.Error()) //errtrack:ignore per-checkpoint customer data; reporting here would be per-request
		}
		if err := group.upstreamCumulative[i].Add(cumulative); err != nil {
			log.Error("failed to add upstream cumulative latency. Ignoring %v.", err.Error()) //errtrack:ignore per-checkpoint customer data; reporting here would be per-request
		}
	}
}

func exportUpstreamSketches(sketches [maxUpstreamHops]*ddsketch.DDSketch, marshal func(proto.Message) ([]byte, error)) []UpstreamHop {
	var out []UpstreamHop
	for i, sketch := range sketches {
		if sketch == nil {
			continue
		}
		b, err := marshal(sketch.ToProto())
		if err != nil {
			log.Error("can't serialize upstream latency. Ignoring: %s", err.Error())
			continue
		}
		out = append(out, UpstreamHop{HopsBack: uint8(i + 1), Sketch: b})
	}
	return out
}

func (p *Processor) add(point statsPoint) {
	currentBucketTime := alignTs(point.timestamp, bucketDuration.Nanoseconds())
	p.addToBuckets(point, currentBucketTime, p.tsTypeCurrentBuckets, true)
	originTimestamp := point.timestamp - point.pathwayLatency
	originBucketTime := alignTs(originTimestamp, bucketDuration.Nanoseconds())
	p.addToBuckets(point, originBucketTime, p.tsTypeOriginBuckets, false)
}

func (p *Processor) addKafkaOffset(o kafkaOffset) {
	btime := alignTs(o.timestamp, bucketDuration.Nanoseconds())
	b := p.getBucket(btime, p.service, p.tsTypeCurrentBuckets)
	if o.offsetType == produceOffset {
		b.latestProduceOffsets[partitionKey{
			partition: o.partition,
			topic:     o.topic,
			cluster:   o.cluster,
		}] = o.offset
		return
	}
	if o.offsetType == highWatermarkOffset {
		b.latestHighWatermarkOffsets[partitionKey{
			partition: o.partition,
			topic:     o.topic,
			cluster:   o.cluster,
		}] = o.offset
		return
	}
	b.latestCommitOffsets[partitionConsumerKey{
		partition: o.partition,
		group:     o.group,
		topic:     o.topic,
		cluster:   o.cluster,
	}] = o.offset
}

func (p *Processor) processInput(in *processorInput) {
	p.stats.payloadsIn.Add(1)
	if in.typ == pointTypeStats {
		p.add(in.point)
	} else if in.typ == pointTypeKafkaOffset {
		p.addKafkaOffset(in.kafkaOffset)
	}
}

func (p *Processor) flushInput() {
	for {
		in := p.in.pop()
		if in == nil {
			return
		}
		p.processInput(in)
	}
}

const (
	minPollInterval = 100 * time.Microsecond
	maxPollInterval = 5 * time.Millisecond
)

// stopDrainTimeout bounds how long Stop waits for in-flight pushes to land.
const stopDrainTimeout = 100 * time.Millisecond

// sendToAgentStalling wraps sendToAgent, marking the reader as stalled on
// the agent call for the duration of the (synchronous) HTTP request, since
// the queue isn't drained while it's in flight.
func (p *Processor) sendToAgentStalling(payloads map[string]StatsPayload) {
	p.readerState.Store(int32(readerStalledOnAgent))
	p.sendToAgent(payloads)
	p.readerState.Store(int32(readerProcessing))
}

func (p *Processor) run(tick <-chan time.Time) {
	pollInterval := minPollInterval
	for {
		select {
		case <-p.stop:
			p.in.drain(time.Now().Add(stopDrainTimeout), p.processInput)
			p.sendToAgentStalling(p.flush(time.Now().Add(bucketDuration * 10)))
			return
		case now := <-tick:
			p.sendToAgentStalling(p.flush(now))
		case done := <-p.flushRequest:
			p.flushInput()
			p.sendToAgentStalling(p.flush(time.Now().Add(bucketDuration * 10)))
			close(done)
		default:
			s := p.in.pop()
			if s == nil {
				p.readerState.Store(int32(readerStalledOnEmptyQueue))
				time.Sleep(pollInterval)
				p.readerState.Store(int32(readerProcessing))
				pollInterval = min(2*pollInterval, maxPollInterval)
				continue
			}
			pollInterval = minPollInterval
			p.processInput(s)
		}
	}
}

func (p *Processor) recordDrop() {
	p.stats.dropped.Add(1)
	switch readerState(p.readerState.Load()) {
	case readerStalledOnAgent:
		p.stats.droppedAgentStall.Add(1)
	case readerStalledOnEmptyQueue:
		p.stats.droppedPollStall.Add(1)
	}
}

func (p *Processor) Start() {
	if atomic.SwapUint64(&p.stopped, 0) == 0 {
		// already running
		log.Warn("(*Processor).Start called more than once. This is likely a programming error.") //errtrack:ignore caller used the lifecycle API out of order
		return
	}
	p.stop = make(chan struct{})
	p.flushRequest = make(chan chan<- struct{})
	p.wg.Go(func() {
		tick := time.NewTicker(time.Second * 10)
		defer tick.Stop()
		p.reportStats(tick.C)
	})
	p.wg.Go(func() {
		tick := time.NewTicker(bucketDuration)
		defer tick.Stop()
		p.run(tick.C)
	})
}

// Flush triggers a flush and waits for it to complete.
func (p *Processor) Flush() {
	if atomic.LoadUint64(&p.stopped) > 0 {
		return
	}
	done := make(chan struct{})
	select {
	case p.flushRequest <- done:
		<-done
	case <-p.stop:
	}
}

func (p *Processor) Stop() {
	if atomic.SwapUint64(&p.stopped, 1) > 0 {
		return
	}
	close(p.stop)
	p.wg.Wait()
}

func (p *Processor) reportStats(tick <-chan time.Time) {
	for {
		select {
		case <-p.stop:
			return
		case <-tick:
		}
		p.statsd.Count("datadog.datastreams.processor.payloads_in", p.stats.payloadsIn.Swap(0), nil, 1)
		p.statsd.Count("datadog.datastreams.processor.flushed_payloads", p.stats.flushedPayloads.Swap(0), nil, 1)
		p.statsd.Count("datadog.datastreams.processor.flushed_buckets", p.stats.flushedBuckets.Swap(0), nil, 1)
		p.statsd.Count("datadog.datastreams.processor.flush_errors", p.stats.flushErrors.Swap(0), nil, 1)
		p.statsd.Count("datadog.datastreams.processor.dropped_payloads", p.stats.dropped.Swap(0), nil, 1)
		p.statsd.Count("datadog.datastreams.processor.dropped_payloads_agent_stall", p.stats.droppedAgentStall.Swap(0), nil, 1)
		p.statsd.Count("datadog.datastreams.processor.dropped_payloads_poll_stall", p.stats.droppedPollStall.Swap(0), nil, 1)
	}
}

func (p *Processor) flushBucket(buckets map[bucketKey]bucket, bk bucketKey, timestampType TimestampType, marshal func(proto.Message) ([]byte, error)) (StatsBucket, serializationErrors) {
	b := buckets[bk]
	delete(buckets, bk)
	return b.exportWithMarshaler(timestampType, marshal)
}

func (p *Processor) flush(now time.Time) map[string]StatsPayload {
	return p.flushWithMarshaler(now, proto.Marshal)
}

func (p *Processor) flushWithMarshaler(now time.Time, marshal func(proto.Message) ([]byte, error)) map[string]StatsPayload {
	nowNano := now.UnixNano()
	payloads := make(map[string]StatsPayload)
	var errs serializationErrors
	addBucket := func(service string, bucket StatsBucket) {
		payload, ok := payloads[service]
		if !ok {
			payload = StatsPayload{
				Service:       service,
				Version:       p.version,
				Env:           p.env,
				Lang:          "go",
				TracerVersion: version.Tag,
				Stats:         make([]StatsBucket, 0, 1),
				ProcessTags:   processtags.GlobalTags().Slice(),
				// ProductMask advertises supported products; always set to APM|DSM while
				// the DSM processor is running.
				ProductMask: productAPM | productDSM,
			}
		}
		payload.Stats = append(payload.Stats, bucket)
		payloads[service] = payload
	}
	for bucketKey := range p.tsTypeCurrentBuckets {
		if bucketKey.btime > nowNano-bucketDuration.Nanoseconds() {
			// do not flush the bucket at the current time
			continue
		}
		bucket, bucketErrors := p.flushBucket(p.tsTypeCurrentBuckets, bucketKey, TimestampTypeCurrent, marshal)
		errs.merge(bucketErrors)
		addBucket(bucketKey.serviceName, bucket)
	}
	for bucketKey := range p.tsTypeOriginBuckets {
		if bucketKey.btime > nowNano-bucketDuration.Nanoseconds() {
			// do not flush the bucket at the current time
			continue
		}
		bucket, bucketErrors := p.flushBucket(p.tsTypeOriginBuckets, bucketKey, TimestampTypeOrigin, marshal)
		errs.merge(bucketErrors)
		addBucket(bucketKey.serviceName, bucket)
	}
	errs.report()
	return payloads
}

func (p *Processor) sendToAgent(payloads map[string]StatsPayload) {
	for _, payload := range payloads {
		p.stats.flushedPayloads.Add(1)
		p.stats.flushedBuckets.Add(int64(len(payload.Stats)))
		if err := p.transport.sendPipelineStats(&payload); err != nil {
			p.stats.flushErrors.Add(1)
		}
	}
}

func (p *Processor) SetCheckpoint(ctx context.Context, edgeTags ...string) context.Context {
	return p.SetCheckpointWithParams(ctx, options.CheckpointParams{}, edgeTags...)
}

func (p *Processor) SetCheckpointWithParams(ctx context.Context, params options.CheckpointParams, edgeTags ...string) context.Context {
	parent, hasParent := PathwayFromContext(ctx)
	direction := directionTag(edgeTags)
	if hasParent && direction != "" && direction == parent.direction {
		// Loop protection: a checkpoint in the same direction as the one before it, such as a
		// second produce on the context the first produce returned, is set on the pathway the
		// first one was set on. Otherwise every repeat would add a hop and a new pair.
		parent, hasParent = parent.closestOpposite()
	}
	parentHash := uint64(0)
	now := p.time()
	pathwayStart := now
	edgeStart := now
	if hasParent {
		pathwayStart = parent.PathwayStart()
		edgeStart = parent.EdgeStart()
		parentHash = parent.GetHash()
	}
	service := p.service
	if params.ServiceOverride != "" {
		service = params.ServiceOverride
	}
	var processTags []string
	var containerTagsHash string
	if pTags := processtags.GlobalTags(); pTags != nil {
		processTags = pTags.Slice()
		containerTagsHash = processtags.ContainerTagsHash()
	}
	child := Pathway{
		hash:         p.hashCache.get(service, p.env, edgeTags, processTags, containerTagsHash, parentHash),
		pathwayStart: pathwayStart,
		edgeStart:    now,

		direction:                direction,
		closestOppositeHash:      parentHash,
		closestOppositeEdgeStart: edgeStart,
		hasClosestOpposite:       hasParent,
	}
	edgeLatency := now.Sub(edgeStart)
	var upstream upstreamHops
	if p.upstreamHopsEnabled {
		if hasParent {
			upstream = parent.upstream
		}
		child.upstream = upstream.push(edgeLatency)
		child.closestOppositeUpstream = upstream
	}
	dropped := p.in.push(&processorInput{typ: pointTypeStats, point: statsPoint{
		serviceName:    service,
		edgeTags:       edgeTags,
		parentHash:     parentHash,
		hash:           child.hash,
		timestamp:      now.UnixNano(),
		pathwayLatency: now.Sub(pathwayStart).Nanoseconds(),
		edgeLatency:    edgeLatency.Nanoseconds(),
		payloadSize:    params.PayloadSize,
		upstream:       upstream,
	}})
	if dropped {
		p.recordDrop()
	}
	return ContextWithPathway(ctx, child)
}

func (p *Processor) TrackKafkaCommitOffset(group string, topic string, partition int32, offset int64) {
	p.TrackKafkaCommitOffsetWithCluster("", group, topic, partition, offset)
}

func (p *Processor) TrackKafkaCommitOffsetWithCluster(cluster string, group string, topic string, partition int32, offset int64) {
	dropped := p.in.push(&processorInput{typ: pointTypeKafkaOffset, kafkaOffset: kafkaOffset{
		offset:     offset,
		group:      group,
		topic:      topic,
		partition:  partition,
		offsetType: commitOffset,
		timestamp:  p.time().UnixNano(),
		cluster:    cluster}})
	if dropped {
		p.recordDrop()
	}
}

func (p *Processor) TrackKafkaProduceOffset(topic string, partition int32, offset int64) {
	p.TrackKafkaProduceOffsetWithCluster("", topic, partition, offset)
}

func (p *Processor) TrackKafkaProduceOffsetWithCluster(cluster string, topic string, partition int32, offset int64) {
	dropped := p.in.push(&processorInput{typ: pointTypeKafkaOffset, kafkaOffset: kafkaOffset{
		offset:     offset,
		topic:      topic,
		partition:  partition,
		offsetType: produceOffset,
		timestamp:  p.time().UnixNano(),
		cluster:    cluster,
	}})
	if dropped {
		p.recordDrop()
	}
}

// TrackKafkaHighWatermarkOffset should be used in the consumer, to track the high watermark offsets of each partition.
func (p *Processor) TrackKafkaHighWatermarkOffset(cluster string, topic string, partition int32, offset int64) {
	dropped := p.in.push(&processorInput{typ: pointTypeKafkaOffset, kafkaOffset: kafkaOffset{
		offset:     offset,
		topic:      topic,
		partition:  partition,
		offsetType: highWatermarkOffset,
		timestamp:  p.time().UnixNano(),
		cluster:    cluster,
	}})
	if dropped {
		p.recordDrop()
	}
}
