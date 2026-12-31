// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024 Datadog, Inc.

package utils

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DataDog/dd-trace-go/v2/internal/civisibility/constants"
)

func setEnvs(t *testing.T, env map[string]any) {
	for key, value := range env {
		if strValue, ok := value.(string); ok {
			t.Setenv(key, strValue)
		}
		if intValue, ok := value.(int); ok {
			t.Setenv(key, strconv.Itoa(intValue))
		}
		if boolValue, ok := value.(bool); ok {
			if boolValue {
				t.Setenv(key, "true")
			} else {
				t.Setenv(key, "false")
			}
		}
		if floatValue, ok := value.(float64); ok {
			t.Setenv(key, strconv.Itoa(int(floatValue)))
		}
	}
}

func sortJSONKeys(jsonStr string) string {
	tmp := map[string]string{}
	_ = json.Unmarshal([]byte(jsonStr), &tmp)
	jsonBytes, _ := json.Marshal(tmp)
	return string(jsonBytes)
}

// TestTags asserts that all tags are extracted from environment variables.
func TestTags(t *testing.T) {
	// Disable diagnostics scanning to prevent tests from reading real _diag directories
	// when running on GitHub Actions runners
	originalDiagEnabled := githubActionsDiagnosticsEnabled
	githubActionsDiagnosticsEnabled = false
	defer func() {
		githubActionsDiagnosticsEnabled = originalDiagEnabled
	}()

	// Reset provider env key when running in CI
	resetProviders := map[string]string{}
	for key := range providers {
		if value, ok := os.LookupEnv(key); ok {
			resetProviders[key] = value
			_ = os.Unsetenv(key)
		}
	}
	defer func() {
		for key, value := range resetProviders {
			_ = os.Setenv(key, value)
		}
	}()

	paths, err := filepath.Glob("testdata/fixtures/providers/*.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		providerName := strings.TrimSuffix(filepath.Base(path), ".json")

		t.Run(providerName, func(t *testing.T) {
			fp, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}

			data, err := io.ReadAll(fp)
			if err != nil {
				t.Fatal(err)
			}

			var examples [][]map[string]any
			if err := json.Unmarshal(data, &examples); err != nil {
				t.Fatal(err)
			}

			for i, line := range examples {
				name := strconv.Itoa(i)
				env := line[0]
				tags := line[1]

				// Because we have a fallback algorithm for some variables
				// we need to initialize some of them to not use the one set by the github action running this test.
				if providerName == "github" {
					// We initialize GITHUB_RUN_ATTEMPT if it doesn't exist to avoid using the one set in the GitHub action.
					if _, ok := env["GITHUB_RUN_ATTEMPT"]; !ok {
						env["GITHUB_RUN_ATTEMPT"] = ""
					}
					// We initialize GITHUB_HEAD_REF if it doesn't exist to avoid using the one set in the GitHub action.
					if _, ok := env["GITHUB_HEAD_REF"]; !ok {
						env["GITHUB_HEAD_REF"] = ""
					}
					// We initialize GITHUB_REF if it doesn't exist to avoid using the one set in the GitHub action.
					if _, ok := env["GITHUB_REF"]; !ok {
						env["GITHUB_REF"] = ""
					}
					// We initialize JOB_CHECK_RUN_ID if it doesn't exist to avoid using the one set in the GitHub action.
					if _, ok := env["JOB_CHECK_RUN_ID"]; !ok {
						env["JOB_CHECK_RUN_ID"] = ""
					}
				}

				t.Run(name, func(t *testing.T) {
					setEnvs(t, env)
					providerTags := getProviderTags()

					for expectedKey, expectedValue := range tags {
						if actualValue, ok := providerTags[expectedKey]; ok {
							if expectedKey == "_dd.ci.env_vars" {
								expectedValue = sortJSONKeys(expectedValue.(string))
							}
							if providerName == "github" && (expectedKey == constants.GitPrBaseBranch || expectedKey == constants.GitPrBaseCommit || expectedKey == constants.GitHeadCommit) {
								continue
							}
							if fmt.Sprintln(expectedValue) != actualValue {
								if expectedValue == strings.ReplaceAll(actualValue, "\\", "/") {
									continue
								}

								t.Fatalf("Key: %s, the actual value (%s) is different to the expected value (%s)", expectedKey, actualValue, expectedValue)
							}
						} else {
							t.Fatalf("Key: %s, doesn't exist.", expectedKey)
						}
					}
				})
			}
		})
	}
}

func TestGitHubEventFile(t *testing.T) {
	originalEventPath := os.Getenv("GITHUB_EVENT_PATH")
	originalBaseRef := os.Getenv("GITHUB_BASE_REF")
	defer func() {
		os.Setenv("GITHUB_EVENT_PATH", originalEventPath)
		os.Setenv("GITHUB_BASE_REF", originalBaseRef)
	}()

	os.Unsetenv("GITHUB_EVENT_PATH")
	os.Unsetenv("GITHUB_BASE_REF")

	checkValue := func(tags map[string]string, key, expectedValue string) {
		if tags[key] != expectedValue {
			t.Fatalf("Key: %s, the actual value (%s) is different to the expected value (%s)", key, tags[key], expectedValue)
		}
	}

	t.Run("with event file", func(t *testing.T) {
		eventFile := "testdata/fixtures/github-event.json"
		t.Setenv("GITHUB_EVENT_PATH", eventFile)
		t.Setenv("GITHUB_BASE_REF", "my-base-ref") // this should be ignored in favor of the event file value

		tags := extractGithubActions()
		expectedHeadCommit := "df289512a51123083a8e6931dd6f57bb3883d4c4"
		expectedBaseCommit := "52e0974c74d41160a03d59ddc73bb9f5adab054b"
		expectedBaseRef := "main"
		expectedPrNumber := "1"

		checkValue(tags, constants.GitHeadCommit, expectedHeadCommit)
		checkValue(tags, constants.GitPrBaseHeadCommit, expectedBaseCommit)
		checkValue(tags, constants.GitPrBaseBranch, expectedBaseRef)
		checkValue(tags, constants.PrNumber, expectedPrNumber)
	})

	t.Run("no event file", func(t *testing.T) {
		t.Setenv("GITHUB_BASE_REF", "my-base-ref") // this should be ignored in favor of the event file value

		tags := extractGithubActions()
		checkValue(tags, constants.GitPrBaseBranch, "my-base-ref")
	})
}

func TestIsNumericJobID(t *testing.T) {
	tests := []struct {
		input    string
		expected bool
	}{
		{"12345678901", true},
		{"0", true},
		{"1", true},
		{"9999999999999999999", true},
		{"", false},
		{"abc", false},
		{"123abc", false},
		{"abc123", false},
		{"-123", false},
		{"12.34", false},
		{" 123", false},
		{"123 ", false},
		{" ", false},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("input=%q", tt.input), func(t *testing.T) {
			if got := isNumericJobID(tt.input); got != tt.expected {
				t.Errorf("isNumericJobID(%q) = %v, want %v", tt.input, got, tt.expected)
			}
		})
	}
}

func TestGithubActionsJobIDFromDiagnostics(t *testing.T) {
	t.Run("valid JSON", func(t *testing.T) {
		diagDir := t.TempDir()
		content := `{"job":{"d":[{"k":"check_run_id","v":12345678901}]}}`
		workerLog := filepath.Join(diagDir, "Worker_20240101.log")
		if err := os.WriteFile(workerLog, []byte(content), 0o644); err != nil {
			t.Fatalf("write worker log: %v", err)
		}

		jobID, ok := tryExtractJobIDFromDiag([]string{diagDir})
		if !ok || jobID != "12345678901" {
			t.Fatalf("expected 12345678901, got %q (ok=%v)", jobID, ok)
		}
	})

	t.Run("valid JSON with float value", func(t *testing.T) {
		diagDir := t.TempDir()
		content := `{"job":{"d":[{"k":"check_run_id","v":55411116365.0}]}}`
		workerLog := filepath.Join(diagDir, "Worker_20240101.log")
		if err := os.WriteFile(workerLog, []byte(content), 0o644); err != nil {
			t.Fatalf("write worker log: %v", err)
		}

		jobID, ok := tryExtractJobIDFromDiag([]string{diagDir})
		if !ok || jobID != "55411116365" {
			t.Fatalf("expected 55411116365, got %q (ok=%v)", jobID, ok)
		}
	})

	t.Run("regex fallback with timestamp prefix", func(t *testing.T) {
		diagDir := t.TempDir()
		content := `[2024-01-01 12:00:00] {"job":{"d":[{"k":"check_run_id","v":12345678901.0}]}}`
		workerLog := filepath.Join(diagDir, "Worker_20240101.log")
		if err := os.WriteFile(workerLog, []byte(content), 0o644); err != nil {
			t.Fatalf("write worker log: %v", err)
		}

		jobID, ok := tryExtractJobIDFromDiag([]string{diagDir})
		if !ok || jobID != "12345678901" {
			t.Fatalf("expected 12345678901, got %q (ok=%v)", jobID, ok)
		}
	})

	t.Run("empty directory", func(t *testing.T) {
		diagDir := t.TempDir()

		jobID, ok := tryExtractJobIDFromDiag([]string{diagDir})
		if ok || jobID != "" {
			t.Fatalf("expected empty result, got %q (ok=%v)", jobID, ok)
		}
	})

	t.Run("non-existent directory", func(t *testing.T) {
		jobID, ok := tryExtractJobIDFromDiag([]string{"/non/existent/path"})
		if ok || jobID != "" {
			t.Fatalf("expected empty result, got %q (ok=%v)", jobID, ok)
		}
	})

	t.Run("newest file is used first", func(t *testing.T) {
		diagDir := t.TempDir()

		// Create older file with different job ID
		oldContent := `{"job":{"d":[{"k":"check_run_id","v":11111111111}]}}`
		oldLog := filepath.Join(diagDir, "Worker_20230101.log")
		if err := os.WriteFile(oldLog, []byte(oldContent), 0o644); err != nil {
			t.Fatalf("write old worker log: %v", err)
		}

		// Create newer file with expected job ID
		newContent := `{"job":{"d":[{"k":"check_run_id","v":22222222222}]}}`
		newLog := filepath.Join(diagDir, "Worker_20240101.log")
		if err := os.WriteFile(newLog, []byte(newContent), 0o644); err != nil {
			t.Fatalf("write new worker log: %v", err)
		}

		// Set explicit modification times to ensure deterministic ordering
		oldTime := time.Date(2023, 1, 1, 0, 0, 0, 0, time.UTC)
		newTime := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
		if err := os.Chtimes(oldLog, oldTime, oldTime); err != nil {
			t.Fatalf("set old log time: %v", err)
		}
		if err := os.Chtimes(newLog, newTime, newTime); err != nil {
			t.Fatalf("set new log time: %v", err)
		}

		jobID, ok := tryExtractJobIDFromDiag([]string{diagDir})
		if !ok || jobID != "22222222222" {
			t.Fatalf("expected 22222222222 (from newest file), got %q (ok=%v)", jobID, ok)
		}
	})

	t.Run("invalid JSON without check_run_id", func(t *testing.T) {
		diagDir := t.TempDir()
		content := `{"job":{"d":[{"k":"other_key","v":12345}]}}`
		workerLog := filepath.Join(diagDir, "Worker_20240101.log")
		if err := os.WriteFile(workerLog, []byte(content), 0o644); err != nil {
			t.Fatalf("write worker log: %v", err)
		}

		jobID, ok := tryExtractJobIDFromDiag([]string{diagDir})
		if ok || jobID != "" {
			t.Fatalf("expected empty result, got %q (ok=%v)", jobID, ok)
		}
	})
}

func TestCIMergeCommitTag(t *testing.T) {
	originalDiagEnabled := githubActionsDiagnosticsEnabled
	githubActionsDiagnosticsEnabled = false
	t.Cleanup(func() {
		githubActionsDiagnosticsEnabled = originalDiagEnabled
	})

	clearProviderEnvs := func(t *testing.T) {
		t.Helper()
		for key := range providers {
			t.Setenv(key, "")
			_ = os.Unsetenv(key)
		}
	}

	mergeSHA := "B9F0FB3FDBb94c9d24b2c75b49663122a529e123"
	wantMergeSHA := strings.ToLower(mergeSHA)
	headSHA := "724FACA55Efebf66fc15bfccc34577c64c5480bd"

	tests := []struct {
		name      string
		env       map[string]string
		wantMerge string
	}{
		{
			name: "appveyor distinct PR merge",
			env: map[string]string{
				"APPVEYOR":                          "true",
				"APPVEYOR_REPO_COMMIT":              mergeSHA,
				"APPVEYOR_PULL_REQUEST_NUMBER":      "42",
				"APPVEYOR_PULL_REQUEST_HEAD_COMMIT": headSHA,
			},
			wantMerge: wantMergeSHA,
		},
		{
			name: "appveyor equal SHAs ignoring case",
			env: map[string]string{
				"APPVEYOR":                          "true",
				"APPVEYOR_REPO_COMMIT":              mergeSHA,
				"APPVEYOR_PULL_REQUEST_NUMBER":      "42",
				"APPVEYOR_PULL_REQUEST_HEAD_COMMIT": wantMergeSHA,
			},
		},
		{
			name: "appveyor non-numeric PR number",
			env: map[string]string{
				"APPVEYOR":                          "true",
				"APPVEYOR_REPO_COMMIT":              mergeSHA,
				"APPVEYOR_PULL_REQUEST_NUMBER":      "false",
				"APPVEYOR_PULL_REQUEST_HEAD_COMMIT": headSHA,
			},
		},
		{
			name: "appveyor invalid head SHA",
			env: map[string]string{
				"APPVEYOR":                          "true",
				"APPVEYOR_REPO_COMMIT":              mergeSHA,
				"APPVEYOR_PULL_REQUEST_NUMBER":      "42",
				"APPVEYOR_PULL_REQUEST_HEAD_COMMIT": "not-a-sha",
			},
		},
		{
			name: "appveyor invalid repo commit SHA",
			env: map[string]string{
				"APPVEYOR":                          "true",
				"APPVEYOR_REPO_COMMIT":              "not-a-sha",
				"APPVEYOR_PULL_REQUEST_NUMBER":      "42",
				"APPVEYOR_PULL_REQUEST_HEAD_COMMIT": headSHA,
			},
		},
		{
			name: "azure pull request merge ref",
			env: map[string]string{
				"TF_BUILD":                          "True",
				"BUILD_REASON":                      "PullRequest",
				"BUILD_SOURCEBRANCH":                "refs/pull/42/merge",
				"BUILD_SOURCEVERSION":               mergeSHA,
				"SYSTEM_PULLREQUEST_SOURCECOMMITID": headSHA,
			},
			wantMerge: wantMergeSHA,
		},
		{
			name: "azure merge ref without pull request reason",
			env: map[string]string{
				"TF_BUILD":            "True",
				"BUILD_REASON":        "IndividualCI",
				"BUILD_SOURCEBRANCH":  "refs/pull/42/merge",
				"BUILD_SOURCEVERSION": mergeSHA,
			},
		},
		{
			name: "azure pull request without merge ref",
			env: map[string]string{
				"TF_BUILD":            "True",
				"BUILD_REASON":        "PullRequest",
				"BUILD_SOURCEBRANCH":  "refs/heads/feature",
				"BUILD_SOURCEVERSION": mergeSHA,
			},
		},
		{
			name: "azure merge ref with invalid SHA",
			env: map[string]string{
				"TF_BUILD":            "True",
				"BUILD_REASON":        "PullRequest",
				"BUILD_SOURCEBRANCH":  "refs/pull/42/merge",
				"BUILD_SOURCEVERSION": "invalid",
			},
		},
		{
			name: "github pull request merge ref",
			env: map[string]string{
				"GITHUB_SHA": mergeSHA,
				"GITHUB_REF": "refs/pull/42/merge",
			},
			wantMerge: wantMergeSHA,
		},
		{
			name: "github pull request merge ref preserved with DD_GIT_COMMIT_SHA override",
			env: map[string]string{
				"GITHUB_SHA":        mergeSHA,
				"GITHUB_REF":        "refs/pull/42/merge",
				"DD_GIT_COMMIT_SHA": headSHA,
			},
			wantMerge: wantMergeSHA,
		},
		{
			name: "github pull request head ref is not merge",
			env: map[string]string{
				"GITHUB_SHA": mergeSHA,
				"GITHUB_REF": "refs/pull/42/head",
			},
		},
		{
			name: "github merge ref with invalid SHA",
			env: map[string]string{
				"GITHUB_SHA": "invalid",
				"GITHUB_REF": "refs/pull/42/merge",
			},
		},
		{
			name: "gitlab merged_result",
			env: map[string]string{
				"GITLAB_CI":                   "true",
				"CI_COMMIT_AUTHOR":            "John Doe <john@doe.com>",
				"CI_MERGE_REQUEST_IID":        "42",
				"CI_MERGE_REQUEST_EVENT_TYPE": "merged_result",
				"CI_COMMIT_SHA":               mergeSHA,
			},
			wantMerge: wantMergeSHA,
		},
		{
			name: "gitlab merge_train",
			env: map[string]string{
				"GITLAB_CI":                   "true",
				"CI_COMMIT_AUTHOR":            "John Doe <john@doe.com>",
				"CI_MERGE_REQUEST_IID":        "42",
				"CI_MERGE_REQUEST_EVENT_TYPE": "merge_train",
				"CI_COMMIT_SHA":               mergeSHA,
			},
			wantMerge: wantMergeSHA,
		},
		{
			name: "gitlab detached merge request",
			env: map[string]string{
				"GITLAB_CI":                   "true",
				"CI_COMMIT_AUTHOR":            "John Doe <john@doe.com>",
				"CI_MERGE_REQUEST_IID":        "42",
				"CI_MERGE_REQUEST_EVENT_TYPE": "detached",
				"CI_COMMIT_SHA":               mergeSHA,
			},
		},
		{
			name: "gitlab merged_result without MR IID",
			env: map[string]string{
				"GITLAB_CI":                   "true",
				"CI_COMMIT_AUTHOR":            "John Doe <john@doe.com>",
				"CI_MERGE_REQUEST_EVENT_TYPE": "merged_result",
				"CI_COMMIT_SHA":               mergeSHA,
			},
		},
		{
			name: "gitlab merged_result with invalid SHA",
			env: map[string]string{
				"GITLAB_CI":                   "true",
				"CI_COMMIT_AUTHOR":            "John Doe <john@doe.com>",
				"CI_MERGE_REQUEST_IID":        "42",
				"CI_MERGE_REQUEST_EVENT_TYPE": "merged_result",
				"CI_COMMIT_SHA":               "invalid",
			},
		},
		{
			name: "travis pull request",
			env: map[string]string{
				"TRAVIS":              "true",
				"TRAVIS_EVENT_TYPE":   "pull_request",
				"TRAVIS_PULL_REQUEST": "42",
				"TRAVIS_COMMIT":       mergeSHA,
			},
			wantMerge: wantMergeSHA,
		},
		{
			name: "travis push with PR number",
			env: map[string]string{
				"TRAVIS":              "true",
				"TRAVIS_EVENT_TYPE":   "push",
				"TRAVIS_PULL_REQUEST": "42",
				"TRAVIS_COMMIT":       mergeSHA,
			},
		},
		{
			name: "travis pull request with non-numeric PR",
			env: map[string]string{
				"TRAVIS":              "true",
				"TRAVIS_EVENT_TYPE":   "pull_request",
				"TRAVIS_PULL_REQUEST": "false",
				"TRAVIS_COMMIT":       mergeSHA,
			},
		},
		{
			name: "travis pull request with invalid SHA",
			env: map[string]string{
				"TRAVIS":              "true",
				"TRAVIS_EVENT_TYPE":   "pull_request",
				"TRAVIS_PULL_REQUEST": "42",
				"TRAVIS_COMMIT":       "invalid",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearProviderEnvs(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			got := getProviderTags()
			if tc.wantMerge == "" {
				if val, ok := got[constants.CIGitMergeCommitSHA]; ok {
					t.Fatalf("expected %s to be absent, got %q", constants.CIGitMergeCommitSHA, val)
				}
				return
			}
			if got[constants.CIGitMergeCommitSHA] != tc.wantMerge {
				t.Fatalf("%s = %q, want %q", constants.CIGitMergeCommitSHA, got[constants.CIGitMergeCommitSHA], tc.wantMerge)
			}
		})
	}
}

func TestAzurePullRequestHeadSHA(t *testing.T) {
	buildSHA := strings.Repeat("a", 40)
	headSHA := strings.Repeat("B", 40)

	for _, tc := range []struct {
		name       string
		sourceSHA  string
		wantCommit string
		wantHead   string
	}{
		{
			name:       "pull request head SHA present",
			sourceSHA:  headSHA,
			wantCommit: strings.ToLower(headSHA),
			wantHead:   strings.ToLower(headSHA),
		},
		{
			name:       "no pull request head SHA",
			sourceSHA:  "",
			wantCommit: buildSHA,
			wantHead:   "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("BUILD_SOURCEVERSION", buildSHA)
			t.Setenv("SYSTEM_PULLREQUEST_SOURCECOMMITID", tc.sourceSHA)
			tags := extractAzurePipelines()
			normalizeTags(tags)
			if tags[constants.GitCommitSHA] != tc.wantCommit {
				t.Fatalf("%s = %q, want %q", constants.GitCommitSHA, tags[constants.GitCommitSHA], tc.wantCommit)
			}
			if tags[constants.GitHeadCommit] != tc.wantHead {
				t.Fatalf("%s = %q, want %q", constants.GitHeadCommit, tags[constants.GitHeadCommit], tc.wantHead)
			}
		})
	}
}

func TestNormalizeCommitSHAsAndUserHeadOverride(t *testing.T) {
	for key := range providers {
		t.Setenv(key, "")
		_ = os.Unsetenv(key)
	}

	sha1 := "B9F0FB3FDBb94c9d24b2c75b49663122a529e123"
	sha256 := strings.Repeat("Ab12", 16)
	baseSHA := "1234567890ABCDEF1234567890abcdef12345678"

	t.Setenv("DD_GIT_COMMIT_SHA", sha1)
	t.Setenv("DD_GIT_COMMIT_HEAD_SHA", sha256)
	t.Setenv("DD_GIT_PULL_REQUEST_BASE_BRANCH_SHA", baseSHA)

	tags := getProviderTags()
	if got, want := tags[constants.GitCommitSHA], strings.ToLower(sha1); got != want {
		t.Fatalf("%s = %q, want %q", constants.GitCommitSHA, got, want)
	}
	if got, want := tags[constants.GitHeadCommit], strings.ToLower(sha256); got != want {
		t.Fatalf("%s = %q, want %q", constants.GitHeadCommit, got, want)
	}
	if got, want := tags[constants.GitPrBaseCommit], strings.ToLower(baseSHA); got != want {
		t.Fatalf("%s = %q, want %q", constants.GitPrBaseCommit, got, want)
	}

	invalidTags := map[string]string{
		constants.GitCommitSHA:        "INVALID-SHORT",
		constants.GitHeadCommit:       "zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz",
		constants.GitPrBaseHeadCommit: "ABCDEF1234567890abcdef1234567890abcdef12",
	}
	normalizeCommitSHAs(invalidTags)
	if invalidTags[constants.GitCommitSHA] != "INVALID-SHORT" {
		t.Fatalf("invalid SHA was modified: %q", invalidTags[constants.GitCommitSHA])
	}
	if invalidTags[constants.GitHeadCommit] != "zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz" {
		t.Fatalf("non-hex 40-char value was modified: %q", invalidTags[constants.GitHeadCommit])
	}
	if got, want := invalidTags[constants.GitPrBaseHeadCommit], "abcdef1234567890abcdef1234567890abcdef12"; got != want {
		t.Fatalf("%s = %q, want %q", constants.GitPrBaseHeadCommit, got, want)
	}
}
