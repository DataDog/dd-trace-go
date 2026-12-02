// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package vaultconfig builds a Vault client inside a dependency module.
package vaultconfig

import (
	"github.com/hashicorp/vault/api"
)

// NewClient returns a client for the Vault server at addr.
func NewClient(addr string) (*api.Client, error) {
	return api.NewClient(&api.Config{Address: addr})
}

// Tune sets the idle connection limit of c to idle and disables keep-alives,
// then returns both settings as c reports them.
func Tune(c *api.Client, idle int) (int, bool) {
	c.SetMaxIdleConnections(idle)
	c.SetDisableKeepAlives(true)
	return c.MaxIdleConnections(), c.DisableKeepAlives()
}
