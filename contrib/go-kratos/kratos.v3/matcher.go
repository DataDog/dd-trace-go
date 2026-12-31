// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package kratos

import (
	"reflect"
	"slices"

	"github.com/go-kratos/kratos/v3/middleware"
)

// MiddlewareMatcher mirrors the internal Kratos matcher used by both servers.
type MiddlewareMatcher interface {
	Use(...middleware.Middleware)
	Add(string, ...middleware.Middleware)
	Match(string) []middleware.Middleware
}

type serverMatcher struct {
	MiddlewareMatcher
	trace middleware.Middleware
}

// WrapServerMatcher is used by automatic instrumentation. Delegate selection
// to Kratos before prepending tracing: matching "" also selects wildcards.
func WrapServerMatcher(m MiddlewareMatcher) MiddlewareMatcher {
	return &serverMatcher{MiddlewareMatcher: m, trace: Server()}
}

func (m *serverMatcher) Match(operation string) []middleware.Middleware {
	selected := m.MiddlewareMatcher.Match(operation)
	if hasMiddleware(selected, m.trace) {
		return selected
	}
	chain := make([]middleware.Middleware, 1, len(selected)+1)
	chain[0] = m.trace
	return append(chain, selected...)
}

// WrapClientMiddleware adds automatic tracing only when the application has
// not already registered Client with its own options.
func WrapClientMiddleware(chain []middleware.Middleware) []middleware.Middleware {
	trace := Client()
	if hasMiddleware(chain, trace) {
		return chain
	}
	return append(slices.Clip(chain), trace)
}

// Server and Client return distinct bound methods. Compare their entry points,
// not their config receivers, so manual options and ordering take precedence.
func hasMiddleware(chain []middleware.Middleware, trace middleware.Middleware) bool {
	pc := reflect.ValueOf(trace).Pointer()
	return slices.ContainsFunc(chain, func(m middleware.Middleware) bool {
		return reflect.ValueOf(m).Pointer() == pc
	})
}
