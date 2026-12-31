// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package redigo

import (
	"context"

	"github.com/gomodule/redigo/redis"
)

// The functions below have the signatures of redigo's dial functions, so that
// Orchestrion can redirect calls to them. Use [Dial], [DialContext] or
// [DialURL] instead.

// OrchestrionDial is the traced replacement for [redis.Dial].
func OrchestrionDial(network, address string, options ...redis.DialOption) (redis.Conn, error) {
	return Dial(network, address, anyOptions(options)...)
}

// OrchestrionDialContext is the traced replacement for [redis.DialContext].
func OrchestrionDialContext(ctx context.Context, network, address string, options ...redis.DialOption) (redis.Conn, error) {
	return DialContext(ctx, network, address, anyOptions(options)...)
}

// OrchestrionDialURL is the traced replacement for [redis.DialURL].
func OrchestrionDialURL(rawurl string, options ...redis.DialOption) (redis.Conn, error) {
	return DialURL(rawurl, anyOptions(options)...)
}

func anyOptions(options []redis.DialOption) []any {
	converted := make([]any, len(options))
	for i, option := range options {
		converted[i] = option
	}
	return converted
}
