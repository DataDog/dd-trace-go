// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package tracer

import (
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/DataDog/datadog-agent/pkg/obfuscate"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace"
	"github.com/DataDog/datadog-agent/pkg/trace/stats"
	otlpmetrics "go.opentelemetry.io/proto/otlp/metrics/v1"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/internal"
	"github.com/DataDog/dd-trace-go/v2/internal/civisibility/constants"
	"github.com/DataDog/dd-trace-go/v2/internal/civisibility/utils"
	"github.com/DataDog/dd-trace-go/v2/internal/globalconfig"
	"github.com/DataDog/dd-trace-go/v2/internal/httpsemconv"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
	"github.com/DataDog/dd-trace-go/v2/internal/processtags"
	"github.com/DataDog/dd-trace-go/v2/internal/telemetry"
	telemetrylog "github.com/DataDog/dd-trace-go/v2/internal/telemetry/log"

	"github.com/DataDog/datadog-go/v5/statsd"
)

// tracerObfuscationVersion indicates which version of stats obfuscation logic we implement
// In the future this can be pulled directly from our obfuscation import.
var tracerObfuscationVersion = 1

// defaultStatsBucketSize specifies the default span of time that will be
// covered in one stats bucket.
var defaultStatsBucketSize = (10 * time.Second).Nanoseconds()

// statsConcentrator abstracts the stats-computation lifecycle so that callers
// don't need nil checks when stats are disabled (e.g. OTLP export mode).
type statsConcentrator interface {
	Start()
	Stop()
	flushAndSend(now time.Time, includeCurrent bool)
	newTracerStatSpan(s *Span, obfuscator *obfuscate.Obfuscator) (*tracerStatSpan, bool)
	trySendSpan(s *tracerStatSpan)
	trySendSpans(spans []*tracerStatSpan)
}

// concentrator aggregates and stores statistics on incoming spans in time buckets,
// flushing them occasionally to the underlying transport located in the given
// tracer config.
type concentrator struct {
	// In specifies the channel to be used for feeding data to the concentrator.
	// In order for In to have a consumer, the concentrator must be started using
	// a call to Start.
	In chan []*tracerStatSpan

	// stopped reports whether the concentrator is stopped (when non-zero)
	stopped uint32 // +checkatomic

	spanConcentrator *stats.SpanConcentrator

	aggregationKey stats.PayloadAggregationKey

	wg           sync.WaitGroup        // waits for any active goroutines
	bucketSize   int64                 // the size of a bucket in nanoseconds
	stop         chan struct{}         // closing this channel triggers shutdown
	cfg          *config               // tracer startup configuration
	statsdClient internal.StatsdClient // statsd client for sending metrics.

	// otelSemantics is captured at construction to avoid reading locked config for every span.
	// This assumes OTel semantic mode remains fixed for the concentrator's lifetime. If the mode
	// becomes dynamically configurable, the concentrator must be recreated or this value updated.
	otelSemantics bool

	// httpSemconv aggregates the OTel HTTP semantic-convention metrics. It is nil
	// unless stats go to the OTLP metrics endpoint in OTel semantics mode.
	httpSemconv *httpSemconvAggregator
	// httpRecorder records the OTel HTTP metrics still in development. It is nil
	// unless the experimental features are enabled along with httpSemconv.
	httpRecorder           *httpSemconvRecorder
	unregisterHTTPRecorder func()

	// sender determines where flushed stats go (the Datadog Agent or an OTLP
	// metrics endpoint) and the destination-specific policy that comes with it.
	sender statsSender
}

type statsSerializationError struct {
	format string
	prefix string
	err    error
}

func (e *statsSerializationError) Error() string {
	if e.prefix != "" {
		return e.prefix + ": " + e.err.Error()
	}
	return e.err.Error()
}
func (e *statsSerializationError) Unwrap() error { return e.err }

func reportStatsSendError(err error) {
	if serializationErr, ok := errors.AsType[*statsSerializationError](err); ok {
		log.Error("Error sending stats payload: %s", err.Error()) //errtrack:ignore reported by ReportError below
		telemetrylog.ReportError(
			"Error serializing stats payload",
			serializationErr.err,
			telemetry.WithTags([]string{"format:" + serializationErr.format}),
		)
	} else {
		log.Error("Error sending stats payload: %s", err.Error()) //errtrack:ignore agent or network failure
	}
}

// statsSender abstracts a concentrator's stats destination: how a flushed
// payload is sent, and the obfuscation/peer-tags policy for that destination.
type statsSender interface {
	// send sends csp. httpMetrics are the OTel HTTP metrics of the same
	// payload version, which only the OTLP destination exports.
	send(csp *pb.ClientStatsPayload, httpMetrics []*otlpmetrics.Metric, retries int, interval time.Duration) error
	shouldObfuscate() bool
	// peerTags returns the peer tags to use for a stat span, given the
	// agent-advertised peer tags.
	peerTags(agentPeerTags []string) []string
	// httpRouteFallback reports whether the OTel http.route tag should be used
	// as a fallback for the HTTPEndpoint stats dimension when http.endpoint is
	// unset. This OTel-attribute mapping only applies to OTLP-routed stats;
	// native /v0.6/stats payloads must keep their existing semantics for spans
	// that never set ext.HTTPEndpoint.
	httpRouteFallback() bool
}

// ddStatsSender sends stats to the Datadog Agent's /v0.6/stats path.
type ddStatsSender struct {
	cfg *config
}

func (s *ddStatsSender) shouldObfuscate() bool {
	// Obfuscate if agent reports an obfuscation version AND our version is at least as new.
	agentObfVersion := s.cfg.agent.load().obfuscationVersion
	return agentObfVersion > 0 && agentObfVersion <= tracerObfuscationVersion
}

func (s *ddStatsSender) peerTags(agentPeerTags []string) []string {
	return agentPeerTags
}

func (s *ddStatsSender) httpRouteFallback() bool {
	return false
}

func (s *ddStatsSender) send(csp *pb.ClientStatsPayload, _ []*otlpmetrics.Metric, retries int, interval time.Duration) error {
	obfVersion := 0
	if s.shouldObfuscate() {
		obfVersion = tracerObfuscationVersion
	} else {
		log.Debug("Stats Obfuscation was skipped, agent will obfuscate (tracer %d, agent %d)", tracerObfuscationVersion, s.cfg.agent.load().obfuscationVersion)
	}
	return sendWithRetry(retries, interval, func() error {
		return s.cfg.ddTransport.sendStats(csp, obfVersion)
	})
}

// otlpStatsSender routes flushed stats to the OTLP metrics endpoint.
type otlpStatsSender struct {
	exporter *otlpMetricsExporter
}

func (s *otlpStatsSender) shouldObfuscate() bool {
	// There is no Datadog Agent downstream of an OTLP concentrator to apply
	// obfuscation, so the tracer must always obfuscate locally.
	return true
}

func (s *otlpStatsSender) peerTags(agentPeerTags []string) []string {
	return agentPeerTags
}

func (s *otlpStatsSender) httpRouteFallback() bool {
	return true
}

func (s *otlpStatsSender) send(csp *pb.ClientStatsPayload, httpMetrics []*otlpmetrics.Metric, retries int, interval time.Duration) error {
	rms, sketchDecodeErr := buildOTLPMetricsRequest(csp, s.exporter.cfg, httpMetrics)
	if sketchDecodeErr != nil {
		// Report once per flushed payload, before the transport retry loop. The
		// decoder logs every malformed summary locally and drops only that summary.
		telemetrylog.ReportError("stats_to_otlp_metrics: failed to decode sketch", sketchDecodeErr)
	}
	return sendWithRetry(retries, interval, func() error {
		return s.exporter.export(rms)
	})
}

type tracerStatSpan struct {
	statSpan *stats.StatSpan
	origin   string
	version  string // per-span version tag; "" means use global aggKey version
	single   [1]*tracerStatSpan
	// httpPoint is set for the HTTP spans counted by the OTel HTTP metrics.
	httpPoint *httpSemconvPoint
}

// newConcentrator creates a new concentrator using the given tracer
// configuration c. It creates buckets of bucketSize nanoseconds duration.
func newConcentrator(c *config, bucketSize int64, statsdClient internal.StatsdClient) *concentrator {
	sCfg := &stats.SpanConcentratorConfig{
		ComputeStatsBySpanKind:       true,
		BucketInterval:               bucketSize,
		WholeKeyCardinalityLimit:     c.internalConfig.StatsWholeKeyCardinalityLimit(),
		ResourceCardinalityLimit:     c.internalConfig.StatsResourceCardinalityLimit(),
		HTTPEndpointCardinalityLimit: c.internalConfig.StatsHTTPEndpointCardinalityLimit(),
		PeerTagsCardinalityLimit:     c.internalConfig.StatsPeerTagsCardinalityLimit(),
		OriginCardinalityLimit:       c.internalConfig.StatsOriginCardinalityLimit(),
	}
	if len(c.internalConfig.StatsAdditionalTags()) > 0 {
		sCfg.AdditionalMetricTagsCardinalityLimit = c.internalConfig.StatsAdditionalTagsCardinalityLimit()
	}
	env := c.agent.load().defaultEnv
	if c.internalConfig.Env() != "" {
		env = c.internalConfig.Env()
	}
	if env == "" {
		// We do this to avoid a panic in the stats calculation logic when env is empty
		// This should never actually happen as the agent MUST have an env configured to start-up
		// That panic will be removed in a future release at which point we can remove this
		env = "unknown-env"
		log.Debug("No DD Env found, normally the agent should have one")
	}
	gitCommitSha := ""
	if c.internalConfig.CIVisibilityEnabled() {
		// We only have this data if we're in CI Visibility
		gitCommitSha = utils.GetCITags()[constants.GitCommitSHA]
	}
	aggKey := stats.PayloadAggregationKey{
		Hostname:     c.internalConfig.Hostname(),
		Env:          env,
		Version:      c.internalConfig.Version(),
		ContainerID:  "", // This intentionally left empty as the Agent will attach the container ID only in certain situations.
		GitCommitSha: gitCommitSha,
		ImageTag:     "",
	}
	spanConcentrator := stats.NewSpanConcentrator(sCfg, time.Now())
	return &concentrator{
		In:               make(chan []*tracerStatSpan, 10000),
		bucketSize:       bucketSize,
		stopped:          1,
		cfg:              c,
		aggregationKey:   aggKey,
		spanConcentrator: spanConcentrator,
		statsdClient:     statsdClient,
		otelSemantics:    c.internalConfig.OTelSemanticsEnabled(),
		sender:           &ddStatsSender{cfg: c},
	}
}

// alignTs returns the provided timestamp truncated to the bucket size.
// It gives us the start time of the time bucket in which such timestamp falls.
func alignTs(ts, bucketSize int64) int64 { return ts - ts%bucketSize }

// Start starts the concentrator. A started concentrator needs to be stopped
// in order to gracefully shut down, using Stop.
func (c *concentrator) Start() {
	if atomic.SwapUint32(&c.stopped, 0) == 0 {
		// already running
		log.Warn("(*concentrator).Start called more than once. This is likely a programming error.")
		return
	}
	c.stop = make(chan struct{})
	if c.httpRecorder != nil {
		c.unregisterHTTPRecorder = httpsemconv.Register(c.httpRecorder)
	}
	c.wg.Go(func() {
		tick := time.NewTicker(time.Duration(c.bucketSize) * time.Nanosecond)
		defer tick.Stop()
		c.runFlusher(tick.C)
	})
	c.wg.Go(func() {
		c.runIngester()
	})
}

// runFlusher runs the flushing loop which sends stats to the underlying transport.
func (c *concentrator) runFlusher(tick <-chan time.Time) {
	for {
		select {
		case now := <-tick:
			c.flushAndSend(now, withoutCurrentBucket)
		case <-c.stop:
			return
		}
	}
}

// statsd returns any tracer configured statsd client, or a no-op.
func (c *concentrator) statsd() internal.StatsdClient {
	if c.statsdClient == nil {
		return &statsd.NoOpClientDirect{}
	}
	return c.statsdClient
}

// runIngester runs the loop which accepts incoming data on the concentrator's In
// channel.
func (c *concentrator) runIngester() {
	for {
		select {
		case spans := <-c.In:
			_ = c.statsd().Count("datadog.tracer.stats.spans_in", int64(len(spans)), nil, 1)
			for _, s := range spans {
				c.add(s)
			}
		case <-c.stop:
			return
		}
	}
}

var (
	// emptyStatsMeta and emptyStatsMetrics are shared read-only empty maps passed
	// to stats.SpanConcentrator.NewStatSpanWithConfig so it does not allocate fresh
	// maps when a span has no flat meta tags or no metrics.
	emptyStatsMeta    = map[string]string{}
	emptyStatsMetrics = map[string]float64{}
)

// +checklocksignore — Post-finish: reads finished span fields during stats computation.
func (c *concentrator) newTracerStatSpan(s *Span, obfuscator *obfuscate.Obfuscator) (*tracerStatSpan, bool) {
	// Stats reads span.kind, _dd.svc_src, status codes and peer tags from the
	// flat metadata map, so promoted keys are not needed here, with two
	// exceptions: promoting a key removes it from the flat map (see
	// SpanMeta.Map), so a promoted runtime-id would silently disappear from
	// the emitted stats when the key is requested as an additional stats tag
	// or as a peer tag by the agent. Both consumers read this same map, so
	// request the merged map in those cases.
	agentInfo := c.cfg.agent.load()
	// Read the additional tags once, so the runtime-id check and the
	// concentrator see the same slice and take the config lock once.
	additionalTags := c.cfg.internalConfig.StatsAdditionalTags()
	spanMeta := s.meta.Map(false)
	if slices.Contains(additionalTags, ext.RuntimeID) ||
		slices.Contains(agentInfo.peerTags, ext.RuntimeID) {
		spanMeta = s.meta.Map(true)
	}
	if len(spanMeta) == 0 && s.metrics[keyTopLevel] != 1 && s.metrics[keyTopLevelLegacy] != 1 && s.metrics[keyMeasured] != 1 {
		return nil, false
	}
	if spanMeta == nil {
		spanMeta = emptyStatsMeta
	}
	spanMetrics := s.metrics
	if spanMetrics == nil {
		spanMetrics = emptyStatsMetrics
	}
	resource := s.resource
	if c.sender.shouldObfuscate() {
		resource = obfuscatedResource(obfuscator, s.spanType, s.resource)
		c.spanConcentrator.SetObfuscationEnabled(true, agentInfo.HasFlag("big_resource"))
	} else {
		c.spanConcentrator.SetObfuscationEnabled(false, false)
	}
	httpMethod := ""
	if c.otelSemantics {
		httpMethod, _ = s.meta.Get(ext.HTTPRequestMethod)
	}
	if httpMethod == "" {
		httpMethod, _ = s.meta.Get(ext.HTTPMethod)
	}
	httpEndpoint, _ := s.meta.Get(ext.HTTPEndpoint)
	if httpEndpoint == "" && c.sender.httpRouteFallback() {
		// http.endpoint (net/http, mux, httptreemux, httprouter) and http.route
		// (chi, fiber, gin, echo, go-restful) are set by disjoint sets of
		// contribs, so this never overrides an explicit http.endpoint value.
		// Only OTLP-routed stats map http.route this way; native /v0.6/stats
		// payloads keep their existing empty-httpEndpoint behavior.
		httpEndpoint, _ = s.meta.Get(ext.HTTPRoute)
	}

	peerTags := c.sender.peerTags(agentInfo.peerTags)
	statSpan, ok := c.spanConcentrator.NewStatSpanWithConfig(stats.StatSpanConfig{
		Service:                 s.service,
		Resource:                resource,
		Name:                    s.name,
		Type:                    s.spanType,
		ParentID:                s.parentID,
		Start:                   s.start,
		Duration:                s.duration,
		Error:                   s.error,
		Meta:                    spanMeta,
		Metrics:                 spanMetrics,
		PeerTags:                peerTags,
		AdditionalMetricTagKeys: additionalTags,
		HTTPMethod:              httpMethod,
		HTTPEndpoint:            httpEndpoint,
	})
	if !ok {
		return nil, false
	}
	origin, _ := s.meta.Get(keyOrigin)
	version, _ := s.meta.Version()
	var httpPoint *httpSemconvPoint
	if c.httpSemconv != nil {
		httpPoint, _ = newHTTPSemconvPoint(s)
	}
	return &tracerStatSpan{
		statSpan:  statSpan,
		origin:    origin,
		version:   version,
		httpPoint: httpPoint,
	}, true
}

// add s into the concentrator's internal stats buckets.
func (c *concentrator) add(s *tracerStatSpan) {
	aggKey := c.aggregationKey
	if s.version != "" {
		aggKey.Version = s.version
	}
	c.spanConcentrator.AddSpan(s.statSpan, aggKey, "", nil, s.origin)
	if s.httpPoint != nil {
		c.httpSemconv.add(s.httpPoint, aggKey.Version)
	}
}

// Stop stops the concentrator and blocks until the operation completes.
func (c *concentrator) Stop() {
	if atomic.SwapUint32(&c.stopped, 1) > 0 {
		return
	}
	if c.unregisterHTTPRecorder != nil {
		c.unregisterHTTPRecorder()
	}
	close(c.stop)
	c.wg.Wait()
	c.drainIn()
	c.flushAndSend(time.Now(), withCurrentBucket)
}

// drainIn synchronously processes any spans already queued on c.In without
// blocking for further additions.
func (c *concentrator) drainIn() {
	for {
		select {
		case spans := <-c.In:
			_ = c.statsd().Count("datadog.tracer.stats.spans_in", int64(len(spans)), nil, 1)
			for _, s := range spans {
				c.add(s)
			}
		default:
			return
		}
	}
}

const (
	withCurrentBucket    = true
	withoutCurrentBucket = false
)

func sendWithRetry(retries int, interval time.Duration, fn func() error) error {
	var err error
	for attempt := 0; attempt <= retries; attempt++ {
		if err = fn(); err == nil {
			return nil
		}
		if attempt < retries {
			time.Sleep(interval)
		}
	}
	return err
}

// flushAndSend flushes all stats buckets and sends them; the current bucket is included only when includeCurrent is true.
// Stats go to the OTLP metrics endpoint when an OTLP exporter is configured; otherwise to the agent's /v0.6/stats path.
func (c *concentrator) flushAndSend(timenow time.Time, includeCurrent bool) {
	// When flushing the current bucket (e.g. tracer.Flush()), drain any spans
	// that have been sent to c.In but not yet processed by runIngester so they
	// are included in the flush rather than silently dropped.
	if includeCurrent {
		c.drainIn()
	}
	csps := c.spanConcentrator.Flush(timenow.UnixNano(), includeCurrent)
	bc := c.spanConcentrator.DrainBlockCounts()
	c.emitCollapseMetrics(bc)
	var httpMetrics map[string][]*otlpmetrics.Metric
	if c.httpSemconv != nil {
		var overflow int64
		httpMetrics, overflow = c.httpSemconv.flush(timenow.UnixNano(), includeCurrent)
		if c.httpRecorder != nil {
			sums, sumOverflow := c.httpRecorder.flush(timenow.UnixNano())
			if len(sums) > 0 {
				version := c.aggregationKey.Version
				httpMetrics[version] = append(httpMetrics[version], sums...)
			}
			overflow += sumOverflow
		}
		c.countCollapsedSpans(overflow, "collapsed:http_semconv_attributes")
		csps = c.addMissingPayloads(csps, httpMetrics)
	}
	if len(csps) == 0 {
		// nothing to flush
		return
	}
	c.statsd().Incr("datadog.tracer.stats.flush_payloads", nil, float64(len(csps)))
	flushedBuckets := 0
	// Given we use a constant PayloadAggregationKey there should only ever be 1 of these, but to be forward
	// compatible in case this ever changes we can just iterate through all of them.
	sendRetries := c.cfg.internalConfig.SendRetries()
	retryInterval := c.cfg.internalConfig.RetryInterval()
	for _, csp := range csps {
		csp.RuntimeID = globalconfig.RuntimeID()
		csp.Service = c.cfg.internalConfig.ServiceName()
		csp.ProcessTags = processtags.GlobalTags().String()
		flushedBuckets += len(csp.Stats)
		err := c.sender.send(csp, httpMetrics[csp.Version], sendRetries, retryInterval)
		if err != nil {
			c.statsd().Incr("datadog.tracer.stats.flush_errors", nil, 1)
			reportStatsSendError(err)
		}
	}
	c.statsd().Incr("datadog.tracer.stats.flush_buckets", nil, float64(flushedBuckets))
}

// addMissingPayloads adds an empty payload for each version which has HTTP
// metrics but no span stats to flush.
func (c *concentrator) addMissingPayloads(csps []*pb.ClientStatsPayload, httpMetrics map[string][]*otlpmetrics.Metric) []*pb.ClientStatsPayload {
	for version := range httpMetrics {
		if slices.ContainsFunc(csps, func(csp *pb.ClientStatsPayload) bool { return csp.Version == version }) {
			continue
		}
		csps = append(csps, &pb.ClientStatsPayload{
			Hostname: c.aggregationKey.Hostname,
			Env:      c.aggregationKey.Env,
			Version:  version,
		})
	}
	return csps
}

// newOTLPMetricsConcentrator creates a concentrator that exports to the OTLP metrics endpoint.
func newOTLPMetricsConcentrator(c *config, statsdClient internal.StatsdClient) *concentrator {
	conc := newConcentrator(c, c.internalConfig.OTLPMetricsFlushInterval().Nanoseconds(), statsdClient)
	conc.sender = &otlpStatsSender{exporter: newOTLPMetricsExporter(c.internalConfig)}
	if conc.otelSemantics {
		conc.httpSemconv = newHTTPSemconvAggregator(conc.bucketSize)
		if c.internalConfig.ExperimentalFeaturesEnabled() {
			conc.httpSemconv.development = true
			conc.httpRecorder = newHTTPSemconvRecorder(conc.httpSemconv, conc.aggregationKey.Version)
		}
	}
	return conc
}

// emitCollapseMetrics sends health and instrumentation telemetry for cardinality collapse events.
// Per the Cardinality Limits RFC:
//   - Health metric:  datadog.tracer.stats.collapsed_spans  (statsd, public)
//   - Telemetry metric: tracers.stats_collapsed_spans       (instrumentation telemetry, internal)
//
// Tags follow the RFC: collapsed:<field>, collapsed:whole_key, oversized:additional_metric_tags.
func (c *concentrator) emitCollapseMetrics(bc stats.BlockCounts) {
	type collapseEntry struct {
		count int64
		tag   string
	}
	entries := []collapseEntry{
		{bc.LengthBlocks, "oversized:additional_metric_tags"},
		{bc.CapBlocks, "collapsed:additional_metric_tags"},
		{bc.ResourceCollapses, "collapsed:resource"},
		{bc.HTTPEndpointCollapses, "collapsed:http_endpoint"},
		{bc.PeerTagsCollapses, "collapsed:peer_tags"},
		{bc.OriginCollapses, "collapsed:origin"},
		{bc.WholeKeyCollapses, "collapsed:whole_key"},
	}
	anyCollapse := false
	for _, e := range entries {
		if e.count <= 0 {
			continue
		}
		anyCollapse = true
		c.countCollapsedSpans(e.count, e.tag)
	}
	if anyCollapse {
		log.Debug("Client-side stats values are being collapsed to 'tracer_blocked_value' in the current flush window. " +
			"This is caused by a tag value exceeding 200 characters, or by exceeding one of the DD_TRACE_STATS_*_CARDINALITY_LIMIT caps.")
	}
}

// countCollapsedSpans reports the spans collapsed for the reason given by tag.
func (c *concentrator) countCollapsedSpans(count int64, tag string) {
	if count <= 0 {
		return
	}
	tags := []string{tag}
	// Health metric (statsd, may be off by default in some deployments)
	c.statsd().Count("datadog.tracer.stats.collapsed_spans", count, tags, 1)
	// Instrumentation telemetry (on by default, internal-facing)
	telemetry.Count(telemetry.NamespaceTracers, "stats_collapsed_spans", tags).Submit(float64(count))
}

// trySendSpan attempts a non-blocking send of the stat span to the
// concentrator's input channel.
func (c *concentrator) trySendSpan(s *tracerStatSpan) {
	c.trySendSpans([]*tracerStatSpan{s})
}

// trySendSpans attempts a non-blocking send of stat spans to the
// concentrator's input channel.
func (c *concentrator) trySendSpans(spans []*tracerStatSpan) {
	select {
	case c.In <- spans:
	default:
		log.Error("Stats channel full, disregarding span batch.") //errtrack:ignore per-span queue capacity limit
	}
}

// noopConcentrator is a no-op implementation of statsConcentrator used when
// client-side stats are disabled (e.g. OTLP export mode).
type noopConcentrator struct{}

func (c *noopConcentrator) Start()                           {}
func (c *noopConcentrator) Stop()                            {}
func (c *noopConcentrator) flushAndSend(_ time.Time, _ bool) {}
func (c *noopConcentrator) newTracerStatSpan(_ *Span, _ *obfuscate.Obfuscator) (*tracerStatSpan, bool) {
	return nil, false
}
func (c *noopConcentrator) trySendSpan(_ *tracerStatSpan)    {}
func (c *noopConcentrator) trySendSpans(_ []*tracerStatSpan) {}
