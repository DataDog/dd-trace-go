// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package config

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	internalconfig "github.com/DataDog/dd-trace-go/v2/internal/config"
	"github.com/DataDog/dd-trace-go/v2/internal/telemetry"
	"github.com/DataDog/dd-trace-go/v2/internal/telemetry/telemetrytest"
)

func TestAgenticOnboarding(t *testing.T) {
	name := telemetry.EnvToTelemetryName(EnvAgenticOnboarding)
	for _, tc := range []struct {
		name           string
		envVarVal      string
		set            bool
		expectedValue  string
		expectedOrigin telemetry.Origin
	}{
		{
			name:           "set-true",
			envVarVal:      "true",
			set:            true,
			expectedValue:  "true",
			expectedOrigin: telemetry.OriginEnvVar,
		},
		{
			name:           "set-arbitrary",
			envVarVal:      "false",
			set:            true,
			expectedValue:  "false",
			expectedOrigin: telemetry.OriginEnvVar,
		},
		{
			name:           "unset",
			expectedValue:  "",
			expectedOrigin: telemetry.OriginDefault,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.set {
				t.Setenv(EnvAgenticOnboarding, tc.envVarVal)
			}

			expected := []telemetry.Configuration{{Name: name, Value: tc.expectedValue, Origin: tc.expectedOrigin}}
			telemetryClient := new(telemetrytest.MockClient)
			telemetryClient.On("RegisterAppConfigs", expected).Return()
			defer telemetry.MockClient(telemetryClient)()

			registerAgenticOnboardingTelemetry()

			// Always emitted, even when unset (RFC-1113).
			telemetryClient.AssertCalled(t, "RegisterAppConfigs", expected)
			telemetryClient.AssertNumberOfCalls(t, "RegisterAppConfigs", 1)
		})
	}
}

func TestSCAEnabled(t *testing.T) {
	for _, tc := range []struct {
		name              string
		envVarVal         string
		telemetryExpected bool
		telemetryLog      string
		expectedValue     bool
	}{
		{
			name:              "true",
			envVarVal:         "true",
			telemetryExpected: true,
			expectedValue:     true,
		},
		{
			name:              "false",
			envVarVal:         "false",
			telemetryExpected: true,
			expectedValue:     false,
		},
		{
			name:              "undefined",
			envVarVal:         "", // special case for undefined
			telemetryExpected: false,
			expectedValue:     false,
		},
		{
			name:              "parsing error",
			envVarVal:         "not a boolean string representation [at {all!}]",
			telemetryExpected: false,
			telemetryLog:      "appsec: failed to get SCA config",
			expectedValue:     false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.envVarVal != "" {
				t.Setenv(EnvSCAEnabled, tc.envVarVal)
			}

			telemetryClient := new(telemetrytest.MockClient)
			telemetryClient.On("RegisterAppConfigs", []telemetry.Configuration{{Name: EnvSCAEnabled, Value: tc.expectedValue, Origin: telemetry.OriginEnvVar}}).Return()
			telemetryClient.On("RegisterAppConfig", EnvSCAEnabled, tc.expectedValue, telemetry.OriginEnvVar).Return()

			var logMatcher any
			if tc.telemetryLog != "" {
				logMatcher = mock.MatchedBy(func(record telemetry.Record) bool {
					return strings.HasPrefix(record.Message, tc.telemetryLog)
				})
				telemetryClient.On("Log", logMatcher, []telemetry.LogOption(nil)).Return()
			}
			defer telemetry.MockClient(telemetryClient)()

			registerSCAAppConfigTelemetry()

			if tc.telemetryExpected {
				telemetryClient.AssertCalled(t, "RegisterAppConfigs", []telemetry.Configuration{{Name: EnvSCAEnabled, Value: tc.expectedValue, Origin: telemetry.OriginEnvVar}})
				telemetryClient.AssertNumberOfCalls(t, "RegisterAppConfigs", 1)
			} else {
				telemetryClient.AssertNumberOfCalls(t, "RegisterAppConfigs", 0)
			}
			if tc.telemetryLog != "" {
				telemetryClient.AssertCalled(t, "Log", logMatcher, []telemetry.LogOption(nil))
			}
		})
	}
}

func TestIsEnabledByEnvironment(t *testing.T) {
	t.Run("invalid-value-is-considered-set", func(t *testing.T) {
		t.Setenv(EnvEnabled, "not-a-bool")
		enabled, set, err := IsEnabledByEnvironment()
		require.False(t, enabled, "invalid value must be false-y")
		require.True(t, set, "an explicitly-set (even invalid) value must report set=true")
		require.Error(t, err, "an invalid value must return a detailed error")
	})

	t.Run("explicit-true", func(t *testing.T) {
		t.Setenv(EnvEnabled, "true")
		enabled, set, err := IsEnabledByEnvironment()
		require.True(t, enabled)
		require.True(t, set)
		require.NoError(t, err)
	})

	t.Run("explicit-false", func(t *testing.T) {
		t.Setenv(EnvEnabled, "false")
		enabled, set, err := IsEnabledByEnvironment()
		require.False(t, enabled)
		require.True(t, set)
		require.NoError(t, err)
	})

	t.Run("empty-value-is-unset", func(t *testing.T) {
		// An empty value follows env conventions (treated as unset) so remote activation stays possible.
		t.Setenv(EnvEnabled, "")
		enabled, set, _ := IsEnabledByEnvironment()
		require.False(t, enabled)
		require.False(t, set)
	})
}

func TestTracerEnablement(t *testing.T) {
	enabled, disabled := true, false
	for _, tc := range []struct {
		name         string
		env          string
		unset        bool
		code         *bool
		wantMode     EnablementMode
		wantOrigin   telemetry.Origin
		wantParseErr bool
	}{
		{name: "unset", unset: true, wantMode: RCStandby, wantOrigin: telemetry.OriginDefault},
		{name: "empty", wantMode: RCStandby, wantOrigin: telemetry.OriginDefault, wantParseErr: true},
		{name: "invalid", env: "invalid", wantMode: ForcedOff, wantOrigin: telemetry.OriginEnvVar, wantParseErr: true},
		{name: "enabled", env: "true", wantMode: ForcedOn, wantOrigin: telemetry.OriginEnvVar},
		{name: "disabled", env: "false", wantMode: ForcedOff, wantOrigin: telemetry.OriginEnvVar},
		{name: "code enables", env: "invalid", code: &enabled, wantMode: ForcedOn, wantOrigin: telemetry.OriginCode},
		{name: "code disables", env: "true", code: &disabled, wantMode: ForcedOff, wantOrigin: telemetry.OriginCode},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(EnvEnabled, tc.env)
			if tc.unset {
				require.NoError(t, os.Unsetenv(EnvEnabled))
			}
			snapshot := internalconfig.CreateNew()
			if tc.code != nil {
				snapshot.SetAppSecEnabled(*tc.code, telemetry.OriginCode, internalconfig.ProductTracer)
				snapshot.SetAppSecEnabled(!*tc.code, telemetry.OriginCode, internalconfig.ProductProfiler)
				snapshot.ApplyAppSecEnablement(internalconfig.AppSecEnablement{
					Enabled: !*tc.code, Explicit: true, Origin: telemetry.OriginEnvVar,
				})
			}

			mode, origin, err := NewStartConfig(WithTracerEnablement(snapshot)).EnablementMode()

			require.Equal(t, tc.wantMode, mode)
			require.Equal(t, tc.wantOrigin, origin)
			if tc.wantParseErr {
				require.ErrorContains(t, err, "non-boolean value for DD_APPSEC_ENABLED")
			} else {
				require.NoError(t, err)
			}
			setting := snapshot.AppSecEnablement()
			require.Equal(t, tc.wantMode == ForcedOn, setting.Enabled)
			require.Equal(t, tc.wantMode != RCStandby, setting.Explicit)
			require.ErrorIs(t, setting.Err, err)
		})
	}
}

func TestDisabledFeaturesFromEnv(t *testing.T) {
	for _, tc := range []struct {
		name     string
		value    string
		expected map[string]struct{}
	}{
		{name: "empty", value: "", expected: nil},
		{name: "only-separators", value: " , ,", expected: nil},
		{name: "single", value: "http", expected: map[string]struct{}{"http": {}}},
		{
			name:     "list",
			value:    " HTTP, grpc,,http ",
			expected: map[string]struct{}{"http": {}, "grpc": {}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(EnvDisableFeatures, tc.value)
			require.Equal(t, tc.expected, DisabledFeaturesFromEnv())
		})
	}
}
