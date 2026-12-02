// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package appsec

import (
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"

	"github.com/DataDog/go-libddwaf/v5"

	"github.com/DataDog/dd-trace-go/v2/instrumentation/appsec/dyngo"
	globalinternal "github.com/DataDog/dd-trace-go/v2/internal"
	"github.com/DataDog/dd-trace-go/v2/internal/appsec/config"
	"github.com/DataDog/dd-trace-go/v2/internal/appsec/listener"
	"github.com/DataDog/dd-trace-go/v2/internal/appsec/status"
	internalconfig "github.com/DataDog/dd-trace-go/v2/internal/config"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
	"github.com/DataDog/dd-trace-go/v2/internal/remoteconfig"
	"github.com/DataDog/dd-trace-go/v2/internal/telemetry"
	telemetrylog "github.com/DataDog/dd-trace-go/v2/internal/telemetry/log"
)

// Enabled returns true when AppSec is up and running. Meaning that the appsec build tag is enabled, the env var
// DD_APPSEC_ENABLED is set to true, and the tracer is started.
func Enabled() bool {
	a := activeAppSec.Load()
	return a != nil && a.started.Load()
}

// RASPEnabled returns true when DD_APPSEC_RASP_ENABLED=true or is unset. Granted that AppSec is enabled.
func RASPEnabled() bool {
	a := activeAppSec.Load()
	return a != nil && a.started.Load() && a.cfg.RASP
}

// Start AppSec when enabled is enabled by both using the appsec build tag and
// setting the environment variable DD_APPSEC_ENABLED to true.
func Start(opts ...config.StartOption) {
	if globalinternal.BoolEnv("_DD_APPSEC_BLOCKING_UNAVAILABLE", false) {
		opts = append(opts, config.WithBlockingUnavailable(true))
	}
	if globalinternal.BoolEnv("_DD_APPSEC_PROXY_ENVIRONMENT", false) {
		opts = append(opts, config.WithProxyEnvironment())
	}

	startConfig := config.NewStartConfig(opts...)

	mode, modeOrigin, err := startConfig.EnablementMode()
	if err != nil {
		log.Debug("appsec: could not determine the AppSec enablement mode from DD_APPSEC_ENABLED: %s", err.Error())
	}

	defer registerAppsecStartTelemetry(mode, modeOrigin)

	if mode == config.ForcedOff {
		log.Debug("appsec: disabled by the configuration: set the environment variable DD_APPSEC_ENABLED to true to enable it")
		return
	}

	if ok, err := libddwaf.Usable(); !ok && err != nil {
		if mode == config.ForcedOn {
			logUnexpectedStartError(err)
		} else {
			telemetrylog.Error("appsec: remote activation of threats detection cannot be enabled", slog.Any("error", telemetrylog.NewSafeError(err)))
		}
		return
	}

	cfg, err := startConfig.NewConfig()
	if err != nil {
		logUnexpectedStartError(err)
		return
	}
	appsec := newAppSec(cfg)

	log.Debug("appsec: starting the remote configuration client")
	if err := appsec.startRC(); err != nil {
		telemetrylog.Error("appsec: Remote config: disabled due to an instantiation error", slog.Any("error", telemetrylog.NewSafeError(err)))
	}

	if mode == config.RCStandby {
		log.Debug("appsec: %s is not set, appsec won't start until activated through remote configuration", config.EnvEnabled)
		if err := appsec.enableRemoteActivation(); err != nil {
			if errors.Is(err, remoteconfig.ErrClientNotStarted) {
				log.Debug("appsec: remote activation is not available because the remote config client is not started")
			} else {
				logUnexpectedStartError(err)
			}
			appsec.close()
			return
		}
		log.Debug("appsec: awaiting for possible remote activation")
		setActiveAppSec(appsec)
		return
	}

	if err := appsec.start(); err != nil {
		logUnexpectedStartError(err)
		appsec.close()
		return
	}

	internalconfig.RecordProductStart(internalconfig.ProductAppsec)
	setActiveAppSec(appsec)
}

// Implement the AppSec log message C1
func logUnexpectedStartError(err error) {
	log.Error("appsec: could not start because of an unexpected error: %s\nNo security activities will be collected. Please contact support at https://docs.datadoghq.com/help/ for help.", err.Error())

	logger := telemetrylog.With(telemetry.WithTags([]string{"product:appsec"}))
	logger.Error("appsec: could not start because of an unexpected error", slog.Any("error", telemetrylog.NewSafeError(err)))
	telemetry.ProductStartError(telemetry.NamespaceAppSec, err)
}

// Stop AppSec.
func Stop() {
	setActiveAppSec(nil)
}

var (
	activeAppSec atomic.Pointer[appsec]
	mu           sync.Mutex
)

func setActiveAppSec(a *appsec) {
	mu.Lock()
	defer mu.Unlock()
	if previous := activeAppSec.Load(); previous != nil {
		previous.close()
	}
	activeAppSec.Store(a)
}

// close stops the remote config client and AppSec, then releases the WAF manager. The instance must not be used
// afterward.
func (a *appsec) close() {
	a.stopRC()
	a.stop()
	a.cfg.WAFManager.Close()
}

type appsec struct {
	cfg *config.Config
	// featureBuilders are the constructors of the features to start, i.e. the ones not disabled by the configuration.
	featureBuilders []listener.NewFeature
	features        []listener.Feature
	featuresMu      sync.Mutex
	// started is read by Enabled/RASPEnabled and written by start()/stop(), which the
	// remote-config client invokes from its own goroutine; it must be atomic.
	started atomic.Bool
}

func newAppSec(cfg *config.Config) *appsec {
	builders, disabledAddrs := enabledFeatures(cfg.DisabledFeatures)
	cfg.DisabledAddresses = disabledAddrs
	return &appsec{
		cfg:             cfg,
		featureBuilders: builders,
	}
}

// Start AppSec by registering its security protections according to the configured the security rules.
func (a *appsec) start() error {
	if ok, err := libddwaf.Load(); err != nil {
		if !ok {
			return fmt.Errorf("error while loading libddwaf: %w", err)
		}
		log.Error("appsec: non-critical error while loading libddwaf: %s", err.Error()) //errtrack:ignore host native-library compatibility failure
	}

	if err := a.SwapRootOperation(); err != nil {
		return err
	}

	a.enableRCBlocking()
	a.enableRASP()

	status.MarkEnabled()
	a.started.Store(true)
	log.Info("appsec: up and running")

	return nil
}

// Stop AppSec by unregistering the security protections.
func (a *appsec) stop() {
	if !a.started.Load() {
		return
	}

	a.started.Store(false)
	registerAppsecStopTelemetry()
	// Disable RC blocking first so that the following is guaranteed not to be concurrent anymore.
	a.disableRCBlocking()

	a.featuresMu.Lock()
	defer a.featuresMu.Unlock()

	dyngo.SwapRootOperation(nil)

	a.cfg.WAFManager.Reset()

	// TODO: block until no more requests are using dyngo operations

	for _, feature := range a.features {
		feature.Stop()
	}

	a.features = nil
}
