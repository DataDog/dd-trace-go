// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package clickhouse

import (
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"
)

// config holds metadata applied to every span from one wrapped connection.
type config struct {
	spanConfig            *tracer.StartSpanConfig
	serviceName           string
	serviceSource         string
	peerService           string
	resourceName          string
	host                  string
	port                  string
	database              string
	user                  string
	errCheck              func(error) bool
	customTags            map[string]any
	skipNativePropagation bool
}

// Option configures spans from [Open] and [Wrap]. Options never change the
// underlying ClickHouse connection.
type Option interface {
	apply(*config)
}

// OptionFn is a functional option for the ClickHouse integration.
type OptionFn func(*config)

func (fn OptionFn) apply(cfg *config) { fn(cfg) }

func defaults(cfg *config) {
	cfg.serviceName = instr.ServiceName(instrumentation.ComponentDefault, nil)
	cfg.serviceSource = string(instrumentation.PackageClickHouseV2)
}

func newConfig(opts ...Option) *config {
	cfg := new(config)
	defaults(cfg)
	for _, opt := range opts {
		opt.apply(cfg)
	}
	return cfg
}

// WithService sets the service name on ClickHouse spans. Without it, spans use
// the global service name (DD_SERVICE). An empty name keeps that default.
func WithService(name string) OptionFn {
	return func(cfg *config) {
		if name == "" {
			return
		}
		cfg.serviceName = name
		cfg.serviceSource = instrumentation.ServiceSourceWithServiceOption
	}
}

// WithPeerService sets the peer.service tag on ClickHouse spans. Use it to name
// the remote ClickHouse service in Datadog. An empty name omits the tag.
func WithPeerService(name string) OptionFn {
	return func(cfg *config) {
		cfg.peerService = name
	}
}

// WithResourceName replaces the span resource with a fixed name. Use it if
// query text may contain secrets or many distinct values. An empty name uses
// the SQL query, or "Ping" for Ping.
func WithResourceName(name string) OptionFn {
	return func(cfg *config) {
		cfg.resourceName = name
	}
}

// WithHost sets the server hostname tag on spans. [Open] sets it from
// [clickhouse.Options] when there is exactly one address; [Wrap] does not
// read it from the connection.
func WithHost(host string) OptionFn {
	return func(cfg *config) {
		cfg.host = host
	}
}

// WithPort sets the server port tag on spans. [Open] sets it from
// [clickhouse.Options] when there is exactly one address; [Wrap] does not
// read it from the connection.
func WithPort(port string) OptionFn {
	return func(cfg *config) {
		cfg.port = port
	}
}

// WithDatabase sets the database name tag on spans. [Open] sets it from
// [clickhouse.Options]; [Wrap] does not read it from the connection.
func WithDatabase(database string) OptionFn {
	return func(cfg *config) {
		cfg.database = database
	}
}

// WithUser sets the database username tag on spans. [Open] sets it from
// [clickhouse.Options]; [Wrap] does not read it from the connection.
func WithUser(user string) OptionFn {
	return func(cfg *config) {
		cfg.user = user
	}
}

// WithErrorCheck controls which driver errors mark spans as errors. The
// callback runs only for non-nil errors. Return false to suppress the error on
// the span; callers still receive the original error. A nil callback reports
// every non-nil error.
func WithErrorCheck(fn func(error) bool) OptionFn {
	return func(cfg *config) {
		cfg.errCheck = fn
	}
}

// WithCustomTag adds a tag to spans created by the integration. It takes
// precedence over a connection tag with the same key, such as db.name.
func WithCustomTag(key string, value any) OptionFn {
	return func(cfg *config) {
		if cfg.customTags == nil {
			cfg.customTags = make(map[string]any)
		}
		cfg.customTags[key] = value
	}
}
