// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Command manualapp is an AWS Lambda function that wraps its handler with
// ddlambda by hand. LAMBDA_VARIANT selects how. Like mainapp, every handler
// tags the active span with lambda_variant and makes one GET to
// LAMBDA_HTTP_URL. Built with otelc, each invocation must still report one
// aws.lambda span.
package main

import (
	"context"
	"io"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/aws/aws-lambda-go/lambda"

	ddlambda "github.com/DataDog/dd-trace-go/contrib/aws/datadog-lambda-go/v2"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
)

var (
	variant = os.Getenv("LAMBDA_VARIANT")  //nolint:forbidigo // set by the test, not a tracer setting
	httpURL = os.Getenv("LAMBDA_HTTP_URL") //nolint:forbidigo // set by the test, not a tracer setting
)

var httpClient = &http.Client{Timeout: 5 * time.Second}

func markInvocation(ctx context.Context) {
	if span, ok := tracer.SpanFromContext(ctx); ok {
		span.SetTag("lambda_variant", variant)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, httpURL, nil)
	if err != nil {
		log.Printf("downstream request: %s", err.Error())
		return
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		log.Printf("downstream request: %s", err.Error())
		return
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
}

type structHandler struct{}

func (structHandler) Invoke(ctx context.Context, _ []byte) ([]byte, error) {
	markInvocation(ctx)
	return []byte("handler-ok"), nil
}

func ok(ctx context.Context) (string, error) {
	markInvocation(ctx)
	return "ok", nil
}

func main() {
	switch variant {
	case "ManualWrapFunction":
		lambda.Start(ddlambda.WrapFunction(ok, nil))
	case "ManualWrapHandler":
		lambda.StartHandler(ddlambda.WrapLambdaHandlerInterface(structHandler{}, nil)) //nolint:staticcheck // deprecated entry points are woven too
	default:
		panic("unknown LAMBDA_VARIANT " + variant)
	}
}
