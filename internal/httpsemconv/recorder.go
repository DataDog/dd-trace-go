// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

// Package httpsemconv connects HTTP instrumentation to the tracer for the OTel
// HTTP semantic-convention metrics which cannot be computed from finished spans.
package httpsemconv

import (
	"sync/atomic"
	"time"
)

// ConnState is the value of the http.connection.state attribute.
type ConnState uint8

const (
	ConnIdle ConnState = iota
	ConnActive
)

func (s ConnState) String() string {
	if s == ConnActive {
		return "active"
	}
	return "idle"
}

// ServerAttrs identifies the requests counted by http.server.active_requests.
type ServerAttrs struct {
	Method, Scheme string
}

// ClientAttrs identifies the server a client sends requests to. A zero value
// means the attribute is unknown.
type ClientAttrs struct {
	Address string
	Port    int
}

// ClientRequestAttrs identifies a client request. A zero value means the
// attribute is absent.
type ClientRequestAttrs struct {
	Method, Address, ErrorType string
	Port, StatusCode           int
}

// Recorder records HTTP metrics. Its methods are safe for concurrent use.
type Recorder interface {
	AddServerActiveRequests(a ServerAttrs, delta int64)
	AddClientActiveRequests(a ClientAttrs, delta int64)
	RecordClientResponseBodySize(a ClientRequestAttrs, bytes int64)
	AddOpenConnections(a ClientAttrs, s ConnState, delta int64)
	RecordConnectionDuration(a ClientAttrs, d time.Duration)
}

var current atomic.Pointer[Recorder]

// Register makes r the recorder returned by [Get]. The returned function removes
// it, unless another recorder was registered in the meantime.
func Register(r Recorder) (unregister func()) {
	registered := &r
	current.Store(registered)
	return func() { current.CompareAndSwap(registered, nil) }
}

// Get returns the registered recorder, or nil when the metrics are disabled.
func Get() Recorder {
	if r := current.Load(); r != nil {
		return *r
	}
	return nil
}
