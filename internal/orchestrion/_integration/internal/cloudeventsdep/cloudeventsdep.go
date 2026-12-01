// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package cloudeventsdep creates a CloudEvents client inside a dependency
// module.
package cloudeventsdep

import (
	"context"

	"github.com/cloudevents/sdk-go/v2/binding"
	"github.com/cloudevents/sdk-go/v2/client"
)

type sender struct{}

func (sender) Send(context.Context, binding.Message, ...binding.Transformer) error {
	return nil
}

// NewClient returns a client whose sends always succeed.
func NewClient() (client.Client, error) {
	return client.New(sender{})
}

// Client and ClientErr are built in a package-level var, while this package
// initializes.
var Client, ClientErr = client.New(sender{})
