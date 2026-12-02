// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// otelc skips this whole file. With the otelc version in OTELC_VERSION, an
// //otelc:ignore above a statement fails the build with an undefined
// runtime.HooksSuppressed. TODO: once OTELC_VERSION includes the fix for
// https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/issues/1904,
// create the client in TestCaseUntracedClient.Setup with //otelc:ignore above
// it, and delete this file.

//otelc:ignore

package connectrpc

import "connectrpc.com/connect/v2"

// newUntracedClient returns a client that neither Orchestrion nor otelc instruments.
func newUntracedClient(transport connect.Transport) *connect.Client {
	//orchestrion:ignore
	client := connect.NewClient(transport)
	return client
}
