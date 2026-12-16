// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package otelc holds the otelc rules for cloudevents/sdk-go.v2 and the
// function they call. See otelc.yaml.
package otelc

import (
	"github.com/cloudevents/sdk-go/v2/client"

	cloudeventstrace "github.com/DataDog/dd-trace-go/contrib/cloudevents/sdk-go.v2/v2"
)

// WrapClient installs the Datadog observability service on c, the client a
// CloudEvents constructor returned with err. It applies the same option that
// cloudeventstrace.NewClient adds after the caller's options, so it replaces
// the recording callbacks of an ObservabilityService the caller set.
//
// The otelc rules call it. Applications should use the contrib's NewClient
// instead.
func WrapClient(c client.Client, err error) (client.Client, error) {
	if err != nil || c == nil {
		return c, err
	}
	if err := client.WithObservabilityService(cloudeventstrace.New())(c); err != nil {
		return nil, err
	}
	return c, nil
}
