// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package skippedpkg

import (
	"context"

	"faketracer"
)

func allowedInSkippedPkg(ctx context.Context) {
	_, _ = faketracer.SpanFromContext(ctx)
}
