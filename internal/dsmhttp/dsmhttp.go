// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package dsmhttp

import (
	"context"
	"net/http"
	"sync/atomic"
)

var enabled, withoutPropagation atomic.Bool

type skipKey struct{}

func SetEnabled(on bool) {
	enabled.Store(on)
}

func Enabled() bool {
	return enabled.Load()
}

func SetPropagation(on bool) {
	withoutPropagation.Store(!on)
}

func Propagation() bool {
	return !withoutPropagation.Load()
}

func Allowed(ctx context.Context) bool {
	return enabled.Load() && ctx.Value(skipKey{}) == nil
}

func Skip(ctx context.Context) context.Context {
	return context.WithValue(ctx, skipKey{}, true)
}

func SkipRequest(req *http.Request) *http.Request {
	return req.WithContext(Skip(req.Context()))
}
