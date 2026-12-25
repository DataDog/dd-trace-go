// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package openfeature

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/internal/remoteconfig"
)

// A stopped RC client can still be draining a poll after a new one subscribed.
func TestReplacedRCClientUpdateIsIgnored(t *testing.T) {
	ResetForTest()
	defer ResetForTest()
	defer remoteconfig.Reset()

	require.NoError(t, SubscribeProvider())
	old := Generation()
	remoteconfig.Stop()
	require.NoError(t, SubscribeProvider())
	forwardingCallback(remoteconfig.ProductUpdate{"path/new": []byte("new")})

	require.Nil(t, forwardFrom(old, remoteconfig.ProductUpdate{"path/new": nil, "path/old": []byte("old")}))
	require.Equal(t, remoteconfig.ProductUpdate{"path/new": []byte("new")}, GetBufferedForTest())
}
