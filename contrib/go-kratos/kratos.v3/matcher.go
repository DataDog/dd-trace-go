// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package kratos

import "github.com/go-kratos/kratos/v3/middleware"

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
	chain := make([]middleware.Middleware, 1, len(selected)+1)
	chain[0] = m.trace
	return append(chain, selected...)
}
