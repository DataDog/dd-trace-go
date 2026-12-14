// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package crashtracker

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// ddTagValue returns the value of the first "key:value" entry in a
// comma-separated ddtags string, and whether it was present at all.
func ddTagValue(ddtags, key string) (string, bool) {
	for kv := range strings.SplitSeq(ddtags, ",") {
		if k, v, ok := strings.Cut(kv, ":"); ok && k == key {
			return v, true
		}
	}
	return "", false
}

// assertCanonicalAgentRequest and assertRFC0013Body are the internal-package
// counterparts of the identically-named helpers in e2e_test.go (external
// package crashtracker_test). The duplication is forced by that internal/
// external split — these tests exercise uploadReport and its request builder
// directly rather than through a spawned subprocess — but the two copies
// must assert at least the same things, or the wire contract they're meant
// to guard silently drifts between them.
func assertCanonicalAgentRequest(t *testing.T, r *http.Request) {
	t.Helper()
	if r.URL.Path != "/evp_proxy/v4/api/v2/errorsintake" {
		t.Errorf("path = %q, want /evp_proxy/v4/api/v2/errorsintake", r.URL.Path)
	}
	if got := r.Header.Get("X-Datadog-EVP-Subdomain"); got != "error-tracking-intake" {
		t.Errorf("EVP subdomain = %q, want error-tracking-intake", got)
	}
	if got := r.Header.Get("Content-Encoding"); got != "gzip" {
		t.Errorf("Content-Encoding = %q, want gzip", got)
	}
}

func assertRFC0013Body(t *testing.T, body []byte) map[string]any {
	t.Helper()

	var report map[string]any
	if err := json.Unmarshal(body, &report); err != nil {
		t.Fatalf("body is not valid JSON: %v\n%s", err, body)
	}
	if report["ddsource"] != "crashtracker" {
		t.Errorf("ddsource = %v, want crashtracker", report["ddsource"])
	}
	if report["status"] != "emergency" {
		t.Errorf("status = %v, want emergency", report["status"])
	}
	if _, ok := report["timestamp"].(float64); !ok {
		t.Errorf("timestamp type = %T, want number", report["timestamp"])
	}
	ddtags, _ := report["ddtags"].(string)
	if ddtags == "" {
		t.Error("ddtags is empty")
	}
	// data_schema_version, incomplete, is_crash, and uuid travel as ddtags
	// entries, not top-level fields (see report.go's dataSchemaVersion doc).
	const wantSchemaVersion = "1.8"
	if !strings.Contains(ddtags, "data_schema_version:"+wantSchemaVersion) {
		t.Errorf("ddtags = %q, want it to contain %q", ddtags, "data_schema_version:"+wantSchemaVersion)
	}
	uuidVal, ok := ddTagValue(ddtags, "uuid")
	if !ok {
		t.Errorf("ddtags = %q, want a uuid entry", ddtags)
	} else if _, err := uuid.Parse(uuidVal); err != nil {
		t.Errorf("ddtags uuid = %q, not a valid UUID: %v", uuidVal, err)
	}
	incompleteVal, ok := ddTagValue(ddtags, "incomplete")
	if !ok {
		t.Errorf("ddtags = %q, want an incomplete entry", ddtags)
	}
	if !strings.Contains(ddtags, "is_crash:true") {
		t.Errorf("ddtags = %q, want it to contain %q", ddtags, "is_crash:true")
	}

	errObj, ok := report["error"].(map[string]any)
	if !ok {
		t.Fatalf("error field missing or wrong type: %T", report["error"])
	}
	if errObj["is_crash"] != true {
		t.Errorf("error.is_crash = %v, want true", errObj["is_crash"])
	}
	if errObj["source_type"] != "Crashtracking" {
		t.Errorf("error.source_type = %v, want Crashtracking", errObj["source_type"])
	}
	if _, ok := errObj["type"]; !ok {
		t.Error("error.type missing")
	}
	// A report is permitted to have no primary stack at all (crashingThread
	// returns nil for a dump with zero parsed threads) or a present-but-empty
	// one (reportIncomplete's Stack.Incomplete case, when parseFrames bails
	// before capturing a single frame): asserting non-empty frames
	// unconditionally would fail on a shape production is allowed to emit.
	// Only assert format/frames when the stack is both present and complete.
	if stack, ok := errObj["stack"].(map[string]any); ok && incompleteVal != "true" {
		if stack["format"] != "Datadog Crashtracker 1.0" {
			t.Errorf("error.stack.format = %v, want Datadog Crashtracker 1.0", stack["format"])
		}
		if frames, _ := stack["frames"].([]any); len(frames) == 0 {
			t.Error("error.stack.frames is empty")
		}
	}

	threads, _ := errObj["threads"].([]any)
	if len(threads) == 0 {
		t.Error("error.threads is empty")
	}
	crashedCount := 0
	for _, th := range threads {
		thMap, _ := th.(map[string]any)
		if thMap["crashed"] == true {
			crashedCount++
		}
	}
	if crashedCount != 1 {
		t.Errorf("crashed goroutine count = %d, want 1", crashedCount)
	}

	osInfo, ok := report["os_info"].(map[string]any)
	if !ok {
		t.Fatal("os_info missing or wrong type")
	}
	if architecture, _ := osInfo["architecture"].(string); architecture == "" {
		t.Error("os_info.architecture is empty")
	}
	if version, _ := osInfo["version"].(string); version == "" {
		t.Error("os_info.version is empty")
	}
	return report
}
