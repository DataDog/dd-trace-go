// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package redis

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestOrchestrionNewClusterClientJoinPoint(t *testing.T) {
	_, thisFile, _, ok := runtime.Caller(0)
	require.True(t, ok)
	data, err := os.ReadFile(filepath.Join(filepath.Dir(thisFile), "orchestrion.yml"))
	require.NoError(t, err)

	var cfg struct {
		Aspects []struct {
			JoinPoint struct {
				OneOf []struct {
					FunctionCall string `yaml:"function-call"`
				} `yaml:"one-of"`
				FunctionCall string `yaml:"function-call"`
			} `yaml:"join-point"`
		} `yaml:"aspects"`
	}
	require.NoError(t, yaml.Unmarshal(data, &cfg))

	var calls []string
	for _, aspect := range cfg.Aspects {
		for _, item := range aspect.JoinPoint.OneOf {
			if item.FunctionCall != "" {
				calls = append(calls, item.FunctionCall)
			}
		}
		if aspect.JoinPoint.FunctionCall != "" {
			calls = append(calls, aspect.JoinPoint.FunctionCall)
		}
	}
	require.Contains(t, calls, "github.com/redis/go-redis/v9.NewClusterClient",
		"orchestrion join points: %s", strings.Join(calls, ", "))
}