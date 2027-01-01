// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025 Datadog, Inc.

package config

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"net"
	"net/url"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/DataDog/dd-trace-go/v2/internal"
	"github.com/DataDog/dd-trace-go/v2/internal/civisibility/constants"
	configtelemetry "github.com/DataDog/dd-trace-go/v2/internal/config/configtelemetry"
	"github.com/DataDog/dd-trace-go/v2/internal/config/provider"
	"github.com/DataDog/dd-trace-go/v2/internal/env"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
	"github.com/DataDog/dd-trace-go/v2/internal/samplingrules"
	"github.com/DataDog/dd-trace-go/v2/internal/telemetry"
	telemetrylog "github.com/DataDog/dd-trace-go/v2/internal/telemetry/log"
	"github.com/DataDog/dd-trace-go/v2/internal/traceprof"
)

var (
	useFreshConfig bool
	instance       *Config
	// mu protects instance and useFreshConfig
	mu sync.Mutex
)

// Origin represents where a configuration value came from.
// Re-exported so callers don't need to import internal/telemetry.
type Origin = telemetry.Origin

// Re-exported origin constants for common configuration sources
const (
	OriginCode       = telemetry.OriginCode
	OriginCalculated = telemetry.OriginCalculated
	OriginDefault    = telemetry.OriginDefault
)

// Product identifies which product is setting a config value via programmatic API.
type Product string

const (
	ProductTracer   Product = "tracer"
	ProductProfiler Product = "profiler"
	ProductAppsec   Product = "appsec"
	ProductLLMObs   Product = "llmobs"
)

// programmaticOverride records which product claimed a field via programmatic API.
type programmaticOverride struct {
	product Product
	value   any
}

// Config represents global configuration properties.
// Config instances should be obtained via Get() which always returns a non-nil value.
// Methods on Config assume a non-nil receiver and will panic if called on nil.
// Hot paths that read many fields within a single function should use a snapshot (see snapshots.go) to
// avoid per-field RLock contention on the reader counter.
type Config struct {
	mu sync.RWMutex

	// overrides tracks which product claimed each field via programmatic API (OriginCode).
	// Used by checkOverrideConflict to enforce the cross-product gate.
	overrides map[string]programmaticOverride

	// Config fields are protected by the mutex.
	agentURL *url.URL
	// agentHost is DD_AGENT_HOST, which the OTLP logs exporter falls back to
	// when agentURL has no host.
	agentHost string
	// dogstatsdAddr is the address to connect for sending metrics to the
	// Datadog Agent. If not set, it defaults to "localhost:8125" or to the
	// combination of the environment variables DD_AGENT_HOST and DD_DOGSTATSD_PORT.
	dogstatsdAddr *url.URL
	// dogstatsdAddrExplicit is true when the user explicitly configured the DogStatsD
	// address (via DD_DOGSTATSD_PORT or DD_DOGSTATSD_URL), so agent-reported ports must not overwrite it.
	dogstatsdAddrExplicit bool
	debug                 bool
	// logLevel is the diagnostics threshold selected by OTEL_LOG_LEVEL when debug
	// mode is off. It defaults to info.
	logLevel log.Level
	// logStartup, when true, causes various startup info to be written when the tracer starts.
	logStartup bool
	// serviceName specifies the name of this application.
	serviceName string
	version     string
	// universalVersion, when true, applies the configured version tag to every span
	// regardless of service. When false, only spans whose service matches the
	// configured service get the version tag.
	universalVersion bool
	// env contains the environment that this application will run under.
	env string
	// site specifies the Datadog site to send data to
	site string
	// serviceMappings holds a set of service mappings to dynamically rename services.
	serviceMappings map[string]string
	// hostname is automatically assigned from the OS hostname, or from the DD_TRACE_SOURCE_HOSTNAME environment variable or WithHostname() option.
	hostname string
	// hostnameLookupError is the error returned by os.Hostname() if it fails
	hostnameLookupError        error
	runtimeMetrics             bool
	runtimeMetricsV2           bool
	runtimeMetricsOtel         bool
	profilerHotspots           bool
	profilerEndpoints          bool
	spanAttributeSchemaVersion int
	peerServiceDefaultsEnabled bool
	// maxTagsHeaderLen is the size cap on the x-datadog-tags header value
	maxTagsHeaderLen    int
	peerServiceMappings map[string]string
	// debugAbandonedSpans controls if the tracer should log when old, open spans are found
	debugAbandonedSpans bool
	// spanTimeout represents how old a span can be before it should be logged as a possible
	// misconfiguration. Unused if debugAbandonedSpans is false.
	spanTimeout          time.Duration
	partialFlushMinSpans int
	// partialFlushEnabled specifices whether the tracer should enable partial flushing. Value
	// from DD_TRACE_PARTIAL_FLUSH_ENABLED, default false.
	partialFlushEnabled bool
	// payloadQueueSize is the buffer size of the channel that queues finished trace chunks
	// waiting to be encoded and sent. When the queue is full, new traces are dropped.
	// Value from DD_TRACE_PAYLOAD_QUEUE_SIZE, default DefaultPayloadQueueSize.
	payloadQueueSize int
	// internalMetricsEnabled enables the tracer's internal metrics (statsd) client.
	// Value from DD_TRACE_INTERNAL_METRICS_ENABLED, default true.
	internalMetricsEnabled bool
	// statsComputationEnabled enables client-side stats computation (aka trace metrics).
	statsComputationEnabled bool
	traceAnalyticsEnabled   bool
	// experimentalFeaturesEnabled controls tracer features that are not generally available.
	experimentalFeaturesEnabled bool
	// statsAdditionalTags is a list of tag keys to extract from spans and use as
	// additional aggregation dimensions for client-side stats.
	// Configured via DD_TRACE_STATS_ADDITIONAL_TAGS (comma-separated).
	statsAdditionalTags []string
	// statsAdditionalTagsCardinalityLimit is the maximum number of distinct
	// additional metric tag stats entries per bucket.
	statsAdditionalTagsCardinalityLimit int
	// statsWholeKeyCardinalityLimit caps total distinct BucketsAggregationKeys per bucket.
	// Configured via DD_TRACE_STATS_CARDINALITY_LIMIT.
	statsWholeKeyCardinalityLimit int
	// statsResourceCardinalityLimit caps distinct resource values per bucket.
	// Configured via DD_TRACE_STATS_RESOURCE_CARDINALITY_LIMIT.
	statsResourceCardinalityLimit int
	// statsHTTPEndpointCardinalityLimit caps distinct http_endpoint values per bucket.
	// Configured via DD_TRACE_STATS_HTTP_ENDPOINT_CARDINALITY_LIMIT.
	statsHTTPEndpointCardinalityLimit int
	// statsPeerTagsCardinalityLimit caps distinct peer_tags combinations per bucket.
	// Configured via DD_TRACE_STATS_PEER_TAGS_CARDINALITY_LIMIT.
	statsPeerTagsCardinalityLimit int
	// statsOriginCardinalityLimit caps distinct origin values per bucket.
	// Configured via DD_TRACE_STATS_ORIGIN_CARDINALITY_LIMIT.
	statsOriginCardinalityLimit  int
	dataStreamsMonitoringEnabled bool
	dataStreamsHTTPEnabled       bool
	// dataStreamsIntakeBufferSize is the number of slots in the Data Streams
	// Monitoring processor's input ring buffer.
	dataStreamsIntakeBufferSize int
	// injectKinesis, injectEventBridge, injectSQS, injectSNS and injectSFN control whether the AWS SDK
	// integration writes the Datadog trace context into requests for that service.
	injectKinesis     bool
	injectEventBridge bool
	injectSQS         bool
	injectSNS         bool
	injectSFN         bool
	// dynamicInstrumentationEnabled controls whether the target application can
	// be modified by Dynamic Instrumentation / Live Debugger. If the value is
	// explicitly set to false (as opposed to starting as false by default), then
	// it is frozen -- it cannot be overwritten by Remote Config.
	dynamicInstrumentationEnabled *DynamicConfig[bool]
	// globalSampleRate holds the sample rate for the tracer.
	globalSampleRate *DynamicConfig[float64]
	// globalTags holds a set of tags applied to all spans.
	globalTags *DynamicConfig[map[string]any]
	// headerAsTags holds the header as tags configuration.
	headerAsTags *DynamicConfig[[]string]
	// tracingEnabled controls whether tracing is active. RC can only disable it,
	// never re-enable it once disabled by a local source.
	tracingEnabled *DynamicConfig[bool]
	// ciVisibilityEnabled controls if the tracer is loaded with CI Visibility mode. default false
	ciVisibilityEnabled    bool
	ciVisibilityAgentless  bool
	ciVisibilityNoopTracer bool
	// logDirectory is directory for tracer logs
	logDirectory string
	// traceRateLimitPerSecond specifies the rate limit per second for traces.
	traceRateLimitPerSecond float64
	// logToStdout, if true, indicates we should log all traces to the standard output
	logToStdout bool
	// isLambdaFunction, if true, indicates we are in a lambda function
	isLambdaFunction bool
	// debugStack enables the collection of debug stack traces globally. Error traces will not record a stack trace when this option is false.
	debugStack bool
	// reportHostname indicates whether hostname should be reported on spans.
	// Set to true when DD_TRACE_REPORT_HOSTNAME=true, or when hostname is explicitly configured via DD_TRACE_SOURCE_HOSTNAME or WithHostname().
	reportHostname bool
	// featureFlags specifies any enabled feature flags.
	featureFlags map[string]struct{}
	// retryInterval is the interval between agent connection retries. It has no effect if sendRetries is not set
	retryInterval time.Duration
	// logsOTelEnabled controls if the OpenTelemetry Logs SDK pipeline should be enabled
	logsOTelEnabled bool
	// otelSDKDisabled is set by OTEL_SDK_DISABLED and disables every OTel SDK signal.
	otelSDKDisabled bool
	// BatchLogRecordProcessor settings (OTEL_BLRP_*)
	blrpMaxQueueSize       int
	blrpScheduleDelay      time.Duration
	blrpExportTimeout      time.Duration
	blrpMaxExportBatchSize int
	// OTLP logs exporter settings (OTEL_EXPORTER_OTLP_LOGS_*, falling back to OTEL_EXPORTER_OTLP_*)
	otlpLogsProtocol string
	otlpLogsEndpoint string
	otlpLogsHeaders  map[string]string
	otlpLogsTimeout  time.Duration
	// otlpLogsCompression is "none" or "gzip". Only the http/json exporter reads it;
	// the upstream protobuf exporters read the environment themselves.
	otlpLogsCompression string
	// otlpLogsTLS and otlpLogsGenericTLS hold the logs-specific and the shared OTLP TLS
	// file paths. Only the http/json exporter reads them; the upstream protobuf exporters
	// read the environment themselves.
	otlpLogsTLS, otlpLogsGenericTLS OTLPTLSFiles
	// Resolved HTTP URL; empty when the exporter should use its agent fallback.
	otlpLogsHTTPURL string
	// traceProtocol is the Datadog trace protocol version the user requested
	// (TraceProtocolV04 or TraceProtocolV1). This is independent of whether the
	// trace-agent actually supports it — see RequestedTraceProtocol's doc.
	// Only meaningful when otlpExportMode is false.
	traceProtocol float64
	// traceProtocolOverridesOTLP reports whether DD_TRACE_AGENT_PROTOCOL_VERSION
	// explicitly disabled OTLP export during configuration loading.
	traceProtocolOverridesOTLP bool
	// traceProtocolOrigin is where traceProtocol came from.
	traceProtocolOrigin telemetry.Origin
	// effectiveTraceProtocolBits is the last value reported via
	// ReportEffectiveTraceProtocol, stored as float64 bits so repeated reports
	// of the same value can be deduplicated without inflating config-telemetry
	// seqIDs on every agent-info poll. Deliberately not under mu: it is written
	// from the tracer's poll goroutine and must not contend with hot-path reads
	// of unrelated fields.
	effectiveTraceProtocolBits atomic.Uint64
	// effectiveStatsComputation is the last value reported via
	// ReportEffectiveStatsComputation, as a tri-state: 0 = never reported,
	// 1 = false, 2 = true. The tri-state (rather than an atomic.Bool) makes
	// the first report fire even when the reported value is the zero value.
	// Deliberately not under mu, for the same reason as effectiveTraceProtocolBits.
	effectiveStatsComputation atomic.Uint32
	// otlpExportMode indicates traces should be exported via OTLP rather than
	// a Datadog protocol.
	otlpExportMode bool
	// otlpExportMetricsMode indicates metrics should be exported via OTLP rather than
	// a Datadog protocol.
	otlpExportMetricsMode bool
	// otlpEndpoint is the resolved OTEL_EXPORTER_OTLP_ENDPOINT base URL; always non-empty.
	otlpEndpoint string
	// otelSemanticsEnabled enables OpenTelemetry semantic conventions and
	// their required global configuration overrides. Set via DD_TRACE_OTEL_SEMANTICS_ENABLED.
	otelSemanticsEnabled bool
	// traceOTelEnabled enables the OpenTelemetry API bridge in Orchestrion builds. Set via DD_TRACE_OTEL_ENABLED.
	traceOTelEnabled bool
	// otlpTraceURL is the OTLP collector endpoint for traces.
	otlpTraceURL string
	// otlpTraceURLDerivedFromAgent reports whether otlpTraceURL should follow
	// programmatic changes to agentURL.
	otlpTraceURLDerivedFromAgent bool
	// otlpTraceHeaders holds the resolved OTLP trace headers from
	// OTEL_EXPORTER_OTLP_TRACES_HEADERS, or OTEL_EXPORTER_OTLP_HEADERS when the former is empty,
	// plus Content-Type: application/x-protobuf.
	otlpTraceHeaders map[string]string
	// otlpSpanMetricsEnabled controls OTLP span metrics export; nil disables it.
	otlpSpanMetricsEnabled *bool
	// otlpMetricsURL is the resolved OTLP metrics endpoint (e.g. http://host:4318/v1/metrics).
	otlpMetricsURL string
	// otlpMetricsHeaders holds HTTP headers for OTLP metrics export.
	otlpMetricsHeaders map[string]string
	// otlpMetricsFlushInterval is the span metrics flush cadence (default 10s).
	otlpMetricsFlushInterval time.Duration
	// otlpMetricsProtocol is the OTLP export protocol for metrics: "http/json" or "http/protobuf".
	otlpMetricsProtocol string

	// OTel runtime metrics exporter and reader settings, resolved from the environment only.
	runtimeMetricsProtocol             string
	runtimeMetricsCompression          string
	runtimeMetricsHTTPEndpoint         string
	runtimeMetricsHTTPPath             string
	runtimeMetricsGRPCEndpoint         string
	runtimeMetricsInsecure             bool
	runtimeMetricsHeaders              map[string]string
	runtimeMetricsExportInterval       time.Duration
	runtimeMetricsExportTimeout        time.Duration
	runtimeMetricsTemporality          string
	runtimeMetricsHistogramAggregation string

	// runtimeMetricsTLS and runtimeMetricsGenericTLS are the metrics-specific and the shared
	// OTLP TLS file paths. Only the http/json exporter reads them.
	runtimeMetricsTLS, runtimeMetricsGenericTLS OTLPTLSFiles

	// traceID128BitEnabled controls if trace IDs are generated as 128-bits or 64-bits.
	traceID128BitEnabled bool
	// apiKey is the Datadog API key from DD_API_KEY (used for agentless intake, LLM Obs, etc.).
	apiKey string
	// httpClientTimeout is the timeout for HTTP requests to the Datadog Agent.
	httpClientTimeout time.Duration
	// sendRetries is the number of times a trace or CI Visibility payload send is retried upon failure.
	sendRetries int
	// propagationStyleInject specifies the propagation style for injection.
	propagationStyleInject string
	// propagationStyleExtract specifies the propagation style for extraction.
	propagationStyleExtract string
	// propagationBehaviorExtract controls what happens when an incoming trace context is found.
	propagationBehaviorExtract string
	// propagationExtractFirst, when true, stops extraction after the first successful extractor.
	propagationExtractFirst bool
	// traceSamplingRules holds the RC-aware trace sampling rules (DD_TRACE_SAMPLING_RULES).
	traceSamplingRules *DynamicConfig[[]samplingrules.SamplingRule]
	// spanSamplingRules holds the single-span sampling rules (DD_SPAN_SAMPLING_RULES).
	spanSamplingRules []samplingrules.SamplingRule
	// spanSamplingRulesOrigin tracks origin separately because, unlike traceSamplingRules,
	// this field isn't a DynamicConfig (no RC support yet).
	spanSamplingRulesOrigin telemetry.Origin
	// appKey is the Datadog application key.
	appKey string
	// ciVisibilityAgentlessURL is a custom agentless endpoint for CI Visibility.
	ciVisibilityAgentlessURL string
	// experimentalFlaggingProviderEnabled enables the experimental OpenFeature RC provider.
	experimentalFlaggingProviderEnabled bool
	// experimentalFlaggingProviderEnabledSet reports whether DD_EXPERIMENTAL_FLAGGING_PROVIDER_ENABLED
	// was explicitly set, distinguishing an opted-in legacy customer from one who never set it.
	experimentalFlaggingProviderEnabledSet bool
	// featureFlagsEnabled is DD_FEATURE_FLAGS_ENABLED, the stable Feature Flagging kill switch.
	// nil means not explicitly set.
	featureFlagsEnabled *bool
	// flagEvalTelemetryOptOutEnabled is
	// DD_FEATURE_FLAGS_EVALUATION_TELEMETRY_PER_SUBJECT_OPT_OUT_ENABLED.
	flagEvalTelemetryOptOutEnabled bool
	// DD_FEATURE_FLAGS_EXPOSURES_DATADOG_LOGGING_ENABLED controls Datadog exposure
	// delivery, without disabling customer hooks, deduplication, or evaluation telemetry.
	featureFlagsExposuresDatadogLoggingEnabled bool
	// featureFlagsExperimentationOptOutMode is kept raw so the provider can
	// reject unsupported values after applying its programmatic override.
	featureFlagsExperimentationOptOutMode string
	// featureFlagsConfigurationSource is DD_FEATURE_FLAGS_CONFIGURATION_SOURCE, kept raw:
	// trimming, casing and validity are resolved by openfeature.resolveSource, which needs
	// to tell a blank value apart from an unrecognized one.
	featureFlagsConfigurationSource string
	// featureFlagsConfigurationSourceSet reports whether featureFlagsConfigurationSource was
	// explicitly configured (any origin other than the default), regardless of whether the
	// value itself is blank.
	featureFlagsConfigurationSourceSet bool
	// featureFlagsAgentlessBaseURL is DD_FEATURE_FLAGS_CONFIGURATION_SOURCE_AGENTLESS_BASE_URL.
	// SENSITIVE: may embed credentials; never log.
	featureFlagsAgentlessBaseURL string
	// featureFlagsAgentlessPollInterval is DD_FEATURE_FLAGS_CONFIGURATION_SOURCE_AGENTLESS_POLL_INTERVAL_SECONDS.
	// An out-of-range value falls back to the default instead of being clamped, so a
	// misconfigured billed-polling interval surfaces rather than quietly becoming a valid one.
	// See validateFeatureFlagsAgentlessPollInterval for the accepted range.
	featureFlagsAgentlessPollInterval time.Duration
	// featureFlagsAgentlessRequestTimeout is DD_FEATURE_FLAGS_CONFIGURATION_SOURCE_AGENTLESS_REQUEST_TIMEOUT_SECONDS.
	// Bounded from above as well as below: an unbounded value overflows once multiplied into
	// a time.Duration, and http.Client reads the resulting negative timeout as "no timeout".
	// See validateFeatureFlagsAgentlessRequestTimeout for the accepted range.
	featureFlagsAgentlessRequestTimeout time.Duration
	// flaggingProviderInitTimeout is DD_EXPERIMENTAL_FLAGGING_PROVIDER_INITIALIZATION_TIMEOUT_MS.
	flaggingProviderInitTimeout time.Duration
	// spanPoolEnabled enables the experimental span pool.
	spanPoolEnabled bool
	// llmObsEnabled controls if LLM Observability is enabled
	llmObsEnabled bool
	// llmObsMLApp is the ML App for LLM Observability
	llmObsMLApp string
	// llmObsProjectName is the project name for LLM Observability
	llmObsProjectName string
	// llmObsAgentlessEnabled controls if LLM Observability is enabled in agentless mode
	llmObsAgentlessEnabled        *bool
	llmObsPromptsCacheTTL         time.Duration
	llmObsPromptsFileCacheEnabled bool
	llmObsPromptsCacheDir         string
	llmObsPromptsTimeout          time.Duration
}

// checkProductConflict enforces the cross-product gate for programmatic API calls.
// Returns true if the caller should abort the update (a different product already
// claimed this field). No-op when product is not supplied or origin is not OriginCode.
// The product parameter is variadic for ergonomic pass-through from Set* methods;
// only the first value is used and callers should pass at most one.
// Must be called while c.mu is held.
func (c *Config) checkProductConflict(field string, origin telemetry.Origin, value any, product ...Product) bool {
	if origin != telemetry.OriginCode || len(product) == 0 {
		return false
	}
	p := product[0]
	if prev, exists := c.overrides[field]; exists && prev.product != p {
		if reflect.DeepEqual(prev.value, value) {
			return false
		}
		telemetry.Count(telemetry.NamespaceGeneral, "config.product_conflict", []string{
			"name:" + field,
			"first_product:" + string(prev.product),
			"second_product:" + string(p),
			"first_value:" + fmt.Sprint(prev.value),
			"second_value:" + fmt.Sprint(value),
		}).Submit(1)
		log.Warn("config: %s already set %s via programmatic API; ignoring %s's attempt to override it",
			prev.product, field, p) //errtrack:ignore conflicting user configuration
		return true
	}
	c.overrides[field] = programmaticOverride{product: p, value: value}
	return false
}

// loadConfig initializes and returns a new config by reading from all configured sources.
// This function is NOT thread-safe and should only be called once through Get's sync.Once.
func loadConfig() *Config {
	cfg := &Config{
		overrides: make(map[string]programmaticOverride),
	}
	p := provider.New()

	// Resolve agent URL from DD_TRACE_AGENT_URL, DD_AGENT_HOST, DD_TRACE_AGENT_PORT.
	// All three are read through the provider so telemetry is reported for each.
	agentURLStr := p.GetString("DD_TRACE_AGENT_URL", "")
	agentHost := p.GetString("DD_AGENT_HOST", "")
	agentPort := p.GetString("DD_TRACE_AGENT_PORT", "")
	cfg.agentURL = resolveAgentURL(agentURLStr, agentHost, agentPort)
	cfg.agentHost = agentHost

	dogstatsdURL := p.GetString("DD_DOGSTATSD_URL", "")
	dogstatsdHost := p.GetString("DD_DOGSTATSD_HOST", "")
	dogstatsdPort := p.GetString("DD_DOGSTATSD_PORT", "")
	if dogstatsdPort != "" || dogstatsdURL != "" {
		cfg.dogstatsdAddrExplicit = true
	}
	cfg.dogstatsdAddr = initialDogstatsdURL(dogstatsdURL, dogstatsdHost, dogstatsdPort, agentHost, DefaultSocketDSDPath)

	cfg.debug = p.GetBool("DD_TRACE_DEBUG", false)
	// OTEL_LOG_LEVEL=debug already reaches debug mode through DD_TRACE_DEBUG, which
	// keeps DD_TRACE_DEBUG precedence; only the higher levels set a threshold here.
	cfg.logLevel = log.LevelInfo
	if lvl, ok := log.ParseLevel(p.GetString("OTEL_LOG_LEVEL", "")); ok && lvl != log.LevelDebug {
		cfg.logLevel = lvl
	}
	cfg.logStartup = p.GetBool("DD_TRACE_STARTUP_LOGS", true)
	cfg.serviceName = p.GetString("DD_SERVICE", "")
	cfg.version = p.GetString("DD_VERSION", "")
	cfg.universalVersion = p.GetBool("DD_TRACE_UNIVERSAL_VERSION_ENABLED", false)
	cfg.env = p.GetString("DD_ENV", "")
	cfg.site = p.GetString("DD_SITE", "datadoghq.com")
	cfg.serviceMappings = p.GetMap("DD_SERVICE_MAPPING", nil, provider.ParseDDMap)
	cfg.runtimeMetrics = p.GetBool("DD_RUNTIME_METRICS_ENABLED", false)
	cfg.runtimeMetricsV2 = p.GetBool("DD_RUNTIME_METRICS_V2_ENABLED", true)
	cfg.otelSDKDisabled = p.GetBool("OTEL_SDK_DISABLED", false)
	cfg.runtimeMetricsOtel = resolveOTelSignalEnabled("DD_METRICS_OTEL_ENABLED", p.GetBool("DD_METRICS_OTEL_ENABLED", false), cfg.otelSDKDisabled)
	cfg.profilerHotspots = p.GetBool("DD_PROFILING_CODE_HOTSPOTS_COLLECTION_ENABLED", true)
	cfg.profilerEndpoints = p.GetBool("DD_PROFILING_ENDPOINT_COLLECTION_ENABLED", true)
	cfg.peerServiceDefaultsEnabled = p.GetBool("DD_TRACE_PEER_SERVICE_DEFAULTS_ENABLED", false)
	cfg.peerServiceMappings = p.GetMap("DD_TRACE_PEER_SERVICE_MAPPING", nil, provider.ParseDDMap)
	cfg.debugAbandonedSpans = p.GetBool("DD_TRACE_DEBUG_ABANDONED_SPANS", false)
	cfg.spanTimeout = p.GetDuration("DD_TRACE_ABANDONED_SPAN_TIMEOUT", 10*time.Minute)
	cfg.partialFlushMinSpans = p.GetIntWithValidator("DD_TRACE_PARTIAL_FLUSH_MIN_SPANS", 1000, validatePartialFlushMinSpans)
	cfg.partialFlushEnabled = p.GetBool("DD_TRACE_PARTIAL_FLUSH_ENABLED", false)
	cfg.payloadQueueSize = p.GetIntWithValidator("DD_TRACE_PAYLOAD_QUEUE_SIZE", DefaultPayloadQueueSize, validatePayloadQueueSize)
	cfg.statsComputationEnabled = p.GetBool("DD_TRACE_STATS_COMPUTATION_ENABLED", true)
	cfg.traceAnalyticsEnabled = p.GetBool("DD_TRACE_ANALYTICS_ENABLED", false)
	cfg.experimentalFeaturesEnabled = p.GetBool("DD_TRACE_EXPERIMENTAL_FEATURES_ENABLED", false)
	if v := p.GetString("DD_TRACE_STATS_ADDITIONAL_TAGS", ""); v != "" {
		var tags []string
		for t := range strings.SplitSeq(v, ",") {
			if t := strings.TrimSpace(t); t != "" {
				tags = append(tags, t)
			}
		}
		cfg.statsAdditionalTags = capAdditionalTagKeys(tags)
	}
	cfg.statsAdditionalTagsCardinalityLimit = p.GetInt("DD_TRACE_STATS_ADDITIONAL_TAGS_CARDINALITY_LIMIT", defaultStatsAdditionalTagsCardinalityLimit)
	if cfg.statsAdditionalTagsCardinalityLimit <= 0 {
		log.Warn("ignoring DD_TRACE_STATS_ADDITIONAL_TAGS_CARDINALITY_LIMIT: non-positive value %d", cfg.statsAdditionalTagsCardinalityLimit) //errtrack:ignore invalid user configuration
		cfg.statsAdditionalTagsCardinalityLimit = defaultStatsAdditionalTagsCardinalityLimit
	}
	cfg.statsWholeKeyCardinalityLimit = p.GetInt("DD_TRACE_STATS_CARDINALITY_LIMIT", defaultStatsWholeKeyCardinalityLimit)
	if cfg.statsWholeKeyCardinalityLimit <= 0 {
		log.Warn("ignoring DD_TRACE_STATS_CARDINALITY_LIMIT: non-positive value %d, using default %d", cfg.statsWholeKeyCardinalityLimit, defaultStatsWholeKeyCardinalityLimit) //errtrack:ignore invalid user configuration
		cfg.statsWholeKeyCardinalityLimit = defaultStatsWholeKeyCardinalityLimit
	}
	cfg.statsResourceCardinalityLimit = p.GetInt("DD_TRACE_STATS_RESOURCE_CARDINALITY_LIMIT", defaultStatsResourceCardinalityLimit)
	if cfg.statsResourceCardinalityLimit <= 0 {
		log.Warn("ignoring DD_TRACE_STATS_RESOURCE_CARDINALITY_LIMIT: non-positive value %d, using default %d", cfg.statsResourceCardinalityLimit, defaultStatsResourceCardinalityLimit) //errtrack:ignore invalid user configuration
		cfg.statsResourceCardinalityLimit = defaultStatsResourceCardinalityLimit
	}
	cfg.statsHTTPEndpointCardinalityLimit = p.GetInt("DD_TRACE_STATS_HTTP_ENDPOINT_CARDINALITY_LIMIT", defaultStatsHTTPEndpointCardinalityLimit)
	if cfg.statsHTTPEndpointCardinalityLimit <= 0 {
		log.Warn("ignoring DD_TRACE_STATS_HTTP_ENDPOINT_CARDINALITY_LIMIT: non-positive value %d, using default %d", cfg.statsHTTPEndpointCardinalityLimit, defaultStatsHTTPEndpointCardinalityLimit) //errtrack:ignore invalid user configuration
		cfg.statsHTTPEndpointCardinalityLimit = defaultStatsHTTPEndpointCardinalityLimit
	}
	cfg.statsPeerTagsCardinalityLimit = p.GetInt("DD_TRACE_STATS_PEER_TAGS_CARDINALITY_LIMIT", defaultStatsPeerTagsCardinalityLimit)
	if cfg.statsPeerTagsCardinalityLimit <= 0 {
		log.Warn("ignoring DD_TRACE_STATS_PEER_TAGS_CARDINALITY_LIMIT: non-positive value %d, using default %d", cfg.statsPeerTagsCardinalityLimit, defaultStatsPeerTagsCardinalityLimit) //errtrack:ignore invalid user configuration
		cfg.statsPeerTagsCardinalityLimit = defaultStatsPeerTagsCardinalityLimit
	}
	cfg.statsOriginCardinalityLimit = p.GetInt("DD_TRACE_STATS_ORIGIN_CARDINALITY_LIMIT", defaultStatsOriginCardinalityLimit)
	if cfg.statsOriginCardinalityLimit <= 0 {
		log.Warn("ignoring DD_TRACE_STATS_ORIGIN_CARDINALITY_LIMIT: non-positive value %d, using default %d", cfg.statsOriginCardinalityLimit, defaultStatsOriginCardinalityLimit) //errtrack:ignore invalid user configuration
		cfg.statsOriginCardinalityLimit = defaultStatsOriginCardinalityLimit
	}
	cfg.dataStreamsMonitoringEnabled = p.GetBool("DD_DATA_STREAMS_ENABLED", false)
	cfg.dataStreamsHTTPEnabled = p.GetBool("DD_DATA_STREAMS_HTTP_ENABLED", true)
	cfg.dataStreamsIntakeBufferSize = p.GetIntWithValidator("DD_DATA_STREAMS_INTAKE_BUFFER_SIZE", defaultDataStreamsIntakeBufferSize, validateDataStreamsIntakeBufferSize)
	cfg.injectKinesis = p.GetBool("DD_TRACE_KINESIS_INJECT_DATADOG_ATTRIBUTE_ENABLED", true)
	cfg.injectEventBridge = p.GetBool("DD_TRACE_EVENTBRIDGE_INJECT_DATADOG_ATTRIBUTE_ENABLED", true)
	cfg.injectSQS = p.GetBool("DD_TRACE_SQS_INJECT_DATADOG_ATTRIBUTE_ENABLED", true)
	cfg.injectSNS = p.GetBool("DD_TRACE_SNS_INJECT_DATADOG_ATTRIBUTE_ENABLED", true)
	cfg.injectSFN = p.GetBool("DD_TRACE_SFN_INJECT_DATADOG_ATTRIBUTE_ENABLED", true)
	cfg.ciVisibilityEnabled = p.GetBool(constants.CIVisibilityEnabledEnvironmentVariable, false)
	cfg.ciVisibilityAgentless = p.GetBool(constants.CIVisibilityAgentlessEnabledEnvironmentVariable, false)
	cfg.ciVisibilityNoopTracer = p.GetBool(constants.CIVisibilityUseNoopTracer, false)
	cfg.logDirectory = p.GetString("DD_TRACE_LOG_DIRECTORY", "")
	cfg.traceRateLimitPerSecond = p.GetFloatWithValidator("DD_TRACE_RATE_LIMIT", DefaultRateLimit, validateRateLimit)
	cfg.debugStack = p.GetBool("DD_TRACE_DEBUG_STACK", true)
	cfg.retryInterval = p.GetDuration("DD_TRACE_RETRY_INTERVAL", time.Millisecond)
	cfg.sendRetries = p.GetIntWithValidator("DD_TRACE_SEND_RETRIES", 0, validateSendRetries)
	cfg.logsOTelEnabled = resolveOTelSignalEnabled("DD_LOGS_OTEL_ENABLED", p.GetBool("DD_LOGS_OTEL_ENABLED", false), cfg.otelSDKDisabled)
	cfg.blrpMaxQueueSize = p.GetIntWithValidator("OTEL_BLRP_MAX_QUEUE_SIZE", defaultBLRPMaxQueueSize, func(v int) bool { return v > 0 })
	cfg.blrpScheduleDelay = time.Duration(p.GetInt64WithValidator("OTEL_BLRP_SCHEDULE_DELAY", defaultBLRPScheduleDelay.Milliseconds(), func(v int64) bool { return v > 0 })) * time.Millisecond
	cfg.blrpExportTimeout = time.Duration(p.GetInt64WithValidator("OTEL_BLRP_EXPORT_TIMEOUT", defaultBLRPExportTimeout.Milliseconds(), func(v int64) bool { return v > 0 })) * time.Millisecond
	cfg.blrpMaxExportBatchSize = p.GetIntWithValidator("OTEL_BLRP_MAX_EXPORT_BATCH_SIZE", defaultBLRPMaxExportBatchSize, func(v int) bool { return v > 0 })
	cfg.otelSemanticsEnabled = p.GetBool("DD_TRACE_OTEL_SEMANTICS_ENABLED", false)
	cfg.traceOTelEnabled = p.GetBool("DD_TRACE_OTEL_ENABLED", false)
	if v := p.GetString("OTEL_LOGS_EXPORTER", ""); v != "" {
		log.Warn("OTEL_LOGS_EXPORTER is not supported") //errtrack:ignore unsupported user configuration
	}
	cfg.otlpExportMetricsMode = p.GetString("OTEL_METRICS_EXPORTER", "otlp") == "otlp"
	traceProtocolStr, traceProtocolOrigin := p.GetStringWithValidatorOrigin("DD_TRACE_AGENT_PROTOCOL_VERSION", TraceProtocolVersionStringV1, validateTraceProtocolVersion)
	cfg.traceProtocol = resolveTraceProtocol(traceProtocolStr)
	cfg.traceProtocolOrigin = traceProtocolOrigin
	cfg.otlpExportMode = p.GetString("OTEL_TRACES_EXPORTER", "") == "otlp"
	// DD_TRACE_AGENT_PROTOCOL_VERSION overrides OTEL_TRACES_EXPORTER
	if p.IsSet("DD_TRACE_AGENT_PROTOCOL_VERSION") {
		cfg.otlpExportMode = false
		cfg.traceProtocolOverridesOTLP = true
	}
	otlpGenericEndpoints := []string{p.GetStringWithValidator("OTEL_EXPORTER_OTLP_ENDPOINT", "", isURL)}
	otlpGenericHeaders := p.GetMap("OTEL_EXPORTER_OTLP_HEADERS", nil, parseOTLPHeaders)
	otlpGenericProtocols := getOTLPGenericValues(p, "OTEL_EXPORTER_OTLP_PROTOCOL")
	for _, v := range otlpGenericProtocols {
		if v != "" && !supportsOTLPProtocol(otlpMetricsProtocols)(v) && !supportsOTLPProtocol(otlpLogsProtocols)(v) {
			log.Warn("Unsupported OTEL_EXPORTER_OTLP_PROTOCOL value; falling back to default.") //errtrack:ignore invalid user configuration
		}
	}
	tracesEndpoint, genericEndpoint := resolveOTLPSetting(p, "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "OTEL_EXPORTER_OTLP_ENDPOINT", otlpGenericEndpoints, isOTLPHTTPURL, cfg.otlpExportMode)
	cfg.otlpEndpoint = resolveOTLPEndpoint(cfg.agentURL, genericEndpoint)
	cfg.otlpTraceURL = resolveOTLPSignalURL(tracesEndpoint, cfg.otlpEndpoint, otlpTracesPath, false)
	cfg.otlpTraceURLDerivedFromAgent = tracesEndpoint == "" && genericEndpoint == ""
	cfg.otlpTraceHeaders = buildOTLPTraceHeaders(resolveOTLPHeaders(otlpGenericHeaders, p.GetMap("OTEL_EXPORTER_OTLP_TRACES_HEADERS", nil, parseOTLPHeaders)))
	v, origin := p.GetBoolWithOrigin("OTEL_TRACES_SPAN_METRICS_ENABLED", false)
	if origin != telemetry.OriginDefault {
		cfg.otlpSpanMetricsEnabled = &v
		// When OTEL_TRACES_SPAN_METRICS_ENABLED is explicitly set to false and
		// DD_TRACE_STATS_COMPUTATION_ENABLED was not explicitly configured,
		// disable native stats too: the user has signalled they want no SDK-side
		// span metrics, and the Datadog-Client-Computed-Stats header should
		// therefore be absent.
		if !v {
			if _, statsOrigin := p.GetBoolWithOrigin("DD_TRACE_STATS_COMPUTATION_ENABLED", true); statsOrigin == telemetry.OriginDefault {
				cfg.SetStatsComputationEnabled(false, telemetry.OriginCalculated)
			}
		}
	}
	// Only warn about OTLP metrics values the span metrics exporter is going to use.
	warnOTLPMetrics := cfg.OTLPSpanMetricsEnabled()
	metricsEndpoint, genericEndpoint := resolveOTLPSetting(p, "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "OTEL_EXPORTER_OTLP_ENDPOINT", otlpGenericEndpoints, isOTLPHTTPURL, warnOTLPMetrics)
	cfg.otlpMetricsURL = resolveOTLPSignalURL(metricsEndpoint, resolveOTLPEndpoint(cfg.agentURL, genericEndpoint), otlpMetricsPath, false)
	cfg.otlpMetricsHeaders = resolveOTLPHeaders(otlpGenericHeaders, p.GetMap("OTEL_EXPORTER_OTLP_METRICS_HEADERS", nil, parseOTLPHeaders))
	cfg.otlpMetricsProtocol = resolveOTLPProtocol(resolveOTLPSetting(p, "OTEL_EXPORTER_OTLP_METRICS_PROTOCOL", "OTEL_EXPORTER_OTLP_PROTOCOL", otlpGenericProtocols, supportsOTLPProtocol(otlpMetricsProtocols), warnOTLPMetrics))
	cfg.otlpMetricsFlushInterval = resolveOTLPMetricsFlushInterval(env.Get("_DD_TRACE_STATS_INTERVAL"))
	envP := provider.NewEnvironment()
	cfg.runtimeMetricsProtocol = resolveOTLPProtocol(resolveOTLPSetting(p, "OTEL_EXPORTER_OTLP_METRICS_PROTOCOL", "OTEL_EXPORTER_OTLP_PROTOCOL", otlpGenericProtocols, supportsOTLPProtocol(otlpRuntimeMetricsProtocols), cfg.runtimeMetricsOtel))
	otlpGenericCompressions := getOTLPGenericValues(p, "OTEL_EXPORTER_OTLP_COMPRESSION")
	cfg.runtimeMetricsCompression = resolveOTLPCompression(resolveOTLPSetting(p, "OTEL_EXPORTER_OTLP_METRICS_COMPRESSION", "OTEL_EXPORTER_OTLP_COMPRESSION", otlpGenericCompressions, supportsOTLPCompression, cfg.runtimeMetricsOtel))
	// An empty value means unset, so it is not warned about.
	notEmpty := func(v string) bool { return v != "" }
	otlpGenericCertificates := getOTLPGenericValues(p, "OTEL_EXPORTER_OTLP_CERTIFICATE")
	otlpGenericClientCertificates := getOTLPGenericValues(p, "OTEL_EXPORTER_OTLP_CLIENT_CERTIFICATE")
	otlpGenericClientKeys := getOTLPGenericValues(p, "OTEL_EXPORTER_OTLP_CLIENT_KEY")
	cfg.runtimeMetricsTLS.Certificate, cfg.runtimeMetricsGenericTLS.Certificate = resolveOTLPSetting(p, "OTEL_EXPORTER_OTLP_METRICS_CERTIFICATE", "OTEL_EXPORTER_OTLP_CERTIFICATE", otlpGenericCertificates, notEmpty, false)
	cfg.runtimeMetricsTLS.ClientCertificate, cfg.runtimeMetricsGenericTLS.ClientCertificate = resolveOTLPSetting(p, "OTEL_EXPORTER_OTLP_METRICS_CLIENT_CERTIFICATE", "OTEL_EXPORTER_OTLP_CLIENT_CERTIFICATE", otlpGenericClientCertificates, notEmpty, false)
	cfg.runtimeMetricsTLS.ClientKey, cfg.runtimeMetricsGenericTLS.ClientKey = resolveOTLPSetting(p, "OTEL_EXPORTER_OTLP_METRICS_CLIENT_KEY", "OTEL_EXPORTER_OTLP_CLIENT_KEY", otlpGenericClientKeys, notEmpty, false)
	cfg.runtimeMetricsHTTPEndpoint, cfg.runtimeMetricsHTTPPath, cfg.runtimeMetricsGRPCEndpoint, cfg.runtimeMetricsInsecure = resolveRuntimeMetricsEndpoint(
		envP.GetString("OTEL_EXPORTER_OTLP_ENDPOINT", ""),
		envP.GetString("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", ""),
		cmp.Or(strings.TrimSpace(envP.GetString("OTEL_EXPORTER_OTLP_METRICS_INSECURE", "")), strings.TrimSpace(envP.GetString("OTEL_EXPORTER_OTLP_INSECURE", ""))),
		cfg.agentURL,
	)
	cfg.runtimeMetricsHeaders = resolveRuntimeMetricsHeaders(envP.GetString("OTEL_EXPORTER_OTLP_HEADERS", ""), envP.GetString("OTEL_EXPORTER_OTLP_METRICS_HEADERS", ""))
	cfg.runtimeMetricsExportInterval = time.Duration(envP.GetIntWithValidator("OTEL_METRIC_EXPORT_INTERVAL", int(defaultRuntimeMetricsExportInterval.Milliseconds()), func(v int) bool { return v > 0 })) * time.Millisecond
	cfg.runtimeMetricsExportTimeout = time.Duration(envP.GetIntWithValidator("OTEL_METRIC_EXPORT_TIMEOUT", int(defaultRuntimeMetricsExportTimeout.Milliseconds()), func(v int) bool { return v > 0 })) * time.Millisecond
	cfg.runtimeMetricsTemporality = strings.ToLower(strings.TrimSpace(envP.GetStringWithValidator("OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE", "delta", func(v string) bool {
		return validateRuntimeMetricsTemporality(v, cfg.runtimeMetricsOtel)
	})))
	cfg.runtimeMetricsHistogramAggregation = strings.ToLower(strings.TrimSpace(envP.GetString("OTEL_EXPORTER_OTLP_METRICS_DEFAULT_HISTOGRAM_AGGREGATION", "explicit_bucket_histogram")))
	logsEndpoint, genericEndpoint := resolveOTLPSetting(p, "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "OTEL_EXPORTER_OTLP_ENDPOINT", otlpGenericEndpoints, isURL, cfg.logsOTelEnabled)
	cfg.otlpLogsEndpoint = cmp.Or(logsEndpoint, genericEndpoint)
	if cfg.otlpLogsEndpoint != "" {
		cfg.otlpLogsHTTPURL = resolveOTLPSignalURL(logsEndpoint, genericEndpoint, otlpLogsPath, true)
	}
	cfg.otlpLogsHeaders = resolveOTLPHeaders(otlpGenericHeaders, p.GetMap("OTEL_EXPORTER_OTLP_LOGS_HEADERS", nil, parseOTLPHeaders))
	cfg.otlpLogsProtocol = resolveOTLPProtocol(resolveOTLPSetting(p, "OTEL_EXPORTER_OTLP_LOGS_PROTOCOL", "OTEL_EXPORTER_OTLP_PROTOCOL", otlpGenericProtocols, supportsOTLPProtocol(otlpLogsProtocols), cfg.logsOTelEnabled))
	cfg.otlpLogsCompression = resolveOTLPCompression(resolveOTLPSetting(p, "OTEL_EXPORTER_OTLP_LOGS_COMPRESSION", "OTEL_EXPORTER_OTLP_COMPRESSION", otlpGenericCompressions, supportsOTLPCompression, cfg.logsOTelEnabled))
	cfg.otlpLogsTLS.Certificate, cfg.otlpLogsGenericTLS.Certificate = resolveOTLPSetting(p, "OTEL_EXPORTER_OTLP_LOGS_CERTIFICATE", "OTEL_EXPORTER_OTLP_CERTIFICATE", otlpGenericCertificates, notEmpty, false)
	cfg.otlpLogsTLS.ClientCertificate, cfg.otlpLogsGenericTLS.ClientCertificate = resolveOTLPSetting(p, "OTEL_EXPORTER_OTLP_LOGS_CLIENT_CERTIFICATE", "OTEL_EXPORTER_OTLP_CLIENT_CERTIFICATE", otlpGenericClientCertificates, notEmpty, false)
	cfg.otlpLogsTLS.ClientKey, cfg.otlpLogsGenericTLS.ClientKey = resolveOTLPSetting(p, "OTEL_EXPORTER_OTLP_LOGS_CLIENT_KEY", "OTEL_EXPORTER_OTLP_CLIENT_KEY", otlpGenericClientKeys, notEmpty, false)
	logsTimeout := p.GetInt64WithValidator("OTEL_EXPORTER_OTLP_TIMEOUT", defaultOTLPTimeout.Milliseconds(), func(v int64) bool { return v >= 0 })
	cfg.otlpLogsTimeout = time.Duration(p.GetInt64WithValidator("OTEL_EXPORTER_OTLP_LOGS_TIMEOUT", logsTimeout, func(v int64) bool { return v >= 0 })) * time.Millisecond
	cfg.traceID128BitEnabled = p.GetBool("DD_TRACE_128_BIT_TRACEID_GENERATION_ENABLED", true)
	cfg.httpClientTimeout = time.Duration(p.GetIntWithValidator("DD_TRACE_AGENT_TIMEOUT", 10, validateAgentTimeout)) * time.Second
	cfg.propagationStyleInject = p.GetString("DD_TRACE_PROPAGATION_STYLE_INJECT", "")
	cfg.propagationStyleExtract = p.GetString("DD_TRACE_PROPAGATION_STYLE_EXTRACT", "")
	cfg.propagationBehaviorExtract = p.GetString("DD_TRACE_PROPAGATION_BEHAVIOR_EXTRACT", "continue")
	cfg.propagationExtractFirst = p.GetBool("DD_TRACE_PROPAGATION_EXTRACT_FIRST", false)
	cfg.appKey = p.GetString("DD_APP_KEY", "")
	cfg.llmObsPromptsCacheTTL = time.Duration(p.GetFloatWithValidator("DD_LLMOBS_PROMPTS_CACHE_TTL", 60, func(value float64) bool {
		return !math.IsNaN(value) && !math.IsInf(value, 0) && (value <= 0 || value <= maxDurationSeconds)
	}) * float64(time.Second))
	cfg.llmObsPromptsFileCacheEnabled = p.GetBool("DD_LLMOBS_PROMPTS_FILE_CACHE_ENABLED", false)
	cfg.llmObsPromptsCacheDir = p.GetString("DD_LLMOBS_PROMPTS_CACHE_DIR", "")
	cfg.llmObsPromptsTimeout = time.Duration(p.GetFloatWithValidator("DD_LLMOBS_PROMPTS_TIMEOUT", 5, func(value float64) bool {
		return value >= 0 && !math.IsNaN(value) && !math.IsInf(value, 0) && value <= maxDurationSeconds
	}) * float64(time.Second))
	cfg.ciVisibilityAgentlessURL = p.GetString("DD_CIVISIBILITY_AGENTLESS_URL", "")
	legacyFlaggingProviderEnabled, legacyFlaggingProviderOrigin := p.GetBoolWithOrigin("DD_EXPERIMENTAL_FLAGGING_PROVIDER_ENABLED", false)
	cfg.experimentalFlaggingProviderEnabled = legacyFlaggingProviderEnabled
	cfg.experimentalFlaggingProviderEnabledSet = legacyFlaggingProviderOrigin != telemetry.OriginDefault
	cfg.spanPoolEnabled = p.GetBool("DD_TRACER_EXPERIMENTAL_SPAN_POOL_ENABLED", false)

	featureFlagsEnabled, featureFlagsEnabledOrigin := p.GetBoolWithOrigin("DD_FEATURE_FLAGS_ENABLED", true)
	if featureFlagsEnabledOrigin != telemetry.OriginDefault {
		cfg.featureFlagsEnabled = &featureFlagsEnabled
	}
	cfg.flagEvalTelemetryOptOutEnabled = p.GetBool("DD_FEATURE_FLAGS_EVALUATION_TELEMETRY_PER_SUBJECT_OPT_OUT_ENABLED", false)
	cfg.featureFlagsExposuresDatadogLoggingEnabled = p.GetBool("DD_FEATURE_FLAGS_EXPOSURES_DATADOG_LOGGING_ENABLED", true)
	cfg.featureFlagsExperimentationOptOutMode = p.GetString("DD_FEATURE_FLAGS_EXPERIMENTATION_OPT_OUT_MODE", "disabled")
	featureFlagsSource, featureFlagsSourceOrigin := p.GetStringWithOrigin("DD_FEATURE_FLAGS_CONFIGURATION_SOURCE", "agentless")
	cfg.featureFlagsConfigurationSource = featureFlagsSource
	cfg.featureFlagsConfigurationSourceSet = featureFlagsSourceOrigin != telemetry.OriginDefault
	cfg.featureFlagsAgentlessBaseURL = p.GetString("DD_FEATURE_FLAGS_CONFIGURATION_SOURCE_AGENTLESS_BASE_URL", "")
	cfg.featureFlagsAgentlessPollInterval = time.Duration(p.GetIntWithValidator("DD_FEATURE_FLAGS_CONFIGURATION_SOURCE_AGENTLESS_POLL_INTERVAL_SECONDS", 30, validateFeatureFlagsAgentlessPollInterval)) * time.Second
	cfg.featureFlagsAgentlessRequestTimeout = time.Duration(p.GetIntWithValidator("DD_FEATURE_FLAGS_CONFIGURATION_SOURCE_AGENTLESS_REQUEST_TIMEOUT_SECONDS", 5, validateFeatureFlagsAgentlessRequestTimeout)) * time.Second
	cfg.flaggingProviderInitTimeout = time.Duration(p.GetIntWithValidator("DD_EXPERIMENTAL_FLAGGING_PROVIDER_INITIALIZATION_TIMEOUT_MS", 10000, validateFlaggingProviderInitTimeout)) * time.Millisecond

	sampleRate, sampleRateOrigin := p.GetFloatWithValidatorOrigin("DD_TRACE_SAMPLE_RATE", math.NaN(), validateSampleRate)
	cfg.globalSampleRate = newDynamicConfig("trace_sample_rate", sampleRate, sampleRateOrigin, equalFloat, nil)

	tracingEnabled, tracingEnabledOrigin := p.GetBoolWithOrigin("DD_TRACE_ENABLED", true)
	cfg.tracingEnabled = newDynamicConfig("tracing_enabled", tracingEnabled, tracingEnabledOrigin, equal[bool], nil)

	enabled, origin := p.GetBoolWithOrigin("DD_DYNAMIC_INSTRUMENTATION_ENABLED", false)
	cfg.dynamicInstrumentationEnabled = newDynamicConfig("dynamic_instrumentation_enabled", enabled, origin, equal[bool], nil)

	headerTags, headerTagsOrigin := parseHeaderAsTagsFromEnv(p)
	cfg.headerAsTags = newDynamicConfig("trace_header_tags", headerTags, headerTagsOrigin, equalSlice[string], propagateHeaderAsTagsToGlobalConfig)

	tags, globalTagsOrigin := p.GetTagsWithOrigin("DD_TAGS")
	cfg.globalTags = newDynamicConfig("trace_tags", cleanGlobalTags(tags), globalTagsOrigin, equalMap[string], nil)
	for k, v := range cfg.globalTags.Get() {
		reportGlobalTagTelemetry(k, v, globalTagsOrigin)
	}

	// Parse feature flags from DD_TRACE_FEATURES as a set
	cfg.featureFlags = make(map[string]struct{})
	if featuresStr := p.GetString("DD_TRACE_FEATURES", ""); featuresStr != "" {
		for _, feat := range strings.FieldsFunc(featuresStr, func(r rune) bool {
			return r == ',' || r == ' '
		}) {
			cfg.featureFlags[strings.TrimSpace(feat)] = struct{}{}
		}
	}

	if schemaStr := p.GetString("DD_TRACE_SPAN_ATTRIBUTE_SCHEMA", ""); schemaStr != "" {
		if v, ok := parseSpanAttributeSchema(schemaStr); ok {
			cfg.spanAttributeSchemaVersion = v
		}
	}
	if cfg.spanAttributeSchemaVersion >= 1 {
		cfg.peerServiceDefaultsEnabled = true
	}
	cfg.applyOTelSemanticsOverrides()

	cfg.maxTagsHeaderLen = resolveMaxTagsHeaderLen(p.GetInt("DD_TRACE_X_DATADOG_TAGS_MAX_LENGTH", DefaultMaxTagsHeaderLen))

	// AWS_LAMBDA_FUNCTION_NAME being set indicates that we're running in an AWS Lambda environment.
	// See: https://docs.aws.amazon.com/lambda/latest/dg/configuration-envvars.html
	// TODO: Is it possible that we can just use `v != ""` to configure one setting, `lambdaMode` instead
	if v, ok := env.Lookup("AWS_LAMBDA_FUNCTION_NAME"); ok {
		cfg.logToStdout = true
		if v != "" {
			cfg.isLambdaFunction = true
		}
	}

	// Internal metrics default to off in Lambda: they add per-invocation statsd
	// overhead for little value and are not usable as distributions there.
	cfg.internalMetricsEnabled = p.GetBool("DD_TRACE_INTERNAL_METRICS_ENABLED", !cfg.isLambdaFunction)

	// Hostname lookup, if DD_TRACE_REPORT_HOSTNAME is true
	// If the hostname lookup fails, an error is set and the hostname is not reported
	// The tracer will fail to start if the hostname lookup fails when it is explicitly configured
	// to report the hostname.
	if p.GetBool("DD_TRACE_REPORT_HOSTNAME", false) {
		hostname, err := os.Hostname()
		if err != nil {
			log.Warn("unable to look up hostname: %s", err.Error()) //errtrack:ignore host environment failure
			cfg.hostnameLookupError = err
		}
		cfg.hostname = hostname
		cfg.reportHostname = true
	}
	// Check if DD_TRACE_SOURCE_HOSTNAME was explicitly set, it takes precedence over the hostname lookup
	if sourceHostname, ok := env.Lookup("DD_TRACE_SOURCE_HOSTNAME"); ok {
		// Explicitly configured hostname - always report it
		cfg.hostname = sourceHostname
		cfg.reportHostname = true
	}

	cfg.apiKey = p.GetString("DD_API_KEY", "")

	traceRules, traceOrigin := samplingRulesFromSource(p, "DD_TRACE_SAMPLING_RULES", samplingrules.SamplingRuleTrace)
	cfg.traceSamplingRules = newDynamicConfig("trace_sample_rules", traceRules, traceOrigin, samplingrules.EqualsFalseNegative, nil)
	configtelemetry.ReportDefault("trace_sample_rules", traceRules)

	spanRules, spanOrigin := samplingRulesFromSource(p, "DD_SPAN_SAMPLING_RULES", samplingrules.SamplingRuleSpan)
	cfg.spanSamplingRules = spanRules
	cfg.spanSamplingRulesOrigin = spanOrigin
	configtelemetry.ReportDefault("span_sample_rules", spanRules)

	cfg.llmObsEnabled = p.GetBool("DD_LLMOBS_ENABLED", false)
	cfg.llmObsMLApp = p.GetString("DD_LLMOBS_ML_APP", "")
	cfg.llmObsProjectName = p.GetString("DD_LLMOBS_PROJECT_NAME", "")
	if v, origin := p.GetBoolWithOrigin("DD_LLMOBS_AGENTLESS_ENABLED", false); origin != telemetry.OriginDefault {
		cfg.llmObsAgentlessEnabled = &v
	}

	return cfg
}

// Get returns the global configuration singleton.
// This function is thread-safe and can be called from multiple goroutines concurrently.
// The configuration is lazily initialized on first access using sync.Once, ensuring
// loadConfig() is called exactly once even under concurrent access.
func Get() *Config {
	mu.Lock()
	defer mu.Unlock()
	if useFreshConfig || instance == nil {
		instance = loadConfig()
	}

	return instance
}

// CreateNew returns a new global configuration instance.
// This function should be used when we need to create a new configuration instance.
// It build a new configuration instance and override the existing one
// loosing any programmatic configuration that would have been applied to the existing instance.
//
// It shouldn't be used to get the global configuration instance to manipulate it but
// should be used when there is a need to reset the global configuration instance.
//
// This is useful when we need to create a new configuration instance when a new product is initialized.
// Each product should have its own configuration instance and apply its own programmatic configuration to it.
//
// If a customer starts multiple tracer with different programmatic configuration only the latest one will be used
// and available globally.
func CreateNew() *Config {
	mu.Lock()
	defer mu.Unlock()
	instance = loadConfig()

	return instance
}

func SetUseFreshConfig(use bool) {
	mu.Lock()
	defer mu.Unlock()
	useFreshConfig = use
}

// RawAgentURL returns a copy of the configured trace agent URL before any
// transport-level rewriting (e.g. unix → http://UDS_...). Use AgentURL()
// for the URL suitable for HTTP requests.
func (c *Config) RawAgentURL() *url.URL {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.agentURL == nil {
		return nil
	}
	u := *c.agentURL
	return &u
}

func (c *Config) SetAgentURL(u *url.URL, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_TRACE_AGENT_URL", origin, u, product...) {
		return
	}
	c.agentURL = u
	if u != nil {
		configtelemetry.Report("DD_TRACE_AGENT_URL", u.String(), origin)
	}
}

// AgentURL returns the URL to use for HTTP requests to the agent.
// For unix-scheme URLs this rewrites to the http://UDS_... form; otherwise
// it returns a copy of the configured URL.
func (c *Config) AgentURL() *url.URL {
	u := c.RawAgentURL()
	if u != nil && u.Scheme == "unix" {
		return internal.UnixDataSocketURL(u.Path)
	}
	return u
}

func (c *Config) DogstatsdAddr() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return formatDogstatsdAddr(c.dogstatsdAddr)
}

// SetDogstatsdAddr records a user-configured DogStatsD address and marks it
// explicit so agent-reported ports cannot overwrite it. Call this only from
// user-facing paths (options, env vars). For agent-reported updates use
// ApplyAgentReportedStatsdPort.
func (c *Config) SetDogstatsdAddr(addr string, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if addr == "" {
		return
	}
	if c.checkProductConflict("DD_DOGSTATSD_URL", origin, addr, product...) {
		return
	}
	c.dogstatsdAddr = parseDogstatsdAddr(addr)
	c.dogstatsdAddrExplicit = true
	configtelemetry.Report("DD_DOGSTATSD_URL", addr, origin)
}

// ApplyAgentReportedStatsdPort applies a port from the agent /info response.
// For user-configured addresses use SetDogstatsdAddr instead. No-op when the
// user already provided an explicit address or the current address is a unix socket.
func (c *Config) ApplyAgentReportedStatsdPort(port int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if port <= 0 {
		return
	}
	if _, claimed := c.overrides["DD_DOGSTATSD_URL"]; claimed {
		return
	}
	// dogstatsdAddr is always set non-nil by loadConfig.
	if c.dogstatsdAddr.Scheme == "unix" {
		return
	}
	if c.dogstatsdAddrExplicit {
		return
	}
	c.dogstatsdAddr.Host = net.JoinHostPort(c.dogstatsdAddr.Hostname(), strconv.Itoa(port))
	configtelemetry.Report("DD_DOGSTATSD_URL", formatDogstatsdAddr(c.dogstatsdAddr), telemetry.OriginCalculated)
}

func (c *Config) Debug() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.debug
}

func (c *Config) SetDebug(enabled bool, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_TRACE_DEBUG", origin, enabled, product...) {
		return
	}
	c.debug = enabled
	configtelemetry.Report("DD_TRACE_DEBUG", enabled, origin)
}

// LogLevel returns the threshold for tracer diagnostics. Debug mode takes
// precedence over the OTEL_LOG_LEVEL threshold.
func (c *Config) LogLevel() log.Level {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.debug {
		return log.LevelDebug
	}
	return c.logLevel
}

func (c *Config) ProfilerEndpoints() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.profilerEndpoints
}

func (c *Config) SetProfilerEndpoints(enabled bool, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_PROFILING_ENDPOINT_COLLECTION_ENABLED", origin, enabled, product...) {
		return
	}
	c.profilerEndpoints = enabled
	configtelemetry.Report("DD_PROFILING_ENDPOINT_COLLECTION_ENABLED", enabled, origin)
}

func (c *Config) ProfilerHotspotsEnabled() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.profilerHotspots
}

func (c *Config) SetProfilerHotspotsEnabled(enabled bool, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict(traceprof.CodeHotspotsEnvVar, origin, enabled, product...) {
		return
	}
	c.profilerHotspots = enabled
	configtelemetry.Report(traceprof.CodeHotspotsEnvVar, enabled, origin)
}
func (c *Config) RuntimeMetricsEnabled() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.runtimeMetrics
}

func (c *Config) SetRuntimeMetricsEnabled(enabled bool, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_RUNTIME_METRICS_ENABLED", origin, enabled, product...) {
		return
	}
	c.runtimeMetrics = enabled
	configtelemetry.Report("DD_RUNTIME_METRICS_ENABLED", enabled, origin)
}

func (c *Config) RuntimeMetricsV2Enabled() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.runtimeMetricsV2
}

func (c *Config) SetRuntimeMetricsV2Enabled(enabled bool, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_RUNTIME_METRICS_V2_ENABLED", origin, enabled, product...) {
		return
	}
	c.runtimeMetricsV2 = enabled
	configtelemetry.Report("DD_RUNTIME_METRICS_V2_ENABLED", enabled, origin)
}

func (c *Config) RuntimeMetricsOtelEnabled() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.runtimeMetricsOtel
}

func (c *Config) SetRuntimeMetricsOtelEnabled(enabled bool, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_METRICS_OTEL_ENABLED", origin, enabled, product...) {
		return
	}
	c.runtimeMetricsOtel = enabled
	configtelemetry.Report("DD_METRICS_OTEL_ENABLED", enabled, origin)
}

// KinesisInjectDatadogAttributeEnabled reports whether the Datadog trace context may be written
// into Kinesis records.
func (c *Config) KinesisInjectDatadogAttributeEnabled() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.injectKinesis
}

// EventBridgeInjectDatadogAttributeEnabled reports whether the Datadog trace context may be
// written into EventBridge event details.
func (c *Config) EventBridgeInjectDatadogAttributeEnabled() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.injectEventBridge
}

// SQSInjectDatadogAttributeEnabled reports whether the Datadog trace context may be written into
// SQS message attributes.
func (c *Config) SQSInjectDatadogAttributeEnabled() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.injectSQS
}

// SNSInjectDatadogAttributeEnabled reports whether the Datadog trace context may be written into
// SNS message attributes.
func (c *Config) SNSInjectDatadogAttributeEnabled() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.injectSNS
}

// SFNInjectDatadogAttributeEnabled reports whether the Datadog trace context may be written into
// the input of Step Functions executions.
func (c *Config) SFNInjectDatadogAttributeEnabled() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.injectSFN
}

func (c *Config) DataStreamsMonitoringEnabled() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.dataStreamsMonitoringEnabled
}

func (c *Config) SetDataStreamsMonitoringEnabled(enabled bool, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_DATA_STREAMS_ENABLED", origin, enabled, product...) {
		return
	}
	c.dataStreamsMonitoringEnabled = enabled
	configtelemetry.Report("DD_DATA_STREAMS_ENABLED", enabled, origin)
}

func (c *Config) DataStreamsHTTPEnabled() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.dataStreamsHTTPEnabled
}

func (c *Config) DataStreamsIntakeBufferSize() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.dataStreamsIntakeBufferSize
}

func (c *Config) SetDataStreamsIntakeBufferSize(size int, origin telemetry.Origin, product ...Product) {
	if !validateDataStreamsIntakeBufferSize(size) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_DATA_STREAMS_INTAKE_BUFFER_SIZE", origin, size, product...) {
		return
	}
	c.dataStreamsIntakeBufferSize = size
	configtelemetry.Report("DD_DATA_STREAMS_INTAKE_BUFFER_SIZE", size, origin)
}

func (c *Config) LogStartup() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.logStartup
}

func (c *Config) SetLogStartup(enabled bool, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_TRACE_STARTUP_LOGS", origin, enabled, product...) {
		return
	}
	c.logStartup = enabled
	configtelemetry.Report("DD_TRACE_STARTUP_LOGS", enabled, origin)
}

func (c *Config) LogToStdout() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.logToStdout
}

func (c *Config) SetLogToStdout(enabled bool, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("logToStdout", origin, enabled, product...) {
		return
	}
	c.logToStdout = enabled
}

func (c *Config) IsLambdaFunction() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.isLambdaFunction
}

func (c *Config) SetIsLambdaFunction(enabled bool, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("isLambdaFunction", origin, enabled, product...) {
		return
	}
	c.isLambdaFunction = enabled
}

func (c *Config) GlobalSampleRate() float64 {
	return c.globalSampleRate.Get()
}

// GlobalSampleRateConfig returns the DynamicConfig for the global sample rate.
// Products use this to apply RC updates and read telemetry snapshots.
func (c *Config) GlobalSampleRateConfig() *DynamicConfig[float64] {
	return c.globalSampleRate
}

func (c *Config) SetGlobalSampleRate(rate float64, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_TRACE_SAMPLE_RATE", origin, rate, product...) {
		return
	}
	c.globalSampleRate.setBaseline(rate, origin)
	configtelemetry.Report("DD_TRACE_SAMPLE_RATE", rate, origin)
}

// GlobalTags returns a copy of the global tags applied to all spans. If no
// global tags are set, returns nil.
func (c *Config) GlobalTags() map[string]any {
	current := c.globalTags.Get()
	if current == nil {
		return nil
	}
	result := make(map[string]any, len(current))
	maps.Copy(result, current)
	return result
}

// GlobalTagsConfig returns the DynamicConfig for global tags, used by the
// tracer's Remote Config handler to apply tracing_tags updates and resets.
func (c *Config) GlobalTagsConfig() *DynamicConfig[map[string]any] {
	return c.globalTags
}

// SetGlobalTag adds or overwrites a single global tag. Like SetServiceMapping it
// is additive, so it carries no cross-product gate. The read-modify-write of the
// startup baseline is guarded by c.mu.
func (c *Config) SetGlobalTag(key string, value any, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	cur, curOrigin := c.globalTags.Baseline()
	nm := make(map[string]any, len(cur)+1)
	maps.Copy(nm, cur)
	nm[key] = value
	c.globalTags.setBaseline(nm, curOrigin)
	c.mu.Unlock()
	reportGlobalTagTelemetry(key, value, origin)
}

func (c *Config) DynamicInstrumentationEnabled() bool {
	return c.dynamicInstrumentationEnabled.Get()
}

// DynamicInstrumentationEnabledConfig returns the DynamicConfig for the
// dynamic instrumentation enabled flag. Products use this to apply RC updates
// and inspect the baseline for local-explicit gating.
func (c *Config) DynamicInstrumentationEnabledConfig() *DynamicConfig[bool] {
	return c.dynamicInstrumentationEnabled
}

func (c *Config) SetDynamicInstrumentationEnabled(enabled bool, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_DYNAMIC_INSTRUMENTATION_ENABLED", origin, enabled, product...) {
		return
	}
	c.dynamicInstrumentationEnabled.setBaseline(enabled, origin)
	configtelemetry.Report("DD_DYNAMIC_INSTRUMENTATION_ENABLED", enabled, origin)
}

func (c *Config) HeaderAsTags() []string {
	return c.headerAsTags.Get()
}

// HeaderAsTagsConfig returns the DynamicConfig for header-as-tags. Used by the
// tracer's RC handler to invoke HandleRC on remote-config updates.
func (c *Config) HeaderAsTagsConfig() *DynamicConfig[[]string] {
	return c.headerAsTags
}

func (c *Config) SetHeaderAsTags(headerAsTags []string, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_TRACE_HEADER_TAGS", origin, headerAsTags, product...) {
		return
	}
	c.headerAsTags.setBaseline(headerAsTags, origin)
	configtelemetry.Report("DD_TRACE_HEADER_TAGS", strings.Join(headerAsTags, ","), origin)
}

func (c *Config) TracingEnabled() bool {
	return c.tracingEnabled.Get()
}

// TracingEnabledConfig returns the DynamicConfig for the tracing-enabled flag.
// Use this only for RC updates (HandleRC). For user-configured changes use SetTracingEnabled.
func (c *Config) TracingEnabledConfig() *DynamicConfig[bool] {
	return c.tracingEnabled
}

// SetTracingEnabled records a user-configured tracing-enabled value. Call this
// only from user-facing paths (options, env vars). For agent/RC updates use
// TracingEnabledConfig().HandleRC(...).
func (c *Config) SetTracingEnabled(enabled bool, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_TRACE_ENABLED", origin, enabled, product...) {
		return
	}
	c.tracingEnabled.setBaseline(enabled, origin)
	configtelemetry.Report("DD_TRACE_ENABLED", enabled, origin)
}

func (c *Config) TraceRateLimitPerSecond() float64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.traceRateLimitPerSecond
}

func (c *Config) SetTraceRateLimitPerSecond(rate float64, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_TRACE_RATE_LIMIT", origin, rate, product...) {
		return
	}
	c.traceRateLimitPerSecond = rate
	configtelemetry.Report("DD_TRACE_RATE_LIMIT", rate, origin)
}

// PartialFlushEnabled returns the partial flushing configuration under a single read lock.
func (c *Config) PartialFlushEnabled() (enabled bool, minSpans int) {
	c.mu.RLock()
	enabled = c.partialFlushEnabled
	minSpans = c.partialFlushMinSpans
	c.mu.RUnlock()
	return enabled, minSpans
}

// PayloadQueueSize returns the buffer size of the trace payload queue.
func (c *Config) PayloadQueueSize() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.payloadQueueSize
}

// SetPayloadQueueSize sets the buffer size of the trace payload queue. Values
// outside the range 1..MaxPayloadQueueSize are rejected with the default kept
// instead: a value below 1 would leave the queue unbuffered and drop almost
// every trace, and a value above MaxPayloadQueueSize can panic with
// "makechan: size out of range" or exhaust memory when the queue is allocated.
func (c *Config) SetPayloadQueueSize(size int, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if size < 1 {
		log.Warn("ignoring DD_TRACE_PAYLOAD_QUEUE_SIZE: value %d is less than 1, using default %d. A value below 1 would leave the queue unbuffered and drop almost every trace.", size, DefaultPayloadQueueSize)
		size = DefaultPayloadQueueSize
	}
	if size > MaxPayloadQueueSize {
		log.Warn("ignoring DD_TRACE_PAYLOAD_QUEUE_SIZE: value %d is above the maximum %d, using default %d. A value above the maximum can panic with \"makechan: size out of range\" or exhaust memory when the queue is allocated.", size, MaxPayloadQueueSize, DefaultPayloadQueueSize)
		size = DefaultPayloadQueueSize
	}
	if c.checkProductConflict("DD_TRACE_PAYLOAD_QUEUE_SIZE", origin, size, product...) {
		return
	}
	c.payloadQueueSize = size
	configtelemetry.Report("DD_TRACE_PAYLOAD_QUEUE_SIZE", size, origin)
}

func (c *Config) SetPartialFlushEnabled(enabled bool, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_TRACE_PARTIAL_FLUSH_ENABLED", origin, enabled, product...) {
		return
	}
	c.partialFlushEnabled = enabled
	configtelemetry.Report("DD_TRACE_PARTIAL_FLUSH_ENABLED", enabled, origin)
}

func (c *Config) SetPartialFlushMinSpans(minSpans int, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_TRACE_PARTIAL_FLUSH_MIN_SPANS", origin, minSpans, product...) {
		return
	}
	c.partialFlushMinSpans = minSpans
	configtelemetry.Report("DD_TRACE_PARTIAL_FLUSH_MIN_SPANS", minSpans, origin)
}

func (c *Config) DebugAbandonedSpans() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.debugAbandonedSpans
}

func (c *Config) SetDebugAbandonedSpans(enabled bool, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_TRACE_DEBUG_ABANDONED_SPANS", origin, enabled, product...) {
		return
	}
	c.debugAbandonedSpans = enabled
	configtelemetry.Report("DD_TRACE_DEBUG_ABANDONED_SPANS", enabled, origin)
}

func (c *Config) SpanTimeout() time.Duration {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.spanTimeout
}

func (c *Config) SetSpanTimeout(timeout time.Duration, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_TRACE_ABANDONED_SPAN_TIMEOUT", origin, timeout, product...) {
		return
	}
	c.spanTimeout = timeout
	configtelemetry.Report("DD_TRACE_ABANDONED_SPAN_TIMEOUT", timeout, origin)
}

func (c *Config) DebugStack() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.debugStack
}

func (c *Config) SetDebugStack(enabled bool, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_TRACE_DEBUG_STACK", origin, enabled, product...) {
		return
	}
	c.debugStack = enabled
	configtelemetry.Report("DD_TRACE_DEBUG_STACK", enabled, origin)
}

func (c *Config) InternalMetricsEnabled() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.internalMetricsEnabled
}

func (c *Config) StatsComputationEnabled() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.statsComputationEnabled
}

func (c *Config) SetStatsComputationEnabled(enabled bool, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_TRACE_STATS_COMPUTATION_ENABLED", origin, enabled, product...) {
		return
	}
	c.statsComputationEnabled = enabled
	configtelemetry.Report("DD_TRACE_STATS_COMPUTATION_ENABLED", enabled, origin)
}

func (c *Config) TraceAnalyticsEnabled() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.traceAnalyticsEnabled
}

func (c *Config) ExperimentalFeaturesEnabled() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.experimentalFeaturesEnabled
}

func (c *Config) StatsAdditionalTags() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if !c.experimentalFeaturesEnabled {
		return nil
	}
	return c.statsAdditionalTags
}

func (c *Config) SetStatsAdditionalTags(tags []string, origin telemetry.Origin, product ...Product) {
	tags = capAdditionalTagKeys(tags)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_TRACE_STATS_ADDITIONAL_TAGS", origin, tags, product...) {
		return
	}
	c.statsAdditionalTags = tags
	configtelemetry.Report("DD_TRACE_STATS_ADDITIONAL_TAGS", tags, origin)
}

func (c *Config) StatsAdditionalTagsCardinalityLimit() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.statsAdditionalTagsCardinalityLimit
}

func (c *Config) StatsWholeKeyCardinalityLimit() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.statsWholeKeyCardinalityLimit
}

func (c *Config) SetStatsWholeKeyCardinalityLimit(limit int, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if limit <= 0 {
		log.Warn("ignoring DD_TRACE_STATS_CARDINALITY_LIMIT: non-positive value %d", limit) //errtrack:ignore invalid programmatic configuration
		return
	}
	if c.checkProductConflict("DD_TRACE_STATS_CARDINALITY_LIMIT", origin, limit, product...) {
		return
	}
	c.statsWholeKeyCardinalityLimit = limit
	configtelemetry.Report("DD_TRACE_STATS_CARDINALITY_LIMIT", limit, origin)
}

func (c *Config) StatsResourceCardinalityLimit() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.statsResourceCardinalityLimit
}

func (c *Config) SetStatsResourceCardinalityLimit(limit int, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if limit <= 0 {
		log.Warn("ignoring DD_TRACE_STATS_RESOURCE_CARDINALITY_LIMIT: non-positive value %d", limit) //errtrack:ignore invalid programmatic configuration
		return
	}
	if c.checkProductConflict("DD_TRACE_STATS_RESOURCE_CARDINALITY_LIMIT", origin, limit, product...) {
		return
	}
	c.statsResourceCardinalityLimit = limit
	configtelemetry.Report("DD_TRACE_STATS_RESOURCE_CARDINALITY_LIMIT", limit, origin)
}

func (c *Config) StatsHTTPEndpointCardinalityLimit() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.statsHTTPEndpointCardinalityLimit
}

func (c *Config) SetStatsHTTPEndpointCardinalityLimit(limit int, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if limit <= 0 {
		log.Warn("ignoring DD_TRACE_STATS_HTTP_ENDPOINT_CARDINALITY_LIMIT: non-positive value %d", limit) //errtrack:ignore invalid programmatic configuration
		return
	}
	if c.checkProductConflict("DD_TRACE_STATS_HTTP_ENDPOINT_CARDINALITY_LIMIT", origin, limit, product...) {
		return
	}
	c.statsHTTPEndpointCardinalityLimit = limit
	configtelemetry.Report("DD_TRACE_STATS_HTTP_ENDPOINT_CARDINALITY_LIMIT", limit, origin)
}

func (c *Config) StatsPeerTagsCardinalityLimit() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.statsPeerTagsCardinalityLimit
}

func (c *Config) SetStatsPeerTagsCardinalityLimit(limit int, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if limit <= 0 {
		log.Warn("ignoring DD_TRACE_STATS_PEER_TAGS_CARDINALITY_LIMIT: non-positive value %d", limit) //errtrack:ignore invalid programmatic configuration
		return
	}
	if c.checkProductConflict("DD_TRACE_STATS_PEER_TAGS_CARDINALITY_LIMIT", origin, limit, product...) {
		return
	}
	c.statsPeerTagsCardinalityLimit = limit
	configtelemetry.Report("DD_TRACE_STATS_PEER_TAGS_CARDINALITY_LIMIT", limit, origin)
}

func (c *Config) StatsOriginCardinalityLimit() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.statsOriginCardinalityLimit
}

func (c *Config) SetStatsOriginCardinalityLimit(limit int, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if limit <= 0 {
		log.Warn("ignoring DD_TRACE_STATS_ORIGIN_CARDINALITY_LIMIT: non-positive value %d", limit) //errtrack:ignore invalid programmatic configuration
		return
	}
	if c.checkProductConflict("DD_TRACE_STATS_ORIGIN_CARDINALITY_LIMIT", origin, limit, product...) {
		return
	}
	c.statsOriginCardinalityLimit = limit
	configtelemetry.Report("DD_TRACE_STATS_ORIGIN_CARDINALITY_LIMIT", limit, origin)
}

func (c *Config) LogDirectory() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.logDirectory
}

func (c *Config) SetLogDirectory(directory string, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_TRACE_LOG_DIRECTORY", origin, directory, product...) {
		return
	}
	c.logDirectory = directory
	configtelemetry.Report("DD_TRACE_LOG_DIRECTORY", directory, origin)
}

func (c *Config) ReportHostname() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.reportHostname
}

func (c *Config) Hostname() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.hostname
}

func (c *Config) SetHostname(hostname string, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_TRACE_SOURCE_HOSTNAME", origin, hostname, product...) {
		return
	}
	c.hostname = hostname
	c.reportHostname = true
	configtelemetry.Report("DD_TRACE_SOURCE_HOSTNAME", hostname, origin)
}

func (c *Config) HostnameLookupError() error {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.hostnameLookupError
}

func (c *Config) Version() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.version
}

func (c *Config) SetVersion(version string, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_VERSION", origin, version, product...) {
		return
	}
	c.version = version
	configtelemetry.Report("DD_VERSION", version, origin)
}

func (c *Config) UniversalVersion() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.universalVersion
}

func (c *Config) SetUniversalVersion(enabled bool, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_TRACE_UNIVERSAL_VERSION_ENABLED", origin, enabled, product...) {
		return
	}
	c.universalVersion = enabled
	configtelemetry.Report("DD_TRACE_UNIVERSAL_VERSION_ENABLED", enabled, origin)
}

func (c *Config) Env() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.env
}

func (c *Config) SetEnv(env string, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_ENV", origin, env, product...) {
		return
	}
	c.env = env
	configtelemetry.Report("DD_ENV", env, origin)
}

func (c *Config) Site() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.site
}

func (c *Config) SetSite(site string, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_SITE", origin, site, product...) {
		return
	}
	c.site = site
	configtelemetry.Report("DD_SITE", site, origin)
}

// SetFeatureFlags adds to the feature flag set. No cross-product gate because this is additive, not a replacement.
func (c *Config) SetFeatureFlags(features []string, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	if c.featureFlags == nil {
		c.featureFlags = make(map[string]struct{})
	}
	for _, feat := range features {
		feat = strings.TrimSpace(feat)
		if feat == "" {
			continue
		}
		c.featureFlags[feat] = struct{}{}
	}
	all := make([]string, 0, len(c.featureFlags))
	for feat := range c.featureFlags {
		all = append(all, feat)
	}
	c.mu.Unlock()

	configtelemetry.Report("DD_TRACE_FEATURES", strings.Join(all, ","), origin)
}

func (c *Config) FeatureFlags() map[string]struct{} {
	c.mu.RLock()
	defer c.mu.RUnlock()
	// Return a copy to prevent external modification
	result := make(map[string]struct{}, len(c.featureFlags))
	maps.Copy(result, c.featureFlags)
	return result
}

// HasFeature performs a single feature flag lookup without copying the underlying map.
// This is better than FeatureFlags() for hot paths (e.g., span creation) to avoid per-call allocations.
func (c *Config) HasFeature(feat string) bool {
	c.mu.RLock()
	ff := c.featureFlags
	if ff == nil {
		c.mu.RUnlock()
		return false
	}
	_, ok := ff[strings.TrimSpace(feat)]
	c.mu.RUnlock()
	return ok
}

// ServiceMappings returns a copy of the service mappings map. If no service mappings are set, returns nil.
func (c *Config) ServiceMappings() map[string]string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	// Return a copy to prevent external modification
	if c.serviceMappings == nil {
		return nil
	}
	result := make(map[string]string, len(c.serviceMappings))
	maps.Copy(result, c.serviceMappings)
	return result
}

// ServiceMapping performs a single mapping lookup without copying the underlying map.
// This is better than ServiceMappings() for hot paths (e.g., span creation) to avoid per-call allocations.
func (c *Config) ServiceMapping(from string) (to string, ok bool) {
	c.mu.RLock()
	m := c.serviceMappings
	if m == nil {
		c.mu.RUnlock()
		return "", false
	}
	to, ok = m[from]
	c.mu.RUnlock()
	return to, ok
}

// SetServiceMapping adds a single service mapping entry. No cross-product gate because this is additive, not a replacement.
func (c *Config) SetServiceMapping(from, to string, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	if c.serviceMappings == nil {
		c.serviceMappings = make(map[string]string)
	}
	c.serviceMappings[from] = to
	all := make([]string, 0, len(c.serviceMappings))
	for k, v := range c.serviceMappings {
		all = append(all, fmt.Sprintf("%s:%s", k, v))
	}
	c.mu.Unlock()

	configtelemetry.Report("DD_SERVICE_MAPPING", strings.Join(all, ","), origin)
}

// SpanAttributeSchemaVersion returns the configured DD_TRACE_SPAN_ATTRIBUTE_SCHEMA version.
// Read on the span-creation hot path; avoids defer to minimise lock cost.
func (c *Config) SpanAttributeSchemaVersion() int {
	c.mu.RLock()
	v := c.spanAttributeSchemaVersion
	c.mu.RUnlock()
	return v
}

// MaxTagsHeaderLen returns the configured cap on the x-datadog-tags header value
// (DD_TRACE_X_DATADOG_TAGS_MAX_LENGTH). A non-positive value disables tags propagation.
func (c *Config) MaxTagsHeaderLen() int {
	c.mu.RLock()
	v := c.maxTagsHeaderLen
	c.mu.RUnlock()
	return v
}

func (c *Config) PeerServiceDefaultsEnabled() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.peerServiceDefaultsEnabled
}

func (c *Config) SetPeerServiceDefaultsEnabled(enabled bool, origin telemetry.Origin) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.peerServiceDefaultsEnabled = enabled
	configtelemetry.Report("DD_TRACE_PEER_SERVICE_DEFAULTS_ENABLED", enabled, origin)
}

// PeerServiceMappings returns a copy of the peer service mappings map. If no mappings are set, returns nil.
// Not intended for hot paths — use PeerServiceMapping for single-key lookups to avoid per-call allocations.
func (c *Config) PeerServiceMappings() map[string]string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.peerServiceMappings == nil {
		return nil
	}
	result := make(map[string]string, len(c.peerServiceMappings))
	maps.Copy(result, c.peerServiceMappings)
	return result
}

// PeerServiceMapping performs a single mapping lookup without copying the underlying map.
// This is better than PeerServiceMappings() for hot paths to avoid per-call allocations.
func (c *Config) PeerServiceMapping(from string) (to string, ok bool) {
	c.mu.RLock()
	m := c.peerServiceMappings
	if m == nil {
		c.mu.RUnlock()
		return "", false
	}
	to, ok = m[from]
	c.mu.RUnlock()
	return to, ok
}

func (c *Config) SetPeerServiceMappings(mappings map[string]string, origin telemetry.Origin) {
	c.mu.Lock()
	c.peerServiceMappings = make(map[string]string, len(mappings))
	maps.Copy(c.peerServiceMappings, mappings)
	all := make([]string, 0, len(c.peerServiceMappings))
	for k, v := range c.peerServiceMappings {
		all = append(all, fmt.Sprintf("%s:%s", k, v))
	}
	c.mu.Unlock()

	configtelemetry.Report("DD_TRACE_PEER_SERVICE_MAPPING", strings.Join(all, ","), origin)
}

func (c *Config) SetPeerServiceMapping(from, to string, origin telemetry.Origin) {
	c.mu.Lock()
	if c.peerServiceMappings == nil {
		c.peerServiceMappings = make(map[string]string)
	}
	c.peerServiceMappings[from] = to
	all := make([]string, 0, len(c.peerServiceMappings))
	for k, v := range c.peerServiceMappings {
		all = append(all, fmt.Sprintf("%s:%s", k, v))
	}
	c.mu.Unlock()

	configtelemetry.Report("DD_TRACE_PEER_SERVICE_MAPPING", strings.Join(all, ","), origin)
}

func (c *Config) RetryInterval() time.Duration {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.retryInterval
}

func (c *Config) SetRetryInterval(interval time.Duration, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_TRACE_RETRY_INTERVAL", origin, interval, product...) {
		return
	}
	c.retryInterval = interval
	configtelemetry.Report("DD_TRACE_RETRY_INTERVAL", interval, origin)
}

func (c *Config) ServiceName() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.serviceName
}

func (c *Config) SetServiceName(name string, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_SERVICE", origin, name, product...) {
		return
	}
	c.serviceName = name
	configtelemetry.Report("DD_SERVICE", name, origin)
}

func (c *Config) CIVisibilityEnabled() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.ciVisibilityEnabled
}

func (c *Config) SetCIVisibilityEnabled(enabled bool, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict(constants.CIVisibilityEnabledEnvironmentVariable, origin, enabled, product...) {
		return
	}
	c.ciVisibilityEnabled = enabled
	configtelemetry.Report(constants.CIVisibilityEnabledEnvironmentVariable, enabled, origin)
}

// CIVisibilityAgentless returns the raw DD_CIVISIBILITY_AGENTLESS_ENABLED value.
// Only valid inside a CIVisibilityEnabled() block; prefer CIVisibilityAgentlessActive() elsewhere.
func (c *Config) CIVisibilityAgentless() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.ciVisibilityAgentless
}

func (c *Config) CIVisibilityNoopTracer() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.ciVisibilityNoopTracer
}

// CIVisibilityAgentlessActive reports whether agentless CI Visibility mode is in effect.
// Agentless is only meaningful when CI Visibility itself is enabled.
func (c *Config) CIVisibilityAgentlessActive() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.ciVisibilityEnabled && c.ciVisibilityAgentless
}

func (c *Config) LogsOTelEnabled() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.logsOTelEnabled
}

// OTelSDKDisabled reports whether OTEL_SDK_DISABLED=true is set.
func (c *Config) OTelSDKDisabled() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.otelSDKDisabled
}

func (c *Config) SetLogsOTelEnabled(enabled bool, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_LOGS_OTEL_ENABLED", origin, enabled, product...) {
		return
	}
	c.logsOTelEnabled = enabled
	configtelemetry.Report("DD_LOGS_OTEL_ENABLED", enabled, origin)
}

func (c *Config) BLRPMaxQueueSize() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.blrpMaxQueueSize
}

func (c *Config) BLRPScheduleDelay() time.Duration {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.blrpScheduleDelay
}

func (c *Config) BLRPExportTimeout() time.Duration {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.blrpExportTimeout
}

func (c *Config) BLRPMaxExportBatchSize() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.blrpMaxExportBatchSize
}

// OTLPLogsProtocol returns "http/protobuf" (default), "http", "http/json" or "grpc".
func (c *Config) OTLPLogsProtocol() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.otlpLogsProtocol
}

// OTLPLogsEndpoint returns an endpoint that parses as a URL, or "" to use the agent.
func (c *Config) OTLPLogsEndpoint() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.otlpLogsEndpoint
}

// OTLPLogsHTTPURL returns the resolved HTTP logs URL, or an empty string when
// the exporter should derive its endpoint from the agent configuration.
func (c *Config) OTLPLogsHTTPURL() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.otlpLogsHTTPURL
}

// OTLPLogsAgentHTTPEndpoint returns the host:port, path, and insecure flag the
// HTTP logs exporter uses when OTLPLogsHTTPURL is empty.
func (c *Config) OTLPLogsAgentHTTPEndpoint() (endpoint, path string, insecure bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	endpoint, insecure = c.otlpLogsAgentEndpoint(otlpDefaultPort)
	return endpoint, otlpLogsPath, insecure
}

// OTLPLogsGRPCEndpoint returns the gRPC logs exporter target and insecure flag.
// The target is only the host of OTLPLogsEndpoint, or the agent host when the
// endpoint is empty. Like the OTel SDK, any scheme other than https is
// insecure; an endpoint without a scheme returns false and leaves transport
// security to the SDK default and OTEL_EXPORTER_OTLP_INSECURE.
func (c *Config) OTLPLogsGRPCEndpoint() (target string, insecure bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.otlpLogsEndpoint == "" {
		return c.otlpLogsAgentEndpoint(otlpDefaultGRPCPort)
	}
	// otlpLogsEndpoint is validated to parse as a URL.
	u, _ := url.Parse(c.otlpLogsEndpoint)
	return cmp.Or(u.Host, u.Path), u.Scheme != "" && u.Scheme != URLSchemeHTTPS
}

// otlpLogsAgentEndpoint returns the agent host with the given port: the agent
// URL host, then DD_AGENT_HOST, then localhost. c.mu must be held.
func (c *Config) otlpLogsAgentEndpoint(port string) (endpoint string, insecure bool) {
	if u := c.agentURL; u != nil && u.Hostname() != "" {
		return net.JoinHostPort(u.Hostname(), port), u.Scheme == URLSchemeHTTP || u.Scheme == URLSchemeUnix
	}
	return net.JoinHostPort(cmp.Or(c.agentHost, internal.DefaultAgentHostname), port), true
}

// OTLPLogsHeaders returns a copy of the resolved OTLP logs headers.
func (c *Config) OTLPLogsHeaders() map[string]string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return maps.Clone(c.otlpLogsHeaders)
}

// OTLPLogsTimeout returns the OTLP logs export timeout.
func (c *Config) OTLPLogsTimeout() time.Duration {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.otlpLogsTimeout
}

func (c *Config) OTelSemanticsEnabled() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.otelSemanticsEnabled
}

// TraceOTelEnabled reports whether DD_TRACE_OTEL_ENABLED enables the OpenTelemetry API bridge.
func (c *Config) TraceOTelEnabled() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.traceOTelEnabled
}

// SetOTelSemanticsEnabled sets whether OTLP-exported spans should match the pure
// OpenTelemetry SDK, and reports the value to configuration telemetry.
func (c *Config) SetOTelSemanticsEnabled(enabled bool, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_TRACE_OTEL_SEMANTICS_ENABLED", origin, enabled, product...) {
		return
	}
	c.otelSemanticsEnabled = enabled
	configtelemetry.Report("DD_TRACE_OTEL_SEMANTICS_ENABLED", enabled, origin)
	c.applyOTelSemanticsOverrides()
}

// ResolveOTelSemanticsConfig recomputes configuration values that depend on
// other values set at different stages of configuration.
func (c *Config) ResolveOTelSemanticsConfig() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.otelSemanticsEnabled {
		return
	}
	if c.otlpTraceURLDerivedFromAgent {
		c.otlpTraceURL = resolveOTLPSignalURL("", resolveOTLPEndpoint(c.agentURL, ""), otlpTracesPath, false)
	}
	c.disableAutomaticPeerService()
}

// TODO: Consider a mechanism for declaring rules and dependencies between
// settings. provider.Provider resolves configuration sources independently for
// each key, but modes such as OTel semantics require specific effective values
// across several settings. tracer.StartOption values can change their inputs
// after loadConfig returns. A resolver could apply declared rules in loadConfig
// and again after all tracer.StartOption values have been applied, centralizing
// conflict warnings and telemetry reported with telemetry.OriginCalculated.

// applyOTelSemanticsOverrides applies settings required by OpenTelemetry
// semantic conventions after their raw values have been resolved.
// The caller must hold c.mu after configuration initialization.
func (c *Config) applyOTelSemanticsOverrides() {
	if !c.otelSemanticsEnabled {
		return
	}
	if c.traceProtocolOverridesOTLP && !c.otlpExportMode {
		telemetrylog.Warn("Enabling DD_TRACE_OTEL_SEMANTICS_ENABLED overrode DD_TRACE_AGENT_PROTOCOL_VERSION's OTLP opt-out")
	}
	c.otlpExportMode = true
	configtelemetry.Report("OTEL_TRACES_EXPORTER", "otlp", telemetry.OriginCalculated)
	if c.spanAttributeSchemaVersion != 0 {
		c.spanAttributeSchemaVersion = 0
		telemetrylog.Warn("Enabling DD_TRACE_OTEL_SEMANTICS_ENABLED overrode DD_TRACE_SPAN_ATTRIBUTE_SCHEMA to v0")
		configtelemetry.Report("DD_TRACE_SPAN_ATTRIBUTE_SCHEMA", "v0", telemetry.OriginCalculated)
	}
	c.disableAutomaticPeerService()
}

// disableAutomaticPeerService disables automatic peer.service calculation as required by OTel semantics.
// The caller must hold c.mu after configuration initialization.
func (c *Config) disableAutomaticPeerService() {
	if !c.peerServiceDefaultsEnabled {
		return
	}
	c.peerServiceDefaultsEnabled = false
	telemetrylog.Warn("Enabling DD_TRACE_OTEL_SEMANTICS_ENABLED overrode DD_TRACE_PEER_SERVICE_DEFAULTS_ENABLED to false")
	configtelemetry.Report("DD_TRACE_PEER_SERVICE_DEFAULTS_ENABLED", false, telemetry.OriginCalculated)
}

// RequestedTraceProtocol returns the Datadog trace protocol version to use for
// /vX/traces (TraceProtocolV04 or TraceProtocolV1). It reflects what has been
// asked for, by the user or by a derived override; it carries no information
// about whether the trace-agent actually supports that protocol. Callers that
// need the protocol in effect on the wire must combine this with agent
// capability. It is independent of stats computation: both native Client-Side
// Stats and OTLP span metrics are signalled out-of-band (the
// Datadog-Client-Computed-Stats header and the separate /v0.6/stats endpoint)
// and are handled identically by the Agent on either protocol.
func (c *Config) RequestedTraceProtocol() float64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.traceProtocol
}

// TraceProtocolOrigin reports where the requested trace protocol came from.
func (c *Config) TraceProtocolOrigin() telemetry.Origin {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.traceProtocolOrigin
}

// SetTraceProtocol sets the requested trace protocol version. It never
// expresses an agent-capability downgrade: callers that need to report the
// wire protocol actually in use should call ReportEffectiveTraceProtocol
// instead, which does not mutate the requested value.
func (c *Config) SetTraceProtocol(v float64, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_TRACE_AGENT_PROTOCOL_VERSION", origin, v, product...) {
		return
	}
	c.traceProtocol = v
	c.traceProtocolOrigin = origin
	// Report the wire-version string, not the float64. The env-var load path
	// reports this key through the provider as the raw string ("1.0"), so
	// reporting a float64 here made the same telemetry key arrive with two
	// different types depending on which source last set it.
	configtelemetry.Report("DD_TRACE_AGENT_PROTOCOL_VERSION", TraceProtocolVersionString(v), origin)
}

// ReportEffectiveTraceProtocol records the wire protocol version actually in
// use (the requested protocol, downgraded when the agent lacks support) for
// DD_TRACE_AGENT_PROTOCOL_VERSION config telemetry. It reports only when the
// value changes from the last report, so periodic re-evaluation (e.g. on an
// agent-info poll) cannot inflate config-telemetry seqIDs. It does NOT modify
// the value returned by RequestedTraceProtocol. Returns true if this call
// changed the recorded value.
func (c *Config) ReportEffectiveTraceProtocol(v float64) bool {
	next := math.Float64bits(v)
	for {
		prev := c.effectiveTraceProtocolBits.Load()
		if prev == next {
			return false
		}
		if c.effectiveTraceProtocolBits.CompareAndSwap(prev, next) {
			configtelemetry.Report("DD_TRACE_AGENT_PROTOCOL_VERSION", TraceProtocolVersionString(v), telemetry.OriginCalculated)
			return true
		}
	}
}

// ReportEffectiveStatsComputation records whether client-side stats are
// actually being computed — which can differ from the configured
// DD_TRACE_STATS_COMPUTATION_ENABLED when an agent-capability workaround
// forces them on — for DD_TRACE_STATS_COMPUTATION_ENABLED config telemetry.
// Like ReportEffectiveTraceProtocol it reports only on change, so periodic
// re-evaluation cannot inflate config-telemetry seqIDs. It does NOT modify
// the value returned by StatsComputationEnabled. Returns true if this call
// changed the recorded value.
func (c *Config) ReportEffectiveStatsComputation(enabled bool) bool {
	next := uint32(1)
	if enabled {
		next = 2
	}
	for {
		prev := c.effectiveStatsComputation.Load()
		if prev == next {
			return false
		}
		if c.effectiveStatsComputation.CompareAndSwap(prev, next) {
			configtelemetry.Report("DD_TRACE_STATS_COMPUTATION_ENABLED", enabled, telemetry.OriginCalculated)
			return true
		}
	}
}

func (c *Config) OTLPTraceURL() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.otlpTraceURL
}

func (c *Config) OTLPEndpoint() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.otlpEndpoint
}

func (c *Config) OTLPExportMode() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.otlpExportMode
}

func (c *Config) SetOTLPExportMode(v bool, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("OTEL_TRACES_EXPORTER", origin, v, product...) {
		return
	}
	if c.otelSemanticsEnabled && !v {
		configtelemetry.Report("OTEL_TRACES_EXPORTER", "otlp", telemetry.OriginCalculated)
		return
	}
	c.otlpExportMode = v
	configtelemetry.Report("OTEL_TRACES_EXPORTER", v, origin)
}

func (c *Config) OTLPExportMetricsMode() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.otlpExportMetricsMode
}

func (c *Config) SetOTLPExportMetricsMode(v bool, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("OTEL_METRICS_EXPORTER", origin, v, product...) {
		return
	}
	c.otlpExportMetricsMode = v
	configtelemetry.Report("OTEL_METRICS_EXPORTER", v, origin)
}

// OTLPTraceHeaders returns a copy of the resolved OTLP trace headers, including Content-Type.
// Safe to return the full map because it is not called in hot paths.
func (c *Config) OTLPTraceHeaders() map[string]string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return maps.Clone(c.otlpTraceHeaders)
}

// OTLPSpanMetricsEnabled reports whether OTLP span metrics export is explicitly enabled.
func (c *Config) OTLPSpanMetricsEnabled() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.otlpSpanMetricsEnabled != nil {
		return *c.otlpSpanMetricsEnabled
	}
	return false
}

func (c *Config) SetOTLPSpanMetricsEnabled(enabled bool, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("OTEL_TRACES_SPAN_METRICS_ENABLED", origin, enabled, product...) {
		return
	}
	v := enabled
	c.otlpSpanMetricsEnabled = &v
	configtelemetry.Report("OTEL_TRACES_SPAN_METRICS_ENABLED", enabled, origin)
}

func (c *Config) OTLPMetricsURL() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.otlpMetricsURL
}

// OTLPMetricsHeaders returns a copy of the resolved OTLP metrics headers map.
func (c *Config) OTLPMetricsHeaders() map[string]string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return maps.Clone(c.otlpMetricsHeaders)
}

func (c *Config) OTLPMetricsFlushInterval() time.Duration {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.otlpMetricsFlushInterval
}

// OTLPMetricsProtocol returns the OTLP export protocol for metrics ("http/json" or "http/protobuf").
func (c *Config) OTLPMetricsProtocol() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.otlpMetricsProtocol
}

// OTLPLogsCompression returns "none" (default) or "gzip".
func (c *Config) OTLPLogsCompression() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.otlpLogsCompression
}

// RuntimeMetricsCompression returns "none" (default) or "gzip".
func (c *Config) RuntimeMetricsCompression() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.runtimeMetricsCompression
}

// OTLPTLSFiles holds the paths of the OTLP TLS files of one configuration level
// (signal-specific or shared). A path is empty when its key is unset.
type OTLPTLSFiles struct {
	// Certificate is the CA file used to verify the server.
	Certificate string
	// ClientCertificate and ClientKey are the client certificate and key files for mTLS.
	ClientCertificate, ClientKey string
}

// OTLPLogsTLSFiles returns the OTLP TLS file paths set for logs only, and the ones
// shared by every OTLP signal.
func (c *Config) OTLPLogsTLSFiles() (signal, generic OTLPTLSFiles) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.otlpLogsTLS, c.otlpLogsGenericTLS
}

// RuntimeMetricsTLSFiles returns the OTLP TLS file paths set for metrics only, and the ones
// shared by every OTLP signal.
func (c *Config) RuntimeMetricsTLSFiles() (signal, generic OTLPTLSFiles) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.runtimeMetricsTLS, c.runtimeMetricsGenericTLS
}

// RuntimeMetricsProtocol returns "http/protobuf" (default), "http", "http/json" or "grpc".
func (c *Config) RuntimeMetricsProtocol() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.runtimeMetricsProtocol
}

func (c *Config) RuntimeMetricsHTTPEndpoint() (endpoint, path string, insecure bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.runtimeMetricsHTTPEndpoint, c.runtimeMetricsHTTPPath, c.runtimeMetricsInsecure
}

func (c *Config) RuntimeMetricsGRPCEndpoint() (endpoint string, insecure bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.runtimeMetricsGRPCEndpoint, c.runtimeMetricsInsecure
}

// RuntimeMetricsHTTPURL returns the URL the HTTP runtime metrics exporter posts to.
func (c *Config) RuntimeMetricsHTTPURL() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return (&url.URL{Scheme: otlpScheme(c.runtimeMetricsInsecure), Host: c.runtimeMetricsHTTPEndpoint, Path: c.runtimeMetricsHTTPPath}).String()
}

// RuntimeMetricsGRPCURL returns the URL of the gRPC runtime metrics exporter target.
func (c *Config) RuntimeMetricsGRPCURL() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return otlpScheme(c.runtimeMetricsInsecure) + "://" + c.runtimeMetricsGRPCEndpoint
}

func otlpScheme(insecure bool) string {
	if insecure {
		return URLSchemeHTTP
	}
	return URLSchemeHTTPS
}

func (c *Config) RuntimeMetricsHeaders() map[string]string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return maps.Clone(c.runtimeMetricsHeaders)
}

func (c *Config) RuntimeMetricsExportInterval() time.Duration {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.runtimeMetricsExportInterval
}

func (c *Config) RuntimeMetricsExportTimeout() time.Duration {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.runtimeMetricsExportTimeout
}

func (c *Config) RuntimeMetricsTemporalityPreference() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.runtimeMetricsTemporality
}

// RuntimeMetricsHistogramAggregation returns the lowercased, unvalidated value of
// OTEL_EXPORTER_OTLP_METRICS_DEFAULT_HISTOGRAM_AGGREGATION, "explicit_bucket_histogram" by default.
func (c *Config) RuntimeMetricsHistogramAggregation() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.runtimeMetricsHistogramAggregation
}

func (c *Config) TraceID128BitEnabled() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.traceID128BitEnabled
}

// APIKey returns the configured Datadog API key (DD_API_KEY).
func (c *Config) APIKey() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.apiKey
}

// AgentTimeout returns the HTTP client timeout used for requests to the Datadog Agent.
func (c *Config) AgentTimeout() time.Duration {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.httpClientTimeout
}

// SetAgentTimeout sets the HTTP client timeout used for requests to the Datadog Agent.
func (c *Config) SetAgentTimeout(timeout time.Duration, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_TRACE_AGENT_TIMEOUT", origin, timeout, product...) {
		return
	}
	c.httpClientTimeout = timeout
	configtelemetry.Report("DD_TRACE_AGENT_TIMEOUT", timeout, origin)
}

// SendRetries returns the configured retry count for payload sends.
func (c *Config) SendRetries() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.sendRetries
}

// SetSendRetries sets the retry count for payload sends.
func (c *Config) SetSendRetries(retries int, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_TRACE_SEND_RETRIES", origin, retries, product...) {
		return
	}
	c.sendRetries = retries
	configtelemetry.Report("DD_TRACE_SEND_RETRIES", retries, origin)
}

func (c *Config) PropagationStyleInject() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.propagationStyleInject
}

func (c *Config) PropagationStyleExtract() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.propagationStyleExtract
}

func (c *Config) PropagationBehaviorExtract() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.propagationBehaviorExtract
}

func (c *Config) PropagationExtractFirst() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.propagationExtractFirst
}

func (c *Config) TraceSamplingRules() []samplingrules.SamplingRule {
	return c.traceSamplingRules.Get()
}

// TraceSamplingRulesConfig returns the DynamicConfig for trace sampling rules.
// Used by the tracer's RC handler to apply remote-config updates.
func (c *Config) TraceSamplingRulesConfig() *DynamicConfig[[]samplingrules.SamplingRule] {
	return c.traceSamplingRules
}

func (c *Config) SetTraceSamplingRules(rules []samplingrules.SamplingRule, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, baselineOrigin := c.traceSamplingRules.Baseline()
	if samplingRulesBlockedByPrecedence("DD_TRACE_SAMPLING_RULES", baselineOrigin, origin) {
		return
	}
	if c.checkProductConflict("DD_TRACE_SAMPLING_RULES", origin, rules, product...) {
		return
	}
	c.traceSamplingRules.setBaseline(rules, origin)
	configtelemetry.Report("trace_sample_rules", rules, origin)
}

func (c *Config) SpanSamplingRules() []samplingrules.SamplingRule {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.spanSamplingRules
}

func (c *Config) SetSpanSamplingRules(rules []samplingrules.SamplingRule, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if samplingRulesBlockedByPrecedence("DD_SPAN_SAMPLING_RULES", c.spanSamplingRulesOrigin, origin) {
		return
	}
	if c.checkProductConflict("DD_SPAN_SAMPLING_RULES", origin, rules, product...) {
		return
	}
	c.spanSamplingRules = rules
	c.spanSamplingRulesOrigin = origin
	configtelemetry.Report("span_sample_rules", rules, origin)
}

func (c *Config) AppKey() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.appKey
}

func (c *Config) LLMObsPromptsCacheTTL() time.Duration {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.llmObsPromptsCacheTTL
}

func (c *Config) LLMObsPromptsFileCacheEnabled() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.llmObsPromptsFileCacheEnabled
}

func (c *Config) LLMObsPromptsCacheDir() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.llmObsPromptsCacheDir
}

func (c *Config) LLMObsPromptsTimeout() time.Duration {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.llmObsPromptsTimeout
}

func (c *Config) CIVisibilityAgentlessURL() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.ciVisibilityAgentlessURL
}

// ExperimentalFlaggingProviderEnabled returns DD_EXPERIMENTAL_FLAGGING_PROVIDER_ENABLED and
// whether it was explicitly set, distinguishing an opted-in legacy customer from one who
// never set it.
func (c *Config) ExperimentalFlaggingProviderEnabled() (enabled, explicit bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.experimentalFlaggingProviderEnabled, c.experimentalFlaggingProviderEnabledSet
}

// FeatureFlagsEnabled returns DD_FEATURE_FLAGS_ENABLED and whether it was explicitly set.
// enabled is only meaningful when explicit is true.
func (c *Config) FeatureFlagsEnabled() (enabled, explicit bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.featureFlagsEnabled == nil {
		return false, false
	}
	return *c.featureFlagsEnabled, true
}

// FlagEvalTelemetryOptOutEnabled returns
// DD_FEATURE_FLAGS_EVALUATION_TELEMETRY_PER_SUBJECT_OPT_OUT_ENABLED.
func (c *Config) FlagEvalTelemetryOptOutEnabled() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.flagEvalTelemetryOptOutEnabled
}

// FeatureFlagsExposuresDatadogLoggingEnabled returns DD_FEATURE_FLAGS_EXPOSURES_DATADOG_LOGGING_ENABLED.
func (c *Config) FeatureFlagsExposuresDatadogLoggingEnabled() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.featureFlagsExposuresDatadogLoggingEnabled
}

// FeatureFlagsExperimentationOptOutMode returns DD_FEATURE_FLAGS_EXPERIMENTATION_OPT_OUT_MODE.
// The provider validates the value after applying its programmatic override.
func (c *Config) FeatureFlagsExperimentationOptOutMode() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.featureFlagsExperimentationOptOutMode
}

// FeatureFlagsConfigurationSource returns DD_FEATURE_FLAGS_CONFIGURATION_SOURCE and whether
// it was explicitly configured, regardless of whether the value itself is blank.
func (c *Config) FeatureFlagsConfigurationSource() (source string, explicit bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.featureFlagsConfigurationSource, c.featureFlagsConfigurationSourceSet
}

// FeatureFlagsAgentlessBaseURL returns DD_FEATURE_FLAGS_CONFIGURATION_SOURCE_AGENTLESS_BASE_URL.
// SENSITIVE: may embed credentials; callers must never log this value.
func (c *Config) FeatureFlagsAgentlessBaseURL() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.featureFlagsAgentlessBaseURL
}

// FeatureFlagsAgentlessPollInterval returns DD_FEATURE_FLAGS_CONFIGURATION_SOURCE_AGENTLESS_POLL_INTERVAL_SECONDS,
// or the default when the configured value was out of range. The value is always positive,
// so callers need not guard a ticker against it.
func (c *Config) FeatureFlagsAgentlessPollInterval() time.Duration {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.featureFlagsAgentlessPollInterval
}

// FeatureFlagsAgentlessRequestTimeout returns DD_FEATURE_FLAGS_CONFIGURATION_SOURCE_AGENTLESS_REQUEST_TIMEOUT_SECONDS,
// or the default when the configured value was out of range. The value is always positive,
// so it is safe to hand to http.Client, which treats a non-positive Timeout as no timeout.
func (c *Config) FeatureFlagsAgentlessRequestTimeout() time.Duration {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.featureFlagsAgentlessRequestTimeout
}

// FlaggingProviderInitTimeout returns DD_EXPERIMENTAL_FLAGGING_PROVIDER_INITIALIZATION_TIMEOUT_MS.
func (c *Config) FlaggingProviderInitTimeout() time.Duration {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.flaggingProviderInitTimeout
}

func (c *Config) SpanPoolEnabled() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.spanPoolEnabled
}

func (c *Config) SetSpanPoolEnabled(enabled bool, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_TRACER_EXPERIMENTAL_SPAN_POOL_ENABLED", origin, enabled, product...) {
		return
	}
	c.spanPoolEnabled = enabled
	configtelemetry.Report("DD_TRACER_EXPERIMENTAL_SPAN_POOL_ENABLED", enabled, origin)
}

// LLMObsEnabled returns DD_LLMOBS_ENABLED.
func (c *Config) LLMObsEnabled() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.llmObsEnabled
}

// SetLLMObsEnabled sets DD_LLMOBS_ENABLED.
func (c *Config) SetLLMObsEnabled(enabled bool, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_LLMOBS_ENABLED", origin, enabled, product...) {
		return
	}
	c.llmObsEnabled = enabled
	configtelemetry.Report("DD_LLMOBS_ENABLED", enabled, origin)
}

// LLMObsMLApp returns DD_LLMOBS_ML_APP.
func (c *Config) LLMObsMLApp() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.llmObsMLApp
}

// SetLLMObsMLApp sets DD_LLMOBS_ML_APP.
func (c *Config) SetLLMObsMLApp(mlApp string, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_LLMOBS_ML_APP", origin, mlApp, product...) {
		return
	}
	c.llmObsMLApp = mlApp
	configtelemetry.Report("DD_LLMOBS_ML_APP", mlApp, origin)
}

// LLMObsProjectName returns DD_LLMOBS_PROJECT_NAME.
func (c *Config) LLMObsProjectName() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.llmObsProjectName
}

// SetLLMObsProjectName sets DD_LLMOBS_PROJECT_NAME.
func (c *Config) SetLLMObsProjectName(name string, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkProductConflict("DD_LLMOBS_PROJECT_NAME", origin, name, product...) {
		return
	}
	c.llmObsProjectName = name
	configtelemetry.Report("DD_LLMOBS_PROJECT_NAME", name, origin)
}

// LLMObsAgentlessEnabled returns DD_LLMOBS_AGENTLESS_ENABLED. It returns nil
// when unset, allowing callers to distinguish an explicit false from unset.
func (c *Config) LLMObsAgentlessEnabled() *bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.llmObsAgentlessEnabled
}

// SetLLMObsAgentlessEnabled sets DD_LLMOBS_AGENTLESS_ENABLED. A nil value
// indicates the setting is unset (tri-state).
func (c *Config) SetLLMObsAgentlessEnabled(v *bool, origin telemetry.Origin, product ...Product) {
	c.mu.Lock()
	defer c.mu.Unlock()
	conflictValue := "unset"
	if v != nil {
		conflictValue = strconv.FormatBool(*v)
	}
	if c.checkProductConflict("DD_LLMOBS_AGENTLESS_ENABLED", origin, conflictValue, product...) {
		return
	}
	c.llmObsAgentlessEnabled = v
	configtelemetry.Report("DD_LLMOBS_AGENTLESS_ENABLED", conflictValue, origin)
}
