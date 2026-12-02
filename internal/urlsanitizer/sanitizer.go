// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/)
// Copyright 2016 Datadog, Inc.

// Package urlsanitizer provides utilities for sanitizing URLs and DSNs by removing sensitive information.
package urlsanitizer

import (
	"net/url"
	"strings"
)

// SanitizeURL removes user credentials from URLs for safe logging.
// It uses Go's built-in url.Redacted() when possible, which preserves usernames but redacts passwords.
// If the URL can't be parsed but appears to contain credentials, it's fully redacted for security.
func SanitizeURL(rawURL string) string {
	if rawURL == "" {
		return rawURL
	}

	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		if containsCredentials(rawURL) {
			return "[REDACTED_URL_WITH_CREDENTIALS]"
		}
		return rawURL
	}

	if parsedURL.User != nil {
		return parsedURL.Redacted()
	}

	return rawURL
}

// containsCredentials checks if a URL string might contain credentials
func containsCredentials(rawURL string) bool {
	if !strings.Contains(rawURL, "://") {
		return false
	}

	_, after, ok := strings.Cut(rawURL, "://")
	if !ok {
		return false
	}

	rest := after

	colonIndex := strings.Index(rest, ":")
	if colonIndex == -1 {
		return false
	}

	atIndex := strings.Index(rest[colonIndex:], "@")
	return atIndex != -1
}
