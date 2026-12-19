// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package tracer

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"time"

	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace"
	"github.com/tinylib/msgp/msgp"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/internal"
	appsecconfig "github.com/DataDog/dd-trace-go/v2/internal/appsec/config"
	internalconfig "github.com/DataDog/dd-trace-go/v2/internal/config"
	"github.com/DataDog/dd-trace-go/v2/internal/globalconfig"
	"github.com/DataDog/dd-trace-go/v2/internal/locking"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
	"github.com/DataDog/dd-trace-go/v2/internal/namingschema"
	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion"
	"github.com/DataDog/dd-trace-go/v2/internal/otelc"
	"github.com/DataDog/dd-trace-go/v2/internal/otelmetricsinstall"
	"github.com/DataDog/dd-trace-go/v2/internal/processtags"
	"github.com/DataDog/dd-trace-go/v2/internal/stableconfig"
	"github.com/DataDog/dd-trace-go/v2/internal/telemetry"
	telemetrylog "github.com/DataDog/dd-trace-go/v2/internal/telemetry/log"
	"github.com/DataDog/dd-trace-go/v2/internal/urlsanitizer"
	"github.com/DataDog/dd-trace-go/v2/internal/version"

	"github.com/DataDog/datadog-go/v5/statsd"
)

var contribIntegrations = map[string]struct {
	name     string // user readable name for startup logs
	imported bool   // true if the user has imported the integration
}{
	"github.com/99designs/gqlgen":                    {"gqlgen", false},
	"github.com/aerospike/aerospike-client-go/v7":    {"Aerospike", false},
	"github.com/aws/aws-sdk-go":                      {"AWS SDK", false},
	"github.com/aws/aws-sdk-go-v2":                   {"AWS SDK v2", false},
	"github.com/bradfitz/gomemcache":                 {"Memcache", false},
	"cloud.google.com/go/pubsub.v1":                  {"Pub/Sub", false},
	"cloud.google.com/go/pubsub/v2":                  {"Pub/Sub v2", false},
	"github.com/cloudevents/sdk-go/v2":               {"CloudEvents SDK v2", false},
	"github.com/confluentinc/confluent-kafka-go":     {"Kafka (confluent)", false},
	"github.com/confluentinc/confluent-kafka-go/v2":  {"Kafka (confluent) v2", false},
	"connectrpc.com/connect":                         {"Connect RPC", false},
	"database/sql":                                   {"SQL", false},
	"github.com/dimfeld/httptreemux/v5":              {"HTTP Treemux", false},
	"github.com/elastic/go-elasticsearch/v6":         {"Elasticsearch v6", false},
	"github.com/emicklei/go-restful/v3":              {"go-restful v3", false},
	"github.com/gin-gonic/gin":                       {"Gin", false},
	"github.com/globalsign/mgo":                      {"MongoDB (mgo)", false},
	"github.com/go-chi/chi":                          {"chi", false},
	"github.com/go-chi/chi/v5":                       {"chi v5", false},
	"github.com/go-pg/pg/v10":                        {"go-pg v10", false},
	"github.com/go-redis/redis":                      {"Redis", false},
	"github.com/go-redis/redis/v7":                   {"Redis v7", false},
	"github.com/go-redis/redis/v8":                   {"Redis v8", false},
	"go.mongodb.org/mongo-driver":                    {"MongoDB", false},
	"github.com/gocql/gocql":                         {"Cassandra", false},
	"github.com/gofiber/fiber/v2":                    {"Fiber", false},
	"github.com/gomodule/redigo":                     {"Redigo", false},
	"google.golang.org/api":                          {"Google API", false},
	"google.golang.org/grpc":                         {"gRPC", false},
	"github.com/gorilla/mux":                         {"Gorilla Mux", false},
	"gorm.io/gorm.v1":                                {"Gorm v1", false},
	"github.com/graph-gophers/graphql-go":            {"Graph Gophers GraphQL", false},
	"github.com/graphql-go/graphql":                  {"GraphQL-Go GraphQL", false},
	"github.com/hashicorp/consul/api":                {"Consul", false},
	"github.com/hashicorp/vault/api":                 {"Vault", false},
	"github.com/jackc/pgx/v5":                        {"PGX", false},
	"github.com/jmoiron/sqlx":                        {"SQLx", false},
	"github.com/julienschmidt/httprouter":            {"HTTP Router", false},
	"k8s.io/client-go/kubernetes":                    {"Kubernetes", false},
	"github.com/labstack/echo/v4":                    {"echo v4", false},
	"log/slog":                                       {"log/slog", false},
	"github.com/mark3labs/mcp-go":                    {"MCP", false},
	"github.com/miekg/dns":                           {"miekg/dns", false},
	"net/http":                                       {"HTTP", false},
	"gopkg.in/olivere/elastic.v5":                    {"Elasticsearch v5", false},
	"github.com/redis/go-redis/v9":                   {"Redis v9", false},
	"github.com/redis/rueidis":                       {"Rueidis", false},
	"github.com/rs/zerolog":                          {"Zerolog", false},
	"github.com/segmentio/kafka-go":                  {"Kafka v0", false},
	"github.com/IBM/sarama":                          {"IBM sarama", false},
	"github.com/Shopify/sarama":                      {"Shopify sarama", false},
	"github.com/sirupsen/logrus":                     {"Logrus", false},
	"github.com/syndtr/goleveldb":                    {"LevelDB", false},
	"github.com/tidwall/buntdb":                      {"BuntDB", false},
	"github.com/twitchtv/twirp":                      {"Twirp", false},
	"github.com/twmb/franz-go":                       {"franz-go", false},
	"github.com/uptrace/bun":                         {"Bun", false},
	"github.com/urfave/negroni":                      {"Negroni", false},
	"github.com/valyala/fasthttp":                    {"FastHTTP", false},
	"github.com/valkey-io/valkey-go":                 {"Valkey", false},
	"go.uber.org/zap":                                {"Zap", false},
	"github.com/opensearch-project/opensearch-go/v4": {"opensearch-go v4", false},
}

// Supported trace protocols.
const (
	traceProtocolV04 = internalconfig.TraceProtocolV04
	traceProtocolV1  = internalconfig.TraceProtocolV1
)

// config holds the tracer configuration.
type config struct {
	// internalConfig holds a reference to the global configuration singleton.
	internalConfig *internalconfig.Config

	// appsecStartOptions controls the options used when starting appsec features.
	appsecStartOptions []appsecconfig.StartOption

	// agent holds the capabilities of the agent and determines some
	// of the behaviour of the tracer. It is updated atomically so that
	// periodic polling can refresh it without locking the hot path.
	agent atomicAgentFeatures

	// protocolState tracks what the tracer has learned about the Agent's
	// support for /v1.0/traces, as a monotone lattice; see
	// trace_protocol_state.go. (*config).advanceTraceProtocolState is its
	// only mutator. Lives on config rather than tracer so that
	// agentTraceWriter can also advance it: a live send rejected specifically
	// for lacking v1 support is authoritative evidence, on the same footing
	// as a negative /info poll (see
	// (*agentTraceWriter).downgradeAfterRejectedSend).
	protocolState atomic.Int32

	// v1StatsOverrideState is the last surfaced state of the v1.0 stats
	// override as a tri-state (0 = never surfaced, 1 = off, 2 = on), so that
	// re-evaluating on every /info poll surfaces only transitions. See
	// surfaceStatsOverride.
	v1StatsOverrideState atomic.Uint32

	// agentInfoPollInterval overrides the default polling interval for /info.
	// A zero value uses defaultAgentInfoPollInterval.
	agentInfoPollInterval time.Duration

	// integrations reports if the user has instrumented a Datadog integration and
	// if they have a version of the library available to integrate.
	integrations map[string]integrationConfig

	// sampler specifies the sampler that will be used for sampling traces.
	sampler RateSampler

	// ddTransport specifies the Datadog transport used to send msgpack traces and stats to the agent.
	ddTransport ddTransport

	// propagator propagates span context cross-process
	propagator Propagator

	// httpClient specifies the HTTP client to be used by the agent's transport.
	httpClient *http.Client

	// agentTransport, if set, is applied as the HTTP client's round-tripper
	// unconditionally after newConfig builds c.httpClient — including after
	// the orchestrion override that discards any WithHTTPClient value. This
	// escape hatch exists specifically because orchestrion replaces c.httpClient
	// to avoid self-tracing, which would cause test helpers to dial the real
	// network even when an in-process agent is provided. Only test helpers
	// (e.g. tracertest) should set this field.
	agentTransport http.RoundTripper

	// llmobsHTTPClient overrides the llmobsconfig.Config.TracerConfig.HTTPClient
	// that tracer.Start builds when starting LLMObs (so it is not clobbered by the agentTransport-based c.httpClient).
	// For test use only (via ddtrace/x/llmobstest).
	llmobsHTTPClient *http.Client

	// llmobsTestBaseURL overrides the transport base URL and bypasses
	// agent-mode/agentless-mode selection. For use in tests only.
	llmobsTestBaseURL string

	// logger specifies the logger to use when printing errors. If not specified, the "log" package
	// will be used.
	logger Logger

	// statsdClient is set when a user provides a custom statsd client for tracking metrics
	// associated with the runtime and the tracer.
	statsdClient internal.StatsdClient

	// tickChan specifies a channel which will receive the time every time the tracer must flush.
	// It defaults to time.Ticker; replaced in tests.
	tickChan <-chan time.Time

	// tracingAsTransport specifies whether the tracer is running in transport-only mode, where traces are only sent when other products request it.
	tracingAsTransport bool

	// otelRuntimeMetricsShouldBeEnabled reports whether OTel runtime metrics
	// should be started instead of the DD statsd runtime metrics paths.
	otelRuntimeMetricsShouldBeEnabled bool

	// otelMeterProviderInstalled reports whether OTel runtime metrics are
	// exported by the MeterProvider the tracer installed.
	otelMeterProviderInstalled bool
}

// StartOption represents a function that can be provided as a parameter to Start.
type StartOption func(*config)

// newConfig renders the tracer configuration based on defaults, environment variables
// and passed user opts.
func newConfig(opts ...StartOption) (*config, error) {
	c := new(config)
	internalconfig.RecordProductStart(internalconfig.ProductTracer)
	c.internalConfig = internalconfig.CreateNew()

	c.sampler = NewAllSampler()

	if c.internalConfig.TraceAnalyticsEnabled() {
		globalconfig.SetAnalyticsRate(1.0)
	}
	if c.internalConfig.ReportHostname() {
		if err := c.internalConfig.HostnameLookupError(); err != nil {
			return c, fmt.Errorf("unable to look up hostname: %s", err.Error())
		}
	}
	namingschema.LoadFromConfig(c.internalConfig)

	for _, fn := range opts {
		if fn == nil {
			continue
		}
		fn(c)
	}
	rawAgentURL := c.internalConfig.RawAgentURL()
	instrumented := orchestrion.Enabled() || otelc.Enabled()
	if c.httpClient == nil || instrumented {
		if instrumented && c.httpClient != nil {
			// Make sure we don't create http client traces from inside the tracer by using our http client
			// TODO(eliott.bouhana): remove once dd:no-span is implemented
			log.Debug("Compile-time instrumentation is enabled, but a custom HTTP client was provided to tracer.Start. This is not supported and will be ignored.")
		}
		if rawAgentURL != nil && rawAgentURL.Scheme == "unix" {
			// If we're connecting over UDS we can just rely on the agent to provide the hostname
			log.Debug("connecting to agent over unix, do not set hostname on any traces")
			c.httpClient = internal.UDSClient(rawAgentURL.Path, cmp.Or(c.internalConfig.AgentTimeout(), defaultHTTPTimeout))
		} else {
			c.httpClient = internal.DefaultHTTPClient(c.internalConfig.AgentTimeout(), false)
		}
	}
	// Allow test helpers to inject an in-process transport so that tracer
	// bootstrap (e.g. /info discovery) never touches the real network even
	// when orchestrion would otherwise override the HTTP client above.
	// We cannot use WithHTTPClient for this because orchestrion unconditionally
	// replaces c.httpClient to avoid self-tracing. agentTransport is applied
	// last so it always wins. For testing only — see config.agentTransport.
	if c.agentTransport != nil {
		c.httpClient = &http.Client{Transport: c.agentTransport}
	}
	WithGlobalTag(ext.RuntimeID, globalconfig.RuntimeID())(c)
	// TODO: env/version/service fall back to global tags when unset. This runs
	// here (after options) rather than in loadConfig because programmatic
	// WithGlobalTag tags — which outrank DD_TAGS — are only applied once the
	// StartOptions have run. Once env/version/service carry origin information
	// through internal/config, this fallback can move into loadConfig and resolve
	// precedence without the tracer's involvement.
	globalTags := c.internalConfig.GlobalTags()
	_, globalTagsOrigin := c.internalConfig.GlobalTagsConfig().Baseline()
	if c.internalConfig.Env() == "" {
		if v, ok := globalTags["env"]; ok {
			if e, ok := v.(string); ok {
				c.internalConfig.SetEnv(e, globalTagsOrigin, internalconfig.ProductTracer)
			}
		}
	}
	if c.internalConfig.Version() == "" {
		if v, ok := globalTags["version"]; ok {
			if ver, ok := v.(string); ok {
				c.internalConfig.SetVersion(ver, globalTagsOrigin, internalconfig.ProductTracer)
			}
		}
	}
	svcIsUserDefined := true
	if c.internalConfig.ServiceName() == "" {
		if v, ok := globalTags["service"]; ok {
			if s, ok := v.(string); ok {
				c.internalConfig.SetServiceName(s, globalTagsOrigin, internalconfig.ProductTracer)
				globalconfig.SetServiceName(s)
			}
		} else {
			// There is not an explicit service set, default to binary name.
			// In this case, don't set a global service name so the contribs continue using their defaults.
			c.internalConfig.SetServiceName(filepath.Base(os.Args[0]), internalconfig.OriginDefault, internalconfig.ProductTracer)
			svcIsUserDefined = false
		}
	} else {
		globalconfig.SetServiceName(c.internalConfig.ServiceName())
	}
	processtags.SetServiceNameTag(c.internalConfig.ServiceName(), svcIsUserDefined)
	if c.ddTransport == nil {
		agentURL := c.internalConfig.AgentURL().String()
		headers := traceTransportHeaders(c.internalConfig)
		c.ddTransport = newHTTPTransport(agentURL, c.httpClient, headers)
	}
	if c.propagator == nil {
		extractFirst := c.internalConfig.PropagationExtractFirst()
		c.propagator = NewPropagator(&PropagatorConfig{
			MaxTagsHeaderLen: c.internalConfig.MaxTagsHeaderLen(),
			InjectStyle:      c.internalConfig.PropagationStyleInject(),
			ExtractStyle:     c.internalConfig.PropagationStyleExtract(),
			BehaviorExtract:  c.internalConfig.PropagationBehaviorExtract(),
			ExtractFirst:     &extractFirst,
		})
	}
	if c.logger != nil {
		log.UseLogger(c.logger)
	}
	// Always apply the level, so that restarting without one restores the default.
	log.SetLevel(c.internalConfig.LogLevel())
	// Check if CI Visibility mode is enabled
	if c.internalConfig.CIVisibilityEnabled() {
		// Increase timeout up to 45 seconds (same as other tracers in CIVis mode)
		c.internalConfig.SetAgentTimeout(time.Second*45, internalconfig.OriginCalculated)
		c.internalConfig.SetLogStartup(false, internalconfig.OriginCalculated) // If we are in CI Visibility mode we don't want to log the startup to stdout to avoid polluting the output
		ciTransport := newCiVisibilityTransport(c)                             // Create a default CI Visibility Transport
		c.ddTransport = ciTransport                                            // Replace the default transport with the CI Visibility transport
	}

	// if using stdout or traces are disabled or we are in ci visibility agentless mode, agent is disabled
	agentDisabled := c.internalConfig.LogToStdout() || !c.internalConfig.TracingEnabled() || c.internalConfig.CIVisibilityAgentlessActive()
	agentURL := c.internalConfig.AgentURL()
	af, protoState := loadAgentFeatures(agentDisabled, agentURL, c.httpClient)
	c.agent.store(af)
	c.advanceTraceProtocolState(protoState)
	// The wire protocol is derived per-use from the requested protocol and the
	// resolved protocol state (see (*config).effectiveTraceProtocol); nothing
	// is baked into the transport or downgraded in config here — only a
	// diagnostic to log and a value to report to config telemetry. Both are
	// skipped when no Datadog trace payload will ever be sent (CI Visibility,
	// log-to-stdout, OTLP export): the protocol derived from this /info
	// response would be meaningless there and could misreport a value that
	// contradicts the user's explicit setting.
	logTraceProtocolDowngrade(c, agentURL, agentDisabled || !c.usesAgentTraceWriter())
	if c.usesAgentTraceWriter() {
		c.internalConfig.ReportEffectiveTraceProtocol(c.effectiveTraceProtocol())
	}

	info, ok := debug.ReadBuildInfo()
	if !ok {
		c.loadContribIntegrations([]*debug.Module{})
	} else {
		c.loadContribIntegrations(info.Deps)
	}
	if c.statsdClient == nil {
		// Push the agent-reported StatsdPort into internal/config so it can
		// fill in the resolved port if no other source provided one. Then
		// mirror the resolved value into globalconfig for contrib readers.
		c.internalConfig.ApplyAgentReportedStatsdPort(af.StatsdPort)
		globalconfig.SetDogstatsdAddr(c.internalConfig.DogstatsdAddr())
	}
	if tracingEnabled, _, _ := stableconfig.Bool("DD_APM_TRACING_ENABLED", true); !tracingEnabled {
		apmTracingDisabled(c)
	}
	// An override the user did not ask for must never be silent. This sits after
	// apmTracingDisabled deliberately: tracingAsTransport is one of the
	// exclusions in forcesStatsForV1Agent and is not set until just above, so
	// surfacing any earlier announces an override that does not actually apply.
	// Every other input to the predicate is resolved before this point.
	c.surfaceStatsOverride(af)
	// Set global 128-bits trace ID generation variable
	traceID128BitEnabled.Store(c.internalConfig.TraceID128BitEnabled())

	c.otelRuntimeMetricsShouldBeEnabled = computeOtelRuntimeMetricsShouldBeEnabled(c)

	// Must run after all startup overrides to DD_TRACE_AGENT_URL and DD_TRACE_PEER_SERVICE_DEFAULTS_ENABLED are applied.
	c.internalConfig.ResolveOTelSemanticsConfig()
	return c, nil
}

func computeOtelRuntimeMetricsShouldBeEnabled(c *config) bool {
	return otelmetricsinstall.StartHook != nil &&
		c.internalConfig.RuntimeMetricsOtelEnabled() &&
		c.internalConfig.OTLPExportMetricsMode() &&
		(c.internalConfig.RuntimeMetricsV2Enabled() || c.internalConfig.RuntimeMetricsEnabled())
}

func apmTracingDisabled(c *config) {
	// Enable tracing as transport layer mode
	// This means to stop sending trace metrics, send one trace per minute and those force-kept by other products
	// using the tracer as transport layer for their data. And finally adding the _dd.apm.enabled=0 tag to all traces
	// to let the backend know that it needs to keep APM UI disabled.
	c.internalConfig.SetGlobalSampleRate(1.0, internalconfig.OriginCalculated)
	c.internalConfig.SetTraceRateLimitPerSecond(1.0/60, internalconfig.OriginCalculated)
	c.tracingAsTransport = true
	WithGlobalTag("_dd.apm.enabled", 0)(c)
	// Disable runtime metrics. In `tracingAsTransport` mode, we'll still
	// tell the agent we computed them, so it doesn't do it either.
	c.internalConfig.SetRuntimeMetricsEnabled(false, internalconfig.OriginCalculated)
	c.internalConfig.SetRuntimeMetricsV2Enabled(false, internalconfig.OriginCalculated)
}

// logTraceProtocolDowngrade logs when a user-requested v1.0 trace protocol is
// denied because the trace-agent does not advertise /v1.0/traces. It logs at
// Warn only when v1.0 was explicitly requested (as opposed to left at its
// default), since the default is v1.0 and an unconditional Warn would fire for
// every user still on a pre-v1 Agent — a fully supported configuration.
// It inspects c.protocolState so that a 404 on /info (protoV04) is treated as
// an affirmative denial, whereas an unreachable agent (protoUnknown) stays silent.
// agentDisabled must already fold in !(*config).usesAgentTraceWriter(): a
// denied v1 is only worth warning about when a Datadog trace payload is
// actually going to be sent.
func logTraceProtocolDowngrade(c *config, agentURL *url.URL, agentDisabled bool) {
	if agentDisabled {
		// No agent in this mode (Lambda, agentless, tracing disabled, CI
		// Visibility, OTLP export); a capability warning would be misleading.
		return
	}
	if c.internalConfig.RequestedTraceProtocol() != traceProtocolV1 || traceProtocolState(c.protocolState.Load()) != protoV04 {
		return // v0.4 was requested, v1 is supported, or support is still unknown.
	}
	// DD_TRACE_AGENT_URL may carry credentials for an authenticated proxy, and
	// unlike the startup log this diagnostic is not gated on
	// DD_TRACE_STARTUP_LOGS, so redact before logging.
	safeURL := urlsanitizer.SanitizeURL(agentURL.String())
	if c.internalConfig.TraceProtocolOrigin() == internalconfig.OriginDefault {
		log.Debug("trace-agent at %s does not expose the %s endpoint; using trace protocol v0.4",
			safeURL, tracesAPIPathV1)
		return
	}
	log.Warn("trace protocol v1.0 was requested but the trace-agent at %s does not expose the %s endpoint; falling back to v0.4. Upgrade the Datadog Agent to enable v1.0.",
		safeURL, tracesAPIPathV1)
}

// traceTransportHeaders returns the headers to send with Datadog agent trace
// transport requests. This does not depend on the trace protocol, so callers
// that only need headers (e.g. the startup diagnostics probe) can call this
// without an extra protocol read.
func traceTransportHeaders(cfg *internalconfig.Config) map[string]string {
	headers := datadogHeaders()
	if cfg.OTLPSpanMetricsEnabled() {
		// Set statically so the header is present on every trace request from startup,
		// before agent /info polling has completed and CanComputeStats becomes true.
		headers["Datadog-Client-Computed-Stats"] = "yes"
	}
	return headers
}

func newStatsdClient(c *config) (internal.StatsdClient, error) {
	if !c.internalConfig.InternalMetricsEnabled() {
		return &statsd.NoOpClientDirect{}, nil
	}
	if c.statsdClient != nil {
		return c.statsdClient, nil
	}
	return internal.NewStatsdClient(c.internalConfig.DogstatsdAddr(), statsTags(c))
}

type integrationConfig struct {
	Instrumented bool   `json:"instrumented"`      // indicates if the user has imported and used the integration
	Available    bool   `json:"available"`         // indicates if the user is using a library that can be used with DataDog integrations
	Version      string `json:"available_version"` // if available, indicates the version of the library the user has
}

// agentFeatures holds information about the trace-agent's capabilities.
// When running WithLambdaMode, a zero-value of this struct will be used
// as features.
type agentFeatures struct {
	// DropP0s reports whether it's ok for the tracer to not send any
	// P0 traces to the agent.
	DropP0s bool

	// Stats reports whether the agent can receive client-computed stats on
	// the /v0.6/stats endpoint.
	Stats bool

	// StatsdPort specifies the Dogstatsd port as provided by the agent.
	// If it's the default, it will be 0, which means 8125.
	StatsdPort int

	// AgentVersion is the version string the trace-agent reports at /info.
	// It may be empty, or not semver at all, for other trace-agent
	// implementations (e.g. serverless) that don't follow the Agent's
	// versioning scheme.
	AgentVersion string

	// featureFlags specifies all the feature flags reported by the trace-agent.
	featureFlags map[string]struct{}

	// peerTags specifies precursor tags to aggregate stats on when client stats is enabled
	peerTags []string

	// traceFilters contains compiled filters advertised by the trace-agent.
	traceFilters *traceFilters

	// defaultEnv is the trace-agent's default env, used for stats calculation if no env override is present
	defaultEnv string

	// metaStructAvailable reports whether the trace-agent can receive spans with the `meta_struct` field.
	metaStructAvailable bool

	// obfuscationVersion reports the trace-agent's version of obfuscation logic. A value of 0 means this field wasn't present.
	obfuscationVersion int

	// spanEvents reports whether the trace-agent can receive spans with the `span_events` field.
	spanEventsAvailable bool

	// evpProxyV2 reports if the trace-agent can receive payloads on the /evp_proxy/v2 endpoint.
	evpProxyV2 bool

	// v1TracesAdvertised reports whether the trace-agent's /info response
	// listed /v1.0/traces. This is a raw observation, refreshed on every poll
	// (see refreshAgentFeatures) — it is NOT itself the wire-format decision.
	// refreshAgentFeatures feeds it into (*config).advanceTraceProtocolState
	// (see trace_protocol_state.go), which is the only thing
	// effectiveTraceProtocol reads. Nothing else should read this field to
	// decide the wire format.
	v1TracesAdvertised bool

	// v1StatsLangUnfixed is agentOmitsLangInV1Stats(AgentVersion), precomputed
	// so the semver comparison stays off the span-finish path. It is a pure
	// function of the version string alone; the protocol condition is
	// applied at read time in forcesStatsForV1Agent, so it cannot
	// desynchronize from v1TracesAdvertised above. Placed in this trailing
	// bool cluster (rather than beside AgentVersion) so it lands in existing
	// padding instead of growing the struct.
	v1StatsLangUnfixed bool

	// hasTelemetryProxy reports whether the trace-agent exposes the /telemetry/proxy/ endpoint.
	// This is only true when the agent has telemetry forwarding enabled (the default).
	// Notably, the Datadog Lambda extension does not expose this endpoint.
	hasTelemetryProxy bool

	// hasRemoteConfig reports whether the trace-agent has remote configuration
	// enabled, as indicated by the presence of /v0.7/config in its endpoints.
	hasRemoteConfig bool

	// reachable reports whether the trace-agent was reachable at startup and
	// responded successfully to the /info endpoint. When false, the agent may
	// simply be unreachable due to a transient startup issue, so the telemetry
	// client should still attempt the agent URL to avoid silently dropping data.
	reachable bool
}

// HasFlag reports whether the agent has set the feat feature flag.
func (a *agentFeatures) HasFlag(feat string) bool {
	_, ok := a.featureFlags[feat]
	return ok
}

// atomicAgentFeatures wraps agentFeatures in an atomic pointer for lock-free
// reads on the hot path. All fields update atomically as a single consistent
// snapshot from one /info response.
type atomicAgentFeatures struct {
	val atomic.Pointer[agentFeatures]
}

func (a *atomicAgentFeatures) load() agentFeatures {
	if p := a.val.Load(); p != nil {
		return *p
	}
	return agentFeatures{}
}

func (a *atomicAgentFeatures) store(f agentFeatures) {
	a.val.Store(&f)
}

// update atomically reads the current snapshot, calls fn with it, and stores
// the result. fn may be called more than once if a concurrent store races the
// CAS; it must therefore be a pure transform with no observable side-effects.
func (a *atomicAgentFeatures) update(fn func(agentFeatures) agentFeatures) {
	for {
		old := a.val.Load()
		var cur agentFeatures
		if old != nil {
			cur = *old
		}
		next := fn(cur)
		if a.val.CompareAndSwap(old, &next) {
			return
		}
	}
}

// errAgentFeaturesNotSupported is returned by fetchAgentFeatures when the
// agent does not expose the /info endpoint (pre-7.28.0 agents). Callers
// should treat this as "no capabilities known" at startup, or "keep the
// previous snapshot" during a poll.
var errAgentFeaturesNotSupported = errors.New("agent does not support /info")

// agentInfoBodyLimit bounds how much of the /info response body the tracer
// reads. A larger body is rejected as a transport/capacity failure, not a
// decode failure.
const agentInfoBodyLimit = 1 << 20

type agentFeaturesDecodeError struct {
	err error
}

func (e *agentFeaturesDecodeError) Error() string {
	return "decoding features: " + e.err.Error()
}
func (e *agentFeaturesDecodeError) Unwrap() error { return e.err }

// fetchAgentFeatures queries the trace-agent's /info endpoint and parses the
// response into an agentFeatures value. It returns an error if the request
// fails or the response cannot be decoded; the caller should retain the
// previous snapshot in that case. A 404 response returns
// errAgentFeaturesNotSupported so callers can distinguish it from a real
// network failure. The request is bound to ctx so callers can cancel it on
// shutdown.
func fetchAgentFeatures(ctx context.Context, agentURL *url.URL, httpClient *http.Client) (agentFeatures, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, agentURL.JoinPath("info").String(), nil)
	if err != nil {
		return agentFeatures{}, fmt.Errorf("creating /info request: %w", err)
	}
	setContainerHeaders(req.Header)
	resp, err := httpClient.Do(req)
	if err != nil {
		return agentFeatures{}, fmt.Errorf("loading features: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		// agent is older than 7.28.0; /info not available
		io.Copy(io.Discard, resp.Body) //nolint:errcheck // best-effort drain for connection reuse
		return agentFeatures{}, errAgentFeaturesNotSupported
	}
	if resp.StatusCode != http.StatusOK {
		return agentFeatures{}, fmt.Errorf("unexpected /info status: %d", resp.StatusCode)
	}
	updateContainerTagsHash(resp.Header)
	type infoResponse struct {
		Version            string   `json:"version"`
		Endpoints          []string `json:"endpoints"`
		ClientDropP0s      bool     `json:"client_drop_p0s"`
		FeatureFlags       []string `json:"feature_flags"`
		PeerTags           []string `json:"peer_tags"`
		SpanMetaStruct     bool     `json:"span_meta_structs"`
		ObfuscationVersion int      `json:"obfuscation_version"`
		SpanEvents         bool     `json:"span_events"`
		FilterTags         struct {
			Require []string `json:"require"`
			Reject  []string `json:"reject"`
		} `json:"filter_tags"`
		FilterTagsRegex struct {
			Require []string `json:"require"`
			Reject  []string `json:"reject"`
		} `json:"filter_tags_regex"`
		IgnoreResources []string `json:"ignore_resources"`
		Config          struct {
			StatsdPort int    `json:"statsd_port"`
			DefaultEnv string `json:"default_env"`
		} `json:"config"`
	}
	var info infoResponse
	// Read the response body before parsing it. A body read can fail mid-stream
	// (connection reset, truncated response, cancellation), and those failures
	// are transport errors, not malformed agent responses — they must stay
	// local-only rather than reach Error Tracking as agentFeaturesDecodeError.
	// One byte is read beyond the limit so an oversized body is rejected here
	// as a capacity failure; a clean EOF at exactly the limit would otherwise
	// hand the decoder truncated JSON and produce a false decode error.
	body, err := io.ReadAll(io.LimitReader(resp.Body, agentInfoBodyLimit+1))
	if err != nil {
		return agentFeatures{}, fmt.Errorf("reading features: %w", err)
	}
	if len(body) > agentInfoBodyLimit {
		return agentFeatures{}, fmt.Errorf("agent info response exceeds %d bytes", agentInfoBodyLimit)
	}
	if err := json.NewDecoder(bytes.NewReader(body)).Decode(&info); err != nil {
		return agentFeatures{}, &agentFeaturesDecodeError{err: err}
	}
	var features agentFeatures
	features.DropP0s = info.ClientDropP0s
	features.StatsdPort = info.Config.StatsdPort
	features.AgentVersion = info.Version
	features.v1StatsLangUnfixed = agentOmitsLangInV1Stats(info.Version)
	features.defaultEnv = info.Config.DefaultEnv
	features.metaStructAvailable = info.SpanMetaStruct
	features.peerTags = info.PeerTags
	features.obfuscationVersion = info.ObfuscationVersion
	features.spanEventsAvailable = info.SpanEvents
	features.traceFilters = newTraceFilters(
		info.FilterTags.Require,
		info.FilterTags.Reject,
		info.FilterTagsRegex.Require,
		info.FilterTagsRegex.Reject,
		info.IgnoreResources,
	)
	for _, endpoint := range info.Endpoints {
		switch endpoint {
		case "/v0.6/stats":
			features.Stats = true
		case "/evp_proxy/v2/":
			features.evpProxyV2 = true
		case "/v1.0/traces":
			features.v1TracesAdvertised = true
		case "/telemetry/proxy/":
			features.hasTelemetryProxy = true
		case "/v0.7/config":
			features.hasRemoteConfig = true
		}
	}
	features.featureFlags = make(map[string]struct{}, len(info.FeatureFlags))
	for _, flag := range info.FeatureFlags {
		features.featureFlags[flag] = struct{}{}
	}
	features.reachable = true
	return features, nil
}

// loadAgentFeatures queries the trace-agent for its capabilities at startup
// and returns the snapshot together with the trace-protocol state it implies:
//   - agent disabled: no agent will ever be asked, so protoV04 is conclusive.
//   - a transient fetch error: no evidence either way, protoUnknown — a later
//     poll can still resolve this in either direction.
//   - a 404 on /info (errAgentFeaturesNotSupported): conclusive, protoV04 —
//     /v1.0/traces support postdates /info support.
//   - a successful response: protoV1 or protoV04 from whether it advertised
//     /v1.0/traces.
func loadAgentFeatures(agentDisabled bool, agentURL *url.URL, httpClient *http.Client) (agentFeatures, traceProtocolState) {
	if agentDisabled {
		// there is no agent; all features off
		return agentFeatures{}, protoV04
	}
	features, err := fetchAgentFeatures(context.Background(), agentURL, httpClient)
	if err != nil {
		if errors.Is(err, errAgentFeaturesNotSupported) {
			return features, protoV04
		}
		if decodeErr, ok := errors.AsType[*agentFeaturesDecodeError](err); ok {
			log.Error("%s", err.Error()) //errtrack:ignore reported by ReportError below
			telemetrylog.ReportError("Failed to decode agent info response", decodeErr.err)
		} else {
			log.Error("%s", err.Error()) //errtrack:ignore agent or network discovery failure
		}
		return features, protoUnknown
	}
	if features.v1TracesAdvertised {
		return features, protoV1
	}
	return features, protoV04
}

// agentEnabled reports whether the tracer should communicate with the agent.
// The agent is considered disabled in serverless (LogToStdout), when the
// tracer itself is disabled, or in CI visibility agentless mode.
func (c *config) agentEnabled() bool {
	return !c.internalConfig.LogToStdout() && c.internalConfig.TracingEnabled() && !c.internalConfig.CIVisibilityAgentlessActive()
}

// usesAgentTraceWriter reports whether newUnstartedTracer will select
// agentTraceWriter as the trace writer, i.e. whether a Datadog v0.4/v1.0
// trace payload will actually be sent to the agent. It must be kept in sync
// with the writer-selection if/else chain there: CI Visibility, log-to-stdout,
// and OTLP export are all selected ahead of the agent writer and never
// encode a Datadog trace payload, so the requested/effective trace protocol
// is meaningless in those modes.
func (c *config) usesAgentTraceWriter() bool {
	return !c.internalConfig.CIVisibilityEnabled() && !c.internalConfig.LogToStdout() && !c.internalConfig.OTLPExportMode()
}

// MarkIntegrationImported labels the given integration as imported
func MarkIntegrationImported(integration string) bool {
	s, ok := contribIntegrations[integration]
	if !ok {
		return false
	}
	s.imported = true
	contribIntegrations[integration] = s
	return true
}

func (c *config) loadContribIntegrations(deps []*debug.Module) {
	integrations := map[string]integrationConfig{}
	for _, s := range contribIntegrations {
		integrations[s.name] = integrationConfig{
			Instrumented: s.imported,
		}
	}
	for _, d := range deps {
		p := d.Path
		s, ok := contribIntegrations[p]
		if !ok {
			continue
		}
		conf := integrations[s.name]
		conf.Available = true
		conf.Version = d.Version
		integrations[s.name] = conf
	}
	c.integrations = integrations
}

// statsComputationRequested reports the tracer's intent to compute
// client-side stats, ignoring any agent-version workaround.
func (c *config) statsComputationRequested() bool {
	return c.internalConfig.HasFeature("discovery") || c.internalConfig.StatsComputationEnabled()
}

// canComputeStats determines whether Client-Side Stats can be computed, which requires:
//   - 'client_drop_p0' is enabled
//   - Trace Agent exposes 'stats' endpoint
//   - Stats Computation is enabled on the tracer (or has 'discovery' FF), OR the
//     v1.0 stats workaround applies (see forcesStatsForV1Agent)
func (c *config) canComputeStats() bool {
	a := c.agent.load()
	return c.canComputeStatsWithAgent(a)
}

func (c *config) canComputeStatsWithAgent(a agentFeatures) bool {
	if !a.Stats || !a.DropP0s {
		// Agent capability gates. forcesStatsForV1Agent sits deliberately
		// inside them: it relaxes the tracer's intent, never the agent's
		// advertised capabilities. An agent that does not accept /v0.6/stats
		// cannot receive client-computed stats at all (POSTing anyway would
		// 404-loop), and one with the probabilistic sampler enabled
		// (client_drop_p0s=false) must keep owning the sampling decision. On
		// such an agent the empty-`lang` aggregation key is accepted as-is:
		// it is a data-quality defect, not data loss, and is not worth
		// overriding an agent capability for.
		return false
	}
	return c.statsComputationRequested() || c.forcesStatsForV1Agent(a)
}

// forcesStatsForV1Agent reports whether client-side stats must be turned on
// against the user's configuration because the tracer is on the v1.0 wire
// protocol and this trace-agent's own v1.0 stats concentrator would aggregate
// stats under an empty `lang` (see agentOmitsLangInV1Stats).
func (c *config) forcesStatsForV1Agent(a agentFeatures) bool {
	if !a.v1StatsLangUnfixed {
		return false
	}
	// Reads only (RequestedTraceProtocol, protocolState) — effectiveTraceProtocol
	// must stay a pure function of those and never consult a
	// client-side-stats predicate, or this and canComputeStatsWithAgent would
	// become circular.
	if c.effectiveTraceProtocol() != traceProtocolV1 {
		return false
	}
	// A no-op when Datadog-Client-Computed-Stats is already sent for another
	// reason (see traceTransportHeaders and transport.go's per-request header
	// logic): the agent then never enters its v1.0 concentrator path, so
	// there is nothing to work around.
	if c.tracingAsTransport || c.internalConfig.OTLPSpanMetricsEnabled() {
		return false
	}
	// In OTLP export mode the stats concentrator is a noopConcentrator (see
	// newTracer), so forcing the override on would enable P0 trace dropping
	// with nothing computing stats to compensate.
	if c.internalConfig.OTLPExportMode() {
		return false
	}
	// CI Visibility cannot use client-computed stats through this workaround
	// at all: even in agent mode (not agentless), ciVisibilityTransport.sendStats
	// is an unconditional no-op, so the agent's buggy v1.0 concentrator is never
	// reached either way. Forcing the override on here would only waste CPU
	// building stats that get discarded, and would wrongly start dropping P0
	// spans for a product whose customers expect full test-span retention.
	if c.internalConfig.CIVisibilityEnabled() {
		return false
	}
	// The Datadog Lambda extension computes trace stats server-side, and
	// contrib/aws/datadog-lambda-go starts the tracer with
	// WithStatsComputation(false) on purpose. Never reverse that.
	return !c.internalConfig.IsLambdaFunction()
}

// statsOverriddenForV1Agent reports whether forcesStatsForV1Agent is the
// reason client-side stats are on — i.e. whether it changed the answer.
// For logging/telemetry only; canComputeStatsWithAgent is the predicate.
//
// Written out rather than expressed as !statsComputationRequested() &&
// canComputeStatsWithAgent(a) to avoid evaluating statsComputationRequested
// twice: canComputeStatsWithAgent already calls it internally.
func (c *config) statsOverriddenForV1Agent(a agentFeatures) bool {
	return !c.statsComputationRequested() && a.Stats && a.DropP0s && c.forcesStatsForV1Agent(a)
}

// surfaceStatsOverride re-evaluates the v1.0 stats workaround against a fresh
// agent snapshot and surfaces it to the log and to config telemetry, but only
// when the answer changes. It is safe — and intended — to call on every /info
// poll: a steady state returns early, so it can neither spam the log nor
// inflate config-telemetry seqIDs.
//
// Re-evaluating is required, not defensive: v1StatsLangUnfixed is deliberately
// left out of refreshAgentFeatures's frozen-field graft list (see
// TestPollAgentInfoLiftsV1StatsWorkaround), so an agent upgraded or rolled back
// under a running tracer changes the answer mid-process. Reporting only at
// startup would let the override engage, or lift, in silence.
//
// It must not be called from inside atomicAgentFeatures.update's transform,
// which has to stay pure: that transform may be re-run on CAS retry.
func (c *config) surfaceStatsOverride(a agentFeatures) {
	next := uint32(1)
	if c.statsOverriddenForV1Agent(a) {
		next = 2
	}
	prev := c.v1StatsOverrideState.Swap(next)
	switch {
	case prev == next: // steady state: nothing to say
	case next == 2:
		c.internalConfig.ReportEffectiveStatsComputation(true)
		log.Warn("client-side stats computation and P0 trace dropping have been enabled because the "+
			"trace-agent reports version %q, whose agent-side stats aggregation for the v1.0 trace "+
			"protocol loses the `lang` dimension. This overrides the configured "+
			"DD_TRACE_STATS_COMPUTATION_ENABLED=false. Upgrade the trace-agent to 7.79.0 or later, or "+
			"set DD_TRACE_AGENT_PROTOCOL_VERSION=0.4, to restore the configured behavior.",
			a.AgentVersion) //errtrack:ignore expected agent compatibility warning
	case prev == 2:
		// Report only on the way back down. Reporting the effective value
		// unconditionally would shadow the user's own origin for
		// DD_TRACE_STATS_COMPUTATION_ENABLED with OriginCalculated at a higher
		// seqID, for every tracer that never hits this workaround.
		c.internalConfig.ReportEffectiveStatsComputation(c.canComputeStatsWithAgent(a))
		log.Info("the v1.0 trace-protocol stats workaround no longer applies (trace-agent version %q); "+
			"client-side stats computation and P0 trace dropping have returned to the configured behavior.",
			a.AgentVersion)
	}
}

// canDropP0s determines whether P0 spans can be dropped.
// Currently equivalent to canComputeStats() as both capabilities are part
// of the Client-Side Stats feature and cannot be enabled independently. This
// also means the v1.0 stats workaround in forcesStatsForV1Agent, once
// enabled, drops P0 traces for agents it targets — an accepted trade-off, not
// an oversight.
func (c *config) canDropP0s() bool {
	return c.canComputeStats()
}

// effectiveTraceProtocol returns the wire protocol in use right now: the
// requested protocol, downgraded to v0.4 unless the tracer has conclusive
// evidence the Agent accepts /v1.0/traces (see traceProtocolState). It is a
// pure function of (requested config, protocol state), re-evaluated on every
// call. Client-side stats are deliberately absent from this check: CSS has no
// bearing on the wire format — the Agent has always accepted v1.0 payloads
// without it.
func (c *config) effectiveTraceProtocol() float64 {
	if c.internalConfig.RequestedTraceProtocol() == traceProtocolV1 && traceProtocolState(c.protocolState.Load()) == protoV1 {
		return traceProtocolV1
	}
	return traceProtocolV04
}

func statsTags(c *config) []string {
	tags := []string{
		"lang:go",
		"lang_version:" + runtime.Version(),
	}
	if v := c.internalConfig.Env(); v != "" {
		tags = append(tags, "env:"+v)
	}
	if v := c.internalConfig.Hostname(); v != "" {
		tags = append(tags, "host:"+v)
	}
	globalTags := c.internalConfig.GlobalTags()
	for k, v := range globalTags {
		if vstr, ok := v.(string); ok {
			tags = append(tags, k+":"+vstr)
		}
	}
	tags = append(tags, processtags.GlobalTags().Slice()...)
	// globalconfig.StatsTags is shared with contrib statsd clients. Process
	// tags are shared too; keep only tracer_version and service tracer-only.
	globalconfig.SetStatsTags(tags)
	tags = append(tags, "tracer_version:"+version.Tag)
	if v := c.internalConfig.ServiceName(); v != "" {
		tags = append(tags, "service:"+v)
	}
	return tags
}

// withNoopStats is used for testing to disable statsd client
func withNoopStats() StartOption {
	return func(c *config) {
		c.statsdClient = &statsd.NoOpClientDirect{}
	}
}

// WithAppSecEnabled specifies whether AppSec features should be activated
// or not.
//
// By default, AppSec features are enabled if `DD_APPSEC_ENABLED` is set to a
// truthy value; and may be enabled by remote configuration if
// `DD_APPSEC_ENABLED` is not set at all.
//
// Using this option to explicitly disable appsec also prevents it from being
// remote activated.
func WithAppSecEnabled(enabled bool) StartOption {
	mode := appsecconfig.ForcedOff
	if enabled {
		mode = appsecconfig.ForcedOn
	}
	return func(c *config) {
		c.appsecStartOptions = append(c.appsecStartOptions, appsecconfig.WithEnablementMode(mode))
	}
}

// WithFeatureFlags specifies a set of feature flags to enable. Please take into account
// that most, if not all features flags are considered to be experimental and result in
// unexpected bugs.
func WithFeatureFlags(feats ...string) StartOption {
	return func(c *config) {
		c.internalConfig.SetFeatureFlags(feats, telemetry.OriginCode)
		log.Info("FEATURES enabled: %s", feats)
	}
}

// WithLogger sets logger as the tracer's error printer.
// Diagnostic and startup tracer logs are prefixed to simplify the search within logs.
// If JSON logging format is required, it's possible to wrap tracer logs using an existing JSON logger with this
// function. To learn more about this possibility, please visit: https://github.com/DataDog/dd-trace-go/issues/2152#issuecomment-1790586933
func WithLogger(logger Logger) StartOption {
	return func(c *config) {
		c.logger = logger
	}
}

// WithDebugStack can be used to globally enable or disable the collection of stack traces when
// spans finish with errors. It is enabled by default. This is a global version of the NoDebugStack
// FinishOption.
func WithDebugStack(enabled bool) StartOption {
	return func(c *config) {
		c.internalConfig.SetDebugStack(enabled, internalconfig.OriginCode)
	}
}

// WithDebugMode enables debug mode on the tracer, resulting in more verbose logging.
func WithDebugMode(enabled bool) StartOption {
	return func(c *config) {
		c.internalConfig.SetDebug(enabled, telemetry.OriginCode)
	}
}

// WithLambdaMode enables lambda mode on the tracer, for use with AWS Lambda.
// This option is only required if the Datadog Lambda Extension is not
// running.
func WithLambdaMode(enabled bool) StartOption {
	return func(c *config) {
		c.internalConfig.SetLogToStdout(enabled, telemetry.OriginCode)
	}
}

// WithSendRetries enables re-sending payloads that are not successfully
// submitted to the agent.  This will cause the tracer to retry the send at
// most `retries` times.
func WithSendRetries(retries int) StartOption {
	return func(c *config) {
		c.internalConfig.SetSendRetries(retries, telemetry.OriginCode)
	}
}

// WithRetryInterval sets the interval, in seconds, for retrying submitting payloads to the agent.
func WithRetryInterval(interval int) StartOption {
	return func(c *config) {
		c.internalConfig.SetRetryInterval(time.Duration(interval)*time.Second, telemetry.OriginCode)
	}
}

// WithPropagator sets an alternative propagator to be used by the tracer.
func WithPropagator(p Propagator) StartOption {
	return func(c *config) {
		c.propagator = p
	}
}

// WithService sets the default service name for the program.
func WithService(name string) StartOption {
	return func(c *config) {
		c.internalConfig.SetServiceName(name, internalconfig.OriginCode, internalconfig.ProductTracer)
		globalconfig.SetServiceName(name)
	}
}

// WithGlobalServiceName causes contrib libraries to use the global service name and not any locally defined service name.
// This is synonymous with `DD_TRACE_REMOVE_INTEGRATION_SERVICE_NAMES_ENABLED`.
func WithGlobalServiceName(enabled bool) StartOption {
	return func(_ *config) {
		namingschema.SetRemoveIntegrationServiceNames(enabled)
	}
}

// WithAgentAddr sets the address where the agent is located. The default is
// localhost:8126. It should contain both host and port.
func WithAgentAddr(addr string) StartOption {
	return func(c *config) {
		c.internalConfig.SetAgentURL(&url.URL{
			Scheme: "http",
			Host:   addr,
		}, telemetry.OriginCode)
	}
}

// WithAgentURL sets the full trace agent URL
func WithAgentURL(agentURL string) StartOption {
	return func(c *config) {
		u, err := url.Parse(agentURL)
		if err != nil {
			if urlErr, ok := errors.AsType[*url.Error](err); ok {
				u, _ = url.Parse(urlErr.URL)
				if u != nil {
					urlErr.URL = u.Redacted()
					log.Warn("Fail to parse Agent URL: %s", urlErr.Err) //errtrack:ignore invalid user configuration
					return
				}
				log.Warn("Fail to parse Agent URL: %s", err.Error()) //errtrack:ignore invalid user configuration
				return
			}
			log.Warn("Fail to parse Agent URL") //errtrack:ignore invalid user configuration
			return
		}
		switch u.Scheme {
		case "http", "https":
			c.internalConfig.SetAgentURL(&url.URL{
				Scheme: u.Scheme,
				Host:   u.Host,
			}, telemetry.OriginCode)
		case "unix":
			c.internalConfig.SetAgentURL(&url.URL{
				Scheme: "unix",
				Path:   u.Path,
			}, telemetry.OriginCode)
		default:
			log.Warn("Unsupported protocol %q in Agent URL %q. Must be one of: http, https, unix.", u.Scheme, agentURL) //errtrack:ignore invalid user configuration
		}
	}
}

// WithAgentTimeout sets the timeout for the agent connection. Timeout is in seconds.
func WithAgentTimeout(timeout int) StartOption {
	return func(c *config) {
		c.internalConfig.SetAgentTimeout(time.Duration(timeout)*time.Second, telemetry.OriginCode)
	}
}

// WithEnv sets the environment to which all traces started by the tracer will be submitted.
// The default value is the environment variable DD_ENV, if it is set.
func WithEnv(env string) StartOption {
	return func(c *config) {
		c.internalConfig.SetEnv(env, telemetry.OriginCode, internalconfig.ProductTracer)
	}
}

// WithServiceMapping determines service "from" to be renamed to service "to".
// This option is is case sensitive and can be used multiple times.
func WithServiceMapping(from, to string) StartOption {
	return func(c *config) {
		c.internalConfig.SetServiceMapping(from, to, telemetry.OriginCode)
	}
}

// WithPeerServiceDefaults sets default calculation for peer.service.
// Related documentation: https://docs.datadoghq.com/tracing/guide/inferred-service-opt-in/?tab=go#apm-tracer-configuration
func WithPeerServiceDefaults(enabled bool) StartOption {
	return func(c *config) {
		c.internalConfig.SetPeerServiceDefaultsEnabled(enabled, telemetry.OriginCode)
	}
}

// WithPeerServiceMapping determines the value of the peer.service tag "from" to be renamed to service "to".
func WithPeerServiceMapping(from, to string) StartOption {
	return func(c *config) {
		c.internalConfig.SetPeerServiceMapping(from, to, telemetry.OriginCode)
	}
}

// WithGlobalTag sets a key/value pair which will be set as a tag on all spans
// created by tracer. This option may be used multiple times.
func WithGlobalTag(k string, v any) StartOption {
	return func(c *config) {
		c.internalConfig.SetGlobalTag(k, v, telemetry.OriginCode, internalconfig.ProductTracer)
	}
}

// WithSampler sets the given sampler to be used with the tracer. By default
// an all-permissive sampler is used.
// Deprecated: Use WithSamplerRate instead. Custom sampling will be phased out in a future release.
func WithSampler(s Sampler) StartOption {
	return func(c *config) {
		c.sampler = &customSampler{s: s}
	}
}

// WithSamplerRate sets the given sampler rate to be used with the tracer.
// The rate must be between 0 and 1. By default an all-permissive sampler rate (1) is used.
func WithSamplerRate(rate float64) StartOption {
	return func(c *config) {
		c.sampler = NewRateSampler(rate)
	}
}

// WithHTTPClient specifies the HTTP client to use when emitting spans to the agent.
func WithHTTPClient(client *http.Client) StartOption {
	return func(c *config) {
		c.httpClient = client
	}
}

// WithUDS configures the HTTP client to dial the Datadog Agent via the specified Unix Domain Socket path.
func WithUDS(socketPath string) StartOption {
	return func(c *config) {
		c.internalConfig.SetAgentURL(&url.URL{
			Scheme: "unix",
			Path:   socketPath,
		}, telemetry.OriginCode)
	}
}

// WithAnalytics allows specifying whether Trace Search & Analytics should be enabled
// for integrations.
func WithAnalytics(on bool) StartOption {
	return func(_ *config) {
		if on {
			globalconfig.SetAnalyticsRate(1.0)
		} else {
			globalconfig.SetAnalyticsRate(math.NaN())
		}
	}
}

// WithAnalyticsRate sets the global sampling rate for sampling APM events.
func WithAnalyticsRate(rate float64) StartOption {
	return func(_ *config) {
		if rate >= 0.0 && rate <= 1.0 {
			globalconfig.SetAnalyticsRate(rate)
		} else {
			globalconfig.SetAnalyticsRate(math.NaN())
		}
	}
}

// WithRuntimeMetrics enables automatic collection of runtime metrics every 10 seconds.
func WithRuntimeMetrics() StartOption {
	return func(cfg *config) {
		telemetry.RegisterAppConfig("runtime_metrics_enabled", true, telemetry.OriginCode)
		cfg.internalConfig.SetRuntimeMetricsEnabled(true, internalconfig.OriginCode)
	}
}

// WithDogstatsdAddr specifies the address to connect to for sending metrics to the Datadog
// Agent. It should be a "host:port" string, or the path to a unix domain socket.If not set, it
// attempts to determine the address of the statsd service according to the following rules:
//  1. Look for /var/run/datadog/dsd.socket and use it if present. IF NOT, continue to #2.
//  2. The host is determined by DD_AGENT_HOST, and defaults to "localhost"
//  3. The port is retrieved from the agent. If not present, it is determined by DD_DOGSTATSD_PORT, and defaults to 8125
//
// This option is in effect when WithRuntimeMetrics is enabled.
func WithDogstatsdAddr(addr string) StartOption {
	return func(cfg *config) {
		cfg.internalConfig.SetDogstatsdAddr(addr, telemetry.OriginCode, internalconfig.ProductTracer)
	}
}

// StatsdClient is the method set the tracer needs from an injected statsd
// client. *statsd.ClientDirect from github.com/DataDog/datadog-go/v5 satisfies
// this at compile time, so passing an incompatible type is a build error
// rather than a silent no-op.
type StatsdClient interface {
	statsd.ClientInterface
	statsd.ClientDirectInterface
}

// WithStatsdClient sets a custom statsd client to be used by the tracer for
// internal metrics. When set, the tracer will not create its own statsd client,
// allowing callers to share a single client across the tracer and application code.
func WithStatsdClient(client StatsdClient) StartOption {
	return func(cfg *config) {
		cfg.statsdClient = client
	}
}

// WithSamplingRules specifies the sampling rates to apply to spans based on the
// provided rules.
func WithSamplingRules(rules []SamplingRule) StartOption {
	return func(cfg *config) {
		var traceRules, spanRules []SamplingRule
		for _, rule := range rules {
			if rule.RuleType() == SamplingRuleSpan {
				spanRules = append(spanRules, rule)
			} else {
				traceRules = append(traceRules, rule)
			}
		}
		if len(traceRules) > 0 {
			cfg.internalConfig.SetTraceSamplingRules(traceRules, telemetry.OriginCode, internalconfig.ProductTracer)
		}
		if len(spanRules) > 0 {
			cfg.internalConfig.SetSpanSamplingRules(spanRules, telemetry.OriginCode, internalconfig.ProductTracer)
		}
	}
}

// WithServiceVersion specifies the version of the service that is running. This will
// be included in spans from this service in the "version" tag, provided that
// span service name and config service name match. Do NOT use with WithUniversalVersion.
func WithServiceVersion(version string) StartOption {
	return func(cfg *config) {
		cfg.internalConfig.SetVersion(version, telemetry.OriginCode, internalconfig.ProductTracer)
		cfg.internalConfig.SetUniversalVersion(false, telemetry.OriginCode, internalconfig.ProductTracer)
	}
}

// WithUniversalVersion specifies the version of the service that is running, and will be applied to all spans,
// regardless of whether span service name and config service name match.
// See: WithService, WithServiceVersion. Do NOT use with WithServiceVersion.
func WithUniversalVersion(version string) StartOption {
	return func(c *config) {
		c.internalConfig.SetVersion(version, telemetry.OriginCode, internalconfig.ProductTracer)
		c.internalConfig.SetUniversalVersion(true, telemetry.OriginCode, internalconfig.ProductTracer)
	}
}

// WithHostname allows specifying the hostname with which to mark outgoing traces.
func WithHostname(name string) StartOption {
	return func(c *config) {
		c.internalConfig.SetHostname(name, telemetry.OriginCode)
	}
}

// WithTraceEnabled allows specifying whether tracing will be enabled
func WithTraceEnabled(enabled bool) StartOption {
	return func(c *config) {
		c.internalConfig.SetTracingEnabled(enabled, telemetry.OriginCode, internalconfig.ProductTracer)
	}
}

// WithLogStartup allows enabling or disabling the startup log.
func WithLogStartup(enabled bool) StartOption {
	return func(c *config) {
		c.internalConfig.SetLogStartup(enabled, internalconfig.OriginCode)
	}
}

// WithProfilerCodeHotspots enables the code hotspots integration between the
// tracer and profiler. This is done by automatically attaching a pprof label
// called "span id" when new spans are created. You should not use this label
// name in your own code when this is enabled. The
// enabled value defaults to the value of the
// DD_PROFILING_CODE_HOTSPOTS_COLLECTION_ENABLED env variable or true.
func WithProfilerCodeHotspots(enabled bool) StartOption {
	return func(c *config) {
		c.internalConfig.SetProfilerHotspotsEnabled(enabled, telemetry.OriginCode)
	}
}

// WithProfilerEndpoints enables the endpoints integration between the tracer
// and profiler. This is done by automatically attaching a pprof label called
// "trace endpoint" holding the resource name of the top-level service span if
// its type is "http", "rpc" or "" (default). You should not use this label
// name in your own code when this is enabled. The enabled value defaults to
// the value of the DD_PROFILING_ENDPOINT_COLLECTION_ENABLED env variable or
// true.
func WithProfilerEndpoints(enabled bool) StartOption {
	return func(c *config) {
		c.internalConfig.SetProfilerEndpoints(enabled, telemetry.OriginCode)
	}
}

// WithDebugSpansMode enables debugging old spans that may have been
// abandoned, which may prevent traces from being set to the Datadog
// Agent, especially if partial flushing is off.
// This setting can also be configured by setting DD_TRACE_DEBUG_ABANDONED_SPANS
// to true. The timeout will default to 10 minutes, unless overwritten
// by DD_TRACE_ABANDONED_SPAN_TIMEOUT.
// This feature is disabled by default. Turning on this debug mode may
// be expensive, so it should only be enabled for debugging purposes.
func WithDebugSpansMode(timeout time.Duration) StartOption {
	return func(c *config) {
		c.internalConfig.SetDebugAbandonedSpans(true, internalconfig.OriginCode)
		c.internalConfig.SetSpanTimeout(timeout, internalconfig.OriginCode)
	}
}

// WithPartialFlushing enables flushing of partially finished traces.
// This is done after "numSpans" have finished in a single local trace at
// which point all finished spans in that trace will be flushed, freeing up
// any memory they were consuming. This can also be configured by setting
// DD_TRACE_PARTIAL_FLUSH_ENABLED to true, which will default to 1000 spans
// unless overriden with DD_TRACE_PARTIAL_FLUSH_MIN_SPANS. Partial flushing
// is disabled by default.
func WithPartialFlushing(numSpans int) StartOption {
	return func(c *config) {
		c.internalConfig.SetPartialFlushEnabled(true, internalconfig.OriginCode)
		c.internalConfig.SetPartialFlushMinSpans(numSpans, internalconfig.OriginCode)
	}
}

// WithPayloadQueueSize sets the size of the buffer that holds finished traces
// waiting to be encoded and sent to the agent. When the queue is full, new
// traces are dropped and reported through the datadog.tracer.traces_dropped
// metric with the reason:queue_full tag. The default is 1000. This can also
// be configured by setting DD_TRACE_PAYLOAD_QUEUE_SIZE. Values outside the
// range 1 to 10000 are ignored and the default is used: a value below 1
// would leave the queue unbuffered and drop almost every trace, and each
// queue slot retains a whole trace chunk until the worker drains it, so a
// larger queue can retain large amounts of memory while the worker is
// stalled.
func WithPayloadQueueSize(size int) StartOption {
	return func(c *config) {
		c.internalConfig.SetPayloadQueueSize(size, internalconfig.OriginCode)
	}
}

// WithStatsComputation enables or disables client-side stats computation,
// allowing the tracer to compute stats from traces. This can reduce network
// traffic to the Datadog Agent, and produce more accurate stats data.
// This can also be configured by setting DD_TRACE_STATS_COMPUTATION_ENABLED.
// Client-side stats is on by default.
//
// This option does not affect the Datadog trace protocol version used to send
// traces; see DD_TRACE_AGENT_PROTOCOL_VERSION.
//
// WithStatsComputation(false) may still be overridden: on the 1.0 protocol,
// against a trace-agent reporting version 7.77.x, 7.78.x, or an unreleased
// 7.79.0 pre-release predating 7.79.0-rc.6, the tracer forces stats
// computation (and P0 trace dropping — the two are not independently
// controllable) on to work around a defect in that agent's own v1.0 stats
// aggregation. See the "Trace Protocol" section of this package's doc.go for
// how to opt out.
func WithStatsComputation(enabled bool) StartOption {
	return func(c *config) {
		c.internalConfig.SetStatsComputationEnabled(enabled, internalconfig.OriginCode)
	}
}

// WithDataStreamsIntakeBufferSize sets the number of slots in the Data Streams
// Monitoring processor's input ring buffer. Once full, new checkpoints and
// Kafka offsets overwrite the oldest unread ones, so raising this value
// trades memory for tolerance to bursts or a slow agent. This can also be
// configured by setting DD_DATA_STREAMS_INTAKE_BUFFER_SIZE. Non-positive
// values are ignored.
func WithDataStreamsIntakeBufferSize(size int) StartOption {
	return func(c *config) {
		c.internalConfig.SetDataStreamsIntakeBufferSize(size, internalconfig.OriginCode)
	}
}

// WithStatsAdditionalTags configures additional tag keys to extract from spans
// and use as extra aggregation dimensions for client-side stats. For example,
// setting tags to []string{"region", "tenant_id"} will cause stats to be
// grouped by those tag values in addition to the standard dimensions.
// This can also be configured by setting DD_TRACE_STATS_ADDITIONAL_TAGS
// (comma-separated list of tag keys).
func WithStatsAdditionalTags(tags []string) StartOption {
	return func(c *config) {
		c.internalConfig.SetStatsAdditionalTags(tags, internalconfig.OriginCode)
	}
}

// WithStatsCardinalityLimit sets the whole-key cardinality limit for client-side stats.
// When the number of distinct aggregation keys in a flush bucket exceeds this limit,
// excess spans are collapsed to a single overflow bucket keyed by "tracer_blocked_value".
// This is the backstop that guarantees a hard memory bound regardless of which field causes explosion.
// Can also be configured via DD_TRACE_STATS_CARDINALITY_LIMIT. Default: 2048.
func WithStatsCardinalityLimit(limit int) StartOption {
	return func(c *config) {
		c.internalConfig.SetStatsWholeKeyCardinalityLimit(limit, internalconfig.OriginCode)
	}
}

// WithStatsResourceCardinalityLimit sets the per-field cardinality limit for the resource field.
// Can also be configured via DD_TRACE_STATS_RESOURCE_CARDINALITY_LIMIT. Default: 1024.
func WithStatsResourceCardinalityLimit(limit int) StartOption {
	return func(c *config) {
		c.internalConfig.SetStatsResourceCardinalityLimit(limit, internalconfig.OriginCode)
	}
}

// WithStatsHTTPEndpointCardinalityLimit sets the per-field cardinality limit for http_endpoint.
// Can also be configured via DD_TRACE_STATS_HTTP_ENDPOINT_CARDINALITY_LIMIT. Default: 512.
func WithStatsHTTPEndpointCardinalityLimit(limit int) StartOption {
	return func(c *config) {
		c.internalConfig.SetStatsHTTPEndpointCardinalityLimit(limit, internalconfig.OriginCode)
	}
}

// WithStatsPeerTagsCardinalityLimit sets the per-field cardinality limit for peer_tags.
// Can also be configured via DD_TRACE_STATS_PEER_TAGS_CARDINALITY_LIMIT. Default: 512.
func WithStatsPeerTagsCardinalityLimit(limit int) StartOption {
	return func(c *config) {
		c.internalConfig.SetStatsPeerTagsCardinalityLimit(limit, internalconfig.OriginCode)
	}
}

// WithStatsOriginCardinalityLimit sets the per-field cardinality limit for origin.
// Can also be configured via DD_TRACE_STATS_ORIGIN_CARDINALITY_LIMIT. Default: 20.
func WithStatsOriginCardinalityLimit(limit int) StartOption {
	return func(c *config) {
		c.internalConfig.SetStatsOriginCardinalityLimit(limit, internalconfig.OriginCode)
	}
}

// WithDynamicInstrumentationEnabled enables or explicitly disables dynamic instrumentation. (Default is false).
func WithDynamicInstrumentationEnabled(enabled bool) StartOption {
	return func(c *config) {
		c.internalConfig.SetDynamicInstrumentationEnabled(enabled, telemetry.OriginCode, internalconfig.ProductTracer)
	}
}

// Tag sets the given key/value pair as a tag on the started Span.
// As with [Span.SetTag], the bytes of string keys and values must not change
// after the call, because they are retained and encoded later.
func Tag(k string, v any) StartSpanOption {
	return func(cfg *StartSpanConfig) {
		if cfg.Tags == nil {
			// Go maps preallocate group storage only for a hint above 8,
			// the runtime's group width. At or below 8, an unsized make is
			// allocation-identical and keeps the compiler's makemap_small
			// fast path, so presizing would only add call overhead.
			if cfg.tagsHint > 8 {
				cfg.Tags = make(map[string]any, cfg.tagsHint)
			} else {
				cfg.Tags = make(map[string]any)
			}
		}
		cfg.Tags[k] = v
	}
}

// WithTags sets the given key/value pairs as tags on the started Span in a
// single call. It clones tags at the moment WithTags is called: mutating
// the map afterward does not change what gets applied, and the same map may
// be safely reused (or mutated) by the caller once WithTags returns. It is
// equivalent to calling Tag for every entry of tags, but avoids allocating
// one closure per tag, which matters when a caller needs to set several
// tags per span on a hot path (e.g. per-request contrib tags).
//
// When used together with WithStartSpanConfig, place WithTags (and any Tag
// call) before WithStartSpanConfig in the option list: WithStartSpanConfig
// aliases the base config's Tags map when no per-call tags have been set
// yet, so a tag write after it would mutate the shared base config's map.
func WithTags(tags map[string]any) StartSpanOption {
	// Snapshot immediately, never nil even for a nil/empty input, so a
	// later WithStartSpanConfig(base) in the same option list always sees a
	// non-nil, distinct Tags map and merges into it (copy) instead of
	// aliasing base's map — see
	// TestWithStartSpanConfigAliasesCachedBaseWhenCalledFirst.
	snapshot := make(map[string]any, len(tags))
	maps.Copy(snapshot, tags)
	return func(cfg *StartSpanConfig) {
		if cfg.Tags == nil {
			// Copy out of snapshot rather than aliasing it: the returned
			// option is meant to be cached and applied to many spans, and
			// cfg.Tags = snapshot would hand every span whose cfg.Tags
			// started nil the same map, so a later Tag() on one span
			// would leak into the others.
			cfg.Tags = make(map[string]any, len(snapshot))
		}
		maps.Copy(cfg.Tags, snapshot)
	}
}

// ServiceName sets the service name on the started span, for example "http.server".
// It takes precedence over a service name supplied by the integration in the same start options.
func ServiceName(name string) StartSpanOption {
	return Tag(ext.ServiceName, name)
}

// ResourceName sets the given resource name on the started span. A resource could
// be an SQL query, a URL, an RPC method or something else.
func ResourceName(name string) StartSpanOption {
	return Tag(ext.ResourceName, name)
}

// SpanType sets the given span type on the started span. Some examples in the case of
// the Datadog APM product could be "web", "db" or "cache".
func SpanType(name string) StartSpanOption {
	return Tag(ext.SpanType, name)
}

// WithSpanLinks sets span links on the started span.
func WithSpanLinks(links []SpanLink) StartSpanOption {
	return func(cfg *StartSpanConfig) {
		cfg.SpanLinks = append(cfg.SpanLinks, links...)
	}
}

var measuredTag = Tag(keyMeasured, 1)

// Measured marks this span to be measured for metrics and stats calculations.
func Measured() StartSpanOption {
	// cache a global instance of this tag: saves one alloc/call
	return measuredTag
}

// WithSpanID sets the SpanID on the started span, instead of using a random number.
// If there is no parent Span (eg from ChildOf), then the TraceID will also be set to the
// value given here.
func WithSpanID(id uint64) StartSpanOption {
	return func(cfg *StartSpanConfig) {
		cfg.SpanID = id
	}
}

// ChildOf tells StartSpan to use the given span context as a parent for the created span.
//
// Deprecated: Use [Span.StartChild] instead.
func ChildOf(ctx *SpanContext) StartSpanOption {
	return func(cfg *StartSpanConfig) {
		cfg.Parent = ctx
	}
}

// childOfIfUnset is [ChildOf] for a parent that was inferred rather than named
// by the caller: it yields to any parent an earlier option already set.
//
// [StartSpanFromContext] uses it for the parent it derives from an *implicit*
// active span, which under Orchestrion may come from goroutine-local storage
// rather than from the context chain. That inference is a guess about which
// scope we are in, so it must not silently discard the parent a caller passed
// explicitly — messaging and RPC integrations extract a parent from the wire
// and pass it as [ChildOf], and losing it splices unrelated traces together.
// The parent snapshotted by [ContextWithSpan] is not inferred and keeps using
// [ChildOf], preserving the long-standing "context wins" contract.
//
// A nil cfg.Parent counts as unset: [ChildOf] cannot express "make this a root"
// (see [StartSpanConfig.Parent]), and integrations do pass ChildOf(nil) when
// extraction is a no-op, e.g. under DD_TRACE_PROPAGATION_BEHAVIOR_EXTRACT=ignore.
func childOfIfUnset(ctx *SpanContext) StartSpanOption {
	return func(cfg *StartSpanConfig) {
		if cfg.Parent == nil {
			cfg.Parent = ctx
		}
	}
}

// withContext associates the ctx with the span.
func withContext(ctx context.Context) StartSpanOption {
	return func(cfg *StartSpanConfig) {
		cfg.Context = ctx
	}
}

// StartTime sets a custom time as the start time for the created span. By
// default a span is started using the creation time.
func StartTime(t time.Time) StartSpanOption {
	return func(cfg *StartSpanConfig) {
		cfg.StartTime = t
	}
}

// AnalyticsRate sets a custom analytics rate for a span. It decides the percentage
// of events that will be picked up by the App Analytics product. It's represents a
// float64 between 0 and 1 where 0.5 would represent 50% of events.
func AnalyticsRate(rate float64) StartSpanOption {
	if math.IsNaN(rate) {
		return func(_ *StartSpanConfig) {}
	}
	return Tag(ext.EventSampleRate, rate)
}

// WithStartSpanConfig merges the given StartSpanConfig into the one used to start the span.
// It is useful when you want to set a common base config, reducing the number of function calls in hot loops.
func WithStartSpanConfig(cfg *StartSpanConfig) StartSpanOption {
	return func(c *StartSpanConfig) {
		// copy cfg into c only if cfg fields are not zero values
		// c fields have precedence, as they may have been set up before running this option
		if c.SpanID == 0 {
			c.SpanID = cfg.SpanID
		}
		if c.Parent == nil {
			c.Parent = cfg.Parent
		}
		if c.Context == nil {
			c.Context = cfg.Context
		}
		if c.SpanLinks == nil {
			c.SpanLinks = cfg.SpanLinks
		}
		if c.StartTime.IsZero() {
			c.StartTime = cfg.StartTime
		}
		// tags are a special case, as we need to merge them
		if c.Tags == nil {
			// if cfg.Tags is nil, this is a no-op
			c.Tags = cfg.Tags
		} else if cfg.Tags != nil {
			maps.Copy(c.Tags, cfg.Tags)
		}
	}
}

// WithHeaderTags enables the integration to attach HTTP request headers as span tags.
// Warning:
// Using this feature can risk exposing sensitive data such as authorization tokens to Datadog.
// Special headers can not be sub-selected. E.g., an entire Cookie header would be transmitted, without the ability to choose specific Cookies.
func WithHeaderTags(headerAsTags []string) StartOption {
	return func(c *config) {
		c.internalConfig.SetHeaderAsTags(headerAsTags, telemetry.OriginCode, internalconfig.ProductTracer)
	}
}

// WithTestDefaults configures the tracer to not send spans to the agent, and to not collect metrics.
// Warning:
// This option should only be used in tests, as it will prevent the tracer from sending spans to the agent.
func WithTestDefaults(statsdClient any) StartOption {
	return func(c *config) {
		if statsdClient == nil {
			statsdClient = &statsd.NoOpClientDirect{}
		}
		c.statsdClient = statsdClient.(internal.StatsdClient)
		c.ddTransport = newDummyTransport()
	}
}

// WithLLMObsEnabled allows to enable LLM Observability (it is disabled by default).
// This is equivalent to the DD_LLMOBS_ENABLED environment variable.
func WithLLMObsEnabled(enabled bool) StartOption {
	return func(c *config) {
		c.internalConfig.SetLLMObsEnabled(enabled, telemetry.OriginCode, internalconfig.ProductTracer)
	}
}

// WithLLMObsMLApp allows to configure the default ML App for LLM Observability.
// It is required to have this configured to use any LLM Observability features.
// This is equivalent to the DD_LLMOBS_ML_APP environment variable.
func WithLLMObsMLApp(mlApp string) StartOption {
	return func(c *config) {
		c.internalConfig.SetLLMObsMLApp(mlApp, telemetry.OriginCode, internalconfig.ProductTracer)
	}
}

// WithLLMObsProjectName allows to configure the default LLM Observability project to use.
// It is required when using the Experiments and Datasets feature.
// This is equivalent to the DD_LLMOBS_PROJECT_NAME environment variable.
func WithLLMObsProjectName(projectName string) StartOption {
	return func(c *config) {
		c.internalConfig.SetLLMObsProjectName(projectName, telemetry.OriginCode, internalconfig.ProductTracer)
	}
}

// WithLLMObsAgentlessEnabled allows to configure LLM Observability to work in agent/agentless mode.
// The default is using the agent if it is available and supports it, otherwise it will default to agentless mode.
// Please note when using agentless mode, a valid DD_API_KEY must also be set.
// This is equivalent to the DD_LLMOBS_AGENTLESS_ENABLED environment variable.
func WithLLMObsAgentlessEnabled(agentlessEnabled bool) StartOption {
	return func(c *config) {
		v := agentlessEnabled
		c.internalConfig.SetLLMObsAgentlessEnabled(&v, telemetry.OriginCode, internalconfig.ProductTracer)
	}
}

// withLLMObsInProcessTransport sets the LLMObs test base URL and injects an
// in-process RoundTripper so that no real network activity occurs during LLMObs
// test requests. testBaseURL is used only for URL path construction.
// Linked with go:linkname from ddtrace/x/llmobstest.
func withLLMObsInProcessTransport(testBaseURL string, rt http.RoundTripper) StartOption {
	return func(c *config) {
		c.llmobsTestBaseURL = testBaseURL
		c.llmobsHTTPClient = &http.Client{Transport: rt}
	}
}

// withAgentTransport injects an in-process HTTP round-tripper for the agent
// transport. It exists because WithHTTPClient cannot be used in tests that run
// under orchestrion: orchestrion unconditionally replaces c.httpClient to
// prevent self-tracing, which would cause the in-process agent transport to be
// discarded and leave the tracer dialing the real network. agentTransport is
// applied after that override in newConfig so it always takes precedence.
// For use in test helpers only.
func withAgentTransport(rt http.RoundTripper) StartOption {
	return func(c *config) {
		c.agentTransport = rt
	}
}

// withForceAgentWriter ensures the tracer uses agentTraceWriter regardless of
// OTEL_TRACES_EXPORTER. Without this, a developer whose shell has
// OTEL_TRACES_EXPORTER=otlp set (e.g. for Claude Code telemetry) would see
// all test spans routed to the remote OTLP endpoint instead of the in-process
// test agent, causing every span-assertion to fail. For use in test helpers only.
func withForceAgentWriter() StartOption {
	return func(c *config) {
		c.internalConfig.SetOTLPExportMode(false, internalconfig.OriginCode)
	}
}

// WithSpanPool controls whether finished spans are recycled via sync.Pool.
// When enabled, spans are pooled for reduced allocation overhead.
// This is equivalent to the DD_TRACER_EXPERIMENTAL_SPAN_POOL_ENABLED environment variable.
func WithSpanPool(enabled bool) StartOption {
	return func(c *config) {
		c.internalConfig.SetSpanPoolEnabled(enabled, telemetry.OriginCode, internalconfig.ProductTracer)
	}
}

// Mock Transport with a real Encoder
type dummyTransport struct {
	mu         locking.RWMutex
	traces     spanLists                // +checklocks:mu
	traceIDs   []uint64                 // +checklocks:mu
	stats      []*pb.ClientStatsPayload // +checklocks:mu
	obfVersion int                      // +checklocks:mu
}

func newDummyTransport() *dummyTransport {
	return &dummyTransport{traces: spanLists{}, obfVersion: -1}
}

func (t *dummyTransport) Len() int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return len(t.traces)
}

func (t *dummyTransport) sendStats(p *pb.ClientStatsPayload, obfVersion int) error {
	t.mu.Lock()
	t.stats = append(t.stats, p)
	t.obfVersion = obfVersion
	t.mu.Unlock()
	return nil
}

func (t *dummyTransport) Stats() []*pb.ClientStatsPayload {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.stats
}

func (t *dummyTransport) ObfuscationVersion() int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.obfVersion
}

func (t *dummyTransport) send(p payload) (io.ReadCloser, error) {
	defer p.Close()
	traces, ids, err := decode(p)
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	t.traces = append(t.traces, traces...)
	t.traceIDs = append(t.traceIDs, ids...)
	t.mu.Unlock()
	ok := io.NopCloser(strings.NewReader("OK"))
	return ok, nil
}

func (t *dummyTransport) endpoint(float64) string {
	return "http://localhost:9/v1.0/traces"
}

// discardTransport drains and discards trace payloads without decoding them.
// It reads the whole body like a real HTTP send would (so encoded-buffer
// lifetime and flush timing stay realistic) but never returns decoded
// spans.
// To use over dummyTransport in benchmarks that measure span creation/encoding
// and doesn't care for decoding overhead that a customer app never performs.
type discardTransport struct{}

var _ ddTransport = discardTransport{}

func (discardTransport) send(p payload) (io.ReadCloser, error) {
	defer p.Close()
	if _, err := io.Copy(io.Discard, p); err != nil {
		return nil, err
	}
	return io.NopCloser(strings.NewReader("OK")), nil
}

func (discardTransport) sendStats(*pb.ClientStatsPayload, int) error {
	return nil
}

func (discardTransport) endpoint(float64) string {
	return "http://localhost:9/v1.0/traces"
}

func decode(p payloadReader) (spanLists, []uint64, error) {
	br := bufio.NewReader(p)
	head, err := br.Peek(1)
	if err == io.EOF || len(head) == 0 {
		return spanLists{}, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	switch first := head[0]; {
	case first == msgpackArray16 || first == msgpackArray32 || first&0xf0 == msgpackArrayFix:
		var traces spanLists
		if err := msgp.Decode(br, &traces); err != nil {
			return nil, nil, err
		}
		ids := make([]uint64, 0, len(traces))
		for _, t := range traces {
			var id uint64
			if len(t) == 0 || t[0] == nil {
				continue
			}
			span := t[0]
			span.mu.Lock()
			id = span.traceID
			span.mu.Unlock()
			ids = append(ids, id)
		}
		return traces, ids, nil
	case first == msgpackMap16 || first == msgpackMap32 || first&0xf0 == msgpackMapFix:
		payload := newPayloadV1()
		payload.buf = make([]byte, 0, p.size())
		if _, err := io.Copy(payload, br); err != nil {
			return nil, nil, err
		}
		if _, err := payload.decodeBuffer(); err != nil {
			return nil, nil, err
		}
		ids := make([]uint64, 0, len(payload.chunks))
		for _, c := range payload.chunks {
			var id uint64
			if len(c.traceID) >= 16 {
				id = binary.BigEndian.Uint64(c.traceID[8:16])
			}
			ids = append(ids, id)
		}
		return payload.traces(), ids, nil
	default:
		return nil, nil, fmt.Errorf("decode: unrecognized msgpack prefix byte 0x%02x", first)
	}
}

func (t *dummyTransport) Reset() {
	t.mu.Lock()
	t.traces = t.traces[:0]
	t.traceIDs = t.traceIDs[:0]
	t.mu.Unlock()
}

func (t *dummyTransport) Traces() spanLists {
	t.mu.Lock()
	defer t.mu.Unlock()

	traces := t.traces
	t.traces = spanLists{}
	return traces
}

func (t *dummyTransport) TraceIDs() []uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	ids := t.traceIDs
	t.traceIDs = nil
	return ids
}

// UserMonitoringConfig is used to configure what is used to identify a user.
// This configuration can be set by combining one or several UserMonitoringOption with a call to SetUser().
type UserMonitoringConfig struct {
	PropagateID bool
	Login       string
	Org         string
	Email       string
	Name        string
	Role        string
	SessionID   string
	Scope       string
	Metadata    map[string]string
}

// UserMonitoringOption represents a function that can be provided as a parameter to SetUser.
type UserMonitoringOption func(*UserMonitoringConfig)

// WithUserMetadata returns the option setting additional metadata of the authenticated user.
// This can be used multiple times and the given data will be tracked as `usr.{key}=value`.
func WithUserMetadata(key, value string) UserMonitoringOption {
	return func(cfg *UserMonitoringConfig) {
		cfg.Metadata[key] = value
	}
}

// WithUserLogin returns the option setting the login of the authenticated user.
func WithUserLogin(login string) UserMonitoringOption {
	return func(cfg *UserMonitoringConfig) {
		cfg.Login = login
	}
}

// WithUserOrg returns the option setting the organization of the authenticated user.
func WithUserOrg(org string) UserMonitoringOption {
	return func(cfg *UserMonitoringConfig) {
		cfg.Org = org
	}
}

// WithUserEmail returns the option setting the email of the authenticated user.
func WithUserEmail(email string) UserMonitoringOption {
	return func(cfg *UserMonitoringConfig) {
		cfg.Email = email
	}
}

// WithUserName returns the option setting the name of the authenticated user.
func WithUserName(name string) UserMonitoringOption {
	return func(cfg *UserMonitoringConfig) {
		cfg.Name = name
	}
}

// WithUserSessionID returns the option setting the session ID of the authenticated user.
func WithUserSessionID(sessionID string) UserMonitoringOption {
	return func(cfg *UserMonitoringConfig) {
		cfg.SessionID = sessionID
	}
}

// WithUserRole returns the option setting the role of the authenticated user.
func WithUserRole(role string) UserMonitoringOption {
	return func(cfg *UserMonitoringConfig) {
		cfg.Role = role
	}
}

// WithUserScope returns the option setting the scope (authorizations) of the authenticated user.
func WithUserScope(scope string) UserMonitoringOption {
	return func(cfg *UserMonitoringConfig) {
		cfg.Scope = scope
	}
}

// WithPropagation returns the option allowing the user id to be propagated through distributed traces.
// The user id is base64 encoded and added to the datadog propagated tags header.
// This option should only be used if you are certain that the user id passed to `SetUser()` does not contain any
// personal identifiable information or any kind of sensitive data, as it will be leaked to other services.
func WithPropagation() UserMonitoringOption {
	return func(cfg *UserMonitoringConfig) {
		cfg.PropagateID = true
	}
}
