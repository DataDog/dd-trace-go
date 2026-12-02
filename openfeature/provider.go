// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025 Datadog, Inc.

package openfeature

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/open-feature/go-sdk/openfeature"

	"github.com/DataDog/dd-trace-go/v2/internal"
	internalconfig "github.com/DataDog/dd-trace-go/v2/internal/config"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
	internalffe "github.com/DataDog/dd-trace-go/v2/internal/openfeature"
	telemetrylog "github.com/DataDog/dd-trace-go/v2/internal/telemetry/log"
)

var _ openfeature.FeatureProvider = (*DatadogProvider)(nil)
var _ openfeature.ContextAwareStateHandler = (*DatadogProvider)(nil)
var _ openfeature.StateHandler = (*DatadogProvider)(nil)

// Sentinel errors for error classification
var (
	errFlagNotFound        = errors.New("flag not found")
	errTypeMismatch        = errors.New("type mismatch")
	errParseError          = errors.New("parse error")
	errNoConfiguration     = errors.New("no configuration loaded")
	errTargetingKeyMissing = errors.New("targeting key missing")
	errInvalidContext      = errors.New("invalid context")
)

const (
	spanEnrichmentEnvVar = "DD_EXPERIMENTAL_FLAGGING_PROVIDER_SPAN_ENRICHMENT_ENABLED"
	// flagEvalCountsEnabledEnvVar is the operator killswitch for the EVP flagevaluation emission path.
	// Default: true (EVP path is ON by default). Set to "false" to disable only the EVP path
	// while leaving the OTel feature_flag.evaluations path unaffected.
	flagEvalCountsEnabledEnvVar = "DD_FLAGGING_EVALUATION_COUNTS_ENABLED"
	// Default timeout for provider shutdown
	defaultShutdownTimeout = 30 * time.Second

	datadogProviderName = "Datadog Provider"
)

func init() {
	internalffe.NewEvaluator = newEvaluator
}

// ProviderConfig contains configuration options for the Datadog OpenFeature provider
type ProviderConfig struct {
	// ExperimentationOptOutMode controls how the provider uses the
	// dd_experimentation_opt_out_at context parameter. The zero value uses
	// DD_FEATURE_FLAGS_EXPERIMENTATION_OPT_OUT_MODE, which defaults to disabled.
	// An explicit non-default mode overrides the environment setting.
	// The provider resolves the mode at construction. Evaluation telemetry is separate.
	ExperimentationOptOutMode ExperimentationOptOutMode

	// EnableEvaluationTelemetryOptOutParameter enables the per-evaluation
	// dd_evaluation_telemetry_opt_out context parameter. Only boolean true
	// suppresses evaluation events, evaluation metrics, and automatic span
	// enrichment. Flag results and experiment exposures are unchanged.
	// The attribute remains available to targeting rules and exposure reporting.
	// Nil uses DD_FEATURE_FLAGS_EVALUATION_TELEMETRY_PER_SUBJECT_OPT_OUT_ENABLED,
	// which defaults to false. A non-nil value overrides the environment setting.
	// The provider copies the value at construction.
	EnableEvaluationTelemetryOptOutParameter *bool

	// ExposureFlushInterval is the interval at which exposure events are flushed to the agent
	// Default: 1 second
	ExposureFlushInterval time.Duration

	// FlagEvaluationFlushInterval is the interval for flushing EVP flag evaluation events.
	// Default: 10 seconds. Leave zero to use the default.
	FlagEvaluationFlushInterval time.Duration

	// FlagSelection limits the flags the provider loads; see FlagSelection.
	// Nil loads every flag. Each provider sends its own selection, which it
	// copies at construction. There is no environment variable for it.
	// The selection applies to the agentless configuration source, the
	// default. With Remote Config, the provider logs a warning and loads
	// every flag.
	// When this provider is the default OpenFeature provider, LLM
	// Observability prompt flags are evaluated through it and share its
	// selection.
	FlagSelection *FlagSelection
}

// DatadogProvider is an OpenFeature provider that evaluates feature flags
// using configuration received from Datadog, either via Remote Config or
// Agentless polling depending on the resolved delivery source.
type DatadogProvider struct {
	experimentationOptOutMode        ExperimentationOptOutMode
	evaluationTelemetryOptOutEnabled bool

	mu            sync.RWMutex
	configuration *universalFlagsConfiguration
	// dependencyEvaluatorState resolves evaluator options lazily and at most
	// once for the current immutable configuration. It is replaced together
	// with configuration under mu. // +checklocks:mu
	dependencyEvaluatorState *dependencyEvaluatorState
	metadata                 openfeature.Metadata

	// configChange is closed and replaced with a fresh channel each time
	// updateConfiguration runs, so a waiter that reads it while p.mu is held
	// observes either the current channel (not yet closed, so it can select
	// on it) or the update it was waiting for (configuration already set).
	// This channel-per-generation approach, rather than sync.Cond, keeps the
	// wait naturally selectable against ctx.Done() without a helper goroutine
	// that can race the wait it is meant to interrupt.
	// Nil on a provider built as a bare struct literal, which tests do; both
	// close sites guard for it.
	configChange chan struct{}

	hooks []openfeature.Hook

	// Exposure tracking
	exposureWriter *exposureWriter

	// Flag evaluation metrics hook (OTel counter via Finally hook)
	flagEvalMetricsHook *flagEvalMetricsHook

	// Flag evaluation EVP writer + hook (new Path B — EVP flagevaluation track).
	// Both fields are nil when DD_FLAGGING_EVALUATION_COUNTS_ENABLED=false (killswitch).
	// Named distinctly from flagEvalHook (OTel) to avoid collisions.
	flagEvalLoggingWriter *flagEvalLoggingWriter
	flagEvalLoggingHook   *flagEvalLoggingHook

	// rawDataWarned records that this provider warned that debug logs include
	// raw evaluation data. See warnRawDebugData.
	rawDataWarned *atomic.Bool
	// dependencyPublisherPanicWarned deduplicates the best-effort telemetry warning.
	dependencyPublisherPanicWarned atomic.Bool

	// source is fixed at construction. // +checklocks:mu
	source internalffe.Source
	// remoteConfigToken identifies this provider's slow-path subscription or
	// fast-path callback attachment. Zero means it owns neither. // +checklocks:mu
	remoteConfigToken internalffe.ProviderToken
	// agentless stays nil unless tryRegisterAgentless registered a poller. // +checklocks:mu
	agentless *agentlessSource
	// shutdownCalled reports whether ShutdownWithContext has already run. // +checklocks:mu
	shutdownCalled bool
	// teardownDone is closed when the teardown goroutine started by
	// ShutdownWithContext finishes; nil until shutdown is called. It is
	// written once under mu. // +checklocks:mu
	teardownDone chan struct{}
	// deliveryErr is set when no delivery source could start; permanent for the process. // +checklocks:mu
	deliveryErr error
	// writersStarted ensures updateConfiguration only starts the periodic
	// flushing writers once, on the first real configuration. // +checklocks:mu
	writersStarted bool

	// eventCh is returned unchanged by every EventChannel call.
	eventCh chan openfeature.Event
	// ready reports whether the provider is currently in the ready state, i.e.
	// whether the last event emitted was ProviderReady or ProviderConfigChange
	// rather than ProviderStale. Used to re-emit ProviderReady on every
	// not-ready-to-ready transition, not just the first one. // +checklocks:mu
	ready bool
	// initialReadyHandoffComplete records that Init's one-time synthetic event
	// outcome is known. If configuration arrives before Init returns, the first
	// ready event is left to the SDK. If Init returns an error first, a later
	// configuration must emit ProviderReady itself. // +checklocks:mu
	initialReadyHandoffComplete bool
}

// NewDatadogProvider creates a new Datadog OpenFeature provider with default configuration.
// Depending on DD_FEATURE_FLAGS_CONFIGURATION_SOURCE (default: agentless), it either polls
// Datadog directly over HTTPS or subscribes to Remote Config updates, and automatically updates
// the provider's configuration when new flag configurations are received.
//
// The provider will be ready to use immediately, but flag evaluations will return errors
// until the first configuration is received.
//
// Returns an error if the remote_config source is selected and activating Remote Config
// delivery fails: starting or subscribing with the default RC client (when no tracer-owned
// subscription exists), a conflicting existing FFE_FLAGS subscription, or callback
// attachment. If the default client is the one at fault, please call tracer.Start before
// creating the provider.
// When flagging is enabled, unsupported experimentation opt-out modes return an error,
// including invalid DD_FEATURE_FLAGS_EXPERIMENTATION_OPT_OUT_MODE values when no
// override is supplied. Disabled flagging returns a NoopProvider.
func NewDatadogProvider(config ProviderConfig) (openfeature.FeatureProvider, error) {
	cfg := internalconfig.Get()
	settings := internalffe.ResolveSettings(cfg)
	if settings.LegacyKeyDecided {
		warnLegacyFlaggingProviderOnce()
	}

	// Disabled flagging takes precedence over opt-out configuration validation.
	if settings.Source != internalffe.SourceDisabled {
		mode, err := config.ExperimentationOptOutMode.resolve()
		if err != nil {
			return nil, err
		}
		config.ExperimentationOptOutMode = mode
	}

	switch settings.Source {
	case internalffe.SourceRemoteConfig:
		logOnboarding("configuration source is %s", settings.Source.String())
		warnFlagSelectionWithRemoteConfig(config.FlagSelection)
		return startWithRemoteConfig(config)
	case internalffe.SourceAgentless:
		logOnboarding("configuration source is %s", settings.Source.String())
		return startWithAgentless(config, settings)
	default:
		logOnboarding("feature flagging is disabled; flag evaluations will return their default values")
		return &openfeature.NoopProvider{}, nil
	}
}

func newEvaluator(domain string) (internalffe.Evaluator, error) {
	client := openfeature.NewDefaultClient()
	if openfeature.ProviderMetadata().Name != datadogProviderName {
		provider, err := NewDatadogProvider(ProviderConfig{})
		if err != nil {
			return nil, err
		}
		if provider.Metadata().Name != datadogProviderName {
			return nil, errors.New("openfeature: Datadog provider is unavailable")
		}
		if err := openfeature.SetNamedProvider(domain, provider); err != nil {
			return nil, err
		}
		client = openfeature.NewClient(domain)
	}
	return newAnyEvaluator(client), nil
}

// anyEvaluationDefault marks the internal UFC adapter's type-agnostic path.
// It is intentionally private so public ObjectValueDetails calls always request
// a JSON flag. Its map representation also keeps the OpenFeature hook default
// value equivalent to the empty object used before this distinction existed.
type anyEvaluationDefault map[string]any

func newAnyEvaluator(client *openfeature.Client) internalffe.Evaluator {
	return func(ctx context.Context, key, targetingKey string, attributes map[string]any) (any, error) {
		if err := waitForProvider(ctx, client); err != nil {
			return nil, err
		}
		details, err := client.ObjectValueDetails(ctx, key, anyEvaluationDefault{}, openfeature.NewEvaluationContext(targetingKey, attributes))
		return details.Value, err
	}
}

func waitForProvider(ctx context.Context, client *openfeature.Client) error {
	if client.State() != openfeature.NotReadyState {
		return nil
	}
	stateChanged := make(chan struct{}, 1)
	notify := func(openfeature.EventDetails) {
		select {
		case stateChanged <- struct{}{}:
		default:
		}
	}
	client.AddHandler(openfeature.ProviderReady, &notify)
	client.AddHandler(openfeature.ProviderError, &notify)
	defer client.RemoveHandler(openfeature.ProviderReady, &notify)
	defer client.RemoveHandler(openfeature.ProviderError, &notify)
	if client.State() != openfeature.NotReadyState {
		return nil
	}
	select {
	case <-stateChanged:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

var warnLegacyFlaggingProviderOnce = sync.OnceFunc(func() {
	log.Warn("openfeature: DD_EXPERIMENTAL_FLAGGING_PROVIDER_ENABLED is deprecated; use DD_FEATURE_FLAGS_CONFIGURATION_SOURCE instead") //errtrack:ignore deprecated user configuration
})

// newDatadogProvider is a test-only bare provider constructor. Tests that use
// it exercise evaluation, hook, and metric behavior without starting a
// delivery source; source-to-transport wiring must be tested through the
// source-specific start functions.
func newDatadogProvider(config ProviderConfig) *DatadogProvider {
	return newDatadogProviderWithSourceAndEVP(
		config,
		internalffe.SourceRemoteConfig,
		newEVPClient(),
	)
}

func reportFlagEvalMetricsCreationError(err error) {
	telemetrylog.LogAndReportError("openfeature: failed to create flag evaluation metrics", err)
}

func handleFlagEvalMetricsCreationError(err error) {
	if _, ok := errors.AsType[*flagEvalMeterProviderError](err); ok {
		log.Error("openfeature: failed to create flag evaluation metrics: %v", err.Error()) //errtrack:ignore invalid user configuration
		return
	}
	reportFlagEvalMetricsCreationError(err)
}

func newDatadogProviderWithSourceAndEVP(
	config ProviderConfig,
	source internalffe.Source,
	evp *evpClient,
) *DatadogProvider {
	telemetryOptOutEnabled := internalconfig.Get().FlagEvalTelemetryOptOutEnabled()
	if config.EnableEvaluationTelemetryOptOutParameter != nil {
		telemetryOptOutEnabled = *config.EnableEvaluationTelemetryOptOutParameter
	}

	// Create exposure writer
	writer := newExposureWriterWithEVP(config, evp)
	if !writer.datadogLoggingEnabled {
		log.Info("openfeature: Datadog exposure delivery is disabled; customer exposure hooks and deduplication remain active")
	}

	// Create exposure hook
	exposureLoggingHook := newExposureHook(writer)

	// Create flag evaluation metrics (noop if DD_METRICS_OTEL_ENABLED != true)
	metrics, err := newFlagEvalMetrics()
	if err != nil {
		handleFlagEvalMetricsCreationError(err)
	}
	evalMetricsHook := newFlagEvalMetricsHook(metrics)

	// Conditionally construct the EVP flagevaluation writer + hook.
	// Gated by DD_FLAGGING_EVALUATION_COUNTS_ENABLED (default true).
	// When false, both fields are left nil and the EVP path is disabled.
	// The OTel hook (flagEvalHook above) is registered unconditionally.
	var evalWriter *flagEvalLoggingWriter
	var evalLoggingHook *flagEvalLoggingHook
	if internal.BoolEnv(flagEvalCountsEnabledEnvVar, true) {
		evalWriter = newFlagEvalLoggingWriterWithEVP(config, evp)
		evalLoggingHook = newFlagEvalLoggingHook(evalWriter)
	}

	var spanEnrichmentHook *spanEnrichmentHook
	if internal.BoolEnv(spanEnrichmentEnvVar, false) {
		spanEnrichmentHook = newSpanEnrichmentHook()
		log.Debug("openfeature: span enrichment is enabled")
	} else {
		log.Debug("openfeature: span enrichment is disabled")
	}

	hooks := make([]openfeature.Hook, 0, 5)
	if exposureLoggingHook != nil {
		hooks = append(hooks, exposureLoggingHook)
	}
	if evalMetricsHook != nil {
		hooks = append(hooks, withEvaluationTelemetryOptOut(evalMetricsHook, telemetryOptOutEnabled))
	}
	if evalLoggingHook != nil {
		hooks = append(hooks, withEvaluationTelemetryOptOut(evalLoggingHook, telemetryOptOutEnabled))
	}
	if spanEnrichmentHook != nil {
		hooks = append(hooks, withEvaluationTelemetryOptOut(spanEnrichmentHook, telemetryOptOutEnabled))
	}
	// The tracer may enable debug logging after the provider is constructed.
	// The hook checks the current level before formatting evaluation details.
	rawDataWarned := new(atomic.Bool)
	hooks = append(hooks, newDebugLoggingHook(rawDataWarned))

	p := &DatadogProvider{
		experimentationOptOutMode:        config.ExperimentationOptOutMode,
		evaluationTelemetryOptOutEnabled: telemetryOptOutEnabled,
		metadata: openfeature.Metadata{
			Name: datadogProviderName,
		},
		hooks:                 hooks,
		exposureWriter:        writer,
		flagEvalMetricsHook:   evalMetricsHook,
		flagEvalLoggingWriter: evalWriter,
		flagEvalLoggingHook:   evalLoggingHook,
		rawDataWarned:         rawDataWarned,
		source:                source,
		eventCh:               make(chan openfeature.Event, eventChannelBufferSize),
		configChange:          make(chan struct{}),
	}
	if log.DebugEnabled() {
		warnRawDebugData(rawDataWarned)
	}

	return p
}

// startWithAgentless registers an Agentless configuration source as the
// provider's delivery source. Registering the source happens under the same
// lock as the shutdownCalled check, so a poller can never be registered after
// Shutdown — that would otherwise leak a billable poller for the process
// lifetime. src.start() runs outside the lock since it launches the poll loop
// in the background and returns immediately.
func startWithAgentless(config ProviderConfig, settings internalffe.Settings) (*DatadogProvider, error) {
	p := newDatadogProviderWithSourceAndEVP(
		config,
		internalffe.SourceAgentless,
		newAgentlessEVPClient(settings),
	)

	src, err := newAgentlessSource(settings, config.FlagSelection, p.updateConfiguration)
	if err != nil {
		// err never contains the configured endpoint or credentials.
		log.Error("openfeature: failed to start agentless configuration source: %v", err.Error()) //errtrack:ignore invalid user configuration
		p.mu.Lock()
		p.deliveryErr = err
		p.mu.Unlock()
		return p, nil
	}

	if !p.tryRegisterAgentless(src) {
		return p, nil
	}

	logOnboarding("starting agentless configuration source at %s (poll interval %s, request timeout %s)",
		redactedOrigin(src.endpoint), settings.PollInterval.String(), settings.RequestTimeout.String())
	src.start()
	return p, nil
}

// tryRegisterAgentless registers src as the provider's active delivery
// source unless Shutdown has already run, in which case it registers
// nothing so a poller can never outlive Shutdown. Returns whether it
// registered src.
func (p *DatadogProvider) tryRegisterAgentless(src *agentlessSource) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.shutdownCalled {
		return false
	}
	p.agentless = src
	return true
}

// updateConfiguration updates the provider's flag configuration. This is
// called by the Remote Config callback or the Agentless poller when a new
// configuration is received.
func (p *DatadogProvider) updateConfiguration(config *universalFlagsConfiguration) {
	// Logged after p.mu is released: an application logger may evaluate a
	// flag, which needs p.mu.
	p.setConfiguration(config).logDebug()
}

// setConfiguration stores config under p.mu and returns the readiness change
// for updateConfiguration to log.
func (p *DatadogProvider) setConfiguration(config *universalFlagsConfiguration) readinessChange {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.shutdownCalled {
		// A poll or RC callback already in flight must not resurrect
		// configuration after Shutdown.
		return readinessUnchanged
	}
	if config != nil {
		for _, flag := range config.Flags {
			flag.mayEvaluateDependencies()
		}
	}
	p.configuration = config
	if config == nil {
		p.dependencyEvaluatorState = nil
	} else {
		p.dependencyEvaluatorState = new(dependencyEvaluatorState)
	}
	// Wake every waiter blocked on the current generation, then start a fresh
	// one for the next update: a closed channel cannot be reused as a signal.
	// configChange is nil on a DatadogProvider built as a bare struct literal
	// (several tests do this to exercise evaluate directly), which never
	// waits on it through InitWithContext; guard the close so that remains
	// safe rather than requiring every such test to also initialize it.
	if p.configChange != nil {
		close(p.configChange)
	}
	p.configChange = make(chan struct{})
	if config != nil && !p.writersStarted {
		// Start periodic flushing on the first real configuration, regardless of
		// whether InitWithContext is still waiting or already gave up on its
		// deadline — otherwise a late configuration would leave these writers
		// never started for the rest of the process.
		if p.exposureWriter != nil {
			p.exposureWriter.start()
		}
		if p.flagEvalLoggingWriter != nil {
			p.flagEvalLoggingWriter.start()
		}
		p.writersStarted = true
	}
	return p.emitFirstOrChangeEvent(config)
}

// getConfiguration returns the current configuration (for testing purposes).
func (p *DatadogProvider) getConfiguration() *universalFlagsConfiguration {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.configuration
}

func (p *DatadogProvider) getEvaluationConfiguration() (*universalFlagsConfiguration, *dependencyEvaluatorState) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.configuration, p.dependencyEvaluatorState
}

// Metadata returns provider metadata including the provider name.
func (p *DatadogProvider) Metadata() openfeature.Metadata {
	return p.metadata
}

// Init initializes the provider. For the Datadog provider,
// this is waiting for the first configuration to be loaded, bounded by
// DD_EXPERIMENTAL_FLAGGING_PROVIDER_INITIALIZATION_TIMEOUT_MS.
func (p *DatadogProvider) Init(evaluationContext openfeature.EvaluationContext) error {
	return p.InitWithContext(context.Background(), evaluationContext)
}

// waitForConfigurationUpdate waits for a configuration update or context
// cancellation. The caller must hold p.mu on entry. p.mu is released while
// waiting and reacquired before this returns, whether or not it returns an
// error.
// +checklocks:p.mu
func (p *DatadogProvider) waitForConfigurationUpdate(ctx context.Context) error {
	// Read the current generation while still holding p.mu, so this can never
	// wait on a channel that a concurrent updateConfiguration already closed
	// and replaced.
	generation := p.configChange
	p.mu.Unlock()
	defer p.mu.Lock()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-generation:
		return nil
	}
}

// InitWithContext initializes the provider with context support.
// This method respects context cancellation and timeouts, allowing users
// to cancel the initialization process if needed. A context without a
// deadline gets DD_EXPERIMENTAL_FLAGGING_PROVIDER_INITIALIZATION_TIMEOUT_MS.
func (p *DatadogProvider) InitWithContext(ctx context.Context, _ openfeature.EvaluationContext) (err error) {
	// The SDK's SetProviderAndWait calls this directly with context.Background(),
	// never Init, so the timeout has to be applied here or it waits forever.
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, internalconfig.Get().FlaggingProviderInitTimeout())
		defer cancel()
	}

	start := time.Now()
	if log.DebugEnabled() {
		deadline, _ := ctx.Deadline()
		logOnboarding("waiting for provider initialization... (timeout %s)", time.Until(deadline).Round(time.Millisecond).String())
	}
	defer func() {
		if err != nil {
			// Routine initialization failures stay in local logs, without telemetry.
			logOnboarding("provider failed to initialize: %s", err.Error())
			return
		}
		logOnboarding("provider initialized successfully in %s", time.Since(start).Round(time.Millisecond).String())
	}()

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.deliveryErr != nil {
		// Permanent: no delivery source could be started, so waiting out the
		// timeout would only delay startup for configuration that can never arrive.
		// Safe to surface: newAgentlessSource's errors never contain the
		// configured endpoint or credentials.
		return &openfeature.ProviderInitError{
			ErrorCode: openfeature.ProviderNotReadyCode,
			Message:   "no feature-flag delivery source could be started: " + p.deliveryErr.Error(),
		}
	}

	for p.configuration == nil {
		if p.shutdownCalled {
			// Shutdown ran while Init was waiting: configuration will never
			// arrive. Return an error rather than nil — nil would tell the
			// OpenFeature SDK initialization succeeded and move it to
			// ReadyState, even though the provider just tore itself down.
			// Unlike the cancel and timeout branches below, this one leaves
			// initialReadyHandoffComplete unset: updateConfiguration returns
			// early once shutdownCalled is true, so no later configuration can
			// reach emitFirstOrChangeEvent and the flag would have no effect.
			return &openfeature.ProviderInitError{
				ErrorCode: openfeature.ProviderFatalCode,
				Message:   "provider was shut down before configuration arrived",
			}
		}
		if err := p.waitForConfigurationUpdate(ctx); err != nil {
			if errors.Is(err, context.Canceled) {
				// The caller explicitly asked to stop waiting, unlike a deadline
				// which may come from the configured fallback below.
				p.initialReadyHandoffComplete = true
				return &openfeature.ProviderInitError{
					ErrorCode: openfeature.ProviderNotReadyCode,
					Message:   "initialization was canceled before configuration arrived",
				}
			}
			// Delivery remains active after a timeout. Mark the initial SDK
			// handoff complete so a later configuration emits ProviderReady and
			// recovers the SDK from this not-ready initialization result.
			p.initialReadyHandoffComplete = true
			log.Warn("openfeature: init did not receive configuration before its deadline; the provider will become ready once configuration arrives") //errtrack:ignore remote configuration timeout
			return &openfeature.ProviderInitError{
				ErrorCode: openfeature.ProviderNotReadyCode,
				Message:   "initialization timed out before configuration arrived",
			}
		}
	}

	return nil
}

// Shutdown shuts down the provider and stops Remote Config updates.
func (p *DatadogProvider) Shutdown() {
	// Use a background context with a reasonable timeout for backward compatibility
	ctx, cancel := context.WithTimeout(context.Background(), defaultShutdownTimeout)
	defer cancel()
	_ = p.ShutdownWithContext(ctx)
}

// ShutdownWithContext shuts down the provider with context support.
// This method respects context cancellation and timeouts, allowing users
// to control how long the shutdown process should take.
func (p *DatadogProvider) ShutdownWithContext(ctx context.Context) error {
	// Claim shutdown and copy out the components to tear down while still
	// holding the lock, then Broadcast so a parked Init wakes up instead of
	// waiting out its timeout. The teardown itself must run without the
	// lock held: agentless.Stop joins the poll goroutine, which itself calls
	// updateConfiguration and takes p.mu, so holding the lock across it
	// would deadlock.
	p.mu.Lock()
	if p.shutdownCalled {
		// Teardown below is idempotent today; returning early keeps that from
		// depending on every future step guarding itself.
		p.mu.Unlock()
		return nil
	}
	p.shutdownCalled = true
	teardownDone := make(chan struct{})
	p.teardownDone = teardownDone
	source := p.source
	remoteConfigToken := p.remoteConfigToken
	p.remoteConfigToken = 0
	agentless := p.agentless
	p.configuration = nil
	p.dependencyEvaluatorState = nil
	// Wake any Init parked on the current generation so it observes
	// shutdownCalled instead of waiting out its timeout.
	if p.configChange != nil {
		close(p.configChange)
	}
	p.configChange = make(chan struct{})
	p.mu.Unlock()
	// Logged after p.mu is released: an application logger may evaluate a
	// flag, which needs p.mu.
	logOnboarding("provider shutting down")

	done := make(chan error, 1)
	go func() {
		defer close(teardownDone)
		var err error
		// An agentless provider never registered an RC capability, so it
		// must not unregister one.
		if source == internalffe.SourceRemoteConfig {
			err = stopRemoteConfig(remoteConfigToken)
		}
		if agentless != nil {
			if stopErr := agentless.Stop(ctx); stopErr != nil {
				// The outer select can still report success on this path, so
				// without this a truncated teardown would be invisible.
				containLoggerPanic(func() {
					log.Warn("openfeature: agentless poller did not stop before the shutdown context expired: %v", stopErr.Error()) //errtrack:ignore caller shutdown deadline
				})
			} else {
				logOnboarding("agentless configuration source stopped")
			}
		}

		p.mu.Lock()
		// Stop the exposure writer
		var flushed int
		var flushErr, metricsErr error
		hasExposureWriter := p.exposureWriter != nil
		if hasExposureWriter {
			flushed, flushErr = p.exposureWriter.flush()
			p.exposureWriter.stop()
		}
		// Stop the EVP flag evaluation writer (nil when killswitch disabled).
		if p.flagEvalLoggingWriter != nil {
			p.flagEvalLoggingWriter.stop()
		}
		// Shut down flag evaluation metrics
		if p.flagEvalMetricsHook != nil && p.flagEvalMetricsHook.metrics != nil {
			metricsErr = p.flagEvalMetricsHook.metrics.shutdown(ctx)
		}
		p.mu.Unlock()

		// Logged after p.mu is released, and even if the outer select already
		// gave up on ctx, since this goroutine still finishes the final flush.
		if hasExposureWriter {
			switch {
			case flushErr != nil:
				containLoggerPanic(func() {
					log.Error("openfeature: failed to send %d pending exposure events at shutdown, dropping them: %v", flushed, flushErr.Error()) //errtrack:ignore remote request failure
				})
			case flushed == 0:
				logOnboarding("shutdown found no pending exposure events to flush")
			default:
				logOnboarding("shutdown sent %d pending exposure event(s)", flushed)
			}
		}
		if metricsErr != nil {
			containLoggerPanic(func() {
				log.Warn("openfeature: flag evaluation metrics did not shut down cleanly: %s", metricsErr.Error()) //errtrack:ignore remote request failure
			})
		}
		done <- err
	}()

	// Wait for completion or context cancellation
	select {
	case <-ctx.Done():
		logOnboarding("provider shutdown did not finish before the context expired: %s", ctx.Err().Error())
		return ctx.Err()
	case err := <-done:
		logOnboarding("provider shut down")
		return err
	}
}

// BooleanEvaluation evaluates a boolean feature flag.
func (p *DatadogProvider) BooleanEvaluation(
	ctx context.Context,
	flagKey string,
	defaultValue bool,
	flatCtx openfeature.FlattenedContext,
) openfeature.BoolResolutionDetail {
	result := p.evaluate(ctx, flagKey, defaultValue, flatCtx, valueTypeBoolean)

	// Convert result to boolean
	boolValue, ok := result.Value.(bool)
	if !ok && result.Error == nil {
		result.Error = fmt.Errorf("%w: flag %q returned non-boolean value: %T", errTypeMismatch, flagKey, result.Value)
		result.Reason = openfeature.ErrorReason
		boolValue = defaultValue
	}

	detail := openfeature.BoolResolutionDetail{
		Value: boolValue,
		ProviderResolutionDetail: openfeature.ProviderResolutionDetail{
			ResolutionError: toResolutionError(result.Error),
			Reason:          result.Reason,
			Variant:         result.VariantKey,
			FlagMetadata:    result.Metadata,
		},
	}
	logResolution(p.rawDataWarned, flagKey, openfeature.Boolean, defaultValue, flatCtx, detail)
	return detail
}

// StringEvaluation evaluates a string feature flag.
func (p *DatadogProvider) StringEvaluation(
	ctx context.Context,
	flagKey string,
	defaultValue string,
	flatCtx openfeature.FlattenedContext,
) openfeature.StringResolutionDetail {
	result := p.evaluate(ctx, flagKey, defaultValue, flatCtx, valueTypeString)

	// Convert result to string
	strValue, ok := result.Value.(string)
	if !ok && result.Error == nil {
		result.Error = fmt.Errorf("%w: flag %q returned non-string value: %T", errTypeMismatch, flagKey, result.Value)
		result.Reason = openfeature.ErrorReason
		strValue = defaultValue
	}

	detail := openfeature.StringResolutionDetail{
		Value: strValue,
		ProviderResolutionDetail: openfeature.ProviderResolutionDetail{
			ResolutionError: toResolutionError(result.Error),
			Reason:          result.Reason,
			Variant:         result.VariantKey,
			FlagMetadata:    result.Metadata,
		},
	}
	logResolution(p.rawDataWarned, flagKey, openfeature.String, defaultValue, flatCtx, detail)
	return detail
}

// FloatEvaluation evaluates a numeric (float) feature flag.
func (p *DatadogProvider) FloatEvaluation(
	ctx context.Context,
	flagKey string,
	defaultValue float64,
	flatCtx openfeature.FlattenedContext,
) openfeature.FloatResolutionDetail {
	result := p.evaluate(ctx, flagKey, defaultValue, flatCtx, valueTypeNumeric)

	// Convert result to float64
	var floatValue float64
	var conversionErr error

	switch v := result.Value.(type) {
	case float64:
		floatValue = v
	case float32:
		floatValue = float64(v)
	case int:
		floatValue, conversionErr = exactFloat(flagKey, int64(v))
	case int64:
		floatValue, conversionErr = exactFloat(flagKey, v)
	case int32:
		floatValue = float64(v)
	default:
		if result.Error == nil {
			conversionErr = fmt.Errorf("%w: flag %q returned non-numeric value: %T", errTypeMismatch, flagKey, result.Value)
			result.Reason = openfeature.ErrorReason
		}
		floatValue = defaultValue
	}

	if conversionErr != nil {
		result.Error = conversionErr
		result.Reason = openfeature.ErrorReason
		floatValue = defaultValue
	}

	detail := openfeature.FloatResolutionDetail{
		Value: floatValue,
		ProviderResolutionDetail: openfeature.ProviderResolutionDetail{
			ResolutionError: toResolutionError(result.Error),
			Reason:          result.Reason,
			Variant:         result.VariantKey,
			FlagMetadata:    result.Metadata,
		},
	}
	logResolution(p.rawDataWarned, flagKey, openfeature.Float, defaultValue, flatCtx, detail)
	return detail
}

// IntEvaluation evaluates an integer feature flag.
func (p *DatadogProvider) IntEvaluation(
	ctx context.Context,
	flagKey string,
	defaultValue int64,
	flatCtx openfeature.FlattenedContext,
) openfeature.IntResolutionDetail {
	result := p.evaluate(ctx, flagKey, defaultValue, flatCtx, valueTypeInteger)

	// Convert result to int64
	var intValue int64
	var conversionErr error

	switch v := result.Value.(type) {
	case int64:
		intValue = v
	case int:
		intValue = int64(v)
	case int32:
		intValue = int64(v)
	case int16:
		intValue = int64(v)
	case int8:
		intValue = int64(v)
	case float64:
		// Accept a whole number in int64 range (e.g., -5.0 → -5); reject lossy reads.
		if v == math.Trunc(v) && v >= -(1<<63) && v < 1<<63 {
			intValue = int64(v)
		} else {
			conversionErr = fmt.Errorf("%w: flag %q returned a value that is not a whole int64: %v", errTypeMismatch, flagKey, v)
		}
	default:
		if result.Error == nil {
			conversionErr = fmt.Errorf("%w: flag %q returned non-integer value: %T", errTypeMismatch, flagKey, result.Value)
			result.Reason = openfeature.ErrorReason
		}
		intValue = defaultValue
	}

	if conversionErr != nil {
		result.Error = conversionErr
		result.Reason = openfeature.ErrorReason
		intValue = defaultValue
	}

	detail := openfeature.IntResolutionDetail{
		Value: intValue,
		ProviderResolutionDetail: openfeature.ProviderResolutionDetail{
			ResolutionError: toResolutionError(result.Error),
			Reason:          result.Reason,
			Variant:         result.VariantKey,
			FlagMetadata:    result.Metadata,
		},
	}
	logResolution(p.rawDataWarned, flagKey, openfeature.Int, defaultValue, flatCtx, detail)
	return detail
}

// ObjectEvaluation evaluates a structured (JSON) feature flag.
func (p *DatadogProvider) ObjectEvaluation(
	ctx context.Context,
	flagKey string,
	defaultValue any,
	flatCtx openfeature.FlattenedContext,
) openfeature.InterfaceResolutionDetail {
	var result evaluationResult
	if internalDefault, ok := defaultValue.(anyEvaluationDefault); ok {
		result = p.evaluateAny(ctx, flagKey, map[string]any(internalDefault), flatCtx)
	} else {
		result = p.evaluate(ctx, flagKey, defaultValue, flatCtx, valueTypeJSON)
	}

	detail := openfeature.InterfaceResolutionDetail{
		Value: result.Value,
		ProviderResolutionDetail: openfeature.ProviderResolutionDetail{
			ResolutionError: toResolutionError(result.Error),
			Reason:          result.Reason,
			Variant:         result.VariantKey,
			FlagMetadata:    result.Metadata,
		},
	}
	logResolution(p.rawDataWarned, flagKey, openfeature.Object, defaultValue, flatCtx, detail)
	return detail
}

// evaluateAny is the private type-agnostic entrypoint used by the internal UFC
// adapter. Public OpenFeature object evaluation requires a JSON flag.
func (p *DatadogProvider) evaluateAny(
	ctx context.Context,
	flagKey string,
	defaultValue any,
	flatCtx openfeature.FlattenedContext,
) evaluationResult {
	return p.evaluate(ctx, flagKey, defaultValue, flatCtx, "")
}

// Hooks returns hooks for one evaluation.
func (p *DatadogProvider) Hooks() []openfeature.Hook {
	// TODO(open-feature/go-sdk#623): Return the shared hooks when go.mod requires
	// the fixed release and the After/Error bridge can be removed.
	// Direct OpenFeature clients call Hooks once per evaluation. Composed providers
	// are guarded in the hook because they can retain this instance. See go-sdk#623.
	// The slice copy and bridge add two allocations with the default four hooks.
	// BenchmarkExposureHooks measures this cost until the bridge can be removed.
	hooks := slices.Clone(p.hooks)
	for i, hook := range hooks {
		if exposure, ok := hook.(*exposureHook); ok {
			hooks[i] = &exposureHook{writer: exposure.writer, warnUnsupported: exposure.warnUnsupported}
		}
	}
	return hooks
}

// evaluate is the core evaluation method that all type-specific methods use.
func (p *DatadogProvider) evaluate(
	ctx context.Context,
	flagKey string,
	defaultValue any,
	flatCtx openfeature.FlattenedContext,
	requestedType valueType,
) (res evaluationResult) {
	// Capture the evaluation time once, at evaluation entry. It is used for allocation
	// time-window checks and EVP first/last evaluation bounds.
	evalNow := time.Now()
	logOnboarding("evaluating flag %q", flagKey)

	// Consent for this evaluation, stamped onto res.Metadata by the defer below. Stays false
	// on paths with no configuration (cancelled context, provider not ready) — an evaluation
	// with no environment behind it withholds consent.
	var observeFullEvaluationData bool
	var environmentIDMetadata, environmentNameMetadata any = "", ""
	defer func() {
		if res.Metadata == nil {
			res.Metadata = make(map[string]any, 4)
		}
		res.Metadata[metadataEvalTimeKey] = evalNow.UnixMilli()
		res.Metadata[metadataObserveFullEvaluationDataKey] = observeFullEvaluationData
		res.Metadata[metadataEnvironmentIDKey] = environmentIDMetadata
		res.Metadata[metadataEnvironmentNameKey] = environmentNameMetadata
	}()

	// Check if context was cancelled before starting evaluation
	select {
	case <-ctx.Done():
		return evaluationResult{
			Value:  defaultValue,
			Reason: openfeature.ErrorReason,
			Error:  ctx.Err(),
		}
	default:
	}

	config, dependencyEvaluatorState := p.getEvaluationConfiguration()

	// Check if configuration is loaded
	if config == nil {
		return evaluationResult{
			Value:  defaultValue,
			Reason: openfeature.ErrorReason,
			Error:  errNoConfiguration,
		}
	}

	// Snapshot the configuration metadata before evaluating. Buffered events retain this
	// identity through configuration replacement or an environment rename. No configuration
	// was evaluated on the early returns above, so those events carry no identity.
	observeFullEvaluationData = config.ObserveFullEvaluationData
	environmentIDMetadata, environmentNameMetadata = config.environmentMetadata()

	exclusion, err := p.experimentationOptOutMode.exclusion(flatCtx)
	if err != nil {
		return evaluationResult{Value: defaultValue, Reason: openfeature.ErrorReason, Error: err}
	}

	// A malformed root activation is a configuration error in future-only mode,
	// so it takes precedence over a caller type mismatch without traversing the
	// dependency graph.
	rootFlag, rootExists := config.Flags[flagKey]
	if rootExists &&
		exclusion.mode == ExperimentationOptOutFutureExperimentsOnly && rootFlag.invalidActivation {
		return evaluationResult{
			Value:  defaultValue,
			Reason: openfeature.ErrorReason,
			Error:  fmt.Errorf("%w: invalid randomizationActivatedAt for flag %q", errParseError, flagKey),
		}
	}

	// Reject a requested type that is incompatible with the configured root before
	// traversing its dependency graph. Invalid and missing root flags continue
	// through the evaluator so they retain their existing error precedence.
	if requestedType != "" && rootExists &&
		!compatibleEvaluationType(rootFlag.VariationType, requestedType) {
		return evaluationResult{
			Value:  defaultValue,
			Reason: openfeature.ErrorReason,
			Error: fmt.Errorf("%w: flag %q is configured as %s, not %s", errTypeMismatch,
				flagKey, rootFlag.VariationType, requestedType),
		}
	}

	// Complete the graph before publishing prerequisite telemetry. The evaluator's
	// returned batch is detached from its memo and exposure state, and each record
	// is cloned again before publication so a failed or mutating publisher cannot
	// affect the root result or another record.
	res = evaluateConfiguredFlagLookedUpWithState(config, flagKey, rootFlag, rootExists, defaultValue,
		flatCtx, evalNow, exclusion, dependencyEvaluatorState)
	p.publishDependencyEvaluations(ctx, flatCtx, res.DependencyEvaluations)
	res.DependencyEvaluations = nil
	return res
}

// compatibleEvaluationType lets OpenFeature Number reads reach the lossless typed
// conversion while retaining strict checks for non-numeric type pairs.
func compatibleEvaluationType(configuredType, requestedType valueType) bool {
	return configuredType == requestedType ||
		isNumericValueType(configuredType) && isNumericValueType(requestedType)
}

func isNumericValueType(t valueType) bool {
	return t == valueTypeNumeric || t == valueTypeInteger
}

func exactFloat(flagKey string, value int64) (float64, error) {
	converted := float64(value)
	if converted >= 1<<63 || int64(converted) != value {
		return 0, fmt.Errorf("%w: flag %q value %d is not exactly representable as float64", errTypeMismatch, flagKey, value)
	}
	return converted, nil
}

func (p *DatadogProvider) publishDependencyEvaluations(
	ctx context.Context,
	flatCtx openfeature.FlattenedContext,
	records []dependencyEvaluationRecord,
) {
	loggingBatch := newDependencyEvaluationLoggingBatch(flatCtx)
	dropped := publishDependencyEvaluationBatch(records, func(record dependencyEvaluationRecord) {
		p.recordDependencyEvaluation(ctx, record.FlagKey, record.FlagType,
			flatCtx, record.Result, &loggingBatch)
	})
	p.reportDependencyPublisherPanics(dropped)
}

func (p *DatadogProvider) reportDependencyPublisherPanics(dropped int64) {
	if dropped > 0 {
		countMetric(metricFlagEvalDropped, dropped, "publisher_panic")
		if p.dependencyPublisherPanicWarned.CompareAndSwap(false, true) {
			containLoggerPanic(func() {
				log.Warn("openfeature: dependency evaluation publisher panicked; dropped %d evaluation(s) (best-effort telemetry)", dropped) //errtrack:ignore recovered telemetry publisher panic
			})
		}
	}
}

func publishDependencyEvaluationBatch(records []dependencyEvaluationRecord, publish func(dependencyEvaluationRecord)) (dropped int64) {
	for _, record := range records {
		record := dependencyEvaluationRecord{
			FlagKey:      record.FlagKey,
			FlagType:     record.FlagType,
			DefaultValue: cloneTelemetryValue(record.DefaultValue),
			Result:       cloneEvaluationResult(record.Result),
		}
		func() {
			defer func() {
				if recover() != nil {
					dropped++
				}
			}()
			publish(record)
		}()
	}
	return dropped
}

func (p *DatadogProvider) recordDependencyEvaluation(
	ctx context.Context,
	flagKey string,
	flagType valueType,
	flatCtx openfeature.FlattenedContext,
	result evaluationResult,
	loggingBatch *dependencyEvaluationLoggingBatch,
) {
	if p.evaluationTelemetryOptOutEnabled {
		if optedOut, _ := flatCtx["dd_evaluation_telemetry_opt_out"].(bool); optedOut {
			return
		}
	}

	details := openfeature.InterfaceEvaluationDetails{
		Value: result.Value,
		EvaluationDetails: openfeature.EvaluationDetails{
			FlagKey:  flagKey,
			FlagType: openFeatureType(flagType),
			ResolutionDetail: openfeature.ResolutionDetail{
				Variant:      result.VariantKey,
				Reason:       result.Reason,
				ErrorCode:    errorCodeFor(result.Error),
				FlagMetadata: result.Metadata,
			},
		},
	}
	if result.Error != nil {
		details.ErrorMessage = result.Error.Error()
	}
	if p.flagEvalMetricsHook != nil && p.flagEvalMetricsHook.metrics != nil {
		p.flagEvalMetricsHook.metrics.record(ctx, flagKey, details)
	}
	if p.flagEvalLoggingWriter != nil {
		p.flagEvalLoggingWriter.recordDependency(loggingBatch, flagKey, details)
	}
}

func openFeatureType(flagType valueType) openfeature.Type {
	switch flagType {
	case valueTypeBoolean:
		return openfeature.Boolean
	case valueTypeString:
		return openfeature.String
	case valueTypeInteger:
		return openfeature.Int
	case valueTypeNumeric:
		return openfeature.Float
	case valueTypeJSON:
		return openfeature.Object
	default:
		return openfeature.Boolean
	}
}

// toResolutionError converts a Go error to an OpenFeature ResolutionError.
// It uses errors.Is to check for wrapped sentinel errors instead of string matching.
func toResolutionError(err error) openfeature.ResolutionError {
	if err == nil {
		return openfeature.ResolutionError{}
	}

	errMsg := err.Error()
	if graphErr, ok := errors.AsType[*dependencyGraphError](err); ok {
		switch graphErr.code {
		case openfeature.FlagNotFoundCode:
			return openfeature.NewFlagNotFoundResolutionError(errMsg)
		case openfeature.ParseErrorCode:
			return openfeature.NewParseErrorResolutionError(errMsg)
		case openfeature.TypeMismatchCode:
			return openfeature.NewTypeMismatchResolutionError(errMsg)
		default:
			return openfeature.NewGeneralResolutionError(errMsg)
		}
	}

	// Check for wrapped sentinel errors using errors.Is
	switch {
	case errors.Is(err, errFlagNotFound):
		return openfeature.NewFlagNotFoundResolutionError(errMsg)
	case errors.Is(err, errTypeMismatch):
		return openfeature.NewTypeMismatchResolutionError(errMsg)
	case errors.Is(err, errParseError):
		return openfeature.NewParseErrorResolutionError(errMsg)
	case errors.Is(err, errNoConfiguration):
		return openfeature.NewProviderNotReadyResolutionError(errMsg)
	case errors.Is(err, errTargetingKeyMissing):
		return openfeature.NewTargetingKeyMissingResolutionError(errMsg)
	case errors.Is(err, errInvalidContext):
		return openfeature.NewInvalidContextResolutionError(errMsg)
	default:
		return openfeature.NewGeneralResolutionError(errMsg)
	}
}

func errorCodeFor(err error) openfeature.ErrorCode {
	if err == nil {
		return ""
	}
	if graphErr, ok := errors.AsType[*dependencyGraphError](err); ok {
		return graphErr.code
	}
	switch {
	case errors.Is(err, errFlagNotFound):
		return openfeature.FlagNotFoundCode
	case errors.Is(err, errTypeMismatch):
		return openfeature.TypeMismatchCode
	case errors.Is(err, errParseError):
		return openfeature.ParseErrorCode
	case errors.Is(err, errNoConfiguration):
		return openfeature.ProviderNotReadyCode
	case errors.Is(err, errTargetingKeyMissing):
		return openfeature.TargetingKeyMissingCode
	case errors.Is(err, errInvalidContext):
		return openfeature.InvalidContextCode
	default:
		return openfeature.GeneralCode
	}
}
