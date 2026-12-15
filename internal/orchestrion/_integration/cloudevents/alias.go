// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package cloudevents

import (
	ceclient "github.com/cloudevents/sdk-go/v2/client"
)

// newAliasedClient is the only use of the client package in this file, which
// imports it under another name.
func newAliasedClient() (ceclient.Client, error) {
	return ceclient.New(sender{})
}
