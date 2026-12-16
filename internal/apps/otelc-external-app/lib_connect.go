// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package main

import (
	"context"

	"connectrpc.com/connect"
)

func init() {
	registerLibrary("connect", func() {
		_ = connect.NewUnaryHandler("/check.v1.CheckService/Check", func(context.Context, *connect.Request[struct{}]) (*connect.Response[struct{}], error) {
			return connect.NewResponse(&struct{}{}), nil
		})
		_ = connect.WithClientOptions()
	})
}
