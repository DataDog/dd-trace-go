// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package connectrpc

import (
	"net/http"

	"connectrpc.com/connect"
)

// newOnlyImportUseHandler holds the only use of the connect import in this file. The rewritten
// call must not leave the import unused.
func newOnlyImportUseHandler() http.Handler {
	return connect.NewUnaryHandler(unaryRPC.procedure, echo)
}
