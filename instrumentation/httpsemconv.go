// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package instrumentation

import (
	internalconfig "github.com/DataDog/dd-trace-go/v2/internal/config"
	"github.com/DataDog/dd-trace-go/v2/internal/httpsemconv"
)

// The types below let integrations in other modules record HTTP metrics. They
// are for internal use by the integrations of this repository only.
type (
	HTTPSemconvRecorder    = httpsemconv.Recorder
	HTTPClientAttrs        = httpsemconv.ClientAttrs
	HTTPClientRequestAttrs = httpsemconv.ClientRequestAttrs
	HTTPConnState          = httpsemconv.ConnState
)

// HTTPConnIdle and HTTPConnActive are the states of a client connection.
const (
	HTTPConnIdle   = httpsemconv.ConnIdle
	HTTPConnActive = httpsemconv.ConnActive
)

// HTTPSemconvRecorder returns the recorder of the OTel HTTP metrics, or nil when
// the tracer does not record them. It is for internal use.
func (i *Instrumentation) HTTPSemconvRecorder() HTTPSemconvRecorder {
	return httpsemconv.Get()
}

// HTTPSemconvExperimentalEnabled reports whether the configuration enables the
// OTel HTTP metrics still in development. It is for internal use.
func (i *Instrumentation) HTTPSemconvExperimentalEnabled() bool {
	cfg := internalconfig.Get()
	return cfg.ExperimentalFeaturesEnabled() && cfg.OTelSemanticsEnabled() && cfg.OTLPSpanMetricsEnabled()
}
