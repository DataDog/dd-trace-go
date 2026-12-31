// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package main

import (
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestOptionalIntegrationsAreOptIn checks that the packages that enable every
// integration import none of the optional ones.
func TestOptionalIntegrationsAreOptIn(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	for _, file := range []string{
		filepath.Join("orchestrion", "all", "orchestrion.tool.go"),
		filepath.Join("otelc", "all", "otel.instrumentation.go"),
	} {
		t.Run(filepath.ToSlash(file), func(t *testing.T) {
			f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(root, file), nil, parser.ImportsOnly)
			require.NoError(t, err)
			imports := make([]string, 0, len(f.Imports))
			for _, spec := range f.Imports {
				path, err := strconv.Unquote(spec.Path.Value)
				require.NoError(t, err)
				imports = append(imports, path)
			}
			require.Contains(t, imports, "github.com/DataDog/dd-trace-go/v2/ddtrace/tracer")
			for pkg := range optionalIntegrations {
				assert.NotContains(t, imports, "github.com/DataDog/dd-trace-go/v2/"+pkg)
			}
		})
	}
}
