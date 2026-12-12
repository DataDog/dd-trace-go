// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package connectrpc

// The span counts of the test cases that only match spans. A second interceptor that traced the
// same call would add a span. Each count is the connect.client and connect.server spans, their
// message spans, and the net/http client and server spans.

func (*TestCase) ExpectedSpanCount() int                    { return 4 }
func (*TestCaseUnarySimple) ExpectedSpanCount() int         { return 4 }
func (*TestCaseNestedClientOptions) ExpectedSpanCount() int { return 4 }
func (*TestCaseSharedOptions) ExpectedSpanCount() int       { return 8 }
func (*TestCaseClientStream) ExpectedSpanCount() int        { return 4 + 4 + 4 }
func (*TestCaseClientStreamSimple) ExpectedSpanCount() int  { return 4 + 4 + 4 }
func (*TestCaseServerStream) ExpectedSpanCount() int        { return 4 + 4 + 4 }
func (*TestCaseServerStreamSimple) ExpectedSpanCount() int  { return 4 + 4 + 4 }
func (*TestCaseBidiStream) ExpectedSpanCount() int          { return 4 + 5 + 5 }

// The client is not traced, so there is no connect.client span.
func (*TestCaseUntracedClient) ExpectedSpanCount() int { return 3 }
