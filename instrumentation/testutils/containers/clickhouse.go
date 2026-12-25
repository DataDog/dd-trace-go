// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

//go:build linux || !githubci

package containers

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tclog "github.com/testcontainers/testcontainers-go/log"
	testclickhouse "github.com/testcontainers/testcontainers-go/modules/clickhouse"
)

// StartClickHouseTestContainer starts a new ClickHouse test container and
// returns it with its native and HTTP protocol addresses. Use the container's
// User, Password, and DbName fields to authenticate.
func StartClickHouseTestContainer(t testing.TB) (container *testclickhouse.ClickHouseContainer, nativeAddr, httpAddr string) {
	ctx := context.Background()
	opts := []testcontainers.ContainerCustomizer{
		testcontainers.WithLogger(tclog.TestLogger(t)),
		WithTestLogConsumer(t),
		// attempt to reuse this container
		testcontainers.CustomizeRequest(testcontainers.GenericContainerRequest{
			ContainerRequest: testcontainers.ContainerRequest{
				Name:     "clickhouse",
				Hostname: "localhost",
			},
			Started: true,
			Reuse:   true,
		}),
	}

	container, err := testclickhouse.Run(ctx, Image("clickhouse"), opts...)
	AssertTestContainersError(t, err)
	RegisterContainerCleanup(t, container)

	nativeAddr, err = container.ConnectionHost(ctx)
	require.NoError(t, err)
	httpAddr, err = container.PortEndpoint(ctx, "8123/tcp", "")
	require.NoError(t, err)

	return container, nativeAddr, httpAddr
}
