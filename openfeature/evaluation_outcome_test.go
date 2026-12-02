// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package openfeature

import (
	"context"
	"strconv"
	"sync"
	"testing"

	of "github.com/open-feature/go-sdk/openfeature"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDependentEvaluationTelemetryUsesTerminalRootOutcome(t *testing.T) {
	for _, countsEnabled := range []bool{true, false} {
		for _, gateEnabled := range []bool{false, true} {
			t.Run("counts="+strconv.FormatBool(countsEnabled)+"/gate="+strconv.FormatBool(gateEnabled), func(t *testing.T) {
				h := newOptOutHarness(t, ProviderConfig{EnableEvaluationTelemetryOptOutParameter: new(gateEnabled)})
				writer := h.provider.flagEvalLoggingWriter
				if !countsEnabled {
					hooks := h.provider.hooks[:0]
					for _, hook := range h.provider.hooks {
						inner := hook
						if gate, ok := hook.(evaluationTelemetryOptOutHook); ok {
							inner = gate.Hook
						}
						if _, logging := inner.(*flagEvalLoggingHook); !logging {
							hooks = append(hooks, hook)
						}
					}
					h.provider.hooks = hooks
					h.provider.flagEvalLoggingHook = nil
					h.provider.flagEvalLoggingWriter = nil
					t.Cleanup(writer.stop)
				}
				root := dependencyTestFlag("root", "on", dependencyCondition("parent", operatorOneOf, "on"))
				root.Allocations[0].Rules[0].Conditions = append(root.Allocations[0].Rules[0].Conditions, dependencyCondition("parent", operatorOneOf, "on"))
				root.Allocations[0].Splits[0].Features = splitFeatures{{Key: "cohort", Value: "assigned", Destinations: []string{"EVALUATION"}}}
				h.provider.updateConfiguration(dependencyTestConfig(dependencyTestFlag("parent", "on", nil), root))
				evalCtx := of.NewEvaluationContext("subject", nil)
				const rejectedCalls = 2
				for range rejectedCalls {
					details, err := h.client.BooleanValueDetails(context.Background(), "root", false, evalCtx, of.WithHooks(rejectExposureResultHook{}))
					require.Error(t, err)
					require.False(t, details.Value)
				}
				details, err := h.client.BooleanValueDetails(context.Background(), "root", false, evalCtx)
				require.NoError(t, err)
				require.True(t, details.Value)
				type series struct{ flag, variant, reason, code, allocation string }
				actual := map[series]int64{}
				for _, point := range findCounter(t, collectMetrics(t, h.reader)) {
					actual[series{getAttr(point, attrFlagKey), getAttr(point, attrVariant), getAttr(point, attrReason), getAttr(point, attrErrorType), getAttr(point, attrAllocationKey)}] += point.Value
				}
				assert.Equal(t, map[series]int64{
					{"parent", "on", "static", "", "parent-allocation"}:      rejectedCalls + 1,
					{"root", "", "error", "general", ""}:                     rejectedCalls,
					{"root", "on", "targeting_match", "", "root-allocation"}: 1,
				}, actual)
				writer.stop()
				if writer.ticker == nil {
					writer.drainAndFlush()
				}
				if countsEnabled {
					var failedRoots, successfulRoots, parents int64
					for _, event := range h.sink.events {
						if event.Flag.Key == "parent" {
							parents += event.EvaluationCount
							require.Nil(t, event.Error)
							continue
						}
						require.Equal(t, "root", event.Flag.Key)
						if event.RuntimeDefault {
							failedRoots += event.EvaluationCount
							require.Nil(t, event.Variant)
							require.Nil(t, event.Allocation)
							require.NotNil(t, event.Error)
							assert.Equal(t, string(of.GeneralCode), event.Error.Message)
							assert.Empty(t, event.Features)
						} else {
							successfulRoots += event.EvaluationCount
							require.NotNil(t, event.Variant)
							require.NotNil(t, event.Allocation)
							require.Nil(t, event.Error)
							assert.Equal(t, map[string]any{"cohort": "assigned"}, event.Features)
						}
					}
					assert.EqualValues(t, rejectedCalls, failedRoots)
					assert.EqualValues(t, 1, successfulRoots)
					assert.EqualValues(t, rejectedCalls+1, parents)
				} else {
					require.Empty(t, h.sink.events)
				}
			})
		}
	}
}

func TestConcurrentEvaluationTelemetryKeepsTerminalOutcomesSeparate(t *testing.T) {
	h := newOptOutHarness(t, ProviderConfig{EnableEvaluationTelemetryOptOutParameter: new(true)})
	h.provider.updateConfiguration(dependencyTestConfig(
		dependencyTestFlag("parent", "on", nil),
		dependencyTestFlag("root", "on", dependencyCondition("parent", operatorOneOf, "on")),
	))
	const callsPerOutcome = 16
	var calls sync.WaitGroup
	for range callsPerOutcome {
		calls.Go(func() {
			details, err := h.client.BooleanValueDetails(context.Background(), "root", false,
				of.NewEvaluationContext("rejected", nil), of.WithHooks(rejectExposureResultHook{}))
			assert.Error(t, err)
			assert.False(t, details.Value)
		})
		calls.Go(func() {
			details, err := h.client.BooleanValueDetails(context.Background(), "root", false, of.NewEvaluationContext("accepted", nil))
			assert.NoError(t, err)
			assert.True(t, details.Value)
		})
	}
	calls.Wait()
	var errors, successes, prerequisites int64
	for _, point := range findCounter(t, collectMetrics(t, h.reader)) {
		if getAttr(point, attrFlagKey) == "parent" {
			prerequisites += point.Value
			continue
		}
		if getAttr(point, attrReason) == "error" {
			errors += point.Value
			assert.Empty(t, getAttr(point, attrVariant))
			assert.Empty(t, getAttr(point, attrAllocationKey))
			assert.Equal(t, "general", getAttr(point, attrErrorType))
		} else {
			successes += point.Value
		}
	}
	assert.EqualValues(t, callsPerOutcome, errors)
	assert.EqualValues(t, callsPerOutcome, successes)
	assert.EqualValues(t, 2*callsPerOutcome, prerequisites)
	h.provider.flagEvalLoggingWriter.stop()
	if h.provider.flagEvalLoggingWriter.ticker == nil {
		h.provider.flagEvalLoggingWriter.drainAndFlush()
	}
	var failedLogs, successfulLogs int64
	for _, event := range h.sink.events {
		if event.Flag.Key != "root" {
			continue
		}
		if event.RuntimeDefault {
			failedLogs += event.EvaluationCount
		} else {
			successfulLogs += event.EvaluationCount
		}
	}
	assert.EqualValues(t, callsPerOutcome, failedLogs)
	assert.EqualValues(t, callsPerOutcome, successfulLogs)
}
