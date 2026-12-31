// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025 Datadog, Inc.

package openfeature

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	rc "github.com/DataDog/datadog-agent/pkg/remoteconfig/state"

	"github.com/DataDog/dd-trace-go/v2/internal"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
	internalffe "github.com/DataDog/dd-trace-go/v2/internal/openfeature"
	"github.com/DataDog/dd-trace-go/v2/internal/remoteconfig"
)

var errInvalidSemverComparand = errors.New("invalid semantic version comparand")

func startWithRemoteConfig(config ProviderConfig) (*DatadogProvider, error) {
	logOnboarding("starting remote_config configuration source (Agent Remote Configuration)")
	provider := newDatadogProviderWithSourceAndEVP(
		config,
		internalffe.SourceRemoteConfig,
		newEVPClient(),
	)

	// Subscribe via the internal package, which serializes with tracer subscription
	// and starts RC only if needed (slow path). Every provider then attaches to the
	// same subscription.
	if err := internalffe.SubscribeProvider(); err != nil {
		return nil, fmt.Errorf("failed to subscribe to Remote Config: %w", err)
	}
	if !attachProvider(provider) {
		// This shouldn't happen since SubscribeProvider just ensured the subscription.
		return nil, errors.New("failed to attach to the Remote Config subscription")
	}
	log.Debug("openfeature: attached to the Remote Config subscription")
	return provider, nil
}

// rcCallback applies one Remote Config update for the FFE_FLAGS product.
//
// Each path delivers a complete configuration, and the provider uses one of
// them at a time: the most recently applied one, as the other SDKs do. Paths
// are never merged. Within one update, removals are handled before
// deliveries, and deliveries are taken in sorted path order, so when several
// paths are delivered together the last valid one in that order is used.
// Removing a path clears the configuration only when that path is the one in
// use. If Remote Config still assigns a path whose configuration was rejected,
// the last valid configuration stays in use until that path is replaced or
// removed too. The result of the whole update is published in one swap, so a
// concurrent evaluation sees either the configuration before the update or
// the one after it.
func (p *DatadogProvider) rcCallback(update remoteconfig.ProductUpdate) map[string]rc.ApplyStatus {
	statuses := make(map[string]rc.ApplyStatus, len(update))
	paths := slices.Sorted(maps.Keys(update))

	p.rcMu.Lock()
	defer p.rcMu.Unlock()

	// A new client, for example after a tracer restart, delivers every path it
	// is assigned and never reports the removal of the previous client's paths.
	if generation := internalffe.Generation(); generation != p.rcGeneration {
		p.rcGeneration = generation
		p.rcPath = ""
		clear(p.rcRejected)
	}

	for _, path := range paths {
		if update[path] != nil {
			continue
		}
		statuses[path] = rc.ApplyStatus{State: rc.ApplyStateAcknowledged}
		delete(p.rcRejected, path)
		if path != p.rcPath {
			logOnboarding("remote_config configuration %q removed; it is not the configuration in use", path)
			continue
		}
		logOnboarding("remote_config configuration %q removed; it was the configuration in use", path)
		p.rcPath = ""
	}
	var next *universalFlagsConfiguration
	for _, path := range paths {
		data := update[path]
		if data == nil {
			continue
		}
		config, status := decodeConfigUpdate(path, data)
		statuses[path] = status
		if config == nil {
			if p.rcRejected == nil {
				p.rcRejected = make(map[string]struct{})
			}
			p.rcRejected[path] = struct{}{}
			continue
		}
		delete(p.rcRejected, path)
		if next != nil {
			logOnboarding("remote_config configuration %q superseded by %q in the same update", p.rcPath, path)
		}
		p.rcPath = path
		next = config
	}
	if next == nil {
		switch {
		case p.rcPath != "" || p.getConfiguration() == nil:
			// The configuration in use, or its absence, is unchanged.
		case len(p.rcRejected) > 0:
			logOnboarding("remote_config still assigns a rejected configuration; keeping the last valid one until it is replaced or removed")
		default:
			logOnboarding("remote_config removed the configuration in use without a valid replacement; no configuration remains in use")
			p.updateConfiguration(nil)
		}
		return statuses
	}

	p.updateConfiguration(next)
	if log.DebugEnabled() {
		// sdk_env is the environment the Remote Config client reports to the
		// Agent; config_env is the one the delivered configuration names.
		logOnboarding("remote_config configuration %q applied successfully (%d flag(s), %d rejected, sdk_env=%s, config_env=%s, created_at=%s)",
			p.rcPath, len(next.Flags), len(next.invalidFlags),
			cmp.Or(remoteconfig.ActiveEnv(), "unset"), cmp.Or(next.Environment.Name, "unset"),
			formatCreatedAt(next.CreatedAt))
		logRejectedFlags(fmt.Sprintf("remote_config configuration %q", p.rcPath), next)
	}
	return statuses
}

// decodeConfigUpdate parses and validates the configuration one Remote Config
// path delivered. It returns nil and an error status when the configuration
// must not be used.
func decodeConfigUpdate(path string, data []byte) (*universalFlagsConfiguration, rc.ApplyStatus) {
	logOnboarding("remote_config configuration %q received", path)

	var config universalFlagsConfiguration
	if err := json.Unmarshal(data, &config); err != nil {
		// Remote Config callbacks run on the Remote Config client goroutine.
		containLoggerPanic(func() {
			log.Error("openfeature: remote config: failed to unmarshal configuration %q, keeping the last known configuration: %v", path, err.Error()) //errtrack:ignore failure is returned through Remote Config apply status
		})
		return nil, rc.ApplyStatus{
			State: rc.ApplyStateError,
			Error: fmt.Sprintf("failed to unmarshal configuration: %v", err),
		}
	}

	if err := validateConfiguration(&config); err != nil {
		// Remote Config callbacks run on the Remote Config client goroutine.
		containLoggerPanic(func() {
			log.Error("openfeature: remote config: invalid configuration %q, keeping the last known configuration: %v", path, err.Error()) //errtrack:ignore failure is returned through Remote Config apply status
		})
		return nil, rc.ApplyStatus{
			State: rc.ApplyStateError,
			Error: fmt.Sprintf("invalid configuration: %v", err),
		}
	}
	return &config, rc.ApplyStatus{State: rc.ApplyStateAcknowledged}
}

// validateConfiguration performs basic validation on a serverConfiguration.
func validateConfiguration(config *universalFlagsConfiguration) error {
	if config == nil {
		return errors.New("configuration is nil")
	}

	if config.Format != "SERVER" {
		return fmt.Errorf("unsupported format %q, expected SERVER (Is the remote config payload the right format ?)", config.Format)
	}

	// Decoding already moves flags that fail to parse or validate into
	// invalidFlags, so they count as delivered flags here: a payload whose
	// every flag was rejected must not replace the last good configuration.
	hasFlags := len(config.Flags) > 0 || len(config.invalidFlags) > 0

	// Validate each flag and delete invalid ones from the map
	// Collect errors for reporting
	errs := make([]error, 0, len(config.Flags))
	maps.DeleteFunc(config.Flags, func(flagKey string, flag *flag) bool {
		err := validateFlag(flagKey, flag)
		errs = append(errs, err)
		return err != nil
	})

	if hasFlags && len(config.Flags) == 0 {
		errs = append(errs, errors.New("all flags are invalid"))
		for _, flagKey := range slices.Sorted(maps.Keys(config.invalidFlags)) {
			errs = append(errs, fmt.Errorf("flag %q: %w", flagKey, config.invalidFlags[flagKey]))
		}
	}

	return errors.Join(errs...)
}

func validateFlag(flagKey string, flag *flag) error {
	if flag == nil {
		return fmt.Errorf("flag %q is nil", flagKey)
	}

	if flag.Key != flagKey {
		return fmt.Errorf("flag key mismatch: map key %q != flag.Key %q", flagKey, flag.Key)
	}

	// Validate variation type
	switch flag.VariationType {
	case valueTypeBoolean, valueTypeString, valueTypeInteger, valueTypeNumeric, valueTypeJSON:
		// Valid types
	default:
		return fmt.Errorf("flag %q has invalid variation type %q", flagKey, flag.VariationType)
	}

	for i, allocation := range flag.Allocations {
		if allocation == nil {
			return fmt.Errorf("flag %q allocation %d is nil", flagKey, i)
		}

		for j, split := range allocation.Splits {
			if split == nil {
				return fmt.Errorf("flag %q allocation %d split %d is nil", flagKey, i, j)
			}

			for _, shard := range split.Shards {
				if shard.TotalShards <= 0 || uint64(shard.TotalShards) > uint64(^uint32(0)) {
					return fmt.Errorf("flag %q allocation %d split %d has shard with invalid TotalShards %d",
						flagKey, i, j, shard.TotalShards)
				}
				for _, shardRange := range shard.Ranges {
					if shardRange == nil {
						return fmt.Errorf("flag %q allocation %d split %d has nil shard range", flagKey, i, j)
					}
					if shardRange.Start < 0 || shardRange.End < 0 {
						return fmt.Errorf("flag %q allocation %d split %d has shard with negative range bounds",
							flagKey, i, j)
					}
				}
			}

			if split.Shards == nil {
				return fmt.Errorf("flag %q allocation %d split %d is missing shards", flagKey, i, j)
			}

			if _, exists := flag.Variations[split.VariationKey]; !exists {
				return fmt.Errorf("flag %q allocation %d split %d references non-existent variation %q",
					flagKey, i, j, split.VariationKey)
			}
		}

		for _, rule := range allocation.Rules {
			if rule == nil {
				return fmt.Errorf("flag %q allocation %d has nil rule", flagKey, i)
			}

			for _, condition := range rule.Conditions {
				if condition == nil {
					return fmt.Errorf("flag %q allocation %d rule has nil condition", flagKey, i)
				}

				switch condition.Operator {
				case operatorLT, operatorLTE, operatorGT, operatorGTE,
					operatorSemverEQ, operatorSemverNEQ, operatorSemverLT,
					operatorSemverLTE, operatorSemverGT, operatorSemverGTE,
					operatorMatches, operatorNotMatches,
					operatorOneOf, operatorNotOneOf, operatorIsNull:
				default:
					return fmt.Errorf("flag %q allocation %d rule has unknown operator %q",
						flagKey, i, condition.Operator)
				}

				switch condition.Operator {
				case operatorLT, operatorLTE, operatorGT, operatorGTE:
					if _, ok := internal.ToFloat64(condition.Value); !ok {
						return fmt.Errorf("flag %q allocation %d rule has condition with operator %q that requires numeric value",
							flagKey, i, condition.Operator)
					}
				case operatorMatches, operatorNotMatches:
					regex, ok := condition.Value.(string)
					if !ok {
						return fmt.Errorf("flag %q allocation %d rule has condition with operator %q that requires string value",
							flagKey, i, condition.Operator)
					}
					if _, err := loadRegex(regex); err != nil {
						return fmt.Errorf("flag %q allocation %d rule has condition with invalid regex %q: %v",
							flagKey, i, regex, err)
					}
				case operatorOneOf, operatorNotOneOf:
					if _, ok := condition.Value.([]any); !ok {
						if _, ok := condition.Value.([]string); !ok {
							return fmt.Errorf("flag %q allocation %d rule has condition with operator %q that requires array value",
								flagKey, i, condition.Operator)
						}
					}
				case operatorIsNull:
					if _, ok := condition.Value.(bool); !ok {
						return fmt.Errorf("flag %q allocation %d rule has condition with operator %q that requires boolean value",
							flagKey, i, condition.Operator)
					}
				case operatorSemverEQ, operatorSemverNEQ, operatorSemverLT,
					operatorSemverLTE, operatorSemverGT, operatorSemverGTE:
					comparand, ok := condition.Value.(string)
					if !ok {
						return fmt.Errorf("%w: flag %q allocation %d rule has condition with operator %q that requires string value",
							errInvalidSemverComparand, flagKey, i, condition.Operator)
					}
					parsedComparand, ok := parseSemver(comparand)
					if !ok {
						return fmt.Errorf("%w: flag %q allocation %d rule has condition with operator %q and invalid semantic version %q",
							errInvalidSemverComparand, flagKey, i, condition.Operator, comparand)
					}
					condition.semverComparand = &parsedComparand
				}
			}
		}
	}
	return nil
}

// stopRemoteConfig detaches the provider from Remote Config updates. When the
// last provider detaches, the FFE_FLAGS evaluation capability is unregistered;
// the subscription itself stays, because the tracer may own it.
func (p *DatadogProvider) stopRemoteConfig() {
	p.mu.Lock()
	detach := p.rcDetach
	p.rcDetach = nil
	p.mu.Unlock()
	if detach != nil {
		detach()
	}
}
