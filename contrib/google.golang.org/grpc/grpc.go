// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

// Package grpc provides functions to trace the google.golang.org/grpc package v1.2.
package grpc // import "github.com/DataDog/dd-trace-go/contrib/google.golang.org/grpc/v2"

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/DataDog/dd-trace-go/contrib/google.golang.org/grpc/v2/internal/grpcutil"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/runtime/protoimpl"
)

const componentName = "google.golang.org/grpc"

var instr *instrumentation.Instrumentation

func init() {
	instr = instrumentation.Load(instrumentation.PackageGRPC)
}

// cache a constant option: saves one allocation per call
var spanTypeRPC = tracer.SpanType(ext.AppTypeRPC)

type fullMethodNameKey struct{}

func (cfg *config) startSpanOptions(opts ...tracer.StartSpanOption) []tracer.StartSpanOption {
	if len(cfg.tags) == 0 && len(cfg.spanOpts) == 0 {
		return opts
	}

	ret := make([]tracer.StartSpanOption, 0, 1+len(cfg.tags)+len(opts))
	for _, opt := range opts {
		ret = append(ret, opt)
	}
	for _, opt := range cfg.spanOpts {
		ret = append(ret, opt)
	}
	for key, tag := range cfg.tags {
		ret = append(ret, tracer.Tag(key, tag))
	}
	return ret
}

func startSpanFromContext(
	ctx context.Context, method, operation string, serviceName string, serviceSource string, opts ...tracer.StartSpanOption,
) (*tracer.Span, context.Context) {
	return startSpanWithResource(ctx, method, method, operation, serviceName, serviceSource, opts...)
}

// startSpanWithResource is startSpanFromContext with a resource name that may
// differ from method. The resource must be set at span start: the tracer reads
// it then for profiler endpoint labels and counts.
func startSpanWithResource(
	ctx context.Context, method, resource, operation string, serviceName string, serviceSource string, opts ...tracer.StartSpanOption,
) (*tracer.Span, context.Context) {
	methodElements := strings.SplitN(strings.TrimPrefix(method, "/"), "/", 2)
	opts = append(opts,
		instrumentation.ServiceNameWithSource(serviceName, serviceSource),
		tracer.ResourceName(resource),
		tracer.Tag(tagMethodName, method),
		spanTypeRPC,
		tracer.Tag(ext.RPCSystem, ext.RPCSystemGRPC),
		tracer.Tag(ext.GRPCFullMethod, method),
		tracer.Tag(ext.RPCService, methodElements[0]),
	)
	md, _ := metadata.FromIncomingContext(ctx) // nil is ok
	if sctx, err := tracer.Extract(grpcutil.MDCarrier(md)); err == nil {
		// If there are span links as a result of context extraction, add them as a StartSpanOption
		if sctx != nil && sctx.SpanLinks() != nil {
			opts = append(opts, tracer.WithSpanLinks(sctx.SpanLinks()))
		}
		opts = append(opts, tracer.ChildOf(sctx))
	}
	return tracer.StartSpanFromContext(ctx, operation, opts...)
}

// Match Span.SetTag's single pointer dereference, including a nil *bool.
func manualSamplingEnabled(tag any) bool {
	if v, ok := tag.(*bool); ok {
		return v != nil && *v
	}
	return tag == true
}

// Span.SetTag dereferences one pointer and treats only the numeric
// AppSec sampler ID as a non-boolean manual keep.
func appSecKeep(tag any) bool {
	const appSecSampler = 5
	// Match the built-in metric types accepted by the tracer. In
	// particular, uintptr and user-defined numeric types are not metrics.
	switch tag.(type) {
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64,
		*int, *int8, *int16, *int32, *int64, *uint, *uint8, *uint16, *uint32, *uint64, *float32, *float64:
		v := reflect.Indirect(reflect.ValueOf(tag))
		return v.IsValid() && v.Convert(reflect.TypeFor[float64]()).Float() == appSecSampler
	default:
		return false
	}
}

// A snapshot for comparing propagation fields must not lock rule sampling.
type stagedCarrier struct {
	grpcutil.MDCarrier
	traceHeader string
}

func (stagedCarrier) DatadogStagedHeaders() {}

// Replay the original priority with the current propagator inputs.
type samplingSnapshot struct {
	stagedCarrier
	previous            *int
	items               map[string]string
	traceID             string
	spanID              string
	pending             string
	traceWrite          func() (string, uint64)
	priorityWrite       func() (string, bool)
	delegatedPriorities map[string]bool
	fieldPair           map[string]int
	delegated           []traceFieldWrite
	pairs               []idPair
	updated             *selectorReplay
}

type traceFieldWrite struct {
	key, configured string
	sequence        uint64
}
type idPair struct{ trace, parent string }

// A root span and its trace can have equal IDs, so two copies of the
// same ID can look like a trace/parent pair. Distinct values rule this out.
func (p idPair) isCopy() bool {
	id, parent := strings.ToLower(p.trace), strings.ToLower(p.parent)
	return strings.TrimSuffix(id, "-id")+"-copy" == parent || strings.TrimSuffix(parent, "-id")+"-copy" == id
}

// Pairs with the same evidence can share a sampling replay, regardless
// of the number of aliases emitted by a propagator.
type pairEvidence struct {
	correlation, parentCorrelation, requestParent, changedParent bool
	independent                                                  bool
	corroborating                                                bool
	scopedRequest                                                bool
	diagnostic                                                   bool
	explicitParent                                               bool
	reservePrimary                                               bool
}

func (c *samplingSnapshot) ObserveDatadogTraceWrites(header func() (string, uint64)) {
	c.traceWrite = header
}

func (c *samplingSnapshot) ObserveDatadogPriorityWrites(writing func() (string, bool)) {
	c.priorityWrite = writing
}

func correlationID(key string) bool {
	name := strings.TrimPrefix(strings.ToLower(key), "x-")
	return name == "request-id" || name == "correlation-id"
}

func (p idPair) explicitParent() bool {
	parent := strings.TrimPrefix(strings.ToLower(p.parent), "x-")
	return strings.HasSuffix(strings.TrimSuffix(parent, "-id"), "-parent")
}

func (p idPair) requestParent() bool {
	parent, ok := strings.CutPrefix(strings.TrimPrefix(strings.ToLower(p.parent), "x-"), "parent-")
	return ok && correlationID(parent)
}

// Track each delegated writer separately. A root span has equal trace
// and span IDs, so matching their values cannot identify parent mirrors.
func (c *samplingSnapshot) Set(key, value string) {
	// Record which ID pair preceded each field. This is only negative
	// evidence for unscoped decisions: a diagnostic mirror must not
	// borrow the transport field of a preceding independent pair.
	if n := len(c.pairs); n != 0 {
		if c.fieldPair == nil {
			c.fieldPair = make(map[string]int)
		}
		c.fieldPair[strings.ToLower(key)] = n - 1
	}
	// The last write wins, including when an adapter reuses a key.
	if c.priorityWrite != nil {
		_, writing := c.priorityWrite()
		wire := strings.ToLower(key)
		if writing {
			if c.delegatedPriorities == nil {
				c.delegatedPriorities = make(map[string]bool)
			}
			c.delegatedPriorities[wire] = true
		} else {
			delete(c.delegatedPriorities, wire)
		}
	}
	if c.traceWrite != nil && value == c.traceID {
		if configured, sequence := c.traceWrite(); configured != "" {
			c.delegated = append(c.delegated, traceFieldWrite{key, configured, sequence})
			c.pending = ""
			c.MDCarrier.Set(key, value)
			return
		}
	}
	// A composed writer can emit several independent pairs. Defer
	// selection until we know which headers survived middleware.
	switch {
	case c.pending != "" && value == c.spanID:
		c.pairs = append(c.pairs, idPair{trace: c.pending, parent: key})
		c.pending = ""
	case value == c.traceID && !strings.EqualFold(key, tracer.DefaultParentIDHeader) &&
		!strings.EqualFold(key, tracer.DefaultTraceIDHeader):
		c.pending = key
	default:
		c.pending = ""
	}
	c.MDCarrier.Set(key, value)
}

func (c *samplingSnapshot) SetDatadogTraceID(key, value string) {
	c.Set(key, value)
}

func (c *samplingSnapshot) SetDatadogSamplingConfig(traceHeader, _ string, _ int) {
	c.traceHeader = traceHeader
}

func (c *samplingSnapshot) DatadogSamplingHeaders() (*int, map[string]string) {
	return c.previous, c.items
}

func (c *stagedCarrier) SetDatadogTraceID(key, value string) {
	c.traceHeader = key
	c.Set(key, value)
}

// Hold only the Datadog decision constant in a control replay. Comparing
// final wire values also identifies priorities renamed after buffering.
type decisionReplay struct {
	*samplingSnapshot
	priority int
}

func (r decisionReplay) DatadogPriorityProbe(string, int) int {
	return r.priority
}

// Share one opposite-decision replay across all inferred ID pairs.
func (c *samplingSnapshot) decisionProbe(span *tracer.Span) (*samplingSnapshot, int) {
	priority, _ := span.Context().SamplingPriority()
	if c.previous != nil {
		priority = *c.previous
	}
	probe := ext.PriorityUserKeep
	if priority > 0 {
		probe = ext.PriorityUserReject
	}
	fields := metadata.MD{}
	replay := &samplingSnapshot{
		stagedCarrier: stagedCarrier{MDCarrier: grpcutil.MDCarrier(fields)},
		traceID:       c.traceID,
		spanID:        c.spanID,
		previous:      &probe,
		items:         c.items,
	}
	if err := tracer.Inject(span.Context(), replay); err != nil {
		return nil, priority
	}
	if c.traceHeader != "" {
		control := metadata.MD{}
		fixed := &samplingSnapshot{
			stagedCarrier: stagedCarrier{MDCarrier: grpcutil.MDCarrier(control)},
			previous:      &probe,
			items:         c.items,
		}
		if err := tracer.Inject(span.Context(), &decisionReplay{fixed, priority}); err != nil {
			return nil, priority
		}
		// A buffered writer may only emit the priority on keep. Compare
		// the last write, distinguishing an absent field from an empty one.
		last := func(values []string) []string {
			if len(values) == 0 {
				return nil
			}
			return values[len(values)-1:]
		}
		before := metadata.MD(c.MDCarrier)
		classify := func(key string) {
			old := last(before[key])
			if slices.Equal(old, last(control[key])) && !slices.Equal(old, last(fields[key])) {
				if replay.delegatedPriorities == nil {
					replay.delegatedPriorities = make(map[string]bool)
				}
				replay.delegatedPriorities[key] = true
			}
		}
		for key := range before {
			classify(key)
		}
		for key := range fields {
			if _, seen := before[key]; !seen {
				classify(key)
			}
		}
	}
	return replay, priority
}

func (p idPair) namespace() (string, bool) {
	return strings.CutSuffix(strings.TrimPrefix(strings.ToLower(p.trace), "x-"), "-id")
}

// When two ID pairs differ only by x-, keep the field with the exact
// writer even if middleware removed that writer's IDs.
func (p idPair) exactAliasOf(other idPair, key string) bool {
	prefix, ok := p.namespace()
	alias, _ := other.namespace()
	return ok && prefix == alias && !strings.EqualFold(p.trace, other.trace) &&
		strings.HasPrefix(key, strings.TrimSuffix(strings.ToLower(p.trace), "-id")+"-")
}

// Match a decision to its ID namespace only when it actually follows
// the sampling probe. A static header with a matching name is not evidence.
func (c *samplingSnapshot) claimDecision(index int, replay *samplingSnapshot, priority int, out metadata.MD, claimed map[string]bool) (found, scoped bool) {
	pair := c.pairs[index]
	prefix, ok := pair.namespace()
	if !ok || replay == nil {
		return false, false
	}
	var buffered []string
	var conflicting bool
	for _, suffix := range []string{"-priority", "-sampling-priority", "-sampled"} {
		for _, key := range []string{prefix + suffix, "x-" + prefix + suffix} {
			// A logging pair cannot claim a delegated priority just
			// because the adapter gave it a matching name.
			if (correlationID(pair.trace) || pair.diagnostic()) && (c.delegatedPriorities[key] || replay.delegatedPriorities[key]) {
				continue
			}
			before, after := metadata.MD(c.MDCarrier)[key], metadata.MD(replay.MDCarrier)[key]
			if len(before) == 0 || len(after) == 0 {
				continue
			}
			old, next := before[len(before)-1], after[len(after)-1]
			numeric := old == strconv.Itoa(priority) && next == strconv.Itoa(*replay.previous)
			if correlationID(pair.trace) {
				source, _ := c.fieldSource(key, replay)
				parents := out.Get(pair.parent)
				explicit := pair.requestParent() && len(parents) != 0
				replacedParent := len(parents) > 0 && parents[len(parents)-1] != c.spanID
				if source.exactAliasOf(pair, key) && len(out.Get(source.trace)) == 0 {
					continue
				}
				namespace, _ := source.namespace()
				own := source == pair || (namespace == prefix && strings.EqualFold(source.parent, pair.parent) && len(out.Get(source.trace)) == 0)
				// A different correlation pair may precede a priority-first
				// writer. A lone logging ID edit cannot establish that link.
				if correlationID(source.trace) && !own && !(explicit && replacedParent) {
					continue
				}
				decision := out[key]
				if !numeric || (len(decision) == 0 && !pair.requestParent() && !replacedParent) {
					continue
				}
				// A stripped alias is not a second surviving writer. A
				// change from manual to automatic reject is not a conflict.
				if source == pair && len(decision) > 0 {
					value, err := strconv.Atoi(decision[len(decision)-1])
					conflicting = conflicting || (err == nil && (value > 0) != (priority > 0))
				}
				// A logging pair with a generic span ID can interrupt a
				// buffered request write even when both logging IDs change.
				// An explicit parent or edited decision identifies a producer.
				if !own && source.trace != "" && !source.diagnostic() {
					ids, request := out.Get(source.trace), out.Get(pair.trace)
					if len(ids) != 0 && ids[len(ids)-1] != c.traceID && len(request) != 0 && request[len(request)-1] == c.traceID {
						if c.fieldPair[key] < index || (source.explicitParent() && len(out.Get(source.parent)) > 0) ||
							(len(decision) > 0 && decision[len(decision)-1] != old) {
							continue
						}
						buffered = append(buffered, key)
						scoped = scoped || explicit
						continue
					}
				}
				scoped = scoped || explicit || own
			}
			if numeric || (old == strconv.FormatBool(priority > 0) && next == strconv.FormatBool(*replay.previous > 0)) {
				claimed[key] = true
				found = true
			}
		}
	}
	// A conflicting request decision leaves even a stripped priority
	// with the changed producer; refreshing it would reinsert the field.
	if !conflicting {
		for _, key := range buffered {
			claimed[key] = true
			found = true
		}
	}
	return found, scoped
}

// A keep-only field may have no original write. Its position then belongs
// to the replay, whose ID pairs need not have the same indexes.
func (c *samplingSnapshot) fieldSource(key string, replay *samplingSnapshot) (idPair, bool) {
	if len(metadata.MD(c.MDCarrier)[key]) == 0 {
		c = replay
	}
	i, ok := c.fieldPair[key]
	if !ok {
		return idPair{}, false
	}
	return c.pairs[i], true
}

// An adapter may buffer a conditional marker past another pair. Start
// with write order for opaque names, then prefer exact ID namespaces.
func (c *samplingSnapshot) conditionalSources(replay *samplingSnapshot, survives func(idPair) bool) map[string]idPair {
	if replay == nil {
		return nil
	}
	var sources map[string]idPair
	suffixes := []string{"-priority", "-sampling-priority", "-sampled", "-mode", "-keep"}
	for key := range replay.delegatedPriorities {
		// W3C state belongs to traceparent, even when an adapter only
		// emits it on keep after writing an unrelated pair of audit IDs.
		if key == "tracestate" {
			continue
		}
		original := len(metadata.MD(c.MDCarrier)[key]) > 0
		probed := len(metadata.MD(replay.MDCarrier)[key]) > 0
		if original == probed {
			continue
		}
		// Keep-only markers are decisions, unlike diagnostic notes.
		if diagnosticField(key) && !slices.ContainsFunc(suffixes, func(suffix string) bool {
			return strings.HasSuffix(key, suffix) && (suffix != "-keep" || probed == (*replay.previous > 0))
		}) {
			continue
		}
		if sources == nil {
			sources = make(map[string]idPair)
		}
		sources[key], _ = c.fieldSource(key, replay)
	}
	if len(sources) == 0 {
		return nil
	}
	// Only a unique namespace can override write order. In particular,
	// audit-id and x-audit-id are distinct pairs with the same prefix.
	owners := make(map[string]idPair)
	for _, pair := range c.pairs {
		prefix, ok := pair.namespace()
		if !ok || !survives(pair) {
			continue
		}
		if prev, seen := owners[prefix]; seen && prev != pair {
			owners[prefix] = idPair{}
		} else {
			owners[prefix] = pair
		}
	}
	for prefix, pair := range owners {
		if pair.trace == "" {
			continue
		}
		for _, suffix := range suffixes {
			for _, key := range []string{prefix + suffix, "x-" + prefix + suffix} {
				if source, conditional := sources[key]; conditional && !source.exactAliasOf(pair, key) {
					sources[key] = pair
				}
			}
		}
	}
	return sources
}

// A mode and a flag may be aliases in a buffered batch. Matching
// sampling values alone do not tie fields from different pairs together.
func (c *samplingSnapshot) modeAlias(key, mode string, priority int, boolean bool) bool {
	i, wroteFlag := c.fieldPair[key]
	j, wroteMode := c.fieldPair[mode]
	if wroteFlag != wroteMode || (wroteFlag && c.pairs[i] != c.pairs[j]) {
		return false
	}
	md := metadata.MD(c.MDCarrier)
	number := md[mode]
	return len(number) > 0 && number[len(number)-1] == strconv.Itoa(priority) && matchingMode(md, key, mode, boolean)
}

// Middleware may edit a flag independently even when the two probes agree.
// Compare the final values, since Kratos replaces earlier writes.
func matchingMode(md metadata.MD, key, mode string, boolean bool) bool {
	flag, number := md[key], md[mode]
	if len(flag) == 0 || len(number) == 0 {
		return false
	}
	want := number[len(number)-1]
	if boolean {
		priority, err := strconv.Atoi(want)
		if err != nil {
			return false
		}
		enabled, err := strconv.ParseBool(strings.ToLower(flag[len(flag)-1]))
		return err == nil && enabled == (priority > 0)
	}
	return flag[len(flag)-1] == want
}

// With W3C or B3, a decimal ID pair alone may just be correlation IDs.
// Fall back to unscoped sampling evidence for opaque formats.
func (c *samplingSnapshot) customDecision(span *tracer.Span, out metadata.MD, pair pairEvidence, replay *samplingSnapshot, priority int, claimed map[string]bool) bool {
	if replay == nil {
		return false
	}
	probe, fields := *replay.previous, metadata.MD(replay.MDCarrier)
	// Decide from explicit fields first. A rejected baggage probe
	// must not mask a priority found later in the metadata map.
	before := metadata.MD(c.MDCarrier)
	items := indexBaggage(c.items)
	candidates := make(baggageValues)
	var keys []string
	// A stable primary pair can emit several aliases before the audit
	// IDs. After buffering, independent fields can also arrive together
	// after the audit IDs. Reserve one ambiguous field, not that whole batch.
	var reserved string
	var haveReservation bool
	available := func(key string) bool {
		if !pair.reservePrimary {
			return true
		}
		if base, copyKey := strings.CutSuffix(key, "-copy"); copyKey && (len(before[base]) != 0 || len(fields[base]) != 0) {
			key = base
		}
		stem, boolean := strings.CutSuffix(key, "-enabled")
		if !boolean {
			stem = strings.TrimSuffix(key, "-mode-flag")
		}
		if stem != key {
			mode := stem + "-mode"
			// A stripped flag cannot contradict the two probes.
			if (len(out[key]) == 0 || matchingMode(out, key, mode, boolean)) && c.modeAlias(key, mode, priority, boolean) && replay.modeAlias(key, mode, probe, boolean) {
				key = mode
			}
		}
		source, ok := c.fieldSource(key, replay)
		if !ok || !source.diagnostic() {
			// An audit priority may precede its own IDs. Require a
			// separate primary field before accepting it.
			if !diagnosticField(key) {
				key = ""
			}
		} else if pair.changedParent || diagnosticField(key) {
			return true
		}
		if !haveReservation {
			reserved, haveReservation = key, true
		}
		return reserved != key
	}
	for _, headers := range []metadata.MD{before, fields} {
		for key, values := range headers {
			switch key {
			case "traceparent", "tracestate", "b3", "x-b3-sampled", "x-datadog-tags", tracer.DefaultBaggageHeader:
				continue
			}
			if claimed[key] || len(values) == 0 {
				continue
			}
			priorityKey := key == "priority" || strings.HasSuffix(key, "-priority")
			source, followsPair := c.fieldSource(key, replay)
			// A forwarded priority alone cannot identify a logging
			// mirror. Replacing both IDs of a custom format is stronger
			// evidence, irrespective of the configured priority name.
			if c.delegatedPriorities[key] || replay.delegatedPriorities[key] {
				// A buffered, renamed decision following an independent
				// pair can be its own priority, not an orphaned header.
				buffered := followsPair && !c.delegatedPriorities[key] && key != tracer.DefaultPriorityHeader
				if pair.corroborating || !pair.independent || (priorityKey && !pair.changedParent && !buffered) {
					continue
				}
			}
			explicitParent := pair.explicitParent
			if followsPair {
				if pair.corroborating {
					// Only the source of this field can disambiguate a
					// suffix such as "-log" from a request logging copy.
					explicitParent = pair.scopedRequest && !correlationID(source.trace) && !source.diagnostic() && source.explicitParent() &&
						len(out.Get(source.trace)) != 0 && len(out.Get(source.parent)) != 0
				}
				switch {
				case pair.correlation && source.diagnostic() && !(pair.requestParent && pair.changedParent):
					continue
				case pair.corroborating && correlationID(source.trace) && diagnosticField(key):
					continue
				}
			}
			// An audit note does not establish a second trace, even if both
			// logging IDs changed. An independent transport field still can.
			if !pair.acceptsDiagnostic(key, priorityKey, len(claimed) != 0) {
				continue
			}
			// An explicit parent need not share its trace key prefix.
			if len(claimed) > 0 && (pair.corroborating || !pair.changedParent) && loggingCopy(key, !explicitParent) {
				continue
			}
			if len(before[key]) != 0 && len(fields[key]) != 0 {
				// A priority field is evidence even when stripped. A
				// diagnostic alongside a correlation ID needs corroboration
				// from the actual parent, not a later logging mirror.
				old, next := before[key][len(before[key])-1], fields[key][len(fields[key])-1]
				// Kratos only transmits the final write to each key.
				if old == next {
					continue
				}
				numeric := old == strconv.Itoa(priority) && next == strconv.Itoa(probe)
				boolean := old == strconv.FormatBool(priority > 0) && next == strconv.FormatBool(probe > 0)
				// A retained decision can be boolean or numeric. Only an
				// explicit priority is evidence after the field is stripped.
				// A parent request ID can accompany a real numeric priority
				// or just a boolean flag for logging.
				if pair.requestParent && priorityKey && numeric && len(out[key]) != 0 {
					return true
				}
				decision := priorityKey || len(out[key]) != 0
				sampled := (numeric || boolean) && (pair.changedParent || (!pair.parentCorrelation && decision))
				unscoped := !pair.correlation && (len(out[key]) != 0 || c.traceHeader != "")
				if (sampled || unscoped) && available(key) {
					return true
				}
				continue
			}
			if pair.correlation {
				continue
			}
			// Kratos uses the last write, even when the first was empty.
			if !items.selectValue(values[len(values)-1], candidates) {
				if available(key) {
					return true
				}
				continue
			}
			keys = append(keys, key)
		}
	}
	return c.probePayloads(span, replay, candidates, keys, func(key, original string, varied []string, _ bool) bool {
		return len(varied) > 0 && original == varied[len(varied)-1] && available(key)
	})
}

// A conditional marker can carry baggage rather than a sampling decision.
// Replay only matching payloads at the priority where they were present.
func (c *samplingSnapshot) conditionalDecision(span *tracer.Span, replay *samplingSnapshot, before, out metadata.MD, survives func(idPair) bool, changed func(string) bool) bool {
	var keys []string
	var items, candidates baggageValues
	var rewritten map[string]string
	for key, source := range c.conditionalSources(replay, survives) {
		if !source.diagnostic() || !survives(source) || !changed(source.trace) || !changed(source.parent) {
			continue
		}
		values := metadata.MD(c.MDCarrier)[key]
		if len(values) == 0 {
			values = metadata.MD(replay.MDCarrier)[key]
		}
		// A forwarded value may be transformed (e.g. uppercased or
		// prefixed). Check the actual adapter output, not raw equality.
		if wire := out[key]; len(wire) > 0 {
			if value := wire[len(wire)-1]; value != values[len(values)-1] {
				if rewritten == nil {
					rewritten = make(map[string]string)
				}
				rewritten[key] = value
				// A cleared label may instead be a presence-only marker.
				// Check both the staged copy and the forwarded adapter.
				if value != "" {
					continue
				}
			}
		}
		if items == nil {
			items, candidates = indexBaggage(c.items), make(baggageValues)
		}
		if !items.selectValue(values[len(values)-1], candidates) {
			return true
		}
		keys = append(keys, key)
	}
	decision := func(key, original string, varied []string, failed bool) bool {
		if len(varied) > 0 {
			return original == varied[len(varied)-1]
		}
		// An allowlist can reject the synthetic tenant. In that case
		// require a decision value, not just a matching baggage label.
		priority, _ := span.Context().SamplingPriority()
		if len(metadata.MD(c.MDCarrier)[key]) == 0 {
			priority = *replay.previous
		} else if c.previous != nil {
			priority = *c.previous
		}
		// Do not introduce a new yes/no marker into a replaced context.
		// A pre-existing, successfully filtered label is not such evidence.
		newMarker := len(c.MDCarrier[key]) == 0 && len(out[key]) == 0
		return matchesDecision(original, priority, failed || newMarker)
	}
	if c.probePayloads(span, replay, candidates, keys, decision) {
		return true
	}
	return len(rewritten) > 0 && c.forwardedDecision(span, before, out, rewritten)
}

func matchesDecision(original string, priority int, allowYesNo bool) bool {
	if value, err := strconv.Atoi(original); err == nil {
		// Some adapters normalize the four priorities to a sampled bit.
		if value == 0 || value == 1 {
			return (value == 1) == (priority > 0)
		}
		return value == priority
	}
	if priority > 0 {
		return strings.EqualFold(original, "keep") || strings.EqualFold(original, "true") || (allowYesNo && strings.EqualFold(original, "yes"))
	}
	return strings.EqualFold(original, "drop") || strings.EqualFold(original, "false") || (allowYesNo && strings.EqualFold(original, "no"))
}

func priorityExtractor(style string) func() tracer.Propagator {
	return sync.OnceValue(func() tracer.Propagator {
		return tracer.NewPropagator(&tracer.PropagatorConfig{
			InjectStyle: style, ExtractStyle: style, BehaviorExtract: "continue",
			// Extract _dd.p.tid so Datadog IDs match the full W3C or B3 ID.
			MaxTagsHeaderLen: 512,
		})
	})
}

var (
	datadogPriority  = priorityExtractor("datadog")
	w3cPriority      = priorityExtractor("tracecontext")
	b3Priority       = priorityExtractor("b3")
	b3SinglePriority = priorityExtractor("b3 single header")
)

// Extract independently so a malformed context cannot mask another format.
func wireContext(md metadata.MD, key string, extractor func() tracer.Propagator) *tracer.SpanContext {
	if len(md.Get(key)) == 0 {
		return nil
	}
	sc, err := extractor().Extract(grpcutil.MDCarrier(md))
	if err != nil || sc == nil {
		return nil
	}
	p, ok := sc.SamplingPriority()
	if !ok || p < ext.PriorityUserReject || p > ext.PriorityUserKeep {
		return nil
	}
	return sc
}

func stagedContext(md metadata.MD) *tracer.SpanContext {
	if sc := wireContext(md, tracer.DefaultTraceIDHeader, datadogPriority); sc != nil {
		return sc
	}
	if sc := wireContext(md, "traceparent", w3cPriority); sc != nil {
		return sc
	}
	if sc := wireContext(md, "b3", b3SinglePriority); sc != nil {
		return sc
	}
	return wireContext(md, "x-b3-traceid", b3Priority)
}

func forwardedPriority(out metadata.MD, staged *tracer.SpanContext) (int, bool) {
	dd := out.Get(tracer.DefaultPriorityHeader)
	if len(out.Get(tracer.DefaultTraceIDHeader)) > 0 {
		if sc := wireContext(out, tracer.DefaultTraceIDHeader, datadogPriority); sc != nil &&
			(staged == nil || sc.TraceID() == staged.TraceID()) {
			return sc.SamplingPriority()
		}
		// A priority with its own trace ID is not an orphan W3C hint.
		dd = nil
	}
	state := out.Get("tracestate")
	if len(state) == 0 && len(dd) == 0 {
		return 0, false
	}
	sc := wireContext(out, "traceparent", w3cPriority)
	if sc == nil || staged != nil && sc.TraceID() != staged.TraceID() {
		return 0, false
	}
	p, _ := sc.SamplingPriority()
	if len(state) > 0 {
		if present, matches := explicitStatePriority(state[len(state)-1], p); present {
			// An orphan priority cannot repair malformed or conflicting
			// state just by repeating the inferred sampled bit.
			return p, matches
		}
	}
	// Some adapters forward a priority next to traceparent without
	// Datadog IDs. Vendor-only state does not invalidate that evidence.
	if len(dd) > 0 {
		explicit, err := strconv.Atoi(dd[len(dd)-1])
		return p, err == nil && p == explicit
	}
	return 0, false
}

// Let the extractor resolve repeated s fields. Check only that its
// result was explicit, not inferred solely from the sampled bit.
func explicitStatePriority(state string, priority int) (present, matches bool) {
	if len(state) > 4096 {
		return true, false
	}
	for member := range strings.SplitSeq(state, ",") {
		member = strings.Trim(member, " \t")
		fields, ok := strings.CutPrefix(member, "dd=")
		if !ok {
			continue
		}
		if len(member) > 256 {
			return true, false
		}
		for field := range strings.SplitSeq(fields, ";") {
			if value, ok := strings.CutPrefix(field, "s:"); ok {
				present = true
				if p, err := strconv.Atoi(value); err == nil {
					// The extractor locks a manual decision, but a later
					// numeric field can supersede an automatic one.
					matches = p == priority
					if matches && (p == ext.PriorityUserKeep || p == ext.PriorityUserReject) {
						return true, true
					}
				}
			}
		}
	}
	return present, matches
}

// Use the smallest rune in each EqualFold class. Lowercasing alone
// would group distinct binary labels such as I and İ.
func foldLabel(value string) string {
	return strings.Map(func(r rune) rune {
		for {
			next := unicode.SimpleFold(r)
			if next <= r {
				return next
			}
			r = next
		}
	}, value)
}

// Index the changed baggage keys by label. A marker can select both a
// literal and a decoded label; only labels present in the input count.
type probeLabels map[string][]string

func (labels probeLabels) match(value string) ([2]string, bool) {
	a := foldLabel(value)
	b := a
	if decoded, err := url.PathUnescape(value); err == nil && decoded != value {
		b = foldLabel(decoded)
	}
	if len(labels[a]) == 0 {
		a = b
	}
	if len(labels[b]) == 0 {
		b = a
	}
	return [2]string{min(a, b), max(a, b)}, len(labels[a]) != 0
}

// When varying all changed items filters the marker, retry only the
// matching labels. An unrelated selector can otherwise hide a literal.
func (labels probeLabels) inject(span *tracer.Span, priority *int, next, probe map[string]string, selected [2]string, keys []string) metadata.MD {
	isolated := maps.Clone(next)
	for _, name := range labels[selected[0]] {
		isolated[name] = probe[name]
	}
	if selected[1] != selected[0] {
		for _, name := range labels[selected[1]] {
			isolated[name] = probe[name]
		}
	}
	if maps.Equal(isolated, probe) {
		return nil
	}
	return injectSnapshot(span, isolated, priority, keys...)
}

// A failed probe provides no output to compare. A stable prefix on the
// same baggage item across both injections still identifies a copy.
func (c *samplingSnapshot) prefixedCopy(key, value string, next map[string]string) bool {
	old := c.MDCarrier[key]
	if len(old) == 0 {
		return false
	}
	for name, item := range c.items {
		if current, ok := next[name]; ok && current != item && item != "" {
			prefix, found := strings.CutSuffix(old[len(old)-1], item)
			if found && prefix != "" && value == prefix+current {
				return true
			}
		}
	}
	return false
}

type filteredCopies struct {
	lower         baggageValues
	upper         map[[2]string]bool
	addedUpper    map[string]string
	fallbackUpper map[string][]string
}

func (copies *filteredCopies) add(value, old string, existed bool) {
	lower := strings.ToLower(value)
	copies.lower[lower] = true
	upper := strings.ToUpper(value)
	if strings.ToLower(upper) == lower {
		return
	}
	if !existed {
		if copies.addedUpper == nil {
			copies.addedUpper = make(map[string]string)
		}
		if prev, ok := copies.addedUpper[upper]; !ok || value < prev {
			copies.addedUpper[upper] = value
		}
		return
	}
	if copies.upper == nil {
		copies.upper = make(map[[2]string]bool)
	}
	copies.upper[[2]string{strings.ToUpper(old), upper}] = true
}

// Uppercasing yeſ yields YES, but YES can also be a literal keep.
// Require the staged marker to show the same transformation.
func (copies filteredCopies) decision(staged []string, value string, priority int, failed bool) bool {
	if value == "" {
		return !copies.lower[""]
	}
	if value == strconv.Itoa(priority) || (value == "1" && priority > 0) || (value == "0" && priority <= 0) {
		return true
	}
	isCopy := func(label string) bool {
		if copies.lower[strings.ToLower(label)] {
			return true
		}
		if len(staged) == 0 || len(copies.upper) == 0 {
			return false
		}
		matches := func(old string) bool {
			return copies.upper[[2]string{old, label}]
		}
		old := staged[len(staged)-1]
		if matches(old) {
			return true
		}
		decoded, err := url.PathUnescape(old)
		return err == nil && decoded != old && matches(decoded)
	}
	if isCopy(value) {
		return false
	}
	if decoded, err := url.PathUnescape(value); err == nil && decoded != value && isCopy(decoded) {
		return false
	}
	return failed || matchesDecision(value, priority, true)
}

func markerLabel[T any](labels map[string]T, value string) (string, bool) {
	if _, ok := labels[value]; ok {
		return value, true
	}
	decoded, err := url.PathUnescape(value)
	_, ok := labels[decoded]
	return decoded, err == nil && ok
}

// Matching labels only identify candidates. A literal marker may coincide
// with an unrelated baggage item, even on both sides of the rewrite.
func (copies filteredCopies) fallback(staged []string, value string) ([2]string, bool) {
	if len(staged) == 0 || len(copies.addedUpper) == 0 {
		return [2]string{}, false
	}
	label, ok := markerLabel(copies.addedUpper, value)
	if !ok {
		return [2]string{}, false
	}
	old, ok := markerLabel(copies.fallbackUpper, staged[len(staged)-1])
	return [2]string{old, copies.addedUpper[label]}, ok && old != label
}

// A literal at one priority can coincide with a copied label at another.
// Use the extracted priority to break ties only among replays that actually
// wrote the forwarded value for this key. Other headers can be stale.
func (c *samplingSnapshot) forwardedDecision(span *tracer.Span, before, out metadata.MD, rewritten map[string]string) bool {
	next := outgoingItems(span, out, c.items, true)
	unchanged := maps.Equal(next, c.items)
	if unchanged {
		for _, value := range rewritten {
			if value != "" {
				return true
			}
		}
	}
	probe := maps.Clone(next)
	labels := make(probeLabels)
	copies := filteredCopies{lower: make(baggageValues)}
	for key, value := range next {
		if old, ok := c.items[key]; unchanged || !ok || old != value {
			probe[key] = variedValue(value)
			copies.add(value, old, ok)
			label := foldLabel(value)
			labels[label] = append(labels[label], key)
		}
	}
	// A newly introduced selector can displace a fallback (tenant over
	// region). Index the possible staged labels once, not per selector.
	if len(copies.addedUpper) != 0 {
		copies.fallbackUpper = make(map[string][]string, len(c.items))
		for name, old := range c.items {
			label := strings.ToUpper(old)
			copies.fallbackUpper[label] = append(copies.fallbackUpper[label], name)
		}
	}
	type evidence struct {
		preferred, copied, decision bool
	}
	matches := make(map[string]evidence)
	original := stagedContext(before)
	forwarded, known := forwardedPriority(out, original)
	restrict := false
	if known {
		staged, ok := span.Context().SamplingPriority()
		if original != nil {
			staged, ok = original.SamplingPriority()
		} else if c.previous != nil {
			staged, ok = *c.previous, true
		}
		restrict = ok && (forwarded > 0) != (staged > 0)
	}
	fields := replaySelectors(span, next, out, func(priority *int, md metadata.MD) {
		p, _ := span.Context().SamplingPriority()
		if priority != nil {
			p = *priority
		}
		// A stale keep-only marker cannot explain an explicit drop
		// (or vice versa). Allow fallback within the same decision.
		if restrict && (p > 0) != (forwarded > 0) {
			return
		}
		preferred := known && p == forwarded
		var varied metadata.MD
		var isolated map[[2]string][]string
		var fallbacks map[[2]string][]string
		probed := false
		record := func(key string, values []string) {
			value := rewritten[key]
			e := matches[key]
			if preferred && !e.preferred {
				e = evidence{preferred: true}
			}
			switch {
			case len(values) == 0:
				if !copies.decision(before[key], value, p, varied == nil) || (varied == nil && c.prefixedCopy(key, value, next)) {
					e.copied = true
				} else if pair, ok := copies.fallback(before[key], value); ok {
					if fallbacks == nil {
						fallbacks = make(map[[2]string][]string)
					}
					fallbacks[pair] = append(fallbacks[pair], key)
				} else {
					e.decision = true
				}
			case values[len(values)-1] != value:
				e.copied = true
			case preferred || value == "" || matchesDecision(value, p, true):
				e.decision = true
			}
			matches[key] = e
		}
		for key, value := range rewritten {
			if values := md[key]; len(values) == 0 || values[len(values)-1] != value {
				continue
			}
			if matches[key].preferred && !preferred {
				continue
			}
			if !probed {
				varied = injectSnapshot(span, probe, priority)
				probed = true
			}
			if len(varied[key]) == 0 && len(labels) > 1 {
				if selected, ok := labels.match(value); ok {
					if isolated == nil {
						isolated = make(map[[2]string][]string)
					}
					isolated[selected] = append(isolated[selected], key)
					continue
				}
			}
			record(key, varied[key])
		}
		// Process each selection once without retaining other groups' outputs.
		for selected, keys := range isolated {
			result := labels.inject(span, priority, next, probe, selected, keys)
			for _, key := range keys {
				record(key, result[key])
			}
		}
		// Replay the staged selector with the real, allowlisted value.
		// Only count a copy if this same marker follows the substitution.
		for pair, keys := range fallbacks {
			items := maps.Clone(c.items)
			for _, name := range copies.fallbackUpper[pair[0]] {
				items[name] = pair[1]
			}
			result := injectSnapshot(span, items, priority, keys...)
			for _, key := range keys {
				e := matches[key]
				if values := result[key]; len(values) != 0 && values[0] == rewritten[key] {
					e.copied = true
				} else {
					e.decision = true
				}
				matches[key] = e
			}
		}
	})
	if !unchanged {
		c.updated = &selectorReplay{items: next, fields: fields}
	}
	for key, value := range rewritten {
		e, matched := matches[key]
		if restrict && !matched && slices.Contains(fields[key], value) {
			// Only an opposite-decision replay wrote this value.
			continue
		}
		if e.decision || (value != "" && !e.copied) {
			return true
		}
	}
	return false
}

func (c *samplingSnapshot) probePayloads(span *tracer.Span, replay *samplingSnapshot, candidates baggageValues, keys []string, accept func(string, string, []string, bool) bool) bool {
	if len(candidates) == 0 {
		return false
	}
	// Vary only matching payloads, leaving unrelated selectors intact.
	for _, side := range []*samplingSnapshot{c, replay} {
		if !slices.ContainsFunc(keys, func(key string) bool { return len(metadata.MD(side.MDCarrier)[key]) > 0 }) {
			continue
		}
		varied := injectSnapshot(span, variedBaggage(c.items, candidates), side.previous)
		for _, key := range keys {
			values := metadata.MD(side.MDCarrier)[key]
			if len(values) > 0 && accept(key, values[len(values)-1], varied[key], varied == nil) {
				return true
			}
		}
	}
	return false
}

func (pair pairEvidence) acceptsDiagnostic(key string, priorityKey, hasClaim bool) bool {
	if !diagnosticField(key) && !(pair.diagnostic && strings.Contains(key, "-log-")) {
		return true
	}
	switch {
	case pair.correlation:
		return false
	case pair.corroborating:
		// An audit priority can belong to an audit pair. It cannot
		// validate a lone request ID edit beside an unrelated trace.
		return priorityKey && (pair.diagnostic || pair.changedParent)
	case pair.diagnostic:
		return priorityKey && (!hasClaim || pair.changedParent)
	default:
		return true
	}
}

func loggingCopy(key string, ambiguous bool) bool {
	name := strings.TrimPrefix(key, "x-")
	return strings.HasPrefix(name, "log-") || (ambiguous && strings.HasSuffix(name, "-log"))
}

func diagnosticField(key string) bool {
	first, _, _ := strings.Cut(strings.TrimPrefix(strings.ToLower(key), "x-"), "-")
	return first == "audit" || first == "log" || first == "diagnostic"
}

func (p idPair) diagnostic() bool {
	return diagnosticField(p.trace) && diagnosticField(p.parent)
}

// Compare trace IDs, not span IDs: another interceptor may have injected
// a child of this root, or an entirely unrelated trace.
func (c *samplingSnapshot) replaced(span *tracer.Span, before, out metadata.MD) bool {
	// Use staged IDs for identity but keep the replay on c for customDecision:
	// Kratos replaces repeated writes while both replay carriers append.
	if before == nil {
		before = metadata.MD(c.MDCarrier)
	}
	// Compare a key present on both sides. Prefer a configured or
	// standard trace ID to a pair inferred from possibly correlated IDs.
	var traceHeader string
	shared := func(key string) bool {
		return key != "" && len(before.Get(key)) > 0 && len(out.Get(key)) > 0
	}
	for _, key := range []string{c.traceHeader, tracer.DefaultTraceIDHeader} {
		if shared(key) {
			traceHeader = key
			break
		}
	}
	changed := func(key string) bool {
		values := out.Get(key)
		return !strings.EqualFold(before.Get(key)[0], values[len(values)-1])
	}
	// Prefer a surviving canonical field within its own delegation.
	// Otherwise check every alias: the first may just be a logging copy.
	for writes := c.delegated; len(writes) > 0; {
		first := writes[0]
		n := 1
		for n < len(writes) && writes[n].sequence == first.sequence {
			n++
		}
		group := writes[:n]
		writes = writes[n:]
		// Classify distinct wire keys, not calls to Set. A stripped
		// canonical ID still identifies its request mirror, but a
		// stripped alias cannot disqualify the sole renamed field.
		keys := make(map[string]bool)
		canonical := strings.ToLower(first.configured)
		var wroteCanonical, wrotePrimary, primary, request bool
		for _, field := range group {
			key := strings.ToLower(field.key)
			wroteCanonical = wroteCanonical || key == canonical
			isPrimary := key == canonical || (!correlationID(key) && !strings.HasSuffix(key, "-copy"))
			wrotePrimary = wrotePrimary || isPrimary
			if shared(key) {
				keys[key] = true
				primary = primary || isPrimary
				request = request || correlationID(key)
			}
		}
		// If the primary was stripped, its copy may be the only
		// surviving trace field. Do not promote a request mirror over it.
		if primary || (!wrotePrimary && request) {
			maps.DeleteFunc(keys, func(key string, _ bool) bool {
				return key != canonical && strings.HasSuffix(key, "-copy")
			})
		}
		for key := range keys {
			if key != canonical && (keys[canonical] || (correlationID(key) && (wroteCanonical || len(keys) > 1))) {
				continue
			}
			if changed(key) {
				return true
			}
			if traceHeader == "" {
				traceHeader = key
			}
		}
	}
	if traceHeader == "" && len(c.pairs) != 0 {
		stagedID := len(before.Get(c.traceHeader)) > 0 || len(before.Get(tracer.DefaultTraceIDHeader)) > 0
		otherFormat := shared("traceparent") || shared("b3") || shared("x-b3-traceid")
		var replay *samplingSnapshot
		var priority int
		rootCopy := func(p idPair) bool { return c.traceID == c.spanID && p.isCopy() }
		hasTracePair := slices.ContainsFunc(c.pairs, func(p idPair) bool {
			return !correlationID(p.trace) && !p.diagnostic() && shared(p.trace) && shared(p.parent) && !rootCopy(p)
		})
		// An audit pair can corroborate a request trace, but only
		// with a separate priority, not a sampling-derived note.
		hasCompanion := hasTracePair || slices.ContainsFunc(c.pairs, func(p idPair) bool {
			return p.diagnostic() && shared(p.trace) && shared(p.parent) && !rootCopy(p)
		})
		claimed := make(map[string]bool)
		if (otherFormat && !stagedID) || (!otherFormat && len(c.pairs) > 1) {
			replay, priority = c.decisionProbe(span)
			survives := func(p idPair) bool {
				if !shared(p.trace) || !shared(p.parent) {
					return false
				}
				// Equal IDs at a local root need not remain copies after
				// middleware injects a different trace and parent.
				trace, parent := out.Get(p.trace), out.Get(p.parent)
				return !rootCopy(p) || !strings.EqualFold(trace[len(trace)-1], parent[len(parent)-1])
			}
			if c.conditionalDecision(span, replay, before, out, survives, changed) {
				return true
			}
			// Confirm named decisions before evaluating request mirrors.
			// A sampled audit pair counts regardless of injection order.
			for i, pair := range c.pairs {
				if correlationID(pair.trace) || !shared(pair.trace) {
					continue
				}
				if found, _ := c.claimDecision(i, replay, priority, out, claimed); !found {
					continue
				}
				if changed(pair.trace) {
					return true
				}
				traceHeader = pair.trace
				hasTracePair = hasTracePair || shared(pair.parent)
				hasCompanion = hasCompanion || hasTracePair
			}
			// Reserve request fields separately: a lone request-priority
			// may be a renamed field of the surviving non-request pair.
			requestFields := make(map[string]bool)
			var requestTrace string
			var requestChanged, requestParentChanged, scopedRequest, stableScoped bool
			for i, pair := range c.pairs {
				if !shared(pair.trace) || !correlationID(pair.trace) {
					continue
				}
				// A request/correlation pair alone can be just logging.
				if !hasCompanion && correlationID(pair.parent) {
					continue
				}
				if found, scoped := c.claimDecision(i, replay, priority, out, requestFields); found {
					requestTrace = pair.trace
					if changed(pair.trace) {
						requestChanged = true
						scopedRequest = scopedRequest || scoped
						requestParentChanged = requestParentChanged || (scoped && shared(pair.parent) && changed(pair.parent))
					} else {
						stableScoped = stableScoped || scoped
					}
				}
			}
			// The other pair can have an opaque decision key. Probe the
			// remaining fields once, independent of header write order.
			companion := pairEvidence{
				independent: hasTracePair, diagnostic: !hasTracePair,
				corroborating: true, changedParent: requestParentChanged,
				// A stable request can reserve its own priority, but
				// cannot lend scope to another, changed request.
				scopedRequest: scopedRequest || (!requestChanged && stableScoped),
			}
			if requestTrace != "" && (!hasCompanion || len(claimed) > 0 ||
				c.customDecision(span, out, companion, replay, priority, requestFields)) {
				if requestChanged {
					return true
				}
				traceHeader = requestTrace
				maps.Copy(claimed, requestFields)
			}
		}
		// Independently sampled opaque formats may still have decisions
		// left over. Never borrow a field already matched to another ID.
		decisions := make(map[pairEvidence]bool)
		for _, pair := range c.pairs {
			// A copy-shaped parent only disqualifies inferred ownership,
			// not a pair with its own confirmed decision above.
			if !shared(pair.trace) || (hasTracePair && rootCopy(pair)) || (otherFormat && stagedID) {
				continue
			}
			changedParent := shared(pair.parent) && changed(pair.parent)
			if len(claimed) != 0 && !changed(pair.trace) {
				continue
			}
			parent := strings.TrimPrefix(strings.ToLower(pair.parent), "x-")
			requestParent := pair.requestParent()
			logParent := requestParent || correlationID(parent) || strings.HasPrefix(parent, "log-")
			// An unsampled audit mirror cannot rule out an opaque request
			// decision when middleware replaced the entire request pair.
			if hasCompanion && correlationID(pair.trace) && logParent && (hasTracePair || !changedParent) {
				continue
			}
			if otherFormat || len(claimed) != 0 {
				evidence := pairEvidence{
					explicitParent:    pair.explicitParent(),
					reservePrimary:    pair.diagnostic() && hasTracePair && len(claimed) == 0,
					diagnostic:        pair.diagnostic(),
					independent:       !correlationID(pair.trace) && !pair.diagnostic() && shared(pair.parent),
					correlation:       correlationID(pair.trace),
					parentCorrelation: logParent,
					requestParent:     requestParent,
					changedParent:     changedParent,
				}
				valid, seen := decisions[evidence]
				if !seen {
					valid = c.customDecision(span, out, evidence, replay, priority, claimed)
					decisions[evidence] = valid
				}
				if !valid {
					continue
				}
			}
			if changed(pair.trace) {
				return true
			}
			traceHeader = pair.trace
		}
	}
	if traceHeader != "" {
		const tags = "x-datadog-tags"
		if traceField(before.Get(tags), ",", "_dd.p.tid=") != traceField(out.Get(tags), ",", "_dd.p.tid=") {
			return true
		}
	}
	for _, key := range []string{traceHeader, "x-b3-traceid", "b3", "traceparent"} {
		if key == "" || len(before.Get(key)) == 0 || len(out.Get(key)) == 0 {
			continue
		}
		// The Datadog and B3 extractors iterate all values in order.
		// A repeated W3C traceparent, on the other hand, is invalid.
		values := out.Get(key)
		old, current := before.Get(key)[0], values[len(values)-1]
		if key == "traceparent" {
			if len(values) != 1 {
				return true
			}
			_, old, _ = strings.Cut(old, "-")
			_, current, _ = strings.Cut(current, "-")
		}
		if key == "traceparent" || key == "b3" {
			old, _, _ = strings.Cut(old, "-")
			current, _, _ = strings.Cut(current, "-")
		}
		if key == "b3" || key == "x-b3-traceid" {
			old = strings.TrimLeft(old, "0")
			current = strings.TrimLeft(current, "0")
		}
		if !strings.EqualFold(old, current) {
			return true
		}
	}
	return false
}

// matchKratos supplies the generic error policy to the owner of the span.
// Only match the current direction and method, not downstream RPCs.
func (cfg *config) matchKratos(ctx context.Context, kind, method string) (context.Context, *tracer.Span) {
	marker := ctx.Value(instrumentation.PackageGoKratosV3)
	if marker == nil {
		return ctx, nil
	}
	key := kind + ":" + method
	call, ok := marker.(interface {
		KratosGRPCMethod() string
		SetGRPCErrorPolicy(func(error, codes.Code) bool, bool)
	})
	if (ok && call.KratosGRPCMethod() != key) || (!ok && marker != key) {
		return ctx, nil
	}
	ctx = context.WithValue(ctx, instrumentation.PackageGoKratosV3, false)
	if _, ignored := cfg.untracedMethods[method]; ignored {
		return ctx, nil
	}
	// Arbitrary start options (parent, start time, links, etc.) cannot be
	// replayed on a running span. Keep the configured interceptor in that case.
	if cfg.explicitSpanOpts {
		return ctx, nil
	}
	span, _ := tracer.SpanFromContext(ctx)
	if owner, ok := marker.(interface{ KratosGRPCSpan() *tracer.Span }); ok {
		span = owner.KratosGRPCSpan()
	}
	if span == nil {
		return ctx, nil
	}
	override := cfg.serviceSource == instrumentation.ServiceSourceWithServiceOption
	keep, hasKeep := cfg.tags[ext.ManualKeep]
	drop, hasDrop := cfg.tags[ext.ManualDrop]
	manual := manualSamplingEnabled(keep) || manualSamplingEnabled(drop)
	ruleTags := len(cfg.tags)
	if hasKeep {
		ruleTags--
	}
	if hasDrop {
		ruleTags--
	}
	// Middleware can force a decision after Kratos prepared the headers,
	// even when this interceptor has no options of its own.
	var changed bool
	var previous int
	if injected, ok := marker.(interface{ KratosGRPCPriority() int }); ok && kind == ext.SpanKindClient {
		current, _ := span.Context().SamplingPriority()
		previous = injected.KratosGRPCPriority()
		changed = current != previous
	}
	var staged metadata.MD
	if original, ok := marker.(interface{ KratosGRPCHeaders() metadata.MD }); ok {
		staged = original.KratosGRPCHeaders()
	}
	// A forced keep can replace a rule keep without changing priority.
	// Compare the decision maker and probability state in that case.
	checkState := len(staged.Get("x-datadog-tags")) != 0 || len(staged.Get("tracestate")) != 0
	// A numeric AppSec keep is handled by Span.SetTag, not the boolean
	// manual tag path. Snapshot before applying it even without other tags.
	appSec := hasKeep && appSecKeep(keep)
	refresh := kind == ext.SpanKindClient && (manual || appSec || changed || ((override || ruleTags > 0) && span.Root() == span))
	var before, reinjected metadata.MD
	var items, stagedItems map[string]string
	var priority int
	if refresh || (kind == ext.SpanKindClient && checkState) {
		if original, ok := marker.(interface{ KratosGRPCBaggage() map[string]string }); ok {
			items = original.KratosGRPCBaggage()
		} else {
			span.Context().ForeachBaggageItem(func(k, v string) bool {
				if items == nil {
					items = make(map[string]string)
				}
				items[k] = v
				return true
			})
		}
		before = metadata.MD{}
		snapshot := &samplingSnapshot{
			stagedCarrier: stagedCarrier{MDCarrier: grpcutil.MDCarrier(before)},
			items:         items,
			traceID:       strconv.FormatUint(span.Context().TraceIDLower(), 10),
			spanID:        strconv.FormatUint(span.Context().SpanID(), 10),
		}
		if changed {
			snapshot.previous = &previous
		}
		if err := tracer.Inject(span.Context(), snapshot); err != nil {
			before = nil
			refresh = manual
		} else {
			// Replay cannot reproduce the original decision maker or
			// its effect on the tags budget. Use the actual injection
			// for identity and tag cleanup, but compare custom fields
			// with the replay so baggage changes are not forwarded.
			if staged != nil {
				if !refresh {
					old, current := staged.Get("tracestate"), before.Get("tracestate")
					refresh = otelFields(old) != otelFields(current) ||
						traceField(old, ";", "t.dm:") != traceField(current, ";", "t.dm:") ||
						traceField(staged.Get("x-datadog-tags"), ",", "_dd.p.dm=") != traceField(before.Get("x-datadog-tags"), ",", "_dd.p.dm=")
				}
				before["x-datadog-tags"] = staged.Get("x-datadog-tags")
				before["tracestate"] = staged.Get("tracestate")
				// The built-in baggage propagator skips sampling-only replay.
				if baggage := staged.Get(tracer.DefaultBaggageHeader); len(baggage) > 0 {
					before[tracer.DefaultBaggageHeader] = baggage
				}
			}
			if refresh && !manual {
				md, _ := metadata.FromOutgoingContext(ctx)
				refresh = !snapshot.replaced(span, staged, md)
			}
			if refresh && snapshot.updated != nil {
				// Keep the confirmed wire selector for the final injection.
				// The live span still holds the middleware's original baggage.
				stagedItems, items = items, snapshot.updated.items
				reinjected = snapshot.updated.fields
			} else if refresh {
				md, _ := metadata.FromOutgoingContext(ctx)
				updated := outgoingItems(span, md, items, false)
				if !maps.Equal(updated, items) {
					stagedItems = items
					reinjected = replaySelectors(span, updated, md, nil)
					items = updated
				}
			}
		}
		priority, _ = span.Context().SamplingPriority()
	}
	// An explicit service.name wins over the integration service at span
	// start. Use the same mapping and version handling on the shared span.
	service, tagged := cfg.tags[ext.ServiceName].(string)
	if ptr, ok := cfg.tags[ext.ServiceName].(*string); ok {
		// Match Span.SetTag's dereference, including nil as the zero value.
		tagged = true
		if ptr != nil {
			service = *ptr
		}
	}
	if tagged {
		const manualSource = "m" // tracer.serviceSourceManual
		span.SetTag(ext.KeyServiceSource, instrumentation.ServiceOverride{Name: service, Source: manualSource})
	} else if override {
		span.SetTag(ext.KeyServiceSource, instrumentation.ServiceOverride{Name: cfg.serviceName.String(), Source: cfg.serviceSource})
	}
	if cfg.analyticsRate != nil {
		span.SetTag(ext.EventSampleRate, *cfg.analyticsRate)
	}
	for k, v := range cfg.tags {
		if tagged && k == ext.ServiceName {
			continue
		}
		span.SetTag(k, v)
	}
	if refresh {
		ctx = refreshSampling(ctx, span, before, reinjected, items, stagedItems, priority, manual || changed)
	}
	if ok {
		call.SetGRPCErrorPolicy(func(err error, code codes.Code) bool {
			if code == codes.Canceled && errors.Is(err, context.Canceled) {
				return false
			}
			if !cfg.shouldRecordError(method, err, code) {
				return false
			}
			cfg.tagErrorDetails(span, err)
			return true
		}, cfg.noDebugStack)
	}
	return ctx, span
}

// samplingCarrier collects only sampling fields. The Datadog propagator knows
// the configured priority key, which can look like a baggage header.
type samplingCarrier struct {
	grpcutil.MDCarrier
	outgoing      metadata.MD
	before        metadata.MD
	reinjected    metadata.MD
	missing       metadata.MD
	items         map[string]string
	stagedItems   map[string]string
	baggage       map[string]string
	maxTagsLen    int
	priorityKey   string
	stateChanged  bool
	customChanges map[string]bool
	routeRetained bool
}

func (*samplingCarrier) DatadogFinalizeHeaders() {}

func (c *samplingCarrier) DatadogSamplingHeaders() (*int, map[string]string) {
	return nil, c.items
}

func (c *samplingCarrier) SetDatadogSamplingConfig(traceHeader, _ string, limit int) {
	c.maxTagsLen = limit
	// This callback runs after injection, including through writer adapters.
	// Don't recreate orphan sampling fields when middleware removed the
	// Datadog context and retained only another propagation format.
	if len(c.before.Get(traceHeader)) > 0 && len(c.outgoing.Get(traceHeader)) == 0 {
		for _, key := range []string{c.priorityKey, tracer.DefaultPriorityHeader, "x-datadog-tags"} {
			if key != "" && len(c.outgoing.Get(key)) == 0 {
				metadata.MD(c.MDCarrier).Delete(key)
			}
		}
	}
}

// Custom propagators may emit a legacy baggage item only on keep.
// Match its full field, never a sampling field with a similar suffix.
func (c *samplingCarrier) baggageField(key, value string) bool {
	name, ok := strings.CutPrefix(key, tracer.DefaultBaggageHeaderPrefix)
	if !ok {
		return false
	}
	decoded, err := url.PathUnescape(value)
	for k, v := range c.items {
		if strings.EqualFold(k, name) && (v == value || (err == nil && v == decoded)) {
			// If the propagator already serialized this item via W3C,
			// a priority-dependent legacy field is a separate marker.
			if c.baggage == nil {
				c.baggage = w3cItems(c.before)
			}
			wire, sent := c.baggage[k]
			return !sent || wire != v
		}
	}
	return false
}

func (c *samplingCarrier) SetDatadogTraceTags(key, value string, limit int) {
	c.maxTagsLen = limit
	c.stateChanged = c.stateChanged || traceField(c.before.Get(key), ",", "_dd.p.dm=") != traceField([]string{value}, ",", "_dd.p.dm=")
	c.MDCarrier.Set(key, value)
}

func traceField(lines []string, sep, prefix string) string {
	var result string
	for _, line := range lines {
		if sep == ";" {
			// The tracer emits the Datadog member first.
			line, _, _ = strings.Cut(line, ",")
		}
		for field := range strings.SplitSeq(line, sep) {
			if strings.HasPrefix(field, prefix) {
				result = field
			}
		}
	}
	return result
}

func (c *samplingCarrier) SetDatadogSamplingPriority(key, value string) {
	c.priorityKey = key
	c.MDCarrier.Set(key, value)
}

func (c *samplingCarrier) Set(key, value string) {
	key = strings.ToLower(key)
	if key == "x-route" {
		c.routeRetained = slices.Contains(c.outgoing[key], value)
	}
	delete(c.missing, key)
	switch key {
	case tracer.DefaultBaggageHeader:
		return
	case "x-b3-sampled":
	case "x-datadog-tags":
		c.stateChanged = c.stateChanged || traceField(c.before.Get(key), ",", "_dd.p.dm=") != traceField([]string{value}, ",", "_dd.p.dm=")
	case "traceparent", "b3":
		// W3C and single-header B3 include the parent and sampling bit
		// in one field. Keep the IDs injected by the intervening span.
		if current := c.outgoing.Get(key); len(current) > 0 {
			old, fresh := strings.Split(current[len(current)-1], "-"), strings.Split(value, "-")
			index := 2
			if key == "traceparent" {
				index = 3
			}
			if len(old) < index || len(fresh) <= index {
				return
			}
			if len(old) == index {
				old = append(old, fresh[index])
			} else {
				old[index] = fresh[index]
			}
			value = strings.Join(old, "-")
		}
	case "tracestate":
		// Propagating tags can be emitted in a different order. Compare the
		// probability member and decision maker, not the serialized tag map.
		old, fresh := c.before.Get(key), []string{value}
		c.stateChanged = c.stateChanged || otelFields(old) != otelFields(fresh) ||
			traceField(old, ";", "t.dm:") != traceField(fresh, ";", "t.dm:")
		if len(c.outgoing.Get(key)) != 0 || len(c.outgoing.Get("traceparent")) != 0 {
			value = samplingTracestate(c.outgoing, c.before, value)
		}
	default:
		// A custom propagator can encode the decision under any key.
		// Only forward fields that changed when applying the manual tags.
		// A later write supersedes the pending update even if the
		// final value is unchanged and needs no update itself.
		delete(c.MDCarrier, key)
		delete(c.customChanges, key)
		old := c.before.Get(key)
		// Kratos sends only the last write, not provisional values
		// accumulated by the replay carrier.
		unchanged := len(old) > 0 && old[len(old)-1] == value
		// Require every outgoing copy to match a known decision.
		if candidates, wire := c.reinjected[key], c.outgoing[key]; len(candidates) > 0 && len(wire) > 0 {
			changed := false
			for _, v := range wire {
				if !slices.Contains(candidates, v) {
					return
				}
				changed = changed || v != value
			}
			if !changed {
				return
			}
		} else if c.before == nil || unchanged {
			return
		} else if len(old) == 0 && (len(c.outgoing.Get(key)) > 0 || c.baggageField(key, value)) {
			// A field newly emitted on keep does not own an existing caller
			// value. This also covers legacy copies with a custom prefix.
			return
		}
		// A writer adapter can rename the decision-maker header, even
		// when priority is unchanged (manual keep to AppSec keep).
		// Track changes per key so a final write can cancel a
		// provisional one without masking changes to other keys.
		if !unchanged {
			if c.customChanges == nil {
				c.customChanges = make(map[string]bool)
			}
			c.customChanges[key] = true
		}
	}
	// Refresh mirrors Kratos, including when a propagation style repeats.
	delete(c.MDCarrier, key)
	c.MDCarrier.Set(key, value)
}

// The outgoing traceparent and tracestate may belong to an intervening interceptor.
func samplingTracestate(out, before metadata.MD, fresh string) string {
	dd, _, _ := strings.Cut(fresh, ",")
	priority, _, _ := strings.Cut(dd, ";")
	var state strings.Builder
	state.WriteString(priority)
	if parents := out.Get("traceparent"); len(parents) > 0 {
		if parts := strings.Split(parents[len(parents)-1], "-"); len(parts) >= 4 && len(parts[2]) == 16 {
			state.WriteString(";p:" + parts[2])
		}
	}
	add := func(field string) {
		if state.Len()+1+len(field) <= 256 {
			state.WriteByte(';')
			state.WriteString(field)
		}
	}
	// Reserve the refreshed decision before fitting optional fields.
	for field := range strings.SplitSeq(dd, ";") {
		if strings.HasPrefix(field, "t.dm:") {
			add(field)
		}
	}
	var vendors []string
	// A probability decision can be a keep or a drop. Only replace
	// sampling subfields, not extensions added by other interceptors.
	probability := otelFields([]string{fresh})
	userPriority := priority == "dd=s:2" || priority == "dd=s:-1"
	hasThreshold := userPriority && (strings.HasPrefix(probability, "th:") || strings.Contains(probability, ";th:"))
	if hasThreshold {
		vendors = append(vendors, ruleOtelState(probability, otelFields(out.Get("tracestate"))))
	}
	for _, line := range out.Get("tracestate") {
		for member := range strings.SplitSeq(line, ",") {
			member = strings.TrimSpace(member)
			if fields, ok := strings.CutPrefix(member, "dd="); ok {
				// AppSec transport mode needs the trace source to honor the
				// decision. Reserve it before fitting optional fields.
				for field := range strings.SplitSeq(fields, ";") {
					if strings.HasPrefix(field, "t.ts:") {
						add(field)
					}
				}
				for field := range strings.SplitSeq(fields, ";") {
					key, _, _ := strings.Cut(field, ":")
					if key != "s" && key != "p" && key != "t.dm" && key != "t.ts" && field != "" {
						add(field)
					}
				}
				continue
			}
			if len(member) > 512 || len(vendors) >= 31 {
				continue
			}
			if fields, ok := strings.CutPrefix(member, "ot="); ok && userPriority {
				if hasThreshold {
					continue
				}
				member = manualOtelState(fields, before.Get("tracestate"), fresh)
			}
			if member != "" {
				vendors = append(vendors, member)
			}
		}
	}
	for _, member := range vendors {
		if state.Len()+1+len(member) > 4096 {
			break
		}
		state.WriteByte(',')
		state.WriteString(member)
	}
	return state.String()
}

func ruleOtelState(fresh, outgoing string) string {
	if outgoing == "" {
		return "ot=" + fresh
	}
	fields := make([]string, 0, 4)
	for field := range strings.SplitSeq(fresh, ";") {
		if strings.HasPrefix(field, "rv:") || strings.HasPrefix(field, "th:") {
			fields = append(fields, field)
		}
	}
	value := strings.Join(fields, ";")
	for field := range strings.SplitSeq(outgoing, ";") {
		if field != "" && !strings.HasPrefix(field, "rv:") && !strings.HasPrefix(field, "th:") && len(value)+1+len(field) <= 256 {
			value += ";" + field
		}
	}
	return "ot=" + value
}

// A forced decision has no probability threshold. Drop locally generated
// randomness only when the tracer removed it; retain upstream or independently
// supplied randomness and unknown subfields.
func manualOtelState(fields string, before []string, fresh string) string {
	removed := otelRandomness(before)
	if removed != "" && removed == otelRandomness([]string{fresh}) {
		removed = ""
	}
	var kept []string
	for field := range strings.SplitSeq(fields, ";") {
		if field == "" || field == removed || strings.HasPrefix(field, "th:") {
			continue
		}
		kept = append(kept, field)
	}
	if len(kept) == 0 {
		return ""
	}
	return "ot=" + strings.Join(kept, ";")
}

func otelRandomness(lines []string) string {
	for field := range strings.SplitSeq(otelFields(lines), ";") {
		if strings.HasPrefix(field, "rv:") {
			return field
		}
	}
	return ""
}

func otelFields(lines []string) string {
	for _, line := range lines {
		for member := range strings.SplitSeq(line, ",") {
			if fields, ok := strings.CutPrefix(strings.TrimSpace(member), "ot="); ok {
				return fields
			}
		}
	}
	return ""
}

// Only _dd.p.dm belongs to the sampling decision. In particular, _dd.p.tid
// encodes the high bits of the outgoing trace ID, not necessarily our own.
func samplingTags(outgoing, fresh []string, limit int) []string {
	var merged strings.Builder
	add := func(tag string) {
		size := merged.Len() + len(tag)
		if merged.Len() != 0 {
			size++ // comma
		}
		if tag == "" || (limit > 0 && size > limit) {
			return
		}
		if merged.Len() != 0 {
			merged.WriteByte(',')
		}
		merged.WriteString(tag)
	}

	// Reserve the high trace ID and trace source before optional tags.
	var tid, source string
	remaining := make(map[string]int)
	for _, field := range outgoing {
		for tag := range strings.SplitSeq(field, ",") {
			key, _, _ := strings.Cut(tag, "=")
			remaining[key]++
			if strings.HasPrefix(tag, "_dd.p.tid=") {
				tid = tag
			} else if strings.HasPrefix(tag, "_dd.p.ts=") {
				source = tag
			}
		}
	}
	add(tid)
	add(source)
	for _, field := range outgoing {
		for tag := range strings.SplitSeq(field, ",") {
			// Extraction keeps the last occurrence. Earlier copies must
			// not consume the budget needed for the current value.
			key, _, _ := strings.Cut(tag, "=")
			remaining[key]--
			if remaining[key] == 0 && key != "_dd.p.dm" && key != "_dd.p.tid" && key != "_dd.p.ts" {
				add(tag)
			}
		}
	}
	add(traceField(fresh, ",", "_dd.p.dm="))
	if merged.Len() == 0 {
		return nil
	}
	return []string{merged.String()}
}

// A selector changes only when middleware also propagated its new value.
// Replay uses the staged selector so its old marker can be removed.
func outgoingItems(span *tracer.Span, md metadata.MD, staged map[string]string, includeWireOnly bool) map[string]string {
	var updated map[string]string
	var baggage map[string]string
	set := func(key, value string) {
		if updated == nil {
			updated = make(map[string]string, len(staged))
			maps.Copy(updated, staged)
		}
		updated[key] = value
	}
	if includeWireOnly {
		baggage = w3cItems(md)
		for key := range md {
			name, legacy := strings.CutPrefix(key, tracer.DefaultBaggageHeaderPrefix)
			if !legacy || name == "" {
				continue
			}
			if value, ok := outgoingItem(md, baggage, name); ok {
				baggage[name] = value
			}
		}
		for key, wire := range baggage {
			if _, ok := staged[key]; !ok {
				set(key, wire)
			}
		}
		for key, old := range staged {
			if wire, ok := outgoingItem(md, baggage, key); ok && wire != old {
				set(key, wire)
			}
		}
	}
	span.Context().ForeachBaggageItem(func(key, value string) bool {
		if old, ok := staged[key]; ok && (includeWireOnly || old == value) {
			return true
		}
		if baggage == nil {
			baggage = w3cItems(md)
		}
		if wire, ok := outgoingItem(md, baggage, key); ok && wire == value {
			set(key, value)
		}
		return true
	})
	if updated != nil {
		return updated
	}
	return staged
}

var baggageExtractor = sync.OnceValue(func() tracer.Propagator {
	return tracer.NewPropagator(&tracer.PropagatorConfig{
		InjectStyle: "baggage", ExtractStyle: "baggage", BehaviorExtract: "continue",
	})
})

// Use the tracer's validation, duplicate handling and item/byte budgets.
func w3cItems(md metadata.MD) map[string]string {
	items := make(map[string]string)
	lines := md.Get(tracer.DefaultBaggageHeader)
	if len(lines) == 0 {
		return items
	}
	line := lines[len(lines)-1]
	// Properties are not part of a selector. Preserve their byte cost
	// and leave percent-encoded semicolons in the value untouched.
	if strings.Contains(line, ";") {
		members := strings.Split(line, ",")
		for i, member := range members {
			if pair, _, ok := strings.Cut(member, ";"); ok {
				// The tracer accepts flag=;prop but rejects flag=. Do not
				// invalidate unrelated selectors by removing the only value.
				if _, v, _ := strings.Cut(pair, "="); strings.TrimSpace(v) == "" {
					continue
				}
				members[i] = pair + strings.Repeat(" ", len(member)-len(pair))
			}
		}
		line = strings.Join(members, ",")
	}
	sc, err := baggageExtractor().Extract(tracer.TextMapCarrier{tracer.DefaultBaggageHeader: line})
	if err == nil && sc != nil {
		sc.ForeachBaggageItem(func(k, v string) bool {
			items[k] = v
			return true
		})
	}
	return items
}

func outgoingItem(md metadata.MD, baggage map[string]string, key string) (string, bool) {
	if value, ok := baggage[key]; ok {
		return value, true
	}
	if values := md.Get(tracer.DefaultBaggageHeaderPrefix + key); len(values) > 0 {
		decoded, err := url.PathUnescape(values[len(values)-1])
		return decoded, err == nil
	}
	return "", false
}

type selectorReplay struct {
	items  map[string]string
	fields metadata.MD
}

// Ignore partial writes from a propagator that rejects this input.
func injectSnapshot(span *tracer.Span, items map[string]string, priority *int, keys ...string) metadata.MD {
	md := metadata.MD{}
	replay := &samplingSnapshot{
		stagedCarrier: stagedCarrier{MDCarrier: grpcutil.MDCarrier(md)},
		items:         items,
		previous:      priority,
	}
	if err := tracer.Inject(span.Context(), replay); err != nil {
		return nil
	}
	if len(keys) == 0 {
		return md
	}
	// Propagators may read back intermediate writes during injection.
	// Only retain the selected markers once the full replay is complete.
	selected := make(metadata.MD, len(keys))
	for _, key := range keys {
		if values := md[key]; len(values) != 0 {
			selected[key] = []string{values[len(values)-1]}
		}
	}
	return selected
}

// Middleware may append complete injections at different priorities.
// Track valid boundaries rather than greedily consuming a shared prefix.
func completeWrites(wire []string, sequences [][]string) bool {
	boundary := make([]bool, len(wire)+1)
	boundary[0] = true
	for i := range wire {
		if !boundary[i] {
			continue
		}
		for _, writes := range sequences {
			end := i + len(writes)
			if end <= len(wire) && slices.Equal(wire[i:end], writes) {
				boundary[end] = true
			}
		}
	}
	return boundary[len(wire)]
}

// Middleware can propagate an intermediate decision different from both
// the staged and final priority. Only on a propagated selector change,
// replay the supported priorities without changing the live span.
func replaySelectors(span *tracer.Span, items map[string]string, wire metadata.MD, observe func(*int, metadata.MD)) metadata.MD {
	fields := metadata.MD{}
	sequences := make(map[string][][]string)
	collect := func(previous *int) {
		md := injectSnapshot(span, items, previous)
		if md == nil {
			return
		}
		if observe != nil {
			observe(previous, md)
		}
		for key, values := range md {
			// gRPC can append the entire sequence. Only accept provisional
			// writes as part of an exact match, never in isolation.
			if len(wire[key]) > 1 && len(values) > 0 && len(wire[key]) >= len(values) {
				sequences[key] = append(sequences[key], values)
			}
			if len(values) != 0 {
				fields[key] = append(fields[key], values[len(values)-1])
			}
		}
	}
	// Only the live trace has the actual decision maker and trace tags.
	collect(nil)
	for _, priority := range []int{ext.PriorityUserReject, ext.PriorityAutoReject, ext.PriorityAutoKeep, ext.PriorityUserKeep} {
		collect(&priority)
	}
	for key, writes := range sequences {
		if completeWrites(wire[key], writes) {
			for _, value := range wire[key] {
				if !slices.Contains(fields[key], value) {
					fields[key] = append(fields[key], value)
				}
			}
		}
	}
	return fields
}

func variedBaggage(items map[string]string, selected baggageValues) map[string]string {
	probe := maps.Clone(items)
	for name, item := range items {
		if selected[item] {
			probe[name] = variedValue(item)
		}
	}
	return probe
}

// Vary the payload without growing it beyond a serializer's byte limit.
// Change both ends, including values already starting with probe text.
func variedValue(item string) string {
	if item == "" {
		// Use a nonempty probe to distinguish a copy from a constant
		// presence marker. A missing replay is still inconclusive.
		return "1"
	}
	b := []byte(item)
	for i, ch := range b {
		switch {
		case ch >= '0' && ch <= '9':
			b[i] = '0' + (ch-'0'+1)%10
		case ch >= 'A' && ch <= 'Z':
			b[i] = 'A' + (ch-'A'+1)%26
		case ch >= 'a' && ch <= 'z':
			b[i] = 'a' + (ch-'a'+1)%26
		default:
			b[i] = 'x'
		}
	}
	return string(b)
}

// Index once per batch, not once per emitted header.
type baggageValues map[string]bool

func indexBaggage(items map[string]string) baggageValues {
	values := make(baggageValues, len(items))
	for _, item := range items {
		values[item] = true
	}
	return values
}

func (values baggageValues) selectValue(value string, selected baggageValues) bool {
	// The same wire value may be a literal item and an escaped copy
	// of another item. Vary both and use the same lookup on retry.
	literal := values[value]
	if literal {
		selected[value] = true
	}
	if decoded, err := url.PathUnescape(value); err == nil && values[decoded] {
		selected[decoded] = true
		return true
	}
	return literal
}

func (c *samplingCarrier) includeReinjectedMarkers() {
	for key, values := range c.reinjected {
		wire := c.outgoing[key]
		if len(c.before[key]) == 0 && len(wire) > 0 && slices.Contains(values, wire[0]) {
			c.missing[key] = wire[:1]
		}
	}
}

// A delegated propagator can copy baggage under any alias on keep.
// Probe all candidates together, regardless of the number of items.
func (c *samplingCarrier) preserveAliases(span *tracer.Span) {
	c.checkAliases(span, c.items, false)
	if c.reinjected != nil {
		c.checkAliases(span, c.stagedItems, true)
	}
}

// Probe retained fields against the selector that emitted them.
func (c *samplingCarrier) checkAliases(span *tracer.Span, baggage map[string]string, previous bool) {
	if len(baggage) == 0 {
		return
	}
	items := indexBaggage(baggage)
	candidates := make(baggageValues)
	var aliases []string
	for key, values := range c.missing {
		wire := c.outgoing[key]
		if len(values) == 0 || len(wire) == 0 || wire[0] != values[0] || key == tracer.DefaultBaggageHeader {
			continue
		}
		onlyStaged := c.reinjected != nil && len(c.reinjected[key]) == 0
		if previous != onlyStaged {
			continue
		}
		if items.selectValue(wire[0], candidates) {
			aliases = append(aliases, key)
		}
	}
	if len(aliases) == 0 {
		return
	}
	probe := variedBaggage(baggage, candidates)
	markers := replaySelectors(span, probe, nil, nil)
	// A copy of the selector itself may have participated in the batch.
	// Retry only missing payloads, restoring the other selectors. This
	// keeps the number of replays independent of the baggage count.
	retry := make(baggageValues)
	replacements := make(map[string]string, len(candidates))
	for name, item := range baggage {
		if candidates[item] {
			replacements[item] = strings.ToLower(probe[name])
		}
	}
	for _, key := range aliases {
		if len(markers[key]) != 0 {
			continue
		}
		// A selector can also equal the payload. Compare the moved
		// field without touching a pre-existing application key.
		value := c.outgoing[key][0]
		if replacement := replacements[value]; value != "" && replacement != "" {
			moved := strings.ReplaceAll(key, strings.ToLower(value), replacement)
			if len(c.before[moved]) == 0 && len(c.reinjected[moved]) == 0 &&
				len(c.outgoing[moved]) == 0 && len(markers[moved]) != 0 {
				markers[key] = markers[moved]
				continue
			}
		}
		items.selectValue(value, retry)
	}
	// If a selector and an exact-match alias both vanished, keep
	// selectors embedded in the missing keys stable for the retry.
	if len(retry) > 1 {
		for _, key := range aliases {
			if len(markers[key]) == 0 {
				for token := range strings.SplitSeq(key, "-") {
					if token != c.outgoing[key][0] {
						delete(retry, token)
					}
				}
			}
		}
	}
	if len(retry) > 0 && len(retry) < len(candidates) {
		replayed := replaySelectors(span, variedBaggage(baggage, retry), nil, nil)
		for _, key := range aliases {
			value := c.outgoing[key][0]
			decoded, err := url.PathUnescape(value)
			if len(markers[key]) == 0 && (retry[value] || (err == nil && retry[decoded])) {
				markers[key] = replayed[key]
			}
		}
	}
	for _, key := range aliases {
		value := c.outgoing[key][0]
		if slices.Contains(markers[key], value) {
			continue
		}
		// A lone alias cannot corroborate itself. Require a companion
		// route that survives the drop, or a companion plus a distinct
		// route-specific marker when both copies disappear together.
		if route, ok := baggage["route"]; ok && value == route && strings.TrimPrefix(key, "x-") == "keep-route" {
			source := c.before
			if !previous && c.reinjected != nil {
				source = c.reinjected
			}
			marker := "keep-" + strings.ToLower(strings.ReplaceAll(route, " ", "-"))
			if slices.Contains(source["x-route"], route) && ((c.routeRetained && slices.Contains(c.outgoing["x-route"], route)) ||
				(marker != key && len(source[marker]) != 0)) {
				continue
			}
		}
		delete(c.missing, key)
	}
}

// Another interceptor may have changed the span since Kratos injected it.
func refreshSampling(ctx context.Context, span *tracer.Span, before, reinjected metadata.MD, items, stagedItems map[string]string, priority int, manual bool) context.Context {
	md, _ := metadata.FromOutgoingContext(ctx)
	fields := metadata.MD{}
	carrier := &samplingCarrier{
		MDCarrier: grpcutil.MDCarrier(fields), outgoing: md, items: items, stagedItems: stagedItems,
		before: before, reinjected: reinjected, missing: maps.Clone(before),
	}
	// Replay appends every write, but Kratos staged only the final one.
	// Normalize before probing aliases as well as removing vanished fields.
	for key, values := range carrier.missing {
		if len(values) > 1 {
			carrier.missing[key] = values[len(values)-1:]
		}
	}
	carrier.includeReinjectedMarkers()
	if err := tracer.Inject(span.Context(), carrier); err != nil {
		return ctx
	}
	carrier.preserveAliases(span)
	const tags = "x-datadog-tags"
	if fields[tags] != nil || before[tags] != nil {
		// Custom propagators without a Datadog configuration may still
		// emit tags. Use a conservative bound only in that case.
		if carrier.maxTagsLen == 0 {
			for _, values := range [][]string{md[tags], fields[tags]} {
				for _, value := range values {
					carrier.maxTagsLen = max(carrier.maxTagsLen, len(value))
				}
			}
		}
		fields[tags] = samplingTags(md[tags], fields[tags], carrier.maxTagsLen)
	}
	// A custom propagator may express keep solely by a field's presence.
	// Remove a vanished marker only if the outgoing value is still ours.
	for key, staged := range carrier.missing {
		if _, emitted := fields[key]; emitted || key == tracer.DefaultBaggageHeader || len(staged) == 0 {
			continue
		}
		wire := md[key]
		if len(wire) == 0 || slices.ContainsFunc(wire, func(v string) bool { return v != staged[0] }) {
			continue
		}
		if !carrier.baggageField(key, staged[0]) {
			fields[key] = nil
			carrier.stateChanged = true
		}
	}
	if current, _ := span.Context().SamplingPriority(); !manual && current == priority && !carrier.stateChanged && len(carrier.customChanges) == 0 {
		return ctx
	}
	if md == nil {
		md = metadata.MD{}
	}
	changed := false
	for key, values := range fields {
		if slices.Equal(md[key], values) {
			continue
		}
		if len(values) == 0 {
			delete(md, key)
		} else {
			md[key] = values
		}
		changed = true
	}
	if !changed {
		return ctx
	}
	return metadata.NewOutgoingContext(ctx, md)
}

func (cfg *config) classifyError(method string, err error) (codes.Code, bool) {
	if errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) {
		return codes.OK, false
	}
	code := status.Code(err)
	return code, cfg.shouldRecordError(method, err, code)
}

func (cfg *config) shouldRecordError(method string, err error, code codes.Code) bool {
	return code != codes.OK && !cfg.nonErrorCodes[code] && (cfg.errCheck == nil || cfg.errCheck(method, err))
}

func (cfg *config) tagErrorDetails(span *tracer.Span, err error) {
	if !cfg.withErrorDetailTags || err == nil {
		return
	}
	if e, ok := status.FromError(err); ok {
		for i, d := range e.Details() {
			if d, ok := d.(proto.Message); ok {
				s := protoimpl.X.MessageStringOf(d)
				span.SetTag(tagStatusDetailsPrefix+fmt.Sprintf("_%d", i), s)
			}
		}
	}
}

func finishWithError(span *tracer.Span, err error, method string, cfg *config) {
	errcode, record := cfg.classifyError(method, err)
	if !record {
		err = nil
	}
	span.SetTag(tagCode, errcode.String())
	cfg.tagErrorDetails(span, err)

	// only allocate finishOptions if needed, and allocate the exact right size
	var finishOptions []tracer.FinishOption
	if err != nil {
		if cfg.noDebugStack {
			finishOptions = []tracer.FinishOption{tracer.WithError(err), tracer.NoDebugStack()}
		} else {
			finishOptions = []tracer.FinishOption{tracer.WithError(err)}
		}
	}
	span.Finish(finishOptions...)
}
