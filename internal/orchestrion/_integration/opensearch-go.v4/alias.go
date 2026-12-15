// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux || !githubci

package opensearch

import (
	osalias "github.com/opensearch-project/opensearch-go/v4"
)

// newAliasedDefaultClient calls the library under an alias the rules do not
// use, and the call is the only use of the import in this file.
func newAliasedDefaultClient() (any, error) {
	return osalias.NewDefaultClient()
}
