// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package kratos

import (
	"context"
	"runtime"
	"testing"

	"github.com/DataDog/go-libddwaf/v5"
)

type AppSecGRPCCase struct{ GRPCTestCase }

func (*AppSecGRPCCase) PreBootstrap(_ context.Context, t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("appsec does not support Windows")
		return
	}
	if ok, err := libddwaf.Usable(); !ok {
		t.Skip("WAF is not available:", err)
		return
	}
	t.Setenv("DD_APPSEC_RULES", "../../../appsec/testdata/blocking.json")
	t.Setenv("DD_APPSEC_WAF_TIMEOUT", "1h")
}

func (tc *AppSecGRPCCase) Run(ctx context.Context, t *testing.T) {
	tc.attack = true
	tc.GRPCTestCase.Run(ctx, t)
}
