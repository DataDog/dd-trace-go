// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package connectv2dep creates connect v2 servers and clients inside a dependency module.
package connectv2dep

import "connectrpc.com/connect/v2"

// NewServer returns a server with no handlers.
func NewServer() *connect.Server {
	return connect.NewServer()
}

// NewClient returns a client that calls through transport.
func NewClient(transport connect.Transport) *connect.Client {
	return connect.NewClient(transport)
}
