// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package main

import (
	"slices"
	"testing"
)

func TestFindNextRC(t *testing.T) {
	tests := []struct {
		name      string
		available []string
		want      string
		wantErr   bool
	}{
		{
			name:      "rc newer than stable",
			available: []string{"1.26.0", "1.27.5", "1.28beta1", "1.28rc1"},
			want:      "1.28.0-rc.1",
		},
		{
			name:      "multiple rcs picks newest",
			available: []string{"1.27.5", "1.28rc1", "1.28rc2"},
			want:      "1.28.0-rc.2",
		},
		{
			name:      "rc with explicit patch number",
			available: []string{"1.27.5", "1.28.0rc1"},
			want:      "1.28.0-rc.1",
		},
		{
			name:      "beta only returns empty",
			available: []string{"1.27.5", "1.28beta1", "1.28beta2"},
			want:      "",
		},
		{
			name:      "no prerelease newer than stable",
			available: []string{"1.27rc1", "1.27.0", "1.27.5"},
			want:      "",
		},
		{
			name:      "older rc before latest stable is ignored",
			available: []string{"1.27.4", "1.28rc1", "1.28.0"},
			want:      "",
		},
		{
			name:      "empty list errors",
			available: nil,
			wantErr:   true,
		},
		{
			name:      "unsupported version string errors",
			available: []string{"1.27.5", "2.0.0"},
			wantErr:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orig := slices.Clone(tt.available)
			got, err := findNextRC(tt.available)
			if (err != nil) != tt.wantErr {
				t.Fatalf("findNextRC() error = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("findNextRC() = %q, want %q", got, tt.want)
			}
			if !slices.Equal(tt.available, orig) {
				t.Errorf("findNextRC() mutated input slice: got %v, want %v", tt.available, orig)
			}
		})
	}
}
