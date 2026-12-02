// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025 Datadog, Inc.

package openfeature

import (
	"strings"
	"time"

	"github.com/DataDog/dd-trace-go/v2/internal/config"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
)

// Source identifies which delivery mechanism feeds feature-flag configuration
// to the provider.
type Source int

const (
	// SourceDisabled means no configuration source should be started.
	SourceDisabled Source = iota
	// SourceAgentless means configuration is polled directly from Datadog over HTTPS.
	SourceAgentless
	// SourceRemoteConfig means configuration is delivered through the Agent's Remote Config.
	SourceRemoteConfig
)

// String returns the DD_FEATURE_FLAGS_CONFIGURATION_SOURCE spelling of s, or
// "disabled" for SourceDisabled.
func (s Source) String() string {
	switch s {
	case SourceAgentless:
		return "agentless"
	case SourceRemoteConfig:
		return "remote_config"
	default:
		return "disabled"
	}
}

// Settings is the resolved, ready-to-use configuration for starting a
// feature-flag delivery source.
type Settings struct {
	Source Source

	// AgentlessBaseURL is the configured Agentless base URL override.
	// SENSITIVE: may embed credentials; never log.
	AgentlessBaseURL string
	PollInterval     time.Duration
	RequestTimeout   time.Duration

	Site   string
	APIKey string
	Env    string

	// LegacyKeyDecided reports whether DD_EXPERIMENTAL_FLAGGING_PROVIDER_ENABLED
	// was the deciding input for Source.
	LegacyKeyDecided bool
}

// ResolveSettings resolves the feature-flag delivery Settings from cfg.
func ResolveSettings(cfg *config.Config) Settings {
	resolved, legacyDecided := resolveSourceFromConfig(cfg)

	return Settings{
		Source:           resolved,
		AgentlessBaseURL: cfg.FeatureFlagsAgentlessBaseURL(),
		PollInterval:     cfg.FeatureFlagsAgentlessPollInterval(),
		RequestTimeout:   cfg.FeatureFlagsAgentlessRequestTimeout(),
		Site:             cfg.Site(),
		APIKey:           cfg.APIKey(),
		Env:              cfg.Env(),
		LegacyKeyDecided: legacyDecided,
	}
}

// resolveSourceFromConfig reads only the four config fields that feed resolveSource,
// so callers that just need the delivery source don't pay for the unrelated reads
// ResolveSettings performs. legacyDecided has the same meaning as in resolveSource.
func resolveSourceFromConfig(cfg *config.Config) (resolved Source, legacyDecided bool) {
	enabled, enabledSet := cfg.FeatureFlagsEnabled()
	source, sourceSet := cfg.FeatureFlagsConfigurationSource()
	legacyEnabled, legacyEnabledSet := cfg.ExperimentalFlaggingProviderEnabled()

	return resolveSource(sourceInputs{
		enabled:          enabled,
		enabledSet:       enabledSet,
		source:           source,
		sourceSet:        sourceSet,
		legacyEnabled:    legacyEnabled,
		legacyEnabledSet: legacyEnabledSet,
	})
}

// RemoteConfigSourceSelected reports whether cfg resolves to SourceRemoteConfig.
// It lets the tracer decide whether to keep its eager Remote Config subscription
// without importing this package's full Settings machinery.
func RemoteConfigSourceSelected(cfg *config.Config) bool {
	source, _ := resolveSourceFromConfig(cfg)
	return source == SourceRemoteConfig
}

// sourceInputs is the pure, table-testable input to resolveSource.
type sourceInputs struct {
	enabled    bool
	enabledSet bool

	source    string // raw, untrimmed
	sourceSet bool

	legacyEnabled    bool
	legacyEnabledSet bool
}

// resolveSource applies the fail-closed precedence rules for selecting a
// delivery Source. legacyDecided reports whether the deprecated
// DD_EXPERIMENTAL_FLAGGING_PROVIDER_ENABLED key was the deciding input.
func resolveSource(in sourceInputs) (source Source, legacyDecided bool) {
	if in.enabledSet && !in.enabled {
		return SourceDisabled, false
	}

	if in.sourceSet {
		if s := strings.ToLower(strings.TrimSpace(in.source)); s != "" {
			switch s {
			case "agentless":
				return SourceAgentless, false
			case "remote_config":
				return SourceRemoteConfig, false
			case "offline":
				return SourceDisabled, false
			default:
				log.Warn("openfeature: unsupported Feature Flagging configuration source %q; provider disabled", in.source) //errtrack:ignore invalid user configuration
				return SourceDisabled, false
			}
		}
	}

	if in.enabledSet {
		return SourceAgentless, false
	}

	if in.legacyEnabledSet {
		if in.legacyEnabled {
			return SourceRemoteConfig, true
		}
		return SourceDisabled, true
	}

	return SourceAgentless, false
}
