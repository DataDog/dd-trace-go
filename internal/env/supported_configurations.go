// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025 Datadog, Inc.

package env

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"

	"github.com/DataDog/dd-trace-go/v2/internal/log"
)

// ConfigurationImplementation describes a setting in the shared configuration manifest.
type ConfigurationImplementation struct {
	Implementation       string   `json:"implementation"`
	Type                 string   `json:"type"`
	ConfigurationNames   []string `json:"configurationNames,omitempty"`
	InternalPropertyName string   `json:"internalPropertyName,omitempty"`
	InternalSetterName   string   `json:"internalSetterName,omitempty"`
	InternalInputName    string   `json:"internalInputName,omitempty"`
	InternalInputType    string   `json:"internalInputType,omitempty"`
	Default              *string  `json:"default"`
	Allowed              string   `json:"allowed,omitempty"`
	Transform            string   `json:"transform,omitempty"`
	Aliases              []string `json:"aliases,omitempty"`
	// Sensitive marks a configuration whose value must not be reported in
	// configuration telemetry.
	Sensitive bool `json:"sensitive,omitempty"`
}

// SupportedConfiguration represents the content of the supported_configurations.json file.
type SupportedConfiguration struct {
	Version                    string                                   `json:"version"`
	SupportedConfigurations    map[string][]ConfigurationImplementation `json:"supportedConfigurations"`
	ProgrammaticConfigurations map[string][]ConfigurationImplementation `json:"programmaticConfigurations,omitempty"`
}

var (
	configFilePath string
	once           sync.Once
	mu             sync.Mutex
)

// getConfigFilePath returns the path to the supported_configurations.json file
// in the same directory as this Go file. The path is calculated once and cached.
//
// This needs to be computed, if we use a relative path, the file will be read
// from current working directory of the running process, not the directory of
// this file.
func getConfigFilePath() string {
	once.Do(func() {
		_, filename, _, _ := runtime.Caller(0)
		dir := filepath.Dir(filename)
		configFilePath = filepath.Join(dir, "supported_configurations.json")
	})
	return configFilePath
}

// addSupportedConfigurationToFile adds a supported configuration to the json file.
// it is used only in testing mode.
//
// It reads the json file, adds the new configuration, and writes it back to the file.
// The JSON output will have sorted keys since Go's json.Marshal sorts map keys automatically.
//
// When called with DD_CONFIG_INVERSION_UNKNOWN nothing is done as it is a special value
// used in a unit test to verify the behavior of unknown env var.
func addSupportedConfigurationToFile(name string) {
	mu.Lock()
	defer mu.Unlock()

	filePath := getConfigFilePath()

	cfg, err := readSupportedConfigurations(filePath)
	if err != nil {
		log.Error("config: failed to read supported configurations: %s", err.Error())
		return
	}

	if _, ok := cfg.SupportedConfigurations[name]; !ok {
		defaultValue := "FIX_ME"
		cfg.SupportedConfigurations[name] = []ConfigurationImplementation{
			{
				Implementation: "A",
				Type:           defaultValue,
				Default:        &defaultValue,
			},
		}
	}

	if err := writeSupportedConfigurations(filePath, cfg); err != nil {
		log.Error("config: failed to write supported configurations: %s", err.Error())
	}
}

// IsSensitive reports whether the given configuration name must not have its value
// reported in configuration telemetry. A name is sensitive if it is listed in the
// generated SensitiveConfigurations set, or if it is an alias of such a key.
func IsSensitive(name string) bool {
	if _, ok := SensitiveConfigurations[name]; ok {
		return true
	}
	for key, aliases := range KeyAliases {
		if _, ok := SensitiveConfigurations[key]; !ok {
			continue
		}
		if slices.Contains(aliases, name) {
			return true
		}
	}
	return false
}

func readSupportedConfigurations(filePath string) (*SupportedConfiguration, error) {
	// read the json file
	jsonFile, err := os.ReadFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("failed to open supported_configurations.json: %w", err)
	}

	var cfg SupportedConfiguration
	if err := json.Unmarshal(jsonFile, &cfg); err != nil {
		return nil, fmt.Errorf("failed to unmarshal SupportedConfiguration: %w", err)
	}
	return &cfg, nil
}

func writeSupportedConfigurations(filePath string, cfg *SupportedConfiguration) error {
	// Write the JSON file. We explicitly disable HTML escaping so strings like "&"
	// remain readable (and stable across test runs) instead of being rendered as
	// "\u0026". Map keys are still deterministically sorted by encoding/json.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(cfg); err != nil {
		return fmt.Errorf("failed to marshal SupportedConfiguration: %w", err)
	}
	jsonFile := bytes.TrimRight(buf.Bytes(), "\n")

	if err := os.WriteFile(filePath, jsonFile, 0644); err != nil {
		return fmt.Errorf("failed to write supported_configurations.json: %w", err)
	}

	return nil
}
