// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package opensearchdep creates opensearch-go clients inside a dependency
// module.
package opensearchdep

import (
	"github.com/opensearch-project/opensearch-go/v4"
	"github.com/opensearch-project/opensearch-go/v4/opensearchapi"
)

// NewClient returns a client for addr.
func NewClient(addr string) (*opensearch.Client, error) {
	return opensearch.NewClient(opensearch.Config{Addresses: []string{addr}})
}

// NewAPIClient returns an opensearchapi client for addr.
func NewAPIClient(addr string) (*opensearchapi.Client, error) {
	return opensearchapi.NewClient(opensearchapi.Config{Client: opensearch.Config{Addresses: []string{addr}}})
}
