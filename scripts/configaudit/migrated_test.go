// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadMigrated_RealRepo(t *testing.T) {
	pkgDir := filepath.Join("..", "..", "internal", "config")
	got, err := loadMigrated(pkgDir)
	if err != nil {
		t.Fatalf("loadMigrated: %v", err)
	}
	// These are migrated as of the plan date.
	for _, key := range []string{
		"DD_SERVICE",
		"DD_TRACE_STARTUP_LOGS",
		"DD_TRACE_AGENT_URL",
		"DD_AGENT_HOST",
		"DD_RUNTIME_METRICS_ENABLED",
		"DD_TRACE_RATE_LIMIT",
		"DD_TRACE_HEADER_TAGS",
		"DD_TRACE_SAMPLE_RATE",
		"DD_TRACE_STATS_ADDITIONAL_TAGS_CARDINALITY_LIMIT",
		"DD_TRACE_STATS_CARDINALITY_LIMIT",
		"DD_TRACE_STATS_HTTP_ENDPOINT_CARDINALITY_LIMIT",
		"DD_TRACE_STATS_ORIGIN_CARDINALITY_LIMIT",
		"DD_TRACE_STATS_PEER_TAGS_CARDINALITY_LIMIT",
		"DD_TRACE_STATS_RESOURCE_CARDINALITY_LIMIT",
		"DD_API_KEY",
		"OTEL_BLRP_SCHEDULE_DELAY",
	} {
		if _, ok := got[key]; !ok {
			t.Errorf("expected %s in migrated set", key)
		}
	}
	// DD_APPSEC_ENABLED is registered but not migrated to internal/config.
	if _, ok := got["DD_APPSEC_ENABLED"]; ok {
		t.Errorf("did not expect DD_APPSEC_ENABLED to be in migrated set yet")
	}
	for key := range got {
		if strings.ContainsAny(key, " \t=%") {
			t.Errorf("unexpected migrated setting %q", key)
		}
	}
}

func TestLoadMigrated_ResolvesPackageConstants(t *testing.T) {
	pkgDir := filepath.Join("..", "..", "internal", "config")
	got, err := loadMigrated(pkgDir)
	if err != nil {
		t.Fatal(err)
	}
	// CIVisibilityEnabledEnvironmentVariable is a constant from internal/civisibility/constants.
	// We require the walker to resolve at least one such cross-package constant.
	if _, ok := got["DD_CIVISIBILITY_ENABLED"]; !ok {
		t.Errorf("expected DD_CIVISIBILITY_ENABLED (resolved from constant) in migrated set")
	}
}

func TestLoadMigrated_FollowsLocalMethodsByReceiver(t *testing.T) {
	t.Setenv("GOWORK", "off")
	pkgDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(pkgDir, "go.mod"), []byte("module github.com/DataDog/dd-trace-go/v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	envDir := filepath.Join(pkgDir, "internal", "env")
	if err := os.MkdirAll(envDir, 0o700); err != nil {
		t.Fatal(err)
	}
	const envSource = "package env\nfunc Get(string) string { return \"\" }\n"
	if err := os.WriteFile(filepath.Join(envDir, "env.go"), []byte(envSource), 0o600); err != nil {
		t.Fatal(err)
	}
	const source = `package config

import (
	"fmt"

	"github.com/DataDog/dd-trace-go/v2/internal/env"
)

type config struct{}
type other struct{}

func loadConfig() {
	var c config
	c.load(true)
	_ = fmt.Sprint("DD_CONFIG_LOOKALIKE")
	_ = other{}.GetString("DD_WRONG_RECEIVER")
}

func (c config) load(recurse bool) {
	_ = env.Get("DD_REACHABLE")
	if recurse {
		c.load(false)
	}
}

func (other) load(bool) {
	_ = env.Get("DD_UNREACHABLE")
}

func (other) GetString(string) string { return "" }
`
	if err := os.WriteFile(filepath.Join(pkgDir, "config.go"), []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := loadMigrated(pkgDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["DD_UNREACHABLE"]; ok {
		t.Fatal("a method on another receiver must not count as migrated")
	}
	if _, ok := got["DD_REACHABLE"]; !ok {
		t.Fatal("expected the method called by loadConfig to count as migrated")
	}
	for _, key := range []string{"DD_CONFIG_LOOKALIKE", "DD_WRONG_RECEIVER"} {
		if _, ok := got[key]; ok {
			t.Errorf("non-reader argument %s must not count as migrated", key)
		}
	}
}
