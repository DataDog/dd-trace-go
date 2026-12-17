// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package config

import (
	"fmt"
	"log/slog"
	"time"

	sharedinternal "github.com/DataDog/dd-trace-go/v2/internal"
	internalconfig "github.com/DataDog/dd-trace-go/v2/internal/config"
	"github.com/DataDog/dd-trace-go/v2/internal/remoteconfig"
	"github.com/DataDog/dd-trace-go/v2/internal/stableconfig"
	"github.com/DataDog/dd-trace-go/v2/internal/telemetry"
	telemetrylog "github.com/DataDog/dd-trace-go/v2/internal/telemetry/log"
)

func init() {
	registerSCAAppConfigTelemetry()
	registerAgenticOnboardingTelemetry()
}

// Register the global app telemetry configuration related to the Software Composition Analysis (SCA) product.
// Report over telemetry whether SCA's enablement env var was set or not along with its value. Nothing is reported in
// case of an error or if the env var is not set.
func registerSCAAppConfigTelemetry() {
	_, _, err := stableconfig.Bool(EnvSCAEnabled, false)
	if err != nil {
		telemetrylog.Error("appsec: failed to get SCA config", slog.Any("error", telemetrylog.NewSafeError(err)))
		return
	}
}

// registerAgenticOnboardingTelemetry reports [EnvAgenticOnboarding] verbatim in configuration
// telemetry (RFC-1113), always emitted: unset reports an empty value with origin=default.
func registerAgenticOnboardingTelemetry() {
	stableconfig.String(EnvAgenticOnboarding, "")
}

// The following environment variables dictate the enablement of different the ASM products.
const (
	// EnvEnabled controls ASM Threats Protection's enablement.
	EnvEnabled = internalconfig.AppSecEnabledKey
	// EnvSCAEnabled controls ASM Software Composition Analysis (SCA)'s enablement.
	EnvSCAEnabled = "DD_APPSEC_SCA_ENABLED"
	// EnvAgenticOnboarding is set by Datadog's agentic onboarding solution when it configures App &
	// API Protection. It carries no behavior; its value is reported in configuration telemetry only.
	EnvAgenticOnboarding = "DD_APPSEC_AGENTIC_ONBOARDING"
)

// StartOption is used to customize the AppSec configuration when invoked with appsec.Start()
type StartOption func(c *StartConfig)

type StartConfig struct {
	// RC is the remote config client configuration to be used.
	RC *remoteconfig.ClientConfig
	// IsEnabled is a function that determines whether AppSec is enabled or not. When unset, the
	// default [IsEnabled] function is used.
	EnablementMode func() (EnablementMode, telemetry.Origin, error)
	// MetaStructAvailable is true if the span can carry meta_struct to the backend: the agent
	// supports it and the tracer does not export over OTLP.
	MetaStructAvailable bool

	APISecOptions []APISecOption

	// BlockingUnavailable is true when the application run in an environment where blocking is not possible
	BlockingUnavailable bool

	// ProxyEnvironment is true if the application is running in a proxy environment,
	// such as within an Envoy External Processor.
	ProxyEnvironment bool
}

type EnablementMode int8

const (
	// ForcedOff is the mode where AppSec is forced to be disabled, not allowing remote activation.
	ForcedOff EnablementMode = -1
	// RCStandby is the mode where AppSec is in stand-by, waiting remote activation.
	RCStandby EnablementMode = 0
	// ForcedOn is the mode where AppSec is forced to be enabled.
	ForcedOn EnablementMode = 1
)

func NewStartConfig(opts ...StartOption) *StartConfig {
	c := &StartConfig{
		EnablementMode: func() (EnablementMode, telemetry.Origin, error) {
			return startupEnablementMode(environmentEnablement())
		},
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// WithEnablementMode forces AppSec enablement, replacing the default initialization conditions
// implemented by [IsEnabledByEnvironment].
func WithEnablementMode(mode EnablementMode) StartOption {
	return func(c *StartConfig) {
		c.EnablementMode = func() (EnablementMode, telemetry.Origin, error) {
			return mode, telemetry.OriginCode, nil
		}
	}
}

// WithTracerEnablement records the startup selection on the tracer's config.
func WithTracerEnablement(snapshot *internalconfig.Config) StartOption {
	return func(c *StartConfig) {
		c.EnablementMode = func() (EnablementMode, telemetry.Origin, error) {
			setting := snapshot.AppSecEnablement()
			if setting.Origin != telemetry.OriginCode {
				setting = snapshot.ApplyAppSecEnablement(environmentEnablement())
			}
			return startupEnablementMode(setting)
		}
	}
}

func startupEnablementMode(setting internalconfig.AppSecEnablement) (EnablementMode, telemetry.Origin, error) {
	if !setting.Explicit {
		return RCStandby, telemetry.OriginDefault, setting.Err
	}
	mode := ForcedOff
	if setting.Enabled {
		mode = ForcedOn
	}
	if setting.Origin == telemetry.OriginCode {
		return mode, telemetry.OriginCode, setting.Err
	}
	// Activation metrics use the environment origin for all explicit non-code inputs.
	return mode, telemetry.OriginEnvVar, setting.Err
}

// WithRCConfig sets the AppSec remote config client configuration to the specified cfg
func WithRCConfig(cfg remoteconfig.ClientConfig) StartOption {
	return func(c *StartConfig) {
		c.RC = &cfg
	}
}

func WithMetaStructAvailable(available bool) StartOption {
	return func(c *StartConfig) {
		c.MetaStructAvailable = available
	}
}

func WithAPISecOptions(opts ...APISecOption) StartOption {
	return func(c *StartConfig) {
		c.APISecOptions = append(c.APISecOptions, opts...)
	}
}

func WithBlockingUnavailable(unavailable bool) StartOption {
	return func(c *StartConfig) {
		c.BlockingUnavailable = unavailable
	}
}

func WithProxyEnvironment() StartOption {
	return func(c *StartConfig) {
		c.APISecOptions = append(c.APISecOptions, WithProxy())
	}
}

// Config is the AppSec configuration.
type Config struct {
	*WAFManager

	// WAFTimeout is the maximum WAF execution time
	WAFTimeout time.Duration
	// TraceRateLimit is the AppSec trace rate limit (traces per second).
	TraceRateLimit int64
	// APISec configuration
	APISec APISecConfig
	// StackTrace is the AppSec stack trace configuration.
	StackTrace StackTraceConfig
	// RC is the remote configuration client used to receive product configuration updates. Nil if RC is disabled (default)
	RC *remoteconfig.ClientConfig
	// RASP determines whether RASP features are enabled or not.
	RASP bool
	// DisabledFeatures is the set of feature names that must not be started, read from [EnvDisableFeatures].
	DisabledFeatures map[string]struct{}
	// DisabledAddresses are the WAF addresses of the disabled features, removed from [Config.SupportedAddresses] so
	// that the WAF never evaluates them. It is set by the appsec package from [Config.DisabledFeatures].
	DisabledAddresses AddressSet
	// SupportedAddresses are the addresses that the AppSec listener will bind to.
	SupportedAddresses AddressSet
	// MetaStructAvailable is true if the span can carry meta_struct to the backend: the agent
	// supports it and the tracer does not export over OTLP.
	MetaStructAvailable bool
	// BlockingUnavailable is true when the application run in an environment where blocking is not possible
	BlockingUnavailable bool
	// TracingAsTransport is true if APM is disabled and manually force keeping a trace is the only way for it to be sent.
	TracingAsTransport bool
}

// AddressSet is a set of WAF addresses.
type AddressSet map[string]struct{}

func NewAddressSet(addrs []string) AddressSet {
	set := make(AddressSet, len(addrs))
	for _, addr := range addrs {
		set[addr] = struct{}{}
	}
	return set
}

// AnyOf returns true if any of the addresses in the set are in the given list.
func (set AddressSet) AnyOf(anyOf ...string) bool {
	for _, addr := range anyOf {
		if _, ok := set[addr]; ok {
			return true
		}
	}

	return false
}

// IsEnabledByEnvironment returns true when appsec is enabled by the environment variable
// [EnvEnabled] being set to a truthy value, as well as whether the environment variable was set at
// all or not (so it is possible to distinguish between explicitly false, and false-by-default).
// If the [EnvEnabled] variable is set to a value that is not a valid boolean (according to
// [strconv.ParseBool]), it is considered false-y, and a detailed error is also returned.
func IsEnabledByEnvironment() (enabled bool, set bool, err error) {
	setting := environmentEnablement()
	return setting.Enabled, setting.Explicit, setting.Err
}

func environmentEnablement() internalconfig.AppSecEnablement {
	enabled, source, invalidEnv, err := stableconfig.BoolWithSource(EnvEnabled, internalconfig.DefaultAppSecEnabled)
	// A rejected nonempty environment value is still an explicit choice.
	// Without a valid source, it forces AppSec off and prevents remote activation.
	return internalconfig.AppSecEnablement{
		Enabled:  enabled,
		Explicit: source.Origin != telemetry.OriginDefault || invalidEnv,
		Origin:   source.Origin,
		ConfigID: source.ConfigID,
		Err:      err,
	}
}

// NewConfig returns a fresh appsec configuration read from the env
func (c *StartConfig) NewConfig() (*Config, error) {
	data, err := RulesFromEnv()
	if err != nil {
		return nil, fmt.Errorf("reading WAF rules from environment: %w", err)
	}
	manager, err := NewWAFManagerWithStaticRules(NewObfuscatorConfig(), data)
	if err != nil {
		return nil, err
	}

	return &Config{
		WAFManager:          manager,
		WAFTimeout:          WAFTimeoutFromEnv(),
		TraceRateLimit:      RateLimitFromEnv(),
		APISec:              NewAPISecConfig(c.APISecOptions...),
		StackTrace:          NewStackTraceConfig(),
		RASP:                RASPEnabled(),
		DisabledFeatures:    DisabledFeaturesFromEnv(),
		RC:                  c.RC,
		MetaStructAvailable: c.MetaStructAvailable,
		BlockingUnavailable: c.BlockingUnavailable,
		TracingAsTransport:  !sharedinternal.BoolEnv("DD_APM_TRACING_ENABLED", true),
	}, nil
}
