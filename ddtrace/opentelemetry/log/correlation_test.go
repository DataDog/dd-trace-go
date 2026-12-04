// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025 Datadog, Inc.

package log

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/opentelemetry"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	oteltrace "go.opentelemetry.io/otel/trace"
)

func TestDDSpanContextToOtel(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	span := tracer.StartSpan("test")
	defer span.Finish()

	ddCtx := span.Context()

	otelCtx := ddSpanContextToOtel(ddCtx)

	assert.True(t, otelCtx.IsValid())

	expectedTraceID := ddCtx.TraceIDBytes()
	actualTraceID := otelCtx.TraceID()
	assert.Equal(t, expectedTraceID[:], actualTraceID[:])

	spanIDBytes := make([]byte, 8)
	for i := range 8 {
		spanIDBytes[i] = byte(ddCtx.SpanID() >> (56 - 8*i))
	}
	var expectedSpanID [8]byte
	copy(expectedSpanID[:], spanIDBytes)
	actualSpanID := otelCtx.SpanID()
	assert.Equal(t, expectedSpanID[:], actualSpanID[:])

	assert.True(t, otelCtx.IsSampled())
}

func TestContextWithDDSpan(t *testing.T) {
	t.Run("adds OTel span wrapper when only DD span present", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		ddSpan := tracer.StartSpan("test")
		defer ddSpan.Finish()
		ctx := tracer.ContextWithSpan(context.Background(), ddSpan)

		retrievedDD, ok := tracer.SpanFromContext(ctx)
		require.True(t, ok)
		assert.Equal(t, ddSpan, retrievedDD)

		otelSpan := oteltrace.SpanFromContext(ctx)
		assert.False(t, otelSpan.SpanContext().IsValid())

		bridgedCtx := contextWithDDSpan(ctx)

		otelSpan = oteltrace.SpanFromContext(bridgedCtx)
		assert.True(t, otelSpan.SpanContext().IsValid())

		expectedTID := ddSpan.Context().TraceIDBytes()
		actualTID := otelSpan.SpanContext().TraceID()
		assert.Equal(t, expectedTID[:], actualTID[:])
	})

	t.Run("preserves existing OTel span", func(t *testing.T) {
		provider := opentelemetry.NewTracerProvider()
		otelTracer := provider.Tracer("test")

		ctx, otelSpan := otelTracer.Start(context.Background(), "test")
		defer otelSpan.End()

		originalSpanCtx := otelSpan.SpanContext()

		bridgedCtx := contextWithDDSpan(ctx)

		retrievedSpan := oteltrace.SpanFromContext(bridgedCtx)
		retrievedSpanCtx := retrievedSpan.SpanContext()

		assert.Equal(t, originalSpanCtx.TraceID(), retrievedSpanCtx.TraceID())
		assert.Equal(t, originalSpanCtx.SpanID(), retrievedSpanCtx.SpanID())
		assert.Equal(t, originalSpanCtx.TraceFlags(), retrievedSpanCtx.TraceFlags())
		assert.Equal(t, originalSpanCtx.IsRemote(), retrievedSpanCtx.IsRemote())

		originalState := originalSpanCtx.TraceState().String()
		retrievedState := retrievedSpanCtx.TraceState().String()

		assert.Contains(t, originalState, "dd=")
		assert.Contains(t, retrievedState, "dd=")

		originalDD, _, _ := strings.Cut(originalState, ",")
		retrievedDD, _, _ := strings.Cut(retrievedState, ",")

		for _, field := range []string{"s:", "p:", "t.tid:", "t.dm:"} {
			if strings.Contains(originalDD, field) {
				assert.Contains(t, retrievedDD, field, "retrieved tracestate should contain field %s", field)
			}
		}
	})

	t.Run("returns original context when no spans present", func(t *testing.T) {
		ctx := context.Background()
		bridgedCtx := contextWithDDSpan(ctx)
		assert.Equal(t, ctx, bridgedCtx)
	})
}

func TestLogCorrelation(t *testing.T) {
	t.Run("DD span IDs appear in exported logs", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		exporter := newTestExporter()

		resource, err := buildResource(context.Background())
		require.NoError(t, err)

		processor := sdklog.NewSimpleProcessor(exporter)
		provider := sdklog.NewLoggerProvider(
			sdklog.WithResource(resource),
			sdklog.WithProcessor(processor),
		)
		defer func() {
			_ = provider.Shutdown(context.Background())
		}()

		ddProvider := &ddAwareLoggerProvider{underlying: provider}

		logger := ddProvider.Logger("test")

		ddSpan := tracer.StartSpan("test-operation")
		defer ddSpan.Finish()

		ddCtx := ddSpan.Context()
		ctx := tracer.ContextWithSpan(context.Background(), ddSpan)

		var logRecord log.Record
		logRecord.SetBody(attribute.StringValue("test log message"))
		logRecord.SetSeverity(log.SeverityInfo)

		logger.Emit(ctx, logRecord)

		err = provider.ForceFlush(context.Background())
		require.NoError(t, err)

		records := exporter.GetRecords()
		require.Len(t, records, 1)

		exportedRecord := records[0]

		expectedTraceID := ddCtx.TraceIDBytes()
		actualTraceID := exportedRecord.TraceID()
		assert.Equal(t, expectedTraceID[:], actualTraceID[:])

		spanIDBytes := make([]byte, 8)
		for i := range 8 {
			spanIDBytes[i] = byte(ddCtx.SpanID() >> (56 - 8*i))
		}
		var expectedSpanID [8]byte
		copy(expectedSpanID[:], spanIDBytes)
		actualSpanID := exportedRecord.SpanID()
		assert.Equal(t, expectedSpanID[:], actualSpanID[:])

		assert.Equal(t, byte(oteltrace.FlagsSampled), byte(exportedRecord.TraceFlags()))
	})

	t.Run("OTel span IDs appear in exported logs", func(t *testing.T) {
		provider := opentelemetry.NewTracerProvider()
		otelTracer := provider.Tracer("test")

		exporter := newTestExporter()

		resource, err := buildResource(context.Background())
		require.NoError(t, err)

		processor := sdklog.NewSimpleProcessor(exporter)
		logProvider := sdklog.NewLoggerProvider(
			sdklog.WithResource(resource),
			sdklog.WithProcessor(processor),
		)
		defer func() {
			_ = logProvider.Shutdown(context.Background())
		}()

		ddProvider := &ddAwareLoggerProvider{underlying: logProvider}

		logger := ddProvider.Logger("test")

		ctx, otelSpan := otelTracer.Start(context.Background(), "test-operation")
		defer otelSpan.End()

		otelSpanCtx := otelSpan.SpanContext()

		var logRecord log.Record
		logRecord.SetBody(attribute.StringValue("test log message from otel span"))
		logRecord.SetSeverity(log.SeverityInfo)

		logger.Emit(ctx, logRecord)

		err = logProvider.ForceFlush(context.Background())
		require.NoError(t, err)

		records := exporter.GetRecords()
		require.Len(t, records, 1)

		exportedRecord := records[0]

		expectedTID := otelSpanCtx.TraceID()
		actualTID := exportedRecord.TraceID()
		assert.Equal(t, expectedTID[:], actualTID[:])

		expectedSID := otelSpanCtx.SpanID()
		actualSID := exportedRecord.SpanID()
		assert.Equal(t, expectedSID[:], actualSID[:])

		assert.Equal(t, byte(otelSpanCtx.TraceFlags()), byte(exportedRecord.TraceFlags()))
	})

	t.Run("logs without span have no trace context", func(t *testing.T) {
		exporter := newTestExporter()

		resource, err := buildResource(context.Background())
		require.NoError(t, err)

		processor := sdklog.NewSimpleProcessor(exporter)
		provider := sdklog.NewLoggerProvider(
			sdklog.WithResource(resource),
			sdklog.WithProcessor(processor),
		)
		defer func() {
			_ = provider.Shutdown(context.Background())
		}()

		ddProvider := &ddAwareLoggerProvider{underlying: provider}

		logger := ddProvider.Logger("test")

		ctx := context.Background()
		var logRecord log.Record
		logRecord.SetBody(attribute.StringValue("test log without span"))
		logRecord.SetSeverity(log.SeverityInfo)

		logger.Emit(ctx, logRecord)

		err = provider.ForceFlush(context.Background())
		require.NoError(t, err)

		records := exporter.GetRecords()
		require.Len(t, records, 1)

		exportedRecord := records[0]

		assert.False(t, exportedRecord.TraceID().IsValid())

		assert.False(t, exportedRecord.SpanID().IsValid())
	})

	t.Run("mixed DD and OTel spans in trace hierarchy", func(t *testing.T) {
		tracer.Start()
		defer tracer.Stop()

		otelProvider := opentelemetry.NewTracerProvider()
		otelTracer := otelProvider.Tracer("test")

		exporter := newTestExporter()

		resource, err := buildResource(context.Background())
		require.NoError(t, err)

		processor := sdklog.NewSimpleProcessor(exporter)
		logProvider := sdklog.NewLoggerProvider(
			sdklog.WithResource(resource),
			sdklog.WithProcessor(processor),
		)
		defer func() {
			_ = logProvider.Shutdown(context.Background())
		}()

		ddProvider := &ddAwareLoggerProvider{underlying: logProvider}

		logger := ddProvider.Logger("test")

		ddSpan := tracer.StartSpan("dd-parent")
		defer ddSpan.Finish()
		ctx := tracer.ContextWithSpan(context.Background(), ddSpan)

		var logRecord1 log.Record
		logRecord1.SetBody(attribute.StringValue("log from DD span"))
		logRecord1.SetSeverity(log.SeverityInfo)
		logger.Emit(ctx, logRecord1)

		ctx2, otelSpan := otelTracer.Start(ctx, "otel-child")
		defer otelSpan.End()

		var logRecord2 log.Record
		logRecord2.SetBody(attribute.StringValue("log from OTel span"))
		logRecord2.SetSeverity(log.SeverityInfo)
		logger.Emit(ctx2, logRecord2)

		err = logProvider.ForceFlush(context.Background())
		require.NoError(t, err)

		records := exporter.GetRecords()
		require.Len(t, records, 2)

		assert.True(t, records[0].TraceID().IsValid())
		assert.True(t, records[1].TraceID().IsValid())

		assert.True(t, records[0].SpanID().IsValid())
		assert.True(t, records[1].SpanID().IsValid())

		ddSpanIDBytes := make([]byte, 8)
		for i := range 8 {
			ddSpanIDBytes[i] = byte(ddSpan.Context().SpanID() >> (56 - 8*i))
		}
		var expectedDDSpanID [8]byte
		copy(expectedDDSpanID[:], ddSpanIDBytes)
		actualSID1 := records[0].SpanID()
		assert.Equal(t, expectedDDSpanID[:], actualSID1[:])

		expectedOtelSID := otelSpan.SpanContext().SpanID()
		actualSID2 := records[1].SpanID()
		assert.Equal(t, expectedOtelSID[:], actualSID2[:])
	})
}
