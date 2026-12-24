// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package valkey

import (
	"github.com/valkey-io/valkey-go"

	"github.com/DataDog/dd-trace-go/v2/instrumentation"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/options"
)

type config struct {
	rawCommand       bool
	serviceName      string
	serviceSource    string
	errCheck         func(err error) bool
	createClientFunc func(clientOption valkey.ClientOption) (valkey.Client, error)
}

// Option represents an option that can be used to create or wrap a client.
type Option func(*config)

func defaultConfig() *config {
	return &config{
		// Do not include the raw command by default since it could contain sensitive data.
		rawCommand:    options.GetBoolEnv("DD_TRACE_VALKEY_RAW_COMMAND", false),
		serviceName:   instr.ServiceName(instrumentation.ComponentDefault, nil),
		serviceSource: string(instrumentation.PackageValkeyIoValkeyGo),
		errCheck: func(err error) bool {
			return err != nil && !valkey.IsValkeyNil(err)
		},
		createClientFunc: valkey.NewClient,
	}
}

// WithRawCommand can be used to set a tag `valkey.raw_command` in the created spans (disabled by default).
// Warning: please note the datadog-agent v7.63.x or below does not support obfuscation for this tag, so use this at your own risk.
func WithRawCommand(rawCommand bool) Option {
	return func(cfg *config) {
		cfg.rawCommand = rawCommand
	}
}

// WithService sets the given service name for the client.
func WithService(name string) Option {
	return func(cfg *config) {
		cfg.serviceName = name
		cfg.serviceSource = instrumentation.ServiceSourceWithServiceOption
	}
}

// WithErrorCheck specifies a function fn which determines whether the passed
// error should be marked as an error.
func WithErrorCheck(fn func(err error) bool) Option {
	return func(cfg *config) {
		cfg.errCheck = fn
	}
}

// WithCreateClientFunc sets a custom function to create the underlying valkey.Client.
// This is useful when you need to wrap or decorate the client before tracing is applied,
// for example to add a valkeyhook:
//
//	valkeytrace.NewClient(
//	    clientOpt,
//	    valkeytrace.WithCreateClientFunc(func(clientOption valkey.ClientOption) (valkey.Client, error) {
//	        cl, err := valkey.NewClient(clientOption)
//	        if err != nil {
//	            return nil, err
//	        }
//	        return valkeyhook.WithHook(cl, &myHook{}), nil
//	    }),
//	)
//
// With automatic instrumentation, the valkey.NewClient call inside fn is
// traced too, so every command gets a second span with the default options.
// To trace it once, put the call in its own assignment and the ignore
// directives on the lines above it:
//
//	//orchestrion:ignore
//	//otelc:ignore
//	cl, err := valkey.NewClient(clientOption)
func WithCreateClientFunc(fn func(clientOption valkey.ClientOption) (valkey.Client, error)) Option {
	return func(cfg *config) {
		cfg.createClientFunc = fn
	}
}
