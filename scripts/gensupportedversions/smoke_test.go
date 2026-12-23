// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package main

import (
	"archive/zip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGenerateSmoke(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		"contrib/redis/go-redis.v9/go.mod": goMod("github.com/DataDog/dd-trace-go/contrib/redis/go-redis.v9/v2",
			"github.com/redis/go-redis/v9 v9.7.3"),
		"contrib/redis/go-redis.v9/manifest.yaml": "name: github.com/redis/go-redis/v9\npackages:\n- name: github.com/redis/go-redis/v9\n",
		// go get -u can't move a pinned version.
		"contrib/Shopify/sarama/go.mod": goMod("github.com/DataDog/dd-trace-go/contrib/Shopify/sarama/v2", "github.com/Shopify/sarama v1.38.1") +
			"\nreplace github.com/Shopify/sarama => github.com/Shopify/sarama v1.38.1\n",
		"contrib/Shopify/sarama/manifest.yaml": "name: github.com/Shopify/sarama\npackages:\n- name: github.com/Shopify/sarama\n",
		// Already on the latest version.
		"contrib/gin-gonic/gin/go.mod":        goMod("github.com/DataDog/dd-trace-go/contrib/gin-gonic/gin/v2", "github.com/gin-gonic/gin v1.12.0"),
		"contrib/gin-gonic/gin/manifest.yaml": "name: github.com/gin-gonic/gin\npackages:\n- name: github.com/gin-gonic/gin\n",
		// No smoke-test data: the smoke tests failed.
		"contrib/IBM/sarama/go.mod":        goMod("github.com/DataDog/dd-trace-go/contrib/IBM/sarama/v2", "github.com/IBM/sarama v1.40.0"),
		"contrib/IBM/sarama/manifest.yaml": "name: github.com/IBM/sarama\npackages:\n- name: github.com/IBM/sarama\n",
	})
	smoke := map[string]smokeRun{
		"contrib/redis/go-redis.v9": {goVersion: "1.27.4", modules: map[string]string{"github.com/redis/go-redis/v9": "v9.18.0"}},
		"contrib/Shopify/sarama":    {goVersion: "1.27.4", modules: map[string]string{"github.com/Shopify/sarama": "v1.38.1"}},
		"contrib/gin-gonic/gin":     {goVersion: "1.27.4", modules: map[string]string{"github.com/gin-gonic/gin": "v1.12.0"}},
	}

	entries, err := generate(root, testGoVersions, smoke, fakeStdlib)
	require.NoError(t, err)

	versions := map[string][]versionGroup{}
	for _, e := range entries {
		versions[e.LibraryName] = e.Versions
	}
	runtimes := map[string][]string{"go": testGoVersions}
	smokeRuntimes := map[string][]string{"go": {"1.27.4"}}
	assert.Equal(t, map[string][]versionGroup{
		"github.com/redis/go-redis/v9": {
			{TestedRuntimes: runtimes, SupportedRange: ">=v9.7.3", Tested: []string{"v9.7.3"}},
			{TestedRuntimes: smokeRuntimes, SupportedRange: ">=v9.7.3", Tested: []string{"v9.18.0"}},
		},
		"github.com/Shopify/sarama": {
			{TestedRuntimes: runtimes, SupportedRange: "v1.38.1", Tested: []string{"v1.38.1"}},
		},
		"github.com/gin-gonic/gin": {
			{TestedRuntimes: runtimes, SupportedRange: ">=v1.12.0", Tested: []string{"v1.12.0"}},
		},
		"github.com/IBM/sarama": {
			{TestedRuntimes: runtimes, SupportedRange: ">=v1.40.0", Tested: []string{"v1.40.0"}},
		},
	}, versions)
}

func TestParseSmokeFile(t *testing.T) {
	dir, run, err := parseSmokeFile(strings.NewReader("contrib contrib/redis/go-redis.v9\ngo go1.27.4\n" +
		"github.com/DataDog/dd-trace-go/contrib/redis/go-redis.v9/v2 \n" + // workspace module
		"github.com/redis/go-redis/v9 v9.18.0\n" +
		"github.com/cespare/xxhash/v2 v2.3.0\n" +
		"github.com/bad version\n" +
		"not a module path v1.0.0\n"))
	require.NoError(t, err)
	assert.Equal(t, "contrib/redis/go-redis.v9", dir)
	assert.Equal(t, smokeRun{goVersion: "1.27.4", modules: map[string]string{
		"github.com/redis/go-redis/v9": "v9.18.0",
		"github.com/cespare/xxhash/v2": "v2.3.0",
	}}, run)

	for name, content := range map[string]string{
		"empty":                "",
		"no go line":           "contrib contrib/gin-gonic/gin\ngithub.com/gin-gonic/gin v1.12.0\n",
		"directory outside":    "contrib ../etc\ngo go1.27.4\ngithub.com/gin-gonic/gin v1.12.0\n",
		"directory not clean":  "contrib contrib/../etc\ngo go1.27.4\ngithub.com/gin-gonic/gin v1.12.0\n",
		"prerelease Go":        "contrib contrib/gin-gonic/gin\ngo go1.28rc1\ngithub.com/gin-gonic/gin v1.12.0\n",
		"no modules":           "contrib contrib/gin-gonic/gin\ngo go1.27.4\n",
		"lines in wrong order": "go go1.27.4\ncontrib contrib/gin-gonic/gin\ngithub.com/gin-gonic/gin v1.12.0\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := parseSmokeFile(strings.NewReader(content))
			assert.Error(t, err)
		})
	}
}

func TestReadSmokeZip(t *testing.T) {
	name := filepath.Join(t.TempDir(), "smoke-versions.zip")
	f, err := os.Create(name)
	require.NoError(t, err)
	w := zip.NewWriter(f)
	for file, content := range map[string]string{
		"contrib_gin-gonic_gin_.txt":     "contrib contrib/gin-gonic/gin\ngo go1.27.4\ngithub.com/gin-gonic/gin v1.12.0\n",
		"contrib_broken_.txt":            "not a smoke file\n",
		"contrib_gin-gonic_gin_.txt.tmp": "contrib contrib/IBM/sarama\ngo go1.27.4\ngithub.com/IBM/sarama v1.46.0\n",
	} {
		fw, err := w.Create(file)
		require.NoError(t, err)
		_, err = fw.Write([]byte(content))
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())
	require.NoError(t, f.Close())

	runs, err := readSmokeZip(name)
	require.NoError(t, err)
	assert.Equal(t, map[string]smokeRun{
		"contrib/gin-gonic/gin": {goVersion: "1.27.4", modules: map[string]string{"github.com/gin-gonic/gin": "v1.12.0"}},
	}, runs)

	_, err = readSmokeZip(filepath.Join(t.TempDir(), "missing.zip"))
	assert.Error(t, err)
}
