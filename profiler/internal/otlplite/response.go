// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package otlplite

import (
	"fmt"

	"github.com/richardartoul/molecule"
	"github.com/richardartoul/molecule/src/codec"
)

// ExportResult is the part of an ExportProfilesServiceResponse used by the
// exporter. HasMessage reports whether the receiver supplied a diagnostic
// message without exposing its text (which may contain sensitive data).
type ExportResult struct {
	RejectedProfiles int64
	HasMessage       bool
}

// DecodeResponse decodes an OTLP ExportProfilesServiceResponse.
func DecodeResponse(data []byte) (ExportResult, error) {
	var result ExportResult
	err := molecule.MessageEach(codec.NewBuffer(data), func(field int32, value molecule.Value) (bool, error) {
		if field != 1 { // partial_success
			return true, nil
		}
		if value.WireType != codec.WireBytes {
			return false, fmt.Errorf("invalid OTLP partial_success wire type: %d", value.WireType)
		}
		return true, decodePartialSuccess(value.Bytes, &result)
	})
	if err != nil {
		return ExportResult{}, err
	}
	return result, nil
}

func decodePartialSuccess(data []byte, result *ExportResult) error {
	return molecule.MessageEach(codec.NewBuffer(data), func(field int32, value molecule.Value) (bool, error) {
		switch field {
		case 1: // rejected_profiles (int64)
			if value.WireType != codec.WireVarint {
				return false, fmt.Errorf("invalid OTLP rejected_profiles wire type: %d", value.WireType)
			}
			result.RejectedProfiles = int64(value.Number)
		case 2: // error_message (string)
			if value.WireType != codec.WireBytes {
				return false, fmt.Errorf("invalid OTLP error_message wire type: %d", value.WireType)
			}
			result.HasMessage = len(value.Bytes) != 0
		}
		return true, nil
	})
}
