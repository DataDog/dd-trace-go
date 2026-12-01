// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package otlplite

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pprofile/pprofileotlp"
)

func TestDecodeResponse(t *testing.T) {
	marshal := func(rejected int64, msg string) []byte {
		resp := pprofileotlp.NewExportResponse()
		resp.PartialSuccess().SetRejectedProfiles(rejected)
		resp.PartialSuccess().SetErrorMessage(msg)
		wire, err := resp.MarshalProto()
		require.NoError(t, err)
		return wire
	}

	for _, tc := range []struct {
		name    string
		wire    []byte
		want    ExportResult
		wantErr bool
	}{
		{name: "full success"},
		{name: "warning only", wire: marshal(0, "warning"), want: ExportResult{HasMessage: true}},
		{name: "rejected profiles with message", wire: marshal(2, "warning"), want: ExportResult{RejectedProfiles: 2, HasMessage: true}},
		{name: "truncated wire", wire: []byte{0x0a, 0x02, 0x08}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DecodeResponse(tc.wire)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}
