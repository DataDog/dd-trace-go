// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package tracer

import (
	gocontext "context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"runtime/pprof"
	rt "runtime/trace"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/internal/tracerstats"
	traceinternal "github.com/DataDog/dd-trace-go/v2/ddtrace/tracer/internal"
	globalinternal "github.com/DataDog/dd-trace-go/v2/internal"
	"github.com/DataDog/dd-trace-go/v2/internal/appsec"
	appsecConfig "github.com/DataDog/dd-trace-go/v2/internal/appsec/config"
	internalconfig "github.com/DataDog/dd-trace-go/v2/internal/config"
	"github.com/DataDog/dd-trace-go/v2/internal/crashtrackerstate"
	"github.com/DataDog/dd-trace-go/v2/internal/datastreams"
	"github.com/DataDog/dd-trace-go/v2/internal/globalconfig"
	"github.com/DataDog/dd-trace-go/v2/internal/llmobs"
	illmobs "github.com/DataDog/dd-trace-go/v2/internal/llmobs"
	llmobsconfig "github.com/DataDog/dd-trace-go/v2/internal/llmobs/config"
	"github.com/DataDog/dd-trace-go/v2/internal/locking"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
	"github.com/DataDog/dd-trace-go/v2/internal/otelmetricsinstall"
	"github.com/DataDog/dd-trace-go/v2/internal/otelprocesscontext"
	"github.com/DataDog/dd-trace-go/v2/internal/processtags"
	"github.com/DataDog/dd-trace-go/v2/internal/remoteconfig"
	"github.com/DataDog/dd-trace-go/v2/internal/samplernames"
	"github.com/DataDog/dd-trace-go/v2/internal/telemetry"
	telemetrylog "github.com/DataDog/dd-trace-go/v2/internal/telemetry/log"
	"github.com/DataDog/dd-trace-go/v2/internal/traceprof"
	"github.com/DataDog/dd-trace-go/v2/internal/version"

	"github.com/DataDog/datadog-agent/pkg/obfuscate"
	"github.com/DataDog/go-runtime-metrics-internal/pkg/runtimemetrics"
)

type TracerConf struct { //nolint:revive
	CanComputeStats        bool
	CanDropP0s             bool
	DebugAbandonedSpans    bool
	Disabled               bool
	PartialFlush           bool
	PartialFlushMinSpans   int
	PeerServiceDefaults    bool
	PeerServiceMappings    map[string]string
	EnvTag                 string
	VersionTag             string
	ServiceTag             string
	TracingAsTransport     bool
	isLambdaFunction       bool
	OTLPSpanMetricsEnabled bool
}

// Tracer specifies an implementation of the Datadog tracer which allows starting
// and propagating spans. The official implementation if exposed as functions
// within the "tracer" package.
type Tracer interface {
	// StartSpan starts a span with the given operation name and options.
	StartSpan(operationName string, opts ...StartSpanOption) *Span

	// Extract extracts a span context from a given carrier. Note that baggage item
	// keys will always be lower-cased to maintain consistency. It is impossible to
	// maintain the original casing due to MIME header canonicalization standards.
	Extract(carrier any) (*SpanContext, error)

	// Inject injects a span context into the given carrier.
	Inject(context *SpanContext, carrier any) error

	// TracerConf returns a snapshot of the current configuration of the tracer.
	TracerConf() TracerConf

	// Flush flushes any buffered traces. Flush is in effect only if a tracer
	// is started. Users do not have to call Flush in order to ensure that
	// traces reach Datadog. It is a convenience method dedicated to specific
	// use cases.
	Flush()

	// Stop stops the tracer. Calls to Stop should be idempotent.
	Stop()
}

var _ Tracer = (*tracer)(nil)

// tracer creates, buffers and submits Spans which are used to time blocks of
// computation. They are accumulated and streamed into an internal payload,
// which is flushed to the agent whenever its size exceeds a specific threshold
// or when a certain interval of time has passed, whichever happens first.
//
// tracer operates based on a worker loop which responds to various request
// channels. It additionally holds two buffers which accumulates error and trace
// queues to be processed by the payload encoder.
type tracer struct {
	config *config

	// otlpExportMode caches whether traces export via OTLP (vs the agent), resolved
	// once at startup; OTLP carries span events natively (see serializeSpanEvents).
	otlpExportMode bool

	// stats specifies the concentrator used to compute statistics, when client-side
	// stats are enabled. In OTLP export mode this is a noopConcentrator.
	stats statsConcentrator

	// traceWriter is responsible for sending finished traces to their
	// destination, such as the Trace Agent or Datadog Forwarder.
	traceWriter traceWriter

	// out receives chunk with spans to be added to the payload.
	out chan *chunk

	// flush receives a channel onto which it will confirm after a flush has been
	// triggered and completed.
	flush chan chan<- struct{}

	// stop causes the tracer to shut down when closed.
	stop chan struct{}

	// stopOnce ensures the tracer is stopped exactly once.
	stopOnce sync.Once
	// telemetryStopOnce ensures telemetry shutdown runs once across concurrent Stop calls.
	telemetryStopOnce sync.Once

	// wg waits for all goroutines to exit when stopping.
	wg sync.WaitGroup

	// These maps count the spans started and finished from
	// each component, including contribs and "manual" spans.
	spansStarted  globalinternal.XSyncMapCounterMap
	spansFinished globalinternal.XSyncMapCounterMap

	// Keeps track of the total number of traces dropped for accurate logging.
	totalTracesDropped uint32 // +checkatomic

	logDroppedTraces *time.Ticker

	// defaultSampler is the fallback sampler.
	defaultSampler defaultSampler

	// pid of the process
	pid int

	// rulesSampling holds an instance of the rules sampler used to apply either trace sampling,
	// or single span sampling rules on spans. These are user-defined
	// rules for applying a sampling rate to spans that match the designated service
	// or operation name.
	rulesSampling *rulesSampler

	// obfuscator holds the obfuscator used to obfuscate resources in aggregated stats.
	// obfuscator may be nil if disabled.
	obfuscator *obfuscate.Obfuscator

	// statsd is used for tracking metrics associated with the runtime and the tracer.
	statsd globalinternal.StatsdClient

	// dataStreams processes data streams monitoring information
	dataStreams *datastreams.Processor

	// abandonedSpansDebugger specifies where and how potentially abandoned spans are stored
	// when abandoned spans debugging is enabled.
	abandonedSpansDebugger *abandonedSpansDebugger

	// logFile contains a pointer to the file for writing tracer logs along with helper functionality for closing the file
	// logFile is closed when tracer stops
	// by default, tracer logs to stderr and this setting is unused
	logFile *log.ManagedFile

	// runtimeMetrics is submitting runtime metrics to the agent using statsd.
	runtimeMetrics *runtimemetrics.Emitter

	// telemetry is the telemetry client for the tracer.
	telemetry telemetry.Client

	// State related to the Dynamic Instrumentation product.
	dynInstSubscriptions dynInstSubscriptions

	// flushHandler is called by the worker when an explicit flush is triggered
	// (i.e. when Flush() is called). It defaults to defaultFlushHandler.
	// Tests can override this to provide stronger flush semantics.
	flushHandler func(done chan<- struct{})

	// sharedAttrs holds the process-level promoted span attributes.
	// When universalVersion=true it includes env+version; otherwise env only.
	// All spans start by sharing this pointer; copy-on-write clones it
	// only when a span needs to set per-span fields (component, spanKind).
	sharedAttrs traceinternal.SpanAttributes

	// sharedAttrsForMainSvc is like sharedAttrs but always includes version
	// (when a version is configured). It is used for main-service spans when
	// universalVersion=false so that the version write in StartSpan is a
	// copy-on-write no-op rather than triggering an unnecessary Clone.
	sharedAttrsForMainSvc traceinternal.SpanAttributes
}

type dynInstSubscriptions struct {
	mu                     locking.Mutex
	ldSubscriptionToken    remoteconfig.SubscriptionToken // +checklocks:mu
	symDBSubscriptionToken remoteconfig.SubscriptionToken // +checklocks:mu
}

const (
	// flushInterval is the interval at which the payload contents will be flushed
	// to the transport.
	flushInterval = 2 * time.Second

	// payloadMaxLimit is the maximum payload size allowed and should indicate the
	// maximum size of the package that the agent can receive.
	payloadMaxLimit = 9.5 * 1024 * 1024 // 9.5 MB

	// payloadSizeLimit specifies the maximum allowed size of the payload before
	// it will trigger a flush to the transport.
	payloadSizeLimit = payloadMaxLimit / 2

	// concurrentConnectionLimit specifies the maximum number of concurrent outgoing
	// connections allowed.
	concurrentConnectionLimit = 100
)

// statsInterval is the interval at which health metrics will be sent with the
// statsd client; replaced in tests.
var statsInterval = 10 * time.Second

// startStopMu ensures that calling Start and Stop concurrently doesn't leak
// goroutines. In particular, without this lock TestTracerCleanStop will leak
// goroutines from the internal telemetry client.
//
// TODO: The entire Start/Stop code should be refactored, it's pretty gnarly.
var startStopMu locking.Mutex

// reportInitTime reports the tracer initialization duration as a telemetry metric.
func reportInitTime(start time.Time) {
	telemetry.Distribution(telemetry.NamespaceGeneral, "init_time", nil).Submit(float64(time.Since(start).Milliseconds()))
}

// Start starts the tracer with the given set of options. It will stop and replace
// any running tracer, meaning that calling it several times will result in a restart
// of the tracer by replacing the current instance with a new one.
func Start(opts ...StartOption) error {
	if crashtrackerstate.SupervisorPending() {
		log.Debug("tracer.Start deferred: this process becomes the crashtracker supervisor.")
		crashtrackerstate.Defer(func() {
			if err := Start(opts...); err != nil {
				log.Error("Deferred tracer start failed: %s", err.Error())
			}
		})
		return nil
	}
	return start(false, opts...)
}

func start(ciVisibilityBootstrap bool, opts ...StartOption) error {
	startStopMu.Lock()
	defer startStopMu.Unlock()

	defer reportInitTime(time.Now())

	opts = startOptionsForCIVisibilityLifecycle(opts, ciVisibilityBootstrap)
	t, err := newTracer(opts...)
	if err != nil {
		return err
	}
	resetBaseHashCache()
	if !t.config.internalConfig.TracingEnabled() {
		// TODO: instrumentation telemetry client won't get started
		// if tracing is disabled, but we still want to capture this
		// telemetry information. Will be fixed when the tracer and profiler
		// share control of the global telemetry client.
		t.Stop()
		return nil
	}
	ciVisibilityEnabled := t.config.internalConfig.CIVisibilityEnabled()
	globalTracer := Tracer(t)
	if ciVisibilityEnabled && t.config.internalConfig.CIVisibilityNoopTracer() {
		globalTracer = wrapWithCiVisibilityNoopTracer(t)
	}
	setGlobalTracerWithCIVisibility(globalTracer, ciVisibilityEnabled)
	if t.dataStreams != nil {
		t.dataStreams.Start()
	}
	if t.config.internalConfig.CIVisibilityAgentlessActive() {
		// CI Visibility agentless mode doesn't require remote configuration.

		// start instrumentation telemetry unless it is disabled through the
		// DD_INSTRUMENTATION_TELEMETRY_ENABLED env var
		t.telemetry = startTelemetry(t.config)

		globalinternal.SetTracerInitialized(true)
		return nil
	}

	if t.config.otelRuntimeMetricsShouldBeEnabled {
		installed, err := otelmetricsinstall.StartHook(gocontext.Background())
		if err != nil {
			reportOtelRuntimeMetricsStartError(err)
			t.config.otelRuntimeMetricsShouldBeEnabled = false
		} else {
			log.Debug("OTel runtime metrics enabled.")
		}
		t.config.otelMeterProviderInstalled = installed
	} else if t.config.internalConfig.RuntimeMetricsV2Enabled() {
		// DD statsd path — only when OTel runtime metrics are not active.
		l := slog.New(slogHandler{})
		opts := &runtimemetrics.Options{Logger: l}
		if t.runtimeMetrics, err = runtimemetrics.NewEmitter(t.statsd, opts); err == nil {
			l.Debug("Runtime metrics v2 enabled.")
		} else if isRuntimeMetricsAlreadyStarted(err) {
			// Another component (e.g. an application framework calling
			// runtimemetrics.Start) owns the process-wide emitter. This is a
			// configuration conflict rather than a tracer failure.
			l.Warn("Failed to enable runtime metrics v2: another runtime metrics emitter is already running in this process; the tracer will not emit runtime metrics v2 (set DD_RUNTIME_METRICS_V2_ENABLED=false to silence)", "err", err.Error())
		} else {
			l.Error("Failed to enable runtime metrics v2", "err", err.Error()) //errtrack:ignore duplicate runtime-metrics emitter is application process state
		}
	}

	// appsec.Start() may use the telemetry client to report activation, so it is
	// important this happens _AFTER_ startTelemetry() has been called, so the
	// client is appropriately configured.
	t.startAppSec()

	if t.config.internalConfig.LLMObsEnabled() {
		cfg, resolveErr := buildLLMObsConfig(t.config)
		if err := llmobs.Start(cfg, &llmobsTracerAdapter{}, resolveErr); err != nil {
			return fmt.Errorf("failed to start llmobs: %w", err)
		}
	}

	if t.config.internalConfig.LogStartup() {
		logStartup(t)
	}

	// start instrumentation telemetry unless it is disabled through the
	// DD_INSTRUMENTATION_TELEMETRY_ENABLED env var
	t.telemetry = startTelemetry(t.config)

	// store the configuration in an in-memory file and in a named anonymous mapping,
	// allowing it to be read to determine if the process is instrumented with a tracer
	// and to retrieve relevant tracing information.
	storeConfig(t.config)

	globalinternal.SetTracerInitialized(true)
	return nil
}

// isRuntimeMetricsAlreadyStarted reports whether err is the error returned by
// runtimemetrics.NewEmitter when another emitter is already running. The
// library (go-runtime-metrics-internal v0.0.4-0.20260217080614-b0f4edc38a6d)
// returns an unexported errors.New value without a sentinel, so the message is
// matched.
func isRuntimeMetricsAlreadyStarted(err error) bool {
	return err != nil && strings.Contains(err.Error(), "runtimemetrics has already been started")
}

// buildLLMObsConfig assembles the llmobsconfig.Config used to start LLMObs,
// resolving agentless mode against the agent's advertised features. Callers
// must only invoke this when c.internalConfig.LLMObsEnabled() is true.
func buildLLMObsConfig(c *config) (llmobsconfig.Config, error) {
	af := c.agent.load()
	var resolvedAgentless bool
	if c.llmobsTestBaseURL != "" {
		// TestBaseURL bypasses agent/agentless selection and validation entirely.
		resolvedAgentless = false
	} else {
		var err error
		resolvedAgentless, err = llmobs.ResolveAgentlessEnabled(
			c.internalConfig.LLMObsAgentlessEnabled(),
			af.evpProxyV2,
		)
		if err != nil {
			return llmobsconfig.Config{}, err
		}
	}
	cfg := llmobsconfig.Config{
		Enabled:          true,
		MLApp:            c.internalConfig.LLMObsMLApp(),
		AgentlessEnabled: resolvedAgentless,
		ProjectName:      c.internalConfig.LLMObsProjectName(),
		TracerConfig: llmobsconfig.TracerConfig{
			DDTags:     c.internalConfig.GlobalTags(),
			Env:        c.internalConfig.Env(),
			Service:    c.internalConfig.ServiceName(),
			Version:    c.internalConfig.Version(),
			AgentURL:   c.internalConfig.AgentURL(),
			APIKey:     c.internalConfig.APIKey(),
			APPKey:     c.internalConfig.AppKey(),
			HTTPClient: c.httpClient,
			Site:       c.internalConfig.Site(),
		},
		TestBaseURL: c.llmobsTestBaseURL,
	}
	if c.llmobsHTTPClient != nil {
		cfg.TracerConfig.HTTPClient = c.llmobsHTTPClient
	} else if resolvedAgentless && c.httpClientIsDefaultUDS {
		// The tracer client targets the agent and may dial its Unix socket
		// regardless of the intake URL.
		cfg.TracerConfig.HTTPClient = nil
	}
	return cfg, nil
}

// startAppSec builds the remote-config client config and AppSec start options,
// then starts remote config (if the agent supports it) and AppSec. Both the
// production Start path and the inspectable-tracer bootstrap call this method so
// that WithAppSecEnabled and friends activate identically in both environments.
func (t *tracer) startAppSec() {
	cfg := remoteconfig.DefaultClientConfig()
	cfg.AgentURL = t.config.internalConfig.AgentURL().String()
	cfg.AppVersion = t.config.internalConfig.Version()
	cfg.Env = t.config.internalConfig.Env()
	cfg.HTTP = t.config.httpClient
	cfg.ServiceName = t.config.internalConfig.ServiceName()
	if t.config.agent.load().hasRemoteConfig {
		if err := t.startRemoteConfig(cfg); err != nil {
			if errors.Is(err, remoteconfig.ErrClientNotStarted) {
				log.Debug("remoteconfig: client not started, remote configuration is disabled")
			} else {
				reportRemoteConfigStartupError(err)
			}
		}
	}
	appsecopts := make([]appsecConfig.StartOption, 0, len(t.config.appsecStartOptions)+2)
	appsecopts = append(appsecopts, t.config.appsecStartOptions...)
	appsecopts = append(appsecopts, appsecConfig.WithRCConfig(cfg), appsecConfig.WithMetaStructAvailable(t.metaStructAvailable()))
	appsec.Start(appsecopts...)
}

// metaStructAvailable reports whether callers with a JSON fallback
// (App and API Protection, Span.SetMetaStruct) can emit meta_struct tags.
// In OTLP mode this returns false: agent discovery does not tell us whether
// the OTLP receiver can restore structured report bytes.
func (t *tracer) metaStructAvailable() bool {
	return t.config.agent.load().metaStructAvailable && !t.otlpExportMode
}

// storeConfig stores the process level tracing context both in an in-memory file and
// in a named anonymous mapping.
// This allows an external process, such as the Datadog Agent or fullhost profiler,
// to determine if the process is instrumented with a tracer and to retrieve the process
// level tracing context.
func storeConfig(c *config) {
	uuid, _ := uuid.NewRandom()
	name := "datadog-tracer-info-" + uuid.String()[0:8]

	metadata := Metadata{
		SchemaVersion:      2,
		RuntimeID:          globalconfig.RuntimeID(),
		Language:           "go",
		Version:            version.Tag,
		Hostname:           c.internalConfig.Hostname(),
		ServiceName:        c.internalConfig.ServiceName(),
		ServiceEnvironment: c.internalConfig.Env(),
		ServiceVersion:     c.internalConfig.Version(),
		ProcessTags:        processtags.GlobalTags().String(),
		ContainerID:        globalinternal.ContainerID(),
	}

	data, _ := metadata.MarshalMsg(nil)
	_, err := globalinternal.CreateMemfd(name, data)
	if err != nil {
		// Not reported to Error Tracking: on Linux, memfd_create can fail
		// because the runtime environment denies it (or sealing) via seccomp,
		// kernel capabilities, or resource limits. That's a customer-environment
		// condition, not an actionable SDK defect, and reporting it would create
		// fleet-wide false positives for hardened deployments (e.g. gVisor,
		// locked-down seccomp profiles).
		log.Error("failed to store the configuration: %s", err.Error()) //errtrack:ignore runtime environment can deny memfd creation
	}

	err = otelprocesscontext.PublishProcessContext(metadata.toProcessContext())
	if err != nil {
		// Unlike the memfd site above, this stays reported: PublishProcessContext's
		// error path is not exclusively an environment-hardening condition.
		// otelcontextmapping_linux.go's updateOtelProcessContextMapping can return
		// ErrPayloadTooLarge on a second-or-later Start() in the same process (e.g.
		// Stop() then Start() with a longer ServiceName/Env/Version/ContainerID) if
		// the new payload outgrows the mapping sized on the first call — a genuine
		// dd-trace-go sizing bug across restarts within one process, not seccomp or
		// kernel-capability denial. proto.Marshal failing in PublishProcessContext
		// itself would likewise be our own defect. Silencing this site would also
		// hide those, so it's kept distinct from the memfd sibling deliberately.
		telemetrylog.LogAndReportError("failed to publish the OTEL process context", err)
	}
}

// Stop stops the started tracer. Subsequent calls are valid but become no-op.
func Stop() {
	startStopMu.Lock()
	defer startStopMu.Unlock()

	llmobs.Stop()
	stopGlobalTracerPreservingCIVisibility()
	globalinternal.SetTracerInitialized(false)
	log.Flush()
}

// StartSpan starts a new span with the given operation name and set of options.
// If the tracer is not started, calling this function is a no-op.
func StartSpan(operationName string, opts ...StartSpanOption) *Span {
	return getGlobalTracer().StartSpan(operationName, opts...)
}

// Extract extracts a SpanContext from the carrier. The carrier is expected
// to implement TextMapReader, otherwise an error is returned.
// If the tracer is not started, calling this function is a no-op.
func Extract(carrier any) (*SpanContext, error) {
	return getGlobalTracer().Extract(carrier)
}

// Inject injects the given SpanContext into the carrier. The carrier is
// expected to implement TextMapWriter, otherwise an error is returned.
// If the tracer is not started, calling this function is a no-op.
func Inject(ctx *SpanContext, carrier any) error {
	return getGlobalTracer().Inject(ctx, carrier)
}

// StartSpanFromPropagatedContext starts a new span with the given operation name and set of options.
// The carrier is the propagated context carrier — typically the headers of an incoming HTTP request
// (e.g. tracer.HTTPHeadersCarrier(r.Header)) or a map of metadata from an incoming RPC. It must
// implement TextMapReader so the tracer can read the trace propagation headers from it.
// If the carrier contains a valid span context, the new span will be a child of the existing span.
// If the carrier does not contain a valid span context (e.g. an untraced request), a root span is
// started instead. The returned context contains the new span and should be used for downstream
// propagation.
//
// Example (HTTP server handler):
//
//	func handler(w http.ResponseWriter, r *http.Request) {
//		span, ctx := tracer.StartSpanFromPropagatedContext(r.Context(), "web.request", tracer.HTTPHeadersCarrier(r.Header))
//		defer span.Finish()
//		// use ctx for any child spans created within this handler
//	}
func StartSpanFromPropagatedContext[C TextMapReader](ctx gocontext.Context, operationName string, carrier C, opts ...StartSpanOption) (*Span, gocontext.Context) {
	tr := getGlobalTracer()
	spanCtx, err := tr.Extract(carrier)
	if err != nil && log.DebugEnabled() {
		log.Debug("StartSpanFromPropagatedContext: failed to extract span context: %v", err.Error())
	}
	if spanCtx != nil {
		if links := spanCtx.SpanLinks(); len(links) > 0 {
			opts = append(opts, WithSpanLinks(links))
		}
		opts = append(opts, func(cfg *StartSpanConfig) { cfg.Parent = spanCtx })
	}
	opts = append(opts, withContext(ctx))
	span := tr.StartSpan(operationName, opts...)
	return span, ContextWithSpan(ctx, span)
}

// SetUser associates user information to the current trace which the
// provided span belongs to. The options can be used to tune which user
// bit of information gets monitored. In case of distributed traces,
// the user id can be propagated across traces using the WithPropagation() option.
// See https://docs.datadoghq.com/security_platform/application_security/setup_and_configure/?tab=set_user#add-user-information-to-traces
func SetUser(s *Span, id string, opts ...UserMonitoringOption) {
	if s == nil {
		return
	}
	s.SetUser(id, opts...)
}

func newUnstartedTracer(opts ...StartOption) (t *tracer, err error) {
	c, err := newConfig(opts...)
	if err != nil {
		return nil, err
	}
	statsd, err := newStatsdClient(c)
	if err != nil {
		log.Error("Runtime and health metrics disabled: %s", err.Error()) //errtrack:ignore StatsD configuration or network failure
		// We are not failing here because the error could be cause by
		// a transitory issue.
	}
	defer func() {
		if err != nil {
			statsd.Close()
		}
	}()
	var writer traceWriter
	// otlpExportMode tracks whether the OTLP writer is actually selected below.
	// It cannot be derived from internalConfig.OTLPExportMode() alone: CI Visibility
	// and log-to-stdout are selected ahead of OTLP, and those writers do not serialize
	// native span events, so they must keep events string-tagged.
	var otlpExportMode bool
	var supportsOTLPSpanMetrics bool
	ps := newPrioritySampler()
	var dfltSampler defaultSampler = ps
	if c.internalConfig.CIVisibilityEnabled() {
		writer = newCiVisibilityTraceWriter(c)
	} else if c.internalConfig.LogToStdout() {
		writer = newLogTraceWriter(c, statsd)
	} else if c.internalConfig.OTLPExportMode() {
		dfltSampler = newOtelParentBasedAlwaysOnSampler()
		writer = newOTLPTraceWriter(c)
		otlpExportMode = true
		supportsOTLPSpanMetrics = true
	} else {
		writer = newAgentTraceWriter(c, ps, statsd)
		supportsOTLPSpanMetrics = true
	}
	rulesSampler := newRulesSampler(c.internalConfig.TraceSamplingRules(), c.internalConfig.SpanSamplingRules(), c.internalConfig.GlobalSampleRate(), c.internalConfig.TraceRateLimitPerSecond())
	var dataStreamsProcessor *datastreams.Processor
	if c.internalConfig.DataStreamsMonitoringEnabled() {
		dataStreamsProcessor = datastreams.NewProcessor(statsd, c.internalConfig.Env(), c.internalConfig.ServiceName(), c.internalConfig.Version(), c.internalConfig.AgentURL(), c.httpClient,
			datastreams.WithQueueSize(c.internalConfig.DataStreamsIntakeBufferSize()))
	}
	var logFile *log.ManagedFile
	if v := c.internalConfig.LogDirectory(); v != "" {
		logFile, err = log.OpenFileAtPath(v)
		if err != nil {
			log.Warn("%s", err.Error()) //errtrack:ignore user-selected log path failure
			c.internalConfig.SetLogDirectory("", telemetry.OriginCalculated)
		}
	}
	useOTLPSpanMetrics := c.internalConfig.OTLPSpanMetricsEnabled()
	skipStats := c.internalConfig.OTLPExportMode()
	if c.internalConfig.OTelSemanticsEnabled() {
		useOTLPSpanMetrics = useOTLPSpanMetrics && supportsOTLPSpanMetrics
		skipStats = otlpExportMode
	}
	var sc statsConcentrator
	if useOTLPSpanMetrics {
		// OTLP span metrics: SDK computes and exports stats; agent /v0.6/stats path unused.
		sc = newOTLPMetricsConcentrator(c, statsd)
	} else if skipStats {
		sc = &noopConcentrator{}
	} else {
		sc = newConcentrator(c, defaultStatsBucketSize, statsd)
	}
	t = &tracer{
		config:           c,
		otlpExportMode:   otlpExportMode,
		traceWriter:      writer,
		out:              make(chan *chunk, c.internalConfig.PayloadQueueSize()),
		stop:             make(chan struct{}),
		flush:            make(chan chan<- struct{}),
		rulesSampling:    rulesSampler,
		defaultSampler:   dfltSampler,
		pid:              os.Getpid(),
		logDroppedTraces: time.NewTicker(1 * time.Second),
		stats:            sc,
		spansStarted:     *globalinternal.NewXSyncMapCounterMap(),
		spansFinished:    *globalinternal.NewXSyncMapCounterMap(),
		obfuscator: obfuscate.NewObfuscator(func() obfuscate.Config {
			af := c.agent.load()
			return obfuscate.Config{
				SQL: obfuscate.SQLConfig{
					TableNames:       af.HasFlag("table_names"),
					ReplaceDigits:    af.HasFlag("quantize_sql_tables") || af.HasFlag("replace_sql_digits"),
					KeepSQLAlias:     af.HasFlag("keep_sql_alias"),
					DollarQuotedFunc: af.HasFlag("dollar_quoted_func"),
				},
			}
		}()),
		statsd:      statsd,
		dataStreams: dataStreamsProcessor,
		logFile:     logFile,
	}
	t.flushHandler = t.defaultFlushHandler
	buildSharedAttrs(c, &t.sharedAttrs, &t.sharedAttrsForMainSvc)
	return t, nil
}

// buildSharedAttrs populates the tracer's two shared SpanAttributes instances
// with process-level values (language, runtime-id, env, version) and marks them read-only.
// Every new span starts with a pointer to one of these; the copy-on-write
// mechanism in SpanAttributes.Clone() creates a span-specific copy only when
// a per-span override is needed.
func buildSharedAttrs(c *config, base, mainSvc *traceinternal.SpanAttributes) {
	// language="go" is the same for every span. spanStart only sets it when
	// no shared attrs are in use, so these shared attrs must carry it. Without
	// it, spans that start from them would have no language tag.
	base.Set(traceinternal.AttrLanguage, "go")
	mainSvc.Set(traceinternal.AttrLanguage, "go")
	if rid, ok := c.internalConfig.GlobalTags()[ext.RuntimeID].(string); ok {
		base.Set(traceinternal.AttrRuntimeID, rid)
		mainSvc.Set(traceinternal.AttrRuntimeID, rid)
	}
	if env := c.internalConfig.Env(); env != "" {
		base.Set(traceinternal.AttrEnv, env)
		mainSvc.Set(traceinternal.AttrEnv, env)
	}
	if ver := c.internalConfig.Version(); ver != "" {
		if c.internalConfig.UniversalVersion() {
			base.Set(traceinternal.AttrVersion, ver)
		}
		// Always pre-populate mainSvc with version so that main-service spans
		// in non-universal mode get a COW no-op instead of a Clone.
		mainSvc.Set(traceinternal.AttrVersion, ver)
	}
	base.MarkReadOnly()
	mainSvc.MarkReadOnly()
}

// defaultAgentInfoPollInterval is the default interval at which the tracer
// polls the agent's /info endpoint for capability updates.
const defaultAgentInfoPollInterval = 5 * time.Second

func reportOtelRuntimeMetricsStartError(err error) {
	if registrationErr, ok := errors.AsType[*otelmetricsinstall.RuntimeRegistrationError](err); ok {
		log.Error("Failed to start OTel runtime metrics: %v", err.Error()) //errtrack:ignore reported by ReportError below
		telemetrylog.ReportError("Failed to start OTel runtime metrics", registrationErr.Err)
		return
	}
	log.Error("Failed to start OTel runtime metrics: %v", err.Error()) //errtrack:ignore metrics exporter configuration or environment failure
}

func reportRemoteConfigStartupError(err error) {
	log.Warn("Remote config startup error: %s", err.Error()) //errtrack:ignore reported by ReportError below
	telemetrylog.ReportError("Remote config startup error", err)
}

// newTracer creates a new tracer and starts it.
// NOTE: This function does NOT set the global tracer, which is required for
// most finish span/flushing operations to work as expected. If you are calling
// span.Finish and/or expecting flushing to work, you must call
// setGlobalTracer(...) with the tracer provided by this function.
func newTracer(opts ...StartOption) (*tracer, error) {
	t, err := newUnstartedTracer(opts...)
	if err != nil {
		return nil, err
	}
	c := t.config
	t.statsd.Incr("datadog.tracer.started", nil, 1)
	if c.internalConfig.RuntimeMetricsEnabled() && !c.otelRuntimeMetricsShouldBeEnabled {
		log.Debug("Runtime metrics enabled.")
		t.wg.Go(func() {
			t.reportRuntimeMetrics(defaultMetricsReportInterval)
		})
	}

	if c.internalConfig.DebugAbandonedSpans() {
		log.Info("Abandoned spans logs enabled.")
		t.abandonedSpansDebugger = newAbandonedSpansDebugger()
		t.abandonedSpansDebugger.Start(t.config.internalConfig.SpanTimeout())
	}
	t.wg.Go(func() {
		tick := t.config.tickChan
		if tick == nil {
			ticker := time.NewTicker(flushInterval)
			defer ticker.Stop()
			tick = ticker.C
		}
		t.worker(tick)
	})
	t.wg.Go(func() {
		t.reportHealthMetricsAtInterval(statsInterval)
	})
	t.stats.Start()

	// Periodically refresh agent capabilities from /info so that config changes
	// (e.g. peer tags, span events support) take effect without a tracer restart.
	// Skip when the agent is disabled (lambda / agentless / tracing disabled).
	if c.agentEnabled() {
		interval := c.agentInfoPollInterval
		if interval <= 0 {
			interval = defaultAgentInfoPollInterval
		}
		t.wg.Go(func() { t.pollAgentInfo(interval) })
	}

	return t, nil
}

// refreshAgentFeatures fetches a fresh snapshot from /info and atomically
// updates the dynamic agent capabilities. Static fields that are baked into
// components at startup (statsd address, obfuscator config, etc.) are
// preserved from the current snapshot so a poll can never change them.
//
// The trace-protocol decision is NOT part of that snapshot: it lives in
// config.protocolState (see trace_protocol_state.go), a monotone lattice that
// only ever moves protoUnknown -> protoV1 -> protoV04 (terminal). A poll's
// evidence here and a rejected v1 send's evidence (see
// (*agentTraceWriter).downgradeAfterRejectedSend) both feed the same state
// through advanceTraceProtocolState, so however the poll goroutine and a send
// goroutine interleave, they converge on the same result — there is no
// streak or hysteresis to reason about.
//
// This also means re-upgrading to v1 after a downgrade requires a process
// restart, not just a healthy poll. A poll-count-based hysteresis was tried
// and rejected: /info polls and trace sends are independent requests that a
// load-balanced fleet can route to different backends, so no number of
// consecutive positive polls proves anything about where the next send
// lands. Sticking to v0.4 is the fail-safe direction, since it is
// universally accepted; see doc.go for the resulting trade-off.
func (t *tracer) refreshAgentFeatures() {
	ctx, cancel := gocontext.WithCancel(gocontext.Background())
	defer cancel()
	// Goroutine lifetime bounded by defer cancel() above; no wg tracking needed.
	go func() {
		select {
		case <-t.stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	newFeatures, err := fetchAgentFeatures(ctx, t.config.internalConfig.AgentURL(), t.config.httpClient)
	if err != nil && !errors.Is(err, errAgentFeaturesNotSupported) {
		log.Debug("agent info poll failed: %s", err.Error())
		if decodeErr, ok := errors.AsType[*agentFeaturesDecodeError](err); ok {
			telemetrylog.ReportError("Failed to decode agent info response", decodeErr.err)
		}
		// Keep last-known-good; a network or decode error is never evidence that
		// v1 became unavailable.
		return
	}
	denied := false
	if err != nil {
		// errAgentFeaturesNotSupported means the agent returned 404 on /info,
		// i.e. it doesn't support /info at all. Unlike a generic fetch error,
		// this IS evidence v1 is unavailable: /v1.0/traces support postdates
		// /info support, so an agent without /info cannot serve v1 either.
		// Leave every other dynamic field at its last-known-good value — we
		// have no fresh snapshot to refresh them from.
		denied = t.config.advanceTraceProtocolState(protoV04)
	} else {
		if newFeatures.v1TracesAdvertised {
			t.config.advanceTraceProtocolState(protoV1)
		} else {
			denied = t.config.advanceTraceProtocolState(protoV04)
		}
		// Atomically graft the startup-frozen static fields from the current
		// snapshot onto the fresh dynamic snapshot. update() handles the CAS
		// loop in case a concurrent store races this write. fn must be a pure
		// transform — work on a local copy f so retries start fresh.
		t.config.agent.update(func(current agentFeatures) agentFeatures {
			// f is a shallow copy of newFeatures. Reference-typed fields (map, slice)
			// must be overwritten from current or cloned below to avoid shared mutable
			// backing storage across CAS retries.
			f := newFeatures
			f.StatsdPort = current.StatsdPort
			f.evpProxyV2 = current.evpProxyV2
			f.metaStructAvailable = current.metaStructAvailable
			f.featureFlags = maps.Clone(current.featureFlags) // defensive copy of map
			f.peerTags = slices.Clone(newFeatures.peerTags)   // defensive copy of slice
			f.defaultEnv = current.defaultEnv
			f.reachable = current.reachable
			f.hasTelemetryProxy = current.hasTelemetryProxy
			return f
		})
	}
	// Polling also runs in CI Visibility and OTLP modes, which send no
	// Datadog trace payloads. Skip the log and telemetry there.
	if !t.config.usesAgentTraceWriter() {
		return
	}
	if denied {
		// Startup logs nothing when /info is unreachable, so log here.
		// protoV04 is terminal, so this runs at most once.
		logTraceProtocolDowngrade(t.config, t.config.internalConfig.AgentURL(), false)
	}
	proto := t.config.effectiveTraceProtocol()
	if t.config.internalConfig.ReportEffectiveTraceProtocol(proto) {
		protoStr := internalconfig.TraceProtocolVersionString(proto)
		log.Info("trace protocol changed to %s", protoStr)
		t.statsd.Incr("datadog.tracer.trace_protocol_changed", []string{"to:" + protoStr}, 1)
	}
	// Outside the agent.update() graft above, whose transform must stay pure.
	// The agent version is not grafted, so an agent upgraded or rolled back
	// under a running tracer can engage or lift the v1.0 stats override here;
	// surface that transition rather than letting it change behaviour
	// silently.
	t.config.surfaceStatsOverride(t.config.agent.load())
}

// pollAgentInfo polls the agent /info endpoint at the given interval until the
// tracer stops. It delegates each refresh to refreshAgentFeatures.
func (t *tracer) pollAgentInfo(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			t.refreshAgentFeatures()
		case <-t.stop:
			return
		}
	}
}

// Flush flushes any buffered traces. Flush is in effect only if a tracer
// is started. Users do not have to call Flush in order to ensure that
// traces reach Datadog. It is a convenience method dedicated to a specific
// use case described below.
//
// Flush is of use in Lambda environments, where starting and stopping
// the tracer on each invocation may create too much latency. In this
// scenario, a tracer may be started and stopped by the parent process
// whereas the invocation can make use of Flush to ensure any created spans
// reach the agent.
func Flush() {
	if t := getGlobalTracer(); t != nil {
		t.Flush()
	}
	llmobs.Flush()
}

// Flush triggers a flush and waits for it to complete.
func (t *tracer) Flush() {
	done := make(chan struct{})
	t.flush <- done
	<-done
	if t.dataStreams != nil {
		t.dataStreams.Flush()
	}
}

// worker receives finished traces to be added into the payload, as well
// as periodically flushes traces to the transport.
func (t *tracer) worker(tick <-chan time.Time) {
	for {
		select {
		case trace := <-t.out:
			t.processOutChunk(trace)
		case <-tick:
			t.statsd.Incr("datadog.tracer.flush_triggered", []string{"reason:scheduled"}, 1)
			t.statsd.Gauge("datadog.tracer.queue.length", float64(len(t.out)), nil, 1)
			t.traceWriter.flush()

		case done := <-t.flush:
			t.flushHandler(done)

		case <-t.stop:
		loop:
			// the loop ensures that the payload channel is fully drained
			// before the final flush to ensure no traces are lost (see #526)
			for {
				select {
				case trace := <-t.out:
					t.processOutChunk(trace)
				default:
					break loop
				}
			}
			return
		}
	}
}

// defaultFlushHandler is the production flush handler. It flushes the trace
// writer, statsd client, and stats concentrator.
func (t *tracer) defaultFlushHandler(done chan<- struct{}) {
	t.statsd.Incr("datadog.tracer.flush_triggered", []string{"reason:invoked"}, 1)
	t.traceWriter.flush()
	t.statsd.Flush()
	if !t.config.tracingAsTransport {
		t.stats.flushAndSend(time.Now(), withCurrentBucket)
	}
	// TODO(x): In reality, the traceWriter.flush() call is not synchronous
	// when using the agent traceWriter. However, this functionality is used
	// in Lambda so for that purpose this mechanism should suffice.
	done <- struct{}{}
}

// chunk holds information about a trace chunk to be flushed, including its spans.
// The chunk may be a fully finished local trace chunk, or only a portion of the local trace chunk in the case of
// partial flushing.
//
// It's exported for supporting `mocktracer`.
type chunk struct {
	spans          []*Span
	willSend       bool // willSend indicates whether the trace will be sent to the agent.
	spansToRelease []*Span
	filterRejected bool
}

func (c *chunk) releasableSpans() []*Span {
	if c.spansToRelease != nil {
		return c.spansToRelease
	}
	return c.spans
}

// clear drops references to spans held by this chunk and its slice backing
// arrays, including trace.initialSpans when this chunk is trace.finalChunk.
func (c *chunk) clear() {
	clear(c.spans)
	clear(c.spansToRelease)
	c.spans = nil
	c.spansToRelease = nil
}

func (t *tracer) processOutChunk(trace *chunk) {
	origSpans := trace.spans
	spansToRelease := trace.releasableSpans()
	if trace.filterRejected {
		releaseSpans(t.config.internalConfig.SpanPoolEnabled(), spansToRelease)
		clear(origSpans)
		trace.clear()
		return
	}
	t.sampleChunk(trace)
	if len(trace.spans) > 0 {
		t.traceWriter.add(trace.spans)
	}
	releaseSpans(t.config.internalConfig.SpanPoolEnabled(), spansToRelease)
	clear(origSpans)
	trace.clear()
}

// sampleChunk applies single-span sampling to the provided trace.
func (t *tracer) sampleChunk(c *chunk) {
	if len(c.spans) > 0 {
		if p, ok := c.spans[0].context.SamplingPriority(); ok && p > 0 {
			// The trace is kept, no need to run single span sampling rules.
			return
		}
	}
	var kept []*Span
	if t.rulesSampling.HasSpanRules() {
		// Apply sampling rules to individual spans in the trace.
		for _, span := range c.spans {
			if t.rulesSampling.SampleSpan(span) {
				kept = append(kept, span)
			}
		}
		if len(kept) > 0 && len(kept) < len(c.spans) {
			// Some spans in the trace were kept, so a partial trace will be sent.
			tracerstats.Signal(tracerstats.PartialTraces, 1)
		}
	}
	tracerstats.Signal(tracerstats.DroppedP0Spans, uint32(len(c.spans)-len(kept)))
	if !c.willSend {
		if len(kept) == 0 {
			tracerstats.Signal(tracerstats.DroppedP0Traces, 1)
		}
		c.spans = kept
	}
}

func (t *tracer) pushChunk(trace *chunk) {
	tracerstats.Signal(tracerstats.SpansFinished, uint32(len(trace.spans)))
	select {
	case <-t.stop:
		trace.clear()
		return
	default:
	}
	select {
	case t.out <- trace:
	default:
		log.Debug("payload queue full, trace dropped %d spans", len(trace.spans))
		atomic.AddUint32(&t.totalTracesDropped, 1)
		if !trace.filterRejected {
			// Filter-rejected chunks are already accounted for as reason:trace_filter
			// in emitFilterDrop; counting them again here would double-count the drop.
			t.statsd.Count("datadog.tracer.traces_dropped", 1, []string{"reason:queue_full"}, 1)
			t.statsd.Count("datadog.tracer.spans_dropped", int64(len(trace.spans)), []string{"reason:queue_full"}, 1)
		}
		// Do NOT call releaseSpans here: pushChunk is called from within
		// finish() while s.mu is held. clear() acquires s.mu to serialize
		// after finish(), so calling it here deadlocks the same goroutine.
		// Dropped spans are GC'd instead.
		trace.clear()
	}
	select {
	case <-t.logDroppedTraces.C:
		if t := atomic.SwapUint32(&t.totalTracesDropped, 0); t > 0 {
			log.Error("%d traces dropped through payload queue", t) //errtrack:ignore expected queue capacity already reported as a count
		}
	default:
	}
}

// parseStartSpanOptions runs StartSpanOption closures against a StartSpanConfig.
// Kept out of line from spanStartWithContext so the zero-options path does not
// heap-allocate a StartSpanConfig.
//
//go:noinline
func parseStartSpanOptions(options []StartSpanOption) StartSpanConfig {
	var opts StartSpanConfig
	// A caller passing N options is our best cheap signal for how many
	// Tag-family options it might include; Tag uses this to size Tags on
	// its first write instead of starting unsized and rehashing once the
	// tag count grows past a small map's initial capacity.
	opts.tagsHint = len(options)
	for _, fn := range options {
		if fn == nil {
			continue
		}
		fn(&opts)
	}
	return opts
}

// +checklocksignore — Initialization time, span not yet shared.
// It returns the started span, whether the span is the root of its trace, and
// the service name of the parent span ("" when there is no parent).
func spanStart(operationName string, sharedAttrs *traceinternal.SpanAttributes, poolEnabled bool, options ...StartSpanOption) (*Span, bool, string) {
	return spanStartWithContext(operationName, sharedAttrs, poolEnabled, nil, nil, false, options...)
}

// +checklocksignore — Initialization time, span not yet shared.
func spanStartWithContext(operationName string, sharedAttrs *traceinternal.SpanAttributes, poolEnabled bool, ctx gocontext.Context, ctxParent *SpanContext, overrideParent bool, options ...StartSpanOption) (*Span, bool, string) {
	var (
		startTime    int64
		hasStartTime bool
		context      *SpanContext
		pprofContext = ctx
		id           uint64
		tags         map[string]any
		spanLinks    []SpanLink
	)
	if len(options) > 0 {
		opts := parseStartSpanOptions(options)
		if !opts.StartTime.IsZero() {
			startTime = opts.StartTime.UnixNano()
			hasStartTime = true
		}
		context = opts.Parent
		if opts.Context != nil && pprofContext == nil {
			pprofContext = opts.Context
		}
		id = opts.SpanID
		tags = opts.Tags
		spanLinks = opts.SpanLinks
	}
	if overrideParent {
		context = ctxParent
	} else if ctxParent != nil && context == nil {
		context = ctxParent
	}
	if !hasStartTime {
		startTime = now()
	}

	var (
		parentService       string
		parentServiceSource string
	)

	if context != nil {
		// Batch read service and pprofContext from parent span under single lock
		// to minimize lock contention on the parent span during child creation.
		spanSnapshot := context.getSpanSnapshot()
		parentService = spanSnapshot.service
		parentServiceSource = spanSnapshot.serviceSource

		// Inherit the context.Context from parent span if it was propagated
		// using ChildOf() rather than StartSpanFromContext(), see
		// applyPPROFLabels() below.
		if pprofContext == nil {
			pprofContext = spanSnapshot.pprofCtx
		}
	}
	if pprofContext == nil {
		// For root span's without context, there is no pprofContext, but we need
		// one to avoid a panic() in pprof.WithLabels(). Using context.Background()
		// is not ideal here, as it will cause us to remove all labels from the
		// goroutine when the span finishes. However, the alternatives of not
		// applying labels for such spans or to leave the endpoint/hotspot labels
		// on the goroutine after it finishes are even less appealing. We'll have
		// to properly document this for users.
		pprofContext = gocontext.Background()
	}
	if id == 0 {
		id = generateSpanID(startTime)
	}
	needsNewTrace := context == nil || context.baggageOnly || context.trace == nil // +checklocksignore - Read-only after init.
	span, preCtx, preTrace := acquireSpanWithContext(poolEnabled, needsNewTrace)
	span.name = operationName
	span.service = parentService // inherit from parent if available
	span.serviceSource = parentServiceSource
	span.resource = operationName
	span.spanID = id
	span.traceID = id
	span.start = startTime
	span.integration = "manual"
	span.meta.SwapSharedAttrs(sharedAttrs) // COW: shared until a per-span field is set
	metaHint := len(tags)
	if needsNewTrace && metaHint > 0 {
		// Root spans also receive trace-level tags on finish (_dd.p.dm, _dd.p.tid,
		// _dd.sdk.otlp_export, git metadata), so include them in the map sizing hint
		// to avoid allocating a small map and immediately rehashing it.
		metaHint += 4
	}
	span.meta.ReserveIfLargeEnough(metaHint)

	if len(spanLinks) > 0 {
		span.spanLinks = append(span.spanLinks, spanLinks...)
	}

	if context != nil && !context.baggageOnly { // +checklocksignore - Read-only after init.
		// this is a child span
		span.traceID = context.traceID.Lower()
		span.parentID = context.spanID
		if p, ok := context.SamplingPriority(); ok {
			span.setMetricInit(keySamplingPriority, float64(p))
		}
		if (context.trace == nil || context.trace.root == nil) && context.origin != "" { // +checklocksignore - Read-only after init.
			// mark origin
			span.setMetaInit(keyOrigin, context.origin) // +checklocksignore - Read-only after init.
		}
		if context.reparentID != "" {
			span.setMetaInit(keyReparentID, context.reparentID)
		}

	}
	// Must evaluate isRootSpan before newSpanContext: newSpanContext sets
	// context.trace.root = span, making the nil check unreliable afterward.
	isRootSpan := context == nil || context.trace == nil || context.trace.root == nil
	span.context = initSpanContext(preCtx, preTrace, span, context)
	if isRootSpan && context != nil && illmobs.Enabled() {
		activateInboundLLMObsContext(span.context)
	}
	if pprofContext != nil {
		setLLMObsPropagatingTags(pprofContext, span.context)
	}
	if sharedAttrs == nil {
		span.setMetaInit("language", "go")
	}
	pprofContext, span.taskEnd = startExecutionTracerTask(pprofContext, span)
	span.pprofCtxRestore = pprofContext
	// setTags takes s.mu internally. Tags may override the service name
	// (ServiceName option), so the span service must not be compared with the
	// parent service until every mutation has been applied.
	span.setTags(tags)
	// The span snapshot is populated by tracer.StartSpan once all
	// env/version/service-mapping mutations have been applied, so we
	// don't take the SpanContext lock here. setSpanSnapshotMeta calls
	// triggered by promoted SetTag keys still keep targeted fields in
	// sync until then.
	if isRootSpan {
		traceprof.SetProfilerRootTags(span)
		// The root span of the trace is always a local root (top-level) span.
		markTopLevel(span)
	}
	// The child top-level decision is deferred to StartSpan: the service name
	// may still change there (default service, global tags, service mapping),
	// and the span is a local root span only if its final service differs from
	// its parent's. See https://github.com/DataDog/dd-trace-go/issues/5487.
	return span, isRootSpan, parentService
}

// markTopLevel marks the span as a local root (top-level) span. It sets
// _dd.top_level and removes the redundant _dd.measured tag, because every
// top-level span is measured.
// +checklocksignore — Initialization time, span not yet shared.
func markTopLevel(s *Span) {
	s.setMetricInit(keyTopLevel, 1)
	// all top level spans are measured. So the measured tag is redundant.
	delete(s.metrics, keyMeasured)
}

// markChildTopLevel marks a child span as top-level when its service differs
// from its parent's service. StartSpan runs this decision after applying every
// service mutation (default service, global tags, service mapping). The mock
// tracer applies none of them, so it linknames this function to run the same
// decision on the services from the span options alone.
// +checklocksignore — Initialization time, span not yet shared.
func markChildTopLevel(s *Span, isRootSpan bool, parentService string) {
	if !isRootSpan && parentService != s.service {
		markTopLevel(s)
	}
}

// StartSpan creates, starts, and returns a new Span with the given `operationName`.
func (t *tracer) StartSpan(operationName string, options ...StartSpanOption) *Span {
	return t.startSpan(operationName, "", options...)
}

// +checklocksignore — Initialization time, span not yet returned to caller.
func (t *tracer) startSpan(operationName, ciVisibilityTracerType string, options ...StartSpanOption) *Span {
	return t.startSpanWithContext(operationName, ciVisibilityTracerType, nil, nil, false, options...)
}

// +checklocksignore — Initialization time, span not yet returned to caller.
func (t *tracer) startSpanWithContext(operationName, ciVisibilityTracerType string, ctx gocontext.Context, ctxParent *SpanContext, overrideParent bool, options ...StartSpanOption) *Span {
	if !t.config.internalConfig.TracingEnabled() {
		return nil
	}
	// Snapshot all internal config fields needed below under a single RLock to avoid
	// reader-counter contention on Config.mu when many goroutines call StartSpan.
	cSnap := t.config.internalConfig.SpanStartSnapshot()
	span, isRootSpan, parentService := spanStartWithContext(operationName, &t.sharedAttrs, cSnap.SpanPoolEnabled, ctx, ctxParent, overrideParent, options...)
	if ciVisibilityTracerType != "" {
		setCIVisibilityTracerType(span, ciVisibilityTracerType)
	}

	if span.service == "" {
		span.service = cSnap.ServiceName
	}

	// For non-universal version, promote main-service spans to the version-inclusive
	// shared attrs before applying any tags. This makes the subsequent version write
	// (from config or global tags) a COW no-op instead of triggering a Clone.
	if !cSnap.UniversalVersion && span.service == cSnap.ServiceName {
		span.meta.ReplaceSharedAttrs(&t.sharedAttrs, &t.sharedAttrsForMainSvc)
	}

	span.noDebugStack = !cSnap.DebugStack
	if cSnap.Hostname != "" && cSnap.ReportHostname {
		span.setMetaInit(keyHostname, cSnap.Hostname)
	}
	span.supportsEvents = t.config.agent.load().spanEventsAvailable || t.otlpExportMode

	// add global tags (fast-path when GlobalTags only carries the process
	// runtime-id already set on the span).
	if len(cSnap.GlobalTags) == 1 {
		if rid, ok := cSnap.GlobalTags[ext.RuntimeID].(string); ok {
			if cur, has := span.meta.RuntimeID(); !has || cur != rid {
				span.setTags(cSnap.GlobalTags)
			}
		} else {
			span.setTags(cSnap.GlobalTags)
		}
	} else {
		span.setTags(cSnap.GlobalTags)
	}

	if newSvc, ok := t.config.internalConfig.ServiceMapping(span.service); ok {
		span.service = newSvc
		span.serviceSource = ext.ServiceSourceMapping
	}

	if cSnap.Version != "" {
		if cSnap.UniversalVersion || span.service == cSnap.ServiceName {
			delete(span.metrics, ext.Version)
			span.meta.Set(ext.Version, cSnap.Version)
		}
	}
	if cSnap.Env != "" {
		delete(span.metrics, ext.Environment)
		span.meta.Set(ext.Environment, cSnap.Env)
	}
	// Publish the resolved service to the context snapshot before the sampler
	// runs. A custom Sampler may synchronously start a child span that reads
	// this span's snapshot in spanStart; without this write the child would
	// still see the empty, pre-default service of its parent and falsely
	// compare services. The full snapshot is synced again at the end of
	// StartSpan, after the pprof labels have been applied.
	span.context.setSpanSnapshotService(span.service, span.serviceSource)
	// Every service mutation (default service, service tags, global tags,
	// service mapping) has been applied above, so the span service can now be
	// compared with its parent's: a child span that ends up in a different
	// service is the local root span (service entry point) of that service.
	// See https://github.com/DataDog/dd-trace-go/issues/5487.
	markChildTopLevel(span, isRootSpan, parentService)
	// Apply the pprof labels before t.sample: a custom Sampler receives the span
	// and may publish it to another goroutine, after which writing span fields
	// here would race with that goroutine (e.g. SetTag or Finish).
	t.applyPPROFLabels(span.pprofCtxRestore, span, cSnap)
	if _, ok := span.context.SamplingPriority(); !ok {
		// if not already sampled or a brand new trace, sample it
		t.sample(span)
	}
	if log.DebugEnabled() {
		// avoid allocating the ...interface{} argument if debug logging is disabled
		log.Debug("Started Span: %v, Operation: %s, Resource: %s, Tags: %v, %v", //nolint:gocritic // Debug logging needs full span representation
			span, span.name, span.resource, &span.meta, span.metrics)
	}
	if cSnap.DebugAbandonedSpans {
		select {
		case t.abandonedSpansDebugger.In <- newAbandonedSpanCandidate(span, false):
			// ok
		default:
			log.Error("Abandoned spans channel full, disregarding span.") //errtrack:ignore per-span queue capacity limit
		}
	}
	if span.metrics[keyTopLevel] == 1 {
		// The span is the local root span.
		span.setMetricInit(keySpanAttributeSchemaVersion, float64(t.config.internalConfig.SpanAttributeSchemaVersion()))
	}
	span.setMetricInit(ext.Pid, float64(t.pid))
	t.spansStarted.Inc(span.integration)
	// Re-sync the span snapshot after all tracer-level config (env, version,
	// service mapping, pprof labels) has been applied. spanStart sets the span
	// snapshot earlier, but tracer.StartSpan may overwrite span fields after that
	// re-sync.
	span.context.setSpanSnapshot(span.spanSnapshot())

	return span
}

// applyPPROFLabels applies pprof labels for the profiler's code hotspots and
// endpoint filtering features, and the trace correlation label for AppSec.
// When span finishes, any pprof labels found in ctx are restored. Additionally,
// this func informs the profiler how many times each endpoint is called.
// +checklocksignore — Initialization time, called from StartSpan before the span
// is handed to the sampler, so it is not yet shared with other goroutines.
func (t *tracer) applyPPROFLabels(ctx gocontext.Context, span *Span, snap internalconfig.SpanStartSnapshot) {
	// The "trace id" pprof label is AppSec-only. Profiling features retain their
	// own labels without adding trace correlation cardinality.
	appsecCorrelation := appsec.Enabled()
	if !snap.ProfilerHotspotsEnabled && !snap.ProfilerEndpoints && !appsecCorrelation {
		// No feature needs pprof labels; nothing to restore when the span finishes.
		span.pprofCtxRestore = nil
		return
	}
	// Important: The label keys are ordered alphabetically to take advantage of
	// an upstream optimization that landed in go1.24.  This results in ~10%
	// better performance on BenchmarkStartSpan. See
	// https://go-review.googlesource.com/c/go/+/574516 for more information.
	labels := make([]string, 0, 3*2)
	if snap.ProfilerHotspotsEnabled {
		labels = append(labels, traceprof.SpanID, strconv.FormatUint(span.spanID, 10))
	}
	if root := span.Root(); snap.ProfilerEndpoints && root != nil {
		resource, piiSafe := root.getResourceWithPIISafe()
		if piiSafe {
			labels = append(labels, traceprof.TraceEndpoint, resource)
			if span == root {
				// Inform the profiler of endpoint hits. This is used for the unit of
				// work feature. We can't use APM stats for this since the stats don't
				// have enough cardinality (e.g. runtime-id tags are missing).
				traceprof.GlobalEndpointCounter().Inc(resource)
			}
		}
	}
	if appsecCorrelation {
		// newSpanContext already finalized the hex cache, so this is a pure read.
		labels = append(labels, traceprof.TraceID, span.context.traceID.HexEncoded())
	}
	if len(labels) == 0 {
		// Every enabled feature declined to label this span, so there is nothing
		// to restore when it finishes.
		span.pprofCtxRestore = nil
		return
	}
	pprofActive := pprof.WithLabels(ctx, pprof.Labels(labels...))
	span.pprofCtxRestore = ctx
	span.pprofCtxActive = pprofActive
	pprof.SetGoroutineLabels(pprofActive)
}

// hasEndpointLabel reports whether ctx already carries the profiler's endpoint
// label, i.e. whether endpoint profiling labelled the span when it started.
func hasEndpointLabel(ctx gocontext.Context) bool {
	_, ok := pprof.Label(ctx, traceprof.TraceEndpoint)
	return ok
}

// spanResourcePIISafe returns true if s.resource can be considered to not
// include PII with reasonable confidence. E.g. SQL queries may contain PII,
// but http, rpc or custom (s.spanType == "") span resource names generally do not.
// Callers must ensure s.spanType is not being concurrently written (either by
// holding the span lock or during span initialization).
// +checklocksignore — Reads spanType, expected immutable after initialization.
func spanResourcePIISafe(s *Span) bool {
	return s.spanType == ext.SpanTypeWeb || s.spanType == ext.AppTypeRPC || s.spanType == ""
}

// getResourceWithPIISafe returns the span's resource and whether it's PII-safe
// under a single read lock. This avoids a TOCTOU race on the span type field
// when the span may be concurrently recycled by the pool.
func (s *Span) getResourceWithPIISafe() (resource string, safe bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.resource, spanResourcePIISafe(s)
}

// Stop stops the tracer.
func (t *tracer) Stop() {
	t.stopOnce.Do(func() {
		close(t.stop)
		t.statsd.Incr("datadog.tracer.stopped", nil, 1)
	})
	t.abandonedSpansDebugger.Stop()
	t.stats.Stop()
	t.wg.Wait()
	t.traceWriter.stop()
	if t.runtimeMetrics != nil {
		t.runtimeMetrics.Stop()
	}
	if otelmetricsinstall.ShutdownHook != nil {
		ctx, cancel := gocontext.WithTimeout(gocontext.Background(), 5*time.Second)
		defer cancel()
		if err := otelmetricsinstall.ShutdownHook(ctx); err != nil {
			log.Error("Failed to shut down OTel meter provider: %v", err.Error()) //errtrack:ignore exporter or network shutdown failure
		}
	}
	t.statsd.Close()
	if t.dataStreams != nil {
		t.dataStreams.Stop()
	}
	appsec.Stop()
	remoteconfig.Stop()
	// Flush telemetry before closing the log file so StopApp diagnostics still land.
	// Interim tracer/profiler ownership handshake for the global telemetry client;
	// to be superseded by shared client control (see TODO at newTracer, APMAPI-1771).
	t.telemetryStopOnce.Do(func() {
		client := t.telemetry
		t.telemetry = nil
		if client == nil {
			return
		}
		telemetry.ProductStopped(telemetry.NamespaceTracers)
		if telemetry.GlobalClient() != client {
			// StartApp ignored this client because another product already owns
			// the global one. Close the leftover so its ticker does not leak.
			client.Close()
			return
		}
		if traceprof.ProfilerEnabled() {
			// Profiler started after us and still shares this client. Mark the
			// tracer product stopped and flush, but leave the app running.
			// TODO: profiler.Stop() never stops telemetry, so when the profiler is
			// the last product to stop, app-stopped is never sent and the client's
			// ticker goroutine lives until process exit. Follow-up: profiler.Stop()
			// should send ProductStopped(NamespaceProfilers) and StopApp() when it
			// owns the global client.
			client.Flush()
			return
		}
		telemetry.StopApp()
	})
	// StartApp sends the app-started payload from a background goroutine. An
	// in-flight flush can park its keep-alive connection in the idle pool after
	// CloseIdleConnections runs, so wait for the flush first.
	telemetry.WaitForStartAppFlush()
	// Close log file last to account for any logs from the above calls
	if t.logFile != nil {
		t.logFile.Close()
	}
	t.config.httpClient.CloseIdleConnections()
}

// A propagator adapter may forward only TextMapWriter.Set. Associate the
// actual Datadog configuration with the private view for this injection
// only, without growing every SpanContext or modifying a shared trace.
var samplingConfigs sync.Map // *SpanContext -> *samplingConfig

type samplingConfig struct {
	last            atomic.Pointer[PropagatorConfig]
	writing         atomic.Pointer[PropagatorConfig]
	writingPriority atomic.Bool
	priorityProbe   func(string, int) int
	sequence        atomic.Uint64
}

// A buffering adapter can forward the configured key after the writer returns.
func (c *samplingConfig) priorityHeader() (string, bool) {
	if cfg := c.last.Load(); cfg != nil {
		return cfg.PriorityHeader, c.writingPriority.Load()
	}
	return "", false
}

func (c *samplingConfig) traceHeader() (string, uint64) {
	if cfg := c.writing.Load(); cfg != nil {
		return cfg.TraceHeader, c.sequence.Load()
	}
	return "", 0
}

// Inject uses the configured or default TextMap Propagator.
func (t *tracer) Inject(ctx *SpanContext, carrier any) error {
	if !t.config.internalConfig.TracingEnabled() {
		return nil
	}

	if t.config.tracingAsTransport {
		// in tracing as transport mode, only propagate when there is an upstream appsec event
		if ctx.trace != nil &&
			!globalinternal.VerifyTraceSourceEnabled(ctx.trace.propagatingTag(keyPropagatedTraceSource), globalinternal.ASMTraceSource) {
			return nil
		}
	}

	t.updateSampling(ctx, carrier)
	if c, ok := carrier.(interface {
		DatadogSamplingHeaders() (*int, map[string]string)
	}); ok && ctx != nil {
		// Compare decisions with the same baggage inputs. A custom
		// propagator may use them to select a sampling header. Run
		// sampling above on the real context to preserve root identity.
		previous, items := c.DatadogSamplingHeaders()
		observer, observe := carrier.(interface{ SetDatadogSamplingConfig(string, string, int) })
		if observe || previous != nil || len(items) != 0 || atomic.LoadUint32(&ctx.hasBaggage) != 0 {
			view := &SpanContext{
				traceID: ctx.traceID, spanID: ctx.spanID, trace: ctx.trace, samplingOnly: true,
				origin:   ctx.origin, // +checklocksignore - Read-only after init.
				isRemote: ctx.isRemote, reparentID: ctx.reparentID, updated: true,
			}
			for k, v := range items {
				view.setBaggageItem(k, v)
			}
			if previous != nil {
				view.trace = newTrace()
				view.setSamplingPriority(*previous, samplernames.Unknown)
			}
			if observe {
				var config samplingConfig
				// Let the snapshot distinguish a delegated trace write from
				// a parent or correlation mirror, even through writer adapters.
				if snapshot, ok := carrier.(interface{ ObserveDatadogTraceWrites(func() (string, uint64)) }); ok {
					snapshot.ObserveDatadogTraceWrites(config.traceHeader)
				}
				// Observe the wire key after any adapter renaming or filtering.
				if snapshot, ok := carrier.(interface{ ObserveDatadogPriorityWrites(func() (string, bool)) }); ok {
					snapshot.ObserveDatadogPriorityWrites(config.priorityHeader)
				}
				// Only a private sampling replay can isolate the Datadog
				// field from decisions written independently by an adapter.
				if previous != nil {
					if probe, ok := carrier.(interface{ DatadogPriorityProbe(string, int) int }); ok {
						config.priorityProbe = probe.DatadogPriorityProbe
					}
				}
				samplingConfigs.Store(view, &config)
				defer samplingConfigs.Delete(view)
				err := t.config.propagator.Inject(view, carrier)
				if cfg := config.last.Load(); cfg != nil {
					observer.SetDatadogSamplingConfig(cfg.TraceHeader, cfg.ParentHeader, cfg.MaxTagsHeaderLen)
				}
				return err
			}
			ctx = view
		}
	}
	return t.config.propagator.Inject(ctx, carrier)
}

// updateSampling runs trace sampling rules on the context, since properties like resource / tags
// could change and impact the result of sampling. This must be done once before context is propagated.
func (t *tracer) updateSampling(ctx *SpanContext, carrier any) {
	if ctx == nil {
		return
	}
	// without this check some mock spans tests fail
	if t.rulesSampling == nil || ctx.trace == nil || ctx.trace.root == nil {
		return
	}
	// want to avoid locking the entire trace from a span for long.
	// if SampleTrace successfully samples the trace,
	// it will lock the span and the trace mutexes in span.setSamplingPriorityLocked
	// and trace.setSamplingPriority respectively, so we can't rely on those mutexes.
	_, staging := carrier.(interface{ DatadogStagedHeaders() })
	_, finalizing := carrier.(interface{ DatadogFinalizeHeaders() })
	root := ctx.trace.root.Context() == ctx
	locked, staged := ctx.trace.samplingLockedForInjection(staging && root, finalizing && root)
	if locked {
		// trace sampling decision already taken and locked, no re-sampling shall occur
		return
	}

	if ctx.trace.forcedKeep() {
		return
	}
	// Even if the new tags invalidate the staged rule without matching
	// another, the decision sent to the peer must survive span finish.
	if t.rulesSampling.traces.sampleRules(ctx.trace.root, staged || (staging && root)) || staged {
		ctx.trace.mu.Lock()
		if staging && root {
			ctx.trace.staged = true
		} else {
			ctx.trace.locked = true
		}
		ctx.trace.mu.Unlock()
	}
}

// Extract uses the configured or default TextMap Propagator.
func (t *tracer) Extract(carrier any) (*SpanContext, error) {
	if !t.config.internalConfig.TracingEnabled() {
		return nil, nil
	}
	ctx, err := t.config.propagator.Extract(carrier)
	if t.config.tracingAsTransport && ctx != nil {
		// in tracing as transport mode, reset upstream sampling decision to make sure we keep 1 trace/minute
		if ctx.trace != nil &&
			!globalinternal.VerifyTraceSourceEnabled(ctx.trace.propagatingTag(keyPropagatedTraceSource), globalinternal.ASMTraceSource) {
			ctx.trace.priority.Store(nil) // +checklocksignore - Initialization time, freshly extracted trace not yet shared.
		}
	}
	if ctx != nil && ctx.trace != nil {
		if _, ok := ctx.trace.samplingPriority(); ok {
			// ensure that the trace isn't resampled
			ctx.trace.setLocked(true)
		}
	}
	return ctx, err
}

func (t *tracer) TracerConf() TracerConf {
	pfEnabled, pfMin := t.config.internalConfig.PartialFlushEnabled()
	// canDropP0s is a pure alias of canComputeStats (see its doc comment);
	// compute once so both fields, and both agent.load() calls the two
	// methods would otherwise make, collapse into one.
	canComputeStats := t.config.canComputeStats()
	return TracerConf{
		CanComputeStats:        canComputeStats,
		CanDropP0s:             canComputeStats,
		DebugAbandonedSpans:    t.config.internalConfig.DebugAbandonedSpans(),
		Disabled:               !t.config.internalConfig.TracingEnabled(),
		PartialFlush:           pfEnabled,
		PartialFlushMinSpans:   pfMin,
		PeerServiceDefaults:    t.config.internalConfig.PeerServiceDefaultsEnabled(),
		PeerServiceMappings:    t.config.internalConfig.PeerServiceMappings(),
		EnvTag:                 t.config.internalConfig.Env(),
		VersionTag:             t.config.internalConfig.Version(),
		ServiceTag:             t.config.internalConfig.ServiceName(),
		TracingAsTransport:     t.config.tracingAsTransport,
		isLambdaFunction:       t.config.internalConfig.IsLambdaFunction(),
		OTLPSpanMetricsEnabled: t.config.internalConfig.OTLPSpanMetricsEnabled(),
	}
}

// +checklocks:span.mu
// +checklocks:trace.mu
func (t *tracer) computeSpanStats(trace *trace, span *Span) {
	agentFeatures := t.config.agent.load()
	span.statSpan = nil
	// A capable agent and OTLP span metrics are independent paths to stats
	// computation: don't let the agent-capability check gate out OTLP-only mode.
	if !t.config.internalConfig.TracingEnabled() ||
		(!t.config.internalConfig.OTLPSpanMetricsEnabled() && !t.config.canComputeStatsWithAgent(agentFeatures)) {
		if span == trace.root {
			trace.filterReject = false
		}
		return
	}
	span.statSpan, _ = t.stats.newTracerStatSpan(span, t.obfuscator)
	if span == trace.root {
		trace.filterReject = agentFeatures.traceFilters != nil && agentFeatures.traceFilters.reject(span)
	}
}

// +checklocks:span.mu
func (t *tracer) computeOversizedSpanStats(span *Span) {
	agentFeatures := t.config.agent.load()
	span.statSpan = nil
	// A capable agent and OTLP span metrics are independent paths to stats
	// computation: don't let the agent-capability check gate out OTLP-only mode.
	if !t.config.internalConfig.TracingEnabled() ||
		(!t.config.internalConfig.OTLPSpanMetricsEnabled() && !t.config.canComputeStatsWithAgent(agentFeatures)) {
		return
	}
	// The oversized-trace path sends the stat span immediately and never
	// assembles a chunk, so there is no need to retain it on the span.
	statSpan, _ := t.stats.newTracerStatSpan(span, t.obfuscator)
	if statSpan != nil {
		t.stats.trySendSpan(statSpan)
	}
}

func (t *tracer) submitAbandonedSpan(s *Span, finished bool) {
	select {
	case t.abandonedSpansDebugger.In <- newAbandonedSpanCandidate(s, finished):
		// ok
	default:
		log.Error("Abandoned spans channel full, disregarding span.") //errtrack:ignore per-span queue capacity limit
	}
}

// +checklocksignore — Post-finish: reads finished spans' statSpan during chunk assembly.
func (t *tracer) submitChunk(c *chunk) {
	if c.filterRejected {
		t.emitFilterDrop(len(c.spans))
	} else {
		var first *tracerStatSpan
		var stats []*tracerStatSpan
		for _, span := range c.spans {
			if span == nil || span.statSpan == nil {
				continue
			}
			ss := span.statSpan
			if first == nil {
				first = ss
			} else {
				if stats == nil {
					stats = make([]*tracerStatSpan, 0, len(c.spans))
					stats = append(stats, first)
				}
				stats = append(stats, ss)
			}
		}
		if stats != nil {
			t.stats.trySendSpans(stats)
		} else if first != nil {
			first.single[0] = first
			t.stats.trySendSpans(first.single[:])
		}
	}
	t.pushChunk(c)
}

func (t *tracer) emitFilterDrop(spans int) {
	t.statsd.Count("datadog.tracer.traces_dropped", 1, []string{"reason:trace_filter"}, 1)
	t.statsd.Count("datadog.tracer.spans_dropped", int64(spans), []string{"reason:trace_filter"}, 1)
	telemetry.Count(telemetry.NamespaceTracers, "trace_filter.traces_dropped", []string{"reason:trace_filter"}).Submit(1)
	telemetry.Count(telemetry.NamespaceTracers, "trace_filter.spans_dropped", []string{"reason:trace_filter"}).Submit(float64(spans))
}

// sampleRateMetricKey is the metric key holding the applied sample rate. Has to be the same as the Agent.
const sampleRateMetricKey = "_sample_rate"

// Sample samples a span with the internal sampler.
func (t *tracer) sample(span *Span) {
	if _, ok := span.context.SamplingPriority(); ok {
		// sampling decision was already made
		return
	}
	sampler := t.config.sampler
	if !sampler.Sample(span) {
		span.context.trace.drop()
		span.context.trace.setSamplingPriority(ext.PriorityAutoReject, samplernames.RuleRate)
		return
	}
	if sampler.Rate() < 1 {
		span.setMetric(sampleRateMetricKey, sampler.Rate())
	}
	if t.rulesSampling.SampleTrace(span) {
		return
	}
	if t.rulesSampling.SampleTraceGlobalRate(span) {
		return
	}
	t.defaultSampler.apply(span)
}

// +checklocksignore — Initialization time, called from spanStart before span is shared.
func startExecutionTracerTask(ctx gocontext.Context, span *Span) (gocontext.Context, func()) {
	if !rt.IsEnabled() {
		return ctx, func() {}
	}
	span.goExecTraced = true
	// Task name is the resource (operationName) of the span, e.g.
	// "POST /foo/bar" (http) or "/foo/pkg.Method" (grpc).
	taskName := span.resource
	// If the resource could contain PII (e.g. SQL query that's not using bind
	// arguments), play it safe and just use the span type as the taskName,
	// e.g. "sql".
	if !spanResourcePIISafe(span) {
		taskName = span.spanType
	}
	// The task name is an arbitrary string from the user. If it's too
	// large, like a big SQL query, the execution tracer can crash when we
	// create the task. Cap it at an arbirary length.  For "normal" task
	// names this should be plenty that we can still have the task names for
	// debugging.
	taskName = taskName[:min(128, len(taskName))]
	end := noopTaskEnd
	if !globalinternal.IsExecutionTraced(ctx) {
		var task *rt.Task
		ctx, task = rt.NewTask(ctx, taskName)
		end = task.End
	} else {
		// We only want to skip task creation for this particular span,
		// not necessarily for child spans which can come from different
		// integrations. So update this context to be "not" execution
		// traced so that derived contexts used by child spans don't get
		// skipped.
		ctx, end = globalinternal.ScopedExecutionNotTraced(ctx)
	}
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], span.spanID)
	// TODO: can we make string(b[:]) not allocate? e.g. with unsafe
	// shenanigans? rt.Log won't retain the message string, though perhaps
	// we can't assume that will always be the case.
	rt.Log(ctx, "datadog.uint64_span_id", string(b[:]))
	return ctx, end
}

func noopTaskEnd() {}
