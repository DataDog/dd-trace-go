// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package otlptls

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestImportsAllowlist keeps the package movable: the tracer needs the same loader for
// OTLP traces, so it must not depend on the logs or metrics exporters. Only direct
// imports are checked.
func TestImportsAllowlist(t *testing.T) {
	allowed := map[string]bool{
		"github.com/DataDog/dd-trace-go/v2/internal/config": true,
		"github.com/DataDog/dd-trace-go/v2/internal/log":    true,
	}
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	require.NotEmpty(t, files)

	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		src, err := os.ReadFile(file)
		require.NoError(t, err)
		node, err := parser.ParseFile(token.NewFileSet(), file, src, parser.ImportsOnly)
		require.NoError(t, err)
		for _, imp := range node.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			require.NoError(t, err)
			// Standard library paths have no dot in their first element.
			isStdlib := !strings.Contains(strings.SplitN(path, "/", 2)[0], ".")
			if !isStdlib && !allowed[path] {
				t.Errorf("%s imports %q: only the standard library, internal/config and internal/log are allowed", file, path)
			}
		}
	}
}
