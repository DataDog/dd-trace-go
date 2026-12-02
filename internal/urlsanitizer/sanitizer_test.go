// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/)
// Copyright 2016 Datadog, Inc.

package urlsanitizer

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSanitizeURL(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"https://user:password@example.com/path", "https://user:xxxxx@example.com/path"},
		{"http://admin:secret@db.example.com:5432/mydb", "http://admin:xxxxx@db.example.com:5432/mydb"},

		{"http://token@example.com", "http://token@example.com"},

		{"https://example.com/path", "https://example.com/path"},
		{"http://localhost:8080", "http://localhost:8080"},
		{"ftp://files.example.com/data", "ftp://files.example.com/data"},

		{"", ""},
		{"not-a-url", "not-a-url"},
		{"://invalid:password@host", "[REDACTED_URL_WITH_CREDENTIALS]"},
		{"://invalid", "://invalid"},
	}

	for _, test := range tests {
		result := SanitizeURL(test.input)
		assert.Equal(t, test.expected, result, "Failed for input: %s", test.input)
	}
}

func TestContainsCredentials(t *testing.T) {
	tests := []struct {
		input    string
		expected bool
	}{
		{"https://user:password@example.com", true},
		{"http://admin:secret@db.example.com:5432/mydb", true},
		{"postgres://user:pass@localhost:5432/db", true},

		{"https://example.com/path", false},
		{"http://localhost:8080", false},
		{"ftp://files.example.com", false},
		{"http://token@example.com", false},
		{"not-a-url", false},
		{"", false},
		{"://invalid", false},
	}

	for _, test := range tests {
		result := containsCredentials(test.input)
		assert.Equal(t, test.expected, result, "Failed for input: %s", test.input)
	}
}
