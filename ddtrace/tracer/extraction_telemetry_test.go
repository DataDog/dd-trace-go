// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package tracer

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/internal/telemetry"
	"github.com/DataDog/dd-trace-go/v2/internal/telemetry/telemetrytest"
)

func TestExtractionOutcomeTelemetry(t *testing.T) {
	const (
		ddTraceID1 = "1"
		tcTraceID1 = "00-00000000000000000000000000000001-0000000000000001-01"
		tcTraceID2 = "00-00000000000000000000000000000002-0000000000000002-01"
	)
	count := func(c *telemetrytest.RecordClient, name, style string) float64 {
		return c.Count(telemetry.NamespaceTracers, "context_header_style."+name, []string{"header_style:" + style}).Get()
	}

	for _, tc := range []struct {
		name    string
		headers map[string]string
		want    map[string]map[string]float64 // style -> outcome -> count
	}{
		{
			name:    "both styles agree",
			headers: map[string]string{DefaultTraceIDHeader: ddTraceID1, DefaultParentIDHeader: "1", traceparentHeader: tcTraceID1},
			want: map[string]map[string]float64{
				"datadog":      {"extracted": 1},
				"tracecontext": {"extracted": 1},
			},
		},
		{
			name:    "no headers",
			headers: map[string]string{},
			want: map[string]map[string]float64{
				"datadog":      {"missing": 1},
				"tracecontext": {"missing": 1},
			},
		},
		{
			name:    "malformed traceparent",
			headers: map[string]string{DefaultTraceIDHeader: ddTraceID1, DefaultParentIDHeader: "1", traceparentHeader: "00-zz-01"},
			want: map[string]map[string]float64{
				"datadog":      {"extracted": 1},
				"tracecontext": {"malformed": 1},
			},
		},
		{
			name:    "malformed datadog headers",
			headers: map[string]string{DefaultTraceIDHeader: "not-a-number", DefaultParentIDHeader: "1"},
			want: map[string]map[string]float64{
				"datadog": {"malformed": 1},
			},
		},
		{
			name:    "trace IDs differ",
			headers: map[string]string{DefaultTraceIDHeader: ddTraceID1, DefaultParentIDHeader: "1", traceparentHeader: tcTraceID2},
			want: map[string]map[string]float64{
				"datadog":      {"extracted": 1},
				"tracecontext": {"extracted": 1, "mismatch": 1},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := new(telemetrytest.RecordClient)
			defer telemetry.MockClient(client)()

			_, _ = NewPropagator(nil).Extract(TextMapCarrier(tc.headers))

			for _, style := range []string{"datadog", "tracecontext"} {
				for _, outcome := range []string{"extracted", "missing", "malformed", "mismatch"} {
					assert.Equal(t, tc.want[style][outcome], count(client, outcome, style), "%s %s", style, outcome)
				}
			}
		})
	}
}

func TestTraceSegmentsCreatedTelemetry(t *testing.T) {
	client := new(telemetrytest.RecordClient)
	defer telemetry.MockClient(client)()
	tracer, err := newTracer()
	require.NoError(t, err)
	defer tracer.Stop()

	root := tracer.StartSpan("new")
	tracer.StartSpan("child", ChildOf(root.Context())).Finish()
	root.Finish()

	remote, err := tracer.Extract(TextMapCarrier{DefaultTraceIDHeader: "1", DefaultParentIDHeader: "1"})
	require.NoError(t, err)
	tracer.StartSpan("continued", ChildOf(remote)).Finish()

	segments := func(tag string) float64 {
		return client.Count(telemetry.NamespaceTracers, "trace_segments_created", []string{"new_continued:" + tag}).Get()
	}
	assert.Equal(t, 1.0, segments("new"))
	assert.Equal(t, 1.0, segments("continued"))
}
