// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package traceprof

import (
	"sync/atomic"

	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"

	"github.com/DataDog/dd-trace-go/v2/internal/log"
	"github.com/DataDog/dd-trace-go/v2/internal/remoteconfig"
)

// ProductAPMProfiling is the Remote Config product that activates the profiler.
const ProductAPMProfiling = "APM_PROFILING"

var remoteStarter atomic.Pointer[func() error]

// SetRemoteStarter registers the function that starts the profiler when an
// APM_PROFILING configuration is received. The profiler package registers it
// at init, as the tracer cannot import the profiler package.
func SetRemoteStarter(start func() error) {
	log.Warn("traceprof: SetRemoteStarter %v", start)
	remoteStarter.Store(&start)
}

// SubscribeRC subscribes to the APM_PROFILING product. It is called by the
// tracer when it starts Remote Config. It does nothing if the profiler package
// is not linked into the program.
func SubscribeRC() error {
	if remoteStarter.Load() == nil {
		return nil
	}

	_, err := remoteconfig.Subscribe(ProductAPMProfiling, onRCUpdate)
	return err
}

func onRCUpdate(update remoteconfig.ProductUpdate) map[string]state.ApplyStatus {
	statuses := make(map[string]state.ApplyStatus, len(update))
	start := false

	for path, data := range update {
		statuses[path] = state.ApplyStatus{State: state.ApplyStateAcknowledged}
		if data != nil {
			start = true
		}
	}

	if !start {
		return statuses
	}

	log.Debug("traceprof: received %s configuration, starting the profiler", ProductAPMProfiling)
	if err := (*remoteStarter.Load())(); err != nil {
		log.Warn("traceprof: could not start the profiler from Remote Config: %s", err.Error())
		for path, data := range update {
			if data != nil {
				statuses[path] = state.ApplyStatus{State: state.ApplyStateError, Error: err.Error()}
			}
		}
	}

	return statuses
}
