// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build ignore

// The add_file rule in otelc.yaml copies this file into
// github.com/aws/aws-lambda-go/lambda. It is never compiled in this package.
package otelc

import (
	"context"
	"io"
	_ "unsafe" // for go:linkname
)

// ddlambda imports aws-lambda-go, so this file cannot import it back.
//
//go:linkname __dd_lambda_wrap github.com/DataDog/dd-trace-go/contrib/aws/datadog-lambda-go/v2.wrapOrchestrion
func __dd_lambda_wrap(func(context.Context, []byte) (io.Reader, error)) func(context.Context, []byte) (io.Reader, error)

// __dd_lambda_newHandler applies the options and wraps the function that runs
// each invocation, as start receives it. newHandler returns a *handlerOptions
// unchanged, so the options are not applied a second time.
func __dd_lambda_newHandler(handler interface{}, options ...Option) *handlerOptions {
	h := newHandler(handler, options...)
	h.handlerFunc = __dd_lambda_wrap(h.handlerFunc)
	return h
}
