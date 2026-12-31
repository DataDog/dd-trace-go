// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package testenv

import (
	"os"
	"testing"
)

func TestUnset(t *testing.T) {
	const key = "DD_TESTENV_TEST_KEY"
	t.Setenv(key, "before")

	t.Run("unset", func(t *testing.T) {
		Unset(t, key)
		if v, ok := os.LookupEnv(key); ok {
			t.Fatalf("%s = %q, want it unset", key, v)
		}
	})

	if v := os.Getenv(key); v != "before" {
		t.Fatalf("%s = %q after the subtest, want %q", key, v, "before")
	}
}

func TestClearCI(t *testing.T) {
	for _, key := range CIKeys {
		t.Setenv(key, "set")
	}

	ClearCI()
	// An instrumented binary keeps the keys, so the tests still report.
	keep := instrumented()
	for _, key := range CIKeys {
		v, ok := os.LookupEnv(key)
		if keep && v != "set" {
			t.Errorf("%s = %q, want %q", key, v, "set")
		} else if !keep && ok {
			t.Errorf("%s = %q, want it unset", key, v)
		}
	}
}

func TestUnsetCI(t *testing.T) {
	for _, key := range CIKeys {
		t.Setenv(key, "set")
	}

	t.Run("unset", func(t *testing.T) {
		UnsetCI(t)
		for _, key := range CIKeys {
			if v, ok := os.LookupEnv(key); ok {
				t.Errorf("%s = %q, want it unset", key, v)
			}
		}
	})
}
