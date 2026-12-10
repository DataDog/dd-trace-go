// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package redigo // import "github.com/DataDog/dd-trace-go/contrib/gomodule/redigo/v2"

import (
	"math"

	"github.com/DataDog/dd-trace-go/v2/instrumentation"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/options"
)

type dialConfig struct {
	serviceName    string
	serviceSource  string
	spanName       string
	analyticsRate  float64
	skipRaw        bool
	connectionType int
}

const (
	connectionTypeWithTimeout = iota
	connectionTypeWithContext
	connectionTypeDefault
)

// DialOption describes options for the Redis integration.
type DialOption interface {
	apply(*dialConfig)
}

// DialOptionFn represents options applicable to Dial, DialContext and DialURL.
type DialOptionFn func(*dialConfig)

func (fn DialOptionFn) apply(cfg *dialConfig) {
	fn(cfg)
}

func defaults(cfg *dialConfig) {
	cfg.serviceName = instr.ServiceName(instrumentation.ComponentDefault, nil)
	cfg.serviceSource = string(instrumentation.PackageRedigo)
	cfg.spanName = instr.OperationName(instrumentation.ComponentDefault, nil)
	cfg.analyticsRate = instr.AnalyticsRate(false)
	cfg.skipRaw = !options.GetBoolEnv("DD_TRACE_REDIS_RAW_COMMAND", true)

	// Default to withTimeout to maintain backwards compatibility.
	cfg.connectionType = connectionTypeWithTimeout
}

// WithSkipRawCommand reports whether to skip setting the "redis.raw_command" tag
// on instrumenation spans. This may be useful if the Datadog Agent is not
// set up to obfuscate this value and it could contain sensitive information.
func WithSkipRawCommand(skip bool) DialOptionFn {
	return func(cfg *dialConfig) {
		cfg.skipRaw = skip
	}
}

// WithService sets the given service name for the dialled connection.
func WithService(name string) DialOptionFn {
	return func(cfg *dialConfig) {
		cfg.serviceName = name
		cfg.serviceSource = instrumentation.ServiceSourceWithServiceOption
	}
}

// WithAnalytics enables Trace Analytics for all started spans.
func WithAnalytics(on bool) DialOptionFn {
	return func(cfg *dialConfig) {
		if on {
			cfg.analyticsRate = 1.0
		} else {
			cfg.analyticsRate = math.NaN()
		}
	}
}

// WithAnalyticsRate sets the sampling rate for Trace Analytics events
// correlated to started spans.
func WithAnalyticsRate(rate float64) DialOptionFn {
	return func(cfg *dialConfig) {
		if rate >= 0.0 && rate <= 1.0 {
			cfg.analyticsRate = rate
		} else {
			cfg.analyticsRate = math.NaN()
		}
	}
}

// WithTimeoutConnection makes Dial functions return a [ConnWithTimeout]. This is the default.
func WithTimeoutConnection() DialOptionFn {
	return func(cfg *dialConfig) {
		cfg.connectionType = connectionTypeWithTimeout
	}
}

// WithContextConnection makes Dial functions return a [ConnWithContext].
func WithContextConnection() DialOptionFn {
	return func(cfg *dialConfig) {
		cfg.connectionType = connectionTypeWithContext
	}
}

// WithDefaultConnection makes Dial functions return a [Conn], which implements neither
// [redis.ConnWithTimeout] nor [redis.ConnWithContext].
func WithDefaultConnection() DialOptionFn {
	return func(cfg *dialConfig) {
		cfg.connectionType = connectionTypeDefault
	}
}
