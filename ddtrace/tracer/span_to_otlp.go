// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package tracer

import (
	"encoding/binary"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/tinylib/msgp/msgp"
	otlpcommon "go.opentelemetry.io/proto/otlp/common/v1"
	otlpresource "go.opentelemetry.io/proto/otlp/resource/v1"
	otlptrace "go.opentelemetry.io/proto/otlp/trace/v1"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	internalconfig "github.com/DataDog/dd-trace-go/v2/internal/config"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
	"github.com/DataDog/dd-trace-go/v2/internal/version"
)

// Derived from the default max attributes count for OTLP spans.
// See https://opentelemetry.io/docs/specs/otel/configuration/sdk-environment-variables/#attribute-limits
const maxAttributesCount = 128

// -----------------------------------------------------------------------------
// Resource construction
// -----------------------------------------------------------------------------

// buildBaseResourceAttrs returns the telemetry.sdk.*, service.* and SDK adoption
// resource attributes shared by both trace and metrics OTLP exports.
func buildBaseResourceAttrs(serviceName, svcVersion, env string, otelSemantics bool) []*otlpcommon.KeyValue {
	semantics := "datadog"
	if otelSemantics {
		semantics = "otel"
	}
	attrs := []*otlpcommon.KeyValue{
		otlpKeyValue("service.name", otlpStringValue(serviceName)),
		otlpKeyValue("telemetry.sdk.language", otlpStringValue("go")),
		otlpKeyValue("telemetry.sdk.name", otlpStringValue("datadog")),
		otlpKeyValue("telemetry.sdk.version", otlpStringValue(version.Tag)),
		otlpKeyValue(keySDKOTLPExport, otlpStringValue("true")),
		otlpKeyValue("datadog.sdk.semantics", otlpStringValue(semantics)),
	}
	if env != "" {
		attrs = append(attrs, otlpKeyValue("deployment.environment.name", otlpStringValue(env)))
	}
	if svcVersion != "" {
		attrs = append(attrs, otlpKeyValue("service.version", otlpStringValue(svcVersion)))
	}
	return attrs
}

// ignoredGlobalTags are global tag keys (compared case-insensitively) that are
// not written as resource attributes, because the resource carries them under
// their canonical OTel name or the tracer owns them.
var ignoredGlobalTags = map[string]struct{}{
	"service":                     {},
	ext.Environment:               {},
	ext.Version:                   {},
	"service.name":                {},
	"deployment.environment.name": {},
	"service.version":             {},
	"telemetry.sdk.name":          {},
	"telemetry.sdk.version":       {},
	"telemetry.sdk.language":      {},
	"datadog.sdk.semantics":       {},
	keySDKOTLPExport:              {},
	"_dd.stats_computed":          {},
	// The tracer turns these into span fields or the error flag, so spans
	// never carry them as tags.
	ext.SpanName:          {},
	ext.ResourceName:      {},
	ext.SpanType:          {},
	ext.Error:             {},
	ext.ErrorNoStackTrace: {},
}

// buildResource constructs the OTLP Resource from resolved tracer configuration.
// If cfg is nil, an empty resource is returned. The string global tags (DD_TAGS,
// leftover OTEL_RESOURCE_ATTRIBUTES, WithGlobalTag) are added as resource
// attributes, except ignoredGlobalTags.
func buildResource(cfg *internalconfig.Config) *otlpresource.Resource {
	if cfg == nil {
		return &otlpresource.Resource{}
	}
	attrs := buildBaseResourceAttrs(cfg.ServiceName(), cfg.Version(), cfg.Env(), cfg.OTelSemanticsEnabled())
	// Signal to the backend that the SDK has computed stats so it does not
	// recompute them from the trace spans.
	if cfg.OTLPSpanMetricsEnabled() {
		attrs = append(attrs, otlpKeyValue("_dd.stats_computed", otlpStringValue("true")))
	}
	otelSemantics := cfg.OTelSemanticsEnabled()
	globalTags := cfg.GlobalTags()
	for _, key := range slices.Sorted(maps.Keys(globalTags)) {
		value, ok := globalTags[key].(string)
		if !ok {
			continue
		}
		if _, ok := ignoredGlobalTags[strings.ToLower(key)]; ok {
			continue
		}
		if otelSemantics {
			// Encoded as integers on spans; keep them there rather than
			// exporting them as resource strings.
			if _, ok := otelIntMetricKeys[key]; ok {
				continue
			}
			// Omitted from spans under OTel semantics; don't reintroduce them
			// on the resource.
			if _, ok := ddOnlyAttributeKeys[key]; ok {
				continue
			}
		}
		attrs = append(attrs, otlpKeyValue(key, otlpStringValue(value)))
	}
	return &otlpresource.Resource{Attributes: attrs}
}

// resourceStringAttrs returns the string attributes of r, which convertSpan uses
// to avoid repeating them on spans.
func resourceStringAttrs(r *otlpresource.Resource) map[string]string {
	attrs := make(map[string]string, len(r.Attributes))
	for _, kv := range r.Attributes {
		if v, ok := kv.Value.Value.(*otlpcommon.AnyValue_StringValue); ok {
			attrs[kv.Key] = v.StringValue
		}
	}
	return attrs
}

// -----------------------------------------------------------------------------
// Span conversion (DD Span → OTLP Span and related types)
// -----------------------------------------------------------------------------

// otlpTraceFlagSampled is the W3C "sampled" trace-flag (bit 0), carried in the
// low 8 bits of the OTLP Span.Flags field.
const otlpTraceFlagSampled = uint32(0x1)

// Span tags with the same key and value as one of resourceAttrs are not
// repeated as span attributes, since the resource already carries them.
// +checklocksignore — Post-finish: reads finished span fields during payload encoding.
func convertSpan(s *Span, defaultServiceName string, otelSemantics bool, resourceAttrs map[string]string) *otlptrace.Span {
	p, ok := s.context.SamplingPriority()
	if ok && p < ext.PriorityAutoKeep {
		return nil
	}
	span := &otlptrace.Span{
		TraceId:           convertTraceID(s.context.traceID.Upper(), s.context.traceID.Lower()),
		SpanId:            convertSpanID(s.spanID),
		ParentSpanId:      convertParentSpanID(s.parentID),
		Name:              s.resource,
		Kind:              convertSpanKind(getSpanKind(s)),
		StartTimeUnixNano: uint64(s.start),
		EndTimeUnixNano:   uint64(s.start + s.duration),
		Attributes:        convertSpanAttributes(s, defaultServiceName, otelSemantics, resourceAttrs),
		Events:            convertEvents(s),
		Links:             convertSpanLinks(s.spanLinks),
		Status:            convertSpanStatus(s),
		TraceState:        convertTraceState(s.context, p),
	}
	// Mirror the W3C sampled trace-flag we set on wire injection: kept spans
	// carry the sampled bit. Priority < AutoKeep already returned nil above.
	if ok && p >= ext.PriorityAutoKeep {
		span.Flags = otlpTraceFlagSampled
	}
	return span
}

// +checklocksignore — Post-finish: reads finished span fields during payload encoding.
func convertSpanStatus(s *Span) *otlptrace.Status {
	message, _ := s.meta.Get(ext.ErrorMsg)
	status := &otlptrace.Status{
		Code:    otlptrace.Status_STATUS_CODE_UNSET,
		Message: message,
	}
	if s.error == 1 {
		status.Code = otlptrace.Status_STATUS_CODE_ERROR
	}
	return status
}

func convertSpanLinks(links []SpanLink) []*otlptrace.Span_Link {
	if len(links) == 0 {
		return nil
	}
	otlpLinks := make([]*otlptrace.Span_Link, 0, len(links))
	for _, link := range links {
		otlpLinks = append(otlpLinks, &otlptrace.Span_Link{
			TraceId:    convertTraceID(link.TraceIDHigh, link.TraceID),
			SpanId:     convertSpanID(link.SpanID),
			Attributes: convertMapToOTLPAttributesString(link.Attributes),
			TraceState: link.Tracestate,
			Flags:      link.Flags,
		})
	}
	return otlpLinks
}

// +checklocksignore — Post-finish: reads finished span fields during payload encoding.
func convertEvents(s *Span) []*otlptrace.Span_Event {
	if len(s.spanEvents) == 0 {
		return nil
	}
	events := make([]*otlptrace.Span_Event, 0, len(s.spanEvents))
	for _, event := range s.spanEvents {
		events = append(events, &otlptrace.Span_Event{
			Name:         event.Name,
			TimeUnixNano: uint64(event.TimeUnixNano),
			Attributes:   convertEventAttributes(event.Attributes),
		})
	}
	return events
}

func convertTraceID(high, low uint64) []byte {
	b := make([]byte, 16)
	binary.BigEndian.PutUint64(b[:8], high)
	binary.BigEndian.PutUint64(b[8:], low)
	return b
}

func convertSpanID(spanID uint64) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint64(b, spanID)
	return b
}

func convertParentSpanID(parentID uint64) []byte {
	if parentID == 0 {
		return nil
	}
	return convertSpanID(parentID)
}

func convertSpanKind(spanKind string) otlptrace.Span_SpanKind {
	switch spanKind {
	case ext.SpanKindInternal:
		return otlptrace.Span_SPAN_KIND_INTERNAL
	case ext.SpanKindServer:
		return otlptrace.Span_SPAN_KIND_SERVER
	case ext.SpanKindClient:
		return otlptrace.Span_SPAN_KIND_CLIENT
	case ext.SpanKindProducer:
		return otlptrace.Span_SPAN_KIND_PRODUCER
	case ext.SpanKindConsumer:
		return otlptrace.Span_SPAN_KIND_CONSUMER
	default:
		return otlptrace.Span_SPAN_KIND_UNSPECIFIED
	}
}

// +checklocksignore — Post-finish: reads finished span fields during payload encoding.
func getSpanKind(s *Span) string { v, _ := s.meta.Get(ext.SpanKind); return v }

// -----------------------------------------------------------------------------
// Attribute conversion (DD → OTLP KeyValue / AnyValue)
// -----------------------------------------------------------------------------

// addAttribute appends a key-value pair to attrs and returns true if there is
// still room for more attributes.
func addAttribute(attrs *[]*otlpcommon.KeyValue, key string, val *otlpcommon.AnyValue) bool {
	if val != nil {
		*attrs = append(*attrs, &otlpcommon.KeyValue{Key: key, Value: val})
	}
	return len(*attrs) < maxAttributesCount
}

// otelIntMetricKeys are attributes the OTel semantic conventions define as integers.
// Datadog stores numeric tags as float64, so these are re-encoded as OTLP intValue
// rather than doubleValue to conform to the data model.
var otelIntMetricKeys = map[string]struct{}{
	ext.HTTPResponseStatusCode: {},
	ext.HTTPResponseBodySize:   {},
	ext.HTTPRequestBodySize:    {},
	ext.ServerPort:             {},
	ext.NetworkPeerPort:        {},
	ext.NetworkDestinationPort: {},
	ext.ClientPort:             {},
}

// ddOnlyAttributeKeys are Datadog-specific span tags omitted under OTelSemanticsEnabled;
// they have no OTel equivalent. span.kind is already carried by the OTLP SpanKind field.
// error.type is intentionally excluded: it is a stable OTel span attribute that
// instrumentation sets directly (e.g. otelhttp on failed requests), independent of
// RecordError's "exception" event (exception.type/message/stacktrace). #4889 originally
// suppressed it on the assumption it lived on the exception event instead; it doesn't,
// so it passes through here.
var ddOnlyAttributeKeys = map[string]struct{}{
	ext.ErrorMsg:           {},
	ext.ErrorStack:         {},
	ext.ErrorHandlingStack: {},
	ext.SpanKind:           {},
}

// prioritySpanAttributes are security attributes that should not be evicted by
// other span tags (including other _dd.* keys) when a span exceeds the
// 128-attribute OTLP cap.
var prioritySpanAttributes = [...]string{
	"_dd.appsec.json",
	"_dd.iast.json",
	"_dd.stack",
}

// prioritySpanMetrics are critical tracer metrics that should not be evicted by
// other _dd.* tags (such as inbound _dd.p.* tracestate keys) when a span exceeds
// the 128-attribute OTLP cap.
var prioritySpanMetrics = [...]string{
	keySamplingPriority,
	sampleRateMetricKey,
	"_dd.appsec.enabled",
}

// isDatadogIngestionKey reports whether Datadog ingestion depends on the tag.
// The attribute limit drops user tags before these keys.
func isDatadogIngestionKey(key string) bool {
	if len(key) == 0 {
		return false
	}
	switch key[0] {
	case '_':
		return strings.HasPrefix(key, "_dd.") ||
			key == keySamplingPriority ||
			key == sampleRateMetricKey
	case 'a':
		return key == "appsec.event" ||
			key == "appsec.blocked" ||
			strings.HasPrefix(key, "appsec.events.")
	default:
		return false
	}
}

type spanAttrEncoder struct {
	s                         *Span
	otelSemantics             bool
	resourceAttrs             map[string]string
	attrs                     []*otlpcommon.KeyValue
	encodedMetaStruct         map[string]bool
	emittedPriority           [len(prioritySpanAttributes)]bool
	hasEmittedPriority        bool
	emittedPriorityMetrics    [len(prioritySpanMetrics)]bool
	hasEmittedPriorityMetrics bool
}

func (e *spanAttrEncoder) encodeMetaStruct(key string, structured any) *otlpcommon.AnyValue {
	av := otlpMetaStructValue(key, structured)
	if e.encodedMetaStruct == nil {
		e.encodedMetaStruct = make(map[string]bool)
	}
	e.encodedMetaStruct[key] = av != nil
	return av
}

// add emits key/value, preferring any structured meta_struct form in the
// ordinary attribute's slot instead of spending an extra slot.
// +checklocksignore — Post-finish: reads finished span fields during payload encoding.
func (e *spanAttrEncoder) add(key string, value *otlpcommon.AnyValue) bool {
	if e.hasEmittedPriority {
		for i, pk := range prioritySpanAttributes {
			if e.emittedPriority[i] && key == pk {
				return true
			}
		}
	}
	if structured, ok := e.s.metaStruct[key]; ok {
		if encoded, attempted := e.encodedMetaStruct[key]; attempted {
			if encoded {
				return true // already emitted under this key
			}
		} else if av := e.encodeMetaStruct(key, structured); av != nil {
			value = av
		}
	}
	return addAttribute(&e.attrs, key, value)
}

func (e *spanAttrEncoder) isEmittedPriorityMetric(key string) bool {
	if !e.hasEmittedPriorityMetrics {
		return false
	}
	for i, pk := range prioritySpanMetrics {
		if e.emittedPriorityMetrics[i] && key == pk {
			return true
		}
	}
	return false
}

// +checklocksignore — Post-finish: reads finished span fields during payload encoding.
func (e *spanAttrEncoder) emitPass(limited, datadogPass bool) bool {
	for key, value := range e.s.meta.All() {
		if limited && isDatadogIngestionKey(key) != datadogPass {
			continue
		}
		if v, ok := e.resourceAttrs[key]; ok && v == value {
			continue // already carried by the resource
		}
		if e.otelSemantics {
			if _, skip := ddOnlyAttributeKeys[key]; skip {
				continue
			}
		}
		av := otlpStringValue(value)
		if e.otelSemantics {
			if _, isInt := otelIntMetricKeys[key]; isInt {
				if parsed, err := strconv.ParseInt(value, 10, 64); err == nil {
					av = otlpIntValue(parsed)
				}
			}
		}
		if !e.add(key, av) {
			return false
		}
	}
	for key, value := range e.s.metrics {
		if limited && isDatadogIngestionKey(key) != datadogPass {
			continue
		}
		if e.isEmittedPriorityMetric(key) {
			continue
		}
		if e.otelSemantics {
			if _, skip := ddOnlyAttributeKeys[key]; skip {
				continue
			}
			if _, exists := e.s.meta.Get(key); exists {
				continue
			}
		}
		var av *otlpcommon.AnyValue
		if _, isInt := otelIntMetricKeys[key]; isInt {
			av = otlpIntValue(int64(value))
		} else {
			av = otlpDoubleValue(value)
		}
		if !e.add(key, av) {
			return false
		}
	}
	// Non-priority structured metadata uses whatever space remains in this pass.
	for key, value := range e.s.metaStruct {
		if limited && isDatadogIngestionKey(key) != datadogPass {
			continue
		}
		if _, attempted := e.encodedMetaStruct[key]; attempted {
			continue
		}
		if av := otlpMetaStructValue(key, value); av != nil && !addAttribute(&e.attrs, key, av) {
			return false
		}
	}
	return true
}

// +checklocksignore — Post-finish: reads finished span fields during payload encoding.
func convertSpanAttributes(s *Span, defaultServiceName string, otelSemantics bool, resourceAttrs map[string]string) []*otlpcommon.KeyValue {
	// Upper bound on emitted attributes (+3 for operation.name, resource.name, span.type).
	// limited relies on maxAttrs never undercounting emitted attributes.
	maxAttrs := s.meta.Count() + len(s.metrics) + len(s.metaStruct) + 3
	if s.service != defaultServiceName {
		maxAttrs++
	}
	e := spanAttrEncoder{
		s:             s,
		otelSemantics: otelSemantics,
		resourceAttrs: resourceAttrs,
		attrs:         make([]*otlpcommon.KeyValue, 0, min(maxAttrs, maxAttributesCount)),
	}

	if !otelSemantics {
		if !addAttribute(&e.attrs, "operation.name", otlpStringValue(s.name)) {
			return e.attrs
		}
		if !addAttribute(&e.attrs, "resource.name", otlpStringValue(s.resource)) {
			return e.attrs
		}
		if !addAttribute(&e.attrs, "span.type", otlpStringValue(s.spanType)) {
			return e.attrs
		}
	}
	if s.service != defaultServiceName {
		if !addAttribute(&e.attrs, "service.name", otlpStringValue(s.service)) {
			return e.attrs
		}
	}

	for i, key := range prioritySpanAttributes {
		if structured, ok := s.metaStruct[key]; ok {
			if av := e.encodeMetaStruct(key, structured); av != nil {
				e.emittedPriority[i] = true
				e.hasEmittedPriority = true
				if !addAttribute(&e.attrs, key, av) {
					return e.attrs
				}
				continue
			}
		}
		value, ok := s.meta.Get(key)
		if !ok {
			continue
		}
		if v, ok := resourceAttrs[key]; ok && v == value {
			continue // already carried by the resource
		}
		e.emittedPriority[i] = true
		e.hasEmittedPriority = true
		if !addAttribute(&e.attrs, key, otlpStringValue(value)) {
			return e.attrs
		}
	}

	// When the span may exceed the limit, emit critical tracer metrics and
	// Datadog ingestion keys first so that the limit drops user tags instead.
	// Otherwise one pass is enough.
	limited := maxAttrs > maxAttributesCount
	if limited {
		for i, key := range prioritySpanMetrics {
			value, ok := s.metrics[key]
			if !ok {
				continue
			}
			if otelSemantics {
				if _, exists := s.meta.Get(key); exists {
					continue
				}
			}
			e.emittedPriorityMetrics[i] = true
			e.hasEmittedPriorityMetrics = true
			if !e.add(key, otlpDoubleValue(value)) {
				return e.attrs
			}
		}
		if !e.emitPass(true, true) {
			return e.attrs
		}
	}
	e.emitPass(limited, false)
	return e.attrs
}

// otlpMetaStructValue encodes a single meta_struct entry to OTLP bytesValue,
// logging a warning and returning nil if encoding fails.
func otlpMetaStructValue(key string, value any) *otlpcommon.AnyValue {
	// Carry the same per-entry MessagePack bytes as the native span encoder.
	data, err := marshalMetaStructValue(value)
	if err != nil {
		log.Warn("failed to serialize meta_struct value for key %s: %s", key, err.Error()) //errtrack:ignore per-span payload encoding; report only an aggregate at a non-hot boundary
		return nil
	}
	return otlpBytesValue(data)
}

// marshalMetaStructValue encodes a single meta_struct value using MessagePack,
// normalizing top-level typed-nil pointers to MessagePack nil and recovering
// panics (such as nested typed-nil Marshaler/Extension pointers inside maps or
// slices) per entry so a malformed value cannot crash OTLP export.
func marshalMetaStructValue(value any) (data []byte, err error) {
	if rv := reflect.ValueOf(value); rv.Kind() == reflect.Pointer && rv.IsNil() {
		return msgp.AppendNil(nil), nil
	}
	defer func() {
		if r := recover(); r != nil {
			data = nil
			err = fmt.Errorf("panic marshaling meta_struct value: %v", r)
		}
	}()
	return msgp.AppendIntf(nil, value)
}

func convertMapToOTLPAttributesString(ddAttributes map[string]string) []*otlpcommon.KeyValue {
	out := make([]*otlpcommon.KeyValue, 0, len(ddAttributes))
	for key, value := range ddAttributes {
		out = append(out, otlpKeyValue(key, otlpStringValue(value)))
	}
	return out
}

func convertEventAttributes(ddAttributes map[string]*spanEventAttribute) []*otlpcommon.KeyValue {
	out := make([]*otlpcommon.KeyValue, 0, len(ddAttributes))
	for key, value := range ddAttributes {
		switch value.Type {
		case spanEventAttributeTypeString:
			out = append(out, otlpKeyValue(key, otlpStringValue(value.StringValue)))
		case spanEventAttributeTypeBool:
			out = append(out, otlpKeyValue(key, otlpBoolValue(value.BoolValue)))
		case spanEventAttributeTypeDouble:
			out = append(out, otlpKeyValue(key, otlpDoubleValue(value.DoubleValue)))
		case spanEventAttributeTypeInt:
			out = append(out, otlpKeyValue(key, otlpIntValue(value.IntValue)))
		case spanEventAttributeTypeArray:
			if kv := otlpKeyValue(key, otlpArrayValue(value.ArrayValue)); kv != nil {
				out = append(out, kv)
			}
		}
	}
	return out
}

// convertTraceState builds the OTLP span's trace_state. It reuses
// composeTracestate so the exported value is identical to what wire injection
// would produce: a regenerated dd= member from the live context, the
// DD-managed ot= member (rv/th) when probability sampling applies, followed by
// any inbound third-party vendors. priority is the span's sampling priority.
func convertTraceState(ctx *SpanContext, priority int) string {
	if ctx.trace == nil {
		return ""
	}
	return composeTracestate(ctx, priority, ctx.trace.propagatingTag(tracestateHeader))
}

// --- AnyValue helpers ---

func otlpKeyValue(key string, value *otlpcommon.AnyValue) *otlpcommon.KeyValue {
	if value == nil {
		return nil
	}
	return &otlpcommon.KeyValue{Key: strings.ToValidUTF8(key, "\uFFFD"), Value: value}
}

func otlpStringValue(s string) *otlpcommon.AnyValue {
	return &otlpcommon.AnyValue{Value: &otlpcommon.AnyValue_StringValue{StringValue: strings.ToValidUTF8(s, "\uFFFD")}}
}

func otlpDoubleValue(d float64) *otlpcommon.AnyValue {
	return &otlpcommon.AnyValue{Value: &otlpcommon.AnyValue_DoubleValue{DoubleValue: d}}
}

func otlpBoolValue(b bool) *otlpcommon.AnyValue {
	return &otlpcommon.AnyValue{Value: &otlpcommon.AnyValue_BoolValue{BoolValue: b}}
}

func otlpIntValue(i int64) *otlpcommon.AnyValue {
	return &otlpcommon.AnyValue{Value: &otlpcommon.AnyValue_IntValue{IntValue: i}}
}

func otlpBytesValue(b []byte) *otlpcommon.AnyValue {
	return &otlpcommon.AnyValue{Value: &otlpcommon.AnyValue_BytesValue{BytesValue: b}}
}

func otlpArrayValue(arr *spanEventArrayAttribute) *otlpcommon.AnyValue {
	if arr == nil {
		return nil
	}
	values := make([]*otlpcommon.AnyValue, 0, len(arr.Values))
	for _, v := range arr.Values {
		if av := spanEventArrayAttributeValueToAnyValue(v); av != nil {
			values = append(values, av)
		}
	}
	return &otlpcommon.AnyValue{Value: &otlpcommon.AnyValue_ArrayValue{ArrayValue: &otlpcommon.ArrayValue{Values: values}}}
}

func spanEventArrayAttributeValueToAnyValue(v *spanEventArrayAttributeValue) *otlpcommon.AnyValue {
	if v == nil {
		return nil
	}
	switch v.Type {
	case spanEventArrayAttributeValueTypeString:
		return otlpStringValue(v.StringValue)
	case spanEventArrayAttributeValueTypeBool:
		return otlpBoolValue(v.BoolValue)
	case spanEventArrayAttributeValueTypeInt:
		return otlpIntValue(v.IntValue)
	case spanEventArrayAttributeValueTypeDouble:
		return otlpDoubleValue(v.DoubleValue)
	default:
		return nil
	}
}
