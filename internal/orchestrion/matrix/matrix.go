// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024 Datadog, Inc.

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"regexp"
	"slices"
)

var versionRe = regexp.MustCompile(`^(1\.\d+)(\.\d+)?(?:(beta|rc)(\d+))?$`)

// This program lists available releases of `go` to determine the various labels
// to be provided as `actions/setup-go`'s `go-version` input. It outputs a JSON
// encoded array that always includes `oldstable` and `stable`, and — when
// `-include-rc` is set — may also include a release candidate version if there
// is one newer than `stable`.
func main() {
	includeRC := flag.Bool("include-rc", false, "include a Go release candidate newer than stable, if one exists")
	flag.Parse()

	versions := []string{"oldstable", "stable"}
	if *includeRC {
		available, err := listGoVersions()
		if err != nil {
			log.Fatalln(err)
		}
		rc, err := findNextRC(available)
		if err != nil {
			log.Fatalln(err)
		}
		if rc != "" {
			versions = append(versions, rc)
		}
	}

	jsonText, err := json.Marshal(versions)
	if err != nil {
		log.Fatalln(err)
	}

	if _, err := fmt.Fprintln(os.Stdout, string(jsonText)); err != nil {
		log.Fatalln(err)
	}
}

func listGoVersions() ([]string, error) {
	cmd := exec.Command("go", "list", "-m", "-versions", "-json=Versions", "go")
	var stdout bytes.Buffer
	cmd.Stdout = &stdout

	if err := cmd.Run(); err != nil {
		return nil, err
	}

	var module struct {
		Versions []string `json:"Versions"`
	}
	dec := json.NewDecoder(&stdout)
	if err := dec.Decode(&module); err != nil {
		return nil, err
	}

	if rest, err := io.ReadAll(&stdout); err != nil {
		return nil, err
	} else if rest = bytes.TrimSpace(rest); len(rest) > 0 {
		return nil, fmt.Errorf("unexpected trailing data in go list output: %s", string(rest))
	}

	return module.Versions, nil
}

// findNextRC returns the newest Go release candidate newer than the latest
// stable release in available (which is sorted in semantic versioning order),
// formatted for actions/setup-go (e.g. "1.28.0-rc.1"), or "" if none exists.
func findNextRC(available []string) (string, error) {
	if len(available) == 0 {
		return "", errors.New("no versions found")
	}

	for _, v := range slices.Backward(available) {
		parts := versionRe.FindStringSubmatch(v)
		if parts == nil {
			return "", fmt.Errorf("unsupported version string: %s", v)
		}
		major, minor, pre, serial := parts[1], parts[2], parts[3], parts[4]
		if pre == "" {
			// Not a pre-release, we're done looking for a "next" release!
			return "", nil
		}
		if pre != "rc" {
			// Not a release candidate, we don't test against those...
			continue
		}
		if minor == "" {
			minor = ".0"
		}
		return major + minor + "-" + pre + "." + serial, nil
	}

	return "", nil
}
