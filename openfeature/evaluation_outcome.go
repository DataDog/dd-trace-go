// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package openfeature

import (
	"context"
	"maps"

	of "github.com/open-feature/go-sdk/openfeature"
)

// evaluationOutcome bridges Error to Finally while the OpenFeature dependency
// can pass successful provider details to Finally after an application hook fails.
// Provider.Hooks allocates fresh state for each direct evaluation. Composed
// providers retain child hooks, so they cannot safely use this mutable bridge.
// TODO(open-feature/go-sdk#623): Remove the bridge after upgrading the dependency.
type evaluationOutcome struct {
	of.UnimplementedHook
	err error
}

func (o *evaluationOutcome) Error(_ context.Context, ctx of.HookContext, err error, _ of.HookHints) {
	if ctx.ProviderMetadata().Name == datadogProviderName {
		o.err = err
	}
}

func (o *evaluationOutcome) finalDetails(ctx of.HookContext, details of.InterfaceEvaluationDetails) of.InterfaceEvaluationDetails {
	if o.err == nil || details.ErrorCode != "" {
		return details
	}
	details.Value = ctx.DefaultValue()
	details.Variant = ""
	details.Reason = of.ErrorReason
	details.ErrorCode = of.GeneralCode
	details.ErrorMessage = o.err.Error()
	// Keep configuration identity, consent and evaluation time, but never attribute
	// the caller's default to the assignment discarded by the failing hook.
	details.FlagMetadata = maps.Clone(details.FlagMetadata)
	delete(details.FlagMetadata, metadataAllocationKey)
	delete(details.FlagMetadata, metadataSplitSerialIDKey)
	delete(details.FlagMetadata, metadataDoLogKey)
	delete(details.FlagMetadata, metadataEvaluationFeaturesKey)
	return details
}

func cloneEvaluationHook(hook of.Hook) of.Hook {
	switch h := hook.(type) {
	case *exposureHook:
		return &exposureHook{writer: h.writer, warnUnsupported: h.warnUnsupported}
	case *flagEvalMetricsHook:
		return &flagEvalMetricsHook{metrics: h.metrics}
	case *flagEvalLoggingHook:
		return &flagEvalLoggingHook{writer: h.writer}
	case evaluationTelemetryOptOutHook:
		return evaluationTelemetryOptOutHook{Hook: cloneEvaluationHook(h.Hook)}
	default:
		return hook
	}
}
