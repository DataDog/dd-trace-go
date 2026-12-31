// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

// Package mongo provides functions to trace the mongodb/mongo-go-driver package (https://github.com/mongodb/mongo-go-driver).
// It support v0.2.0 of github.com/mongodb/mongo-go-driver
//
// `NewMonitor` will return an event.CommandMonitor which is used to trace requests.
package mongo

import (
	"context"
	"fmt"
	"math"
	"net"
	"strings"
	"sync"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/event"
)

const componentName = "go.mongodb.org/mongo-driver/mongo"

var instr *instrumentation.Instrumentation

func init() {
	instr = instrumentation.Load(instrumentation.PackageMongoDriver)
}

type spanKey struct {
	ConnectionID string
	RequestID    int64
}

type monitor struct {
	sync.Mutex
	spans map[spanKey]*tracer.Span
	cfg   *config
	// spanCfg holds the tags that are constant for every command issued
	// through this monitor (span type, service, component, span kind,
	// db system/type, analytics rate). It is built once in NewMonitor and
	// merged into each request via WithStartSpanConfig, instead of
	// rebuilding a Tag() closure per tag on every command.
	spanCfg *tracer.StartSpanConfig
}

func (m *monitor) Started(ctx context.Context, evt *event.CommandStartedEvent) {
	hostname, port := peerInfo(evt)
	tags := map[string]any{
		ext.ResourceName:           "mongo." + evt.CommandName,
		ext.DBInstance:             evt.DatabaseName,
		ext.PeerHostname:           hostname,
		ext.NetworkDestinationName: hostname,
		ext.PeerPort:               port,
	}
	if m.cfg.maxQuerySize != 0 {
		b, _ := bson.MarshalExtJSON(evt.Command, false, false)
		if m.cfg.maxQuerySize > 0 {
			// Cap b before converting it: the tag would otherwise be a substring that
			// keeps the whole serialized command alive for the lifetime of the span.
			b = b[:min(len(b), m.cfg.maxQuerySize)]
		}
		query := string(b)
		if m.cfg.maxQuerySize > 0 {
			query = instrumentation.TruncateUTF8(query, m.cfg.maxQuerySize)
		}
		tags[m.cfg.spanName] = query
	}
	span, _ := tracer.StartSpanFromContext(ctx, m.cfg.spanName,
		tracer.WithTags(tags),
		tracer.WithStartSpanConfig(m.spanCfg),
	)
	key := spanKey{
		ConnectionID: evt.ConnectionID,
		RequestID:    evt.RequestID,
	}
	m.Lock()
	m.spans[key] = span
	m.Unlock()
}

func (m *monitor) Succeeded(_ context.Context, evt *event.CommandSucceededEvent) {
	m.Finished(&evt.CommandFinishedEvent, nil)
}

func (m *monitor) Failed(_ context.Context, evt *event.CommandFailedEvent) {
	m.Finished(&evt.CommandFinishedEvent, fmt.Errorf("%s", evt.Failure))
}

func (m *monitor) Finished(evt *event.CommandFinishedEvent, err error) {
	key := spanKey{
		ConnectionID: evt.ConnectionID,
		RequestID:    evt.RequestID,
	}
	m.Lock()
	span, ok := m.spans[key]
	if ok {
		delete(m.spans, key)
	}
	m.Unlock()
	if !ok {
		return
	}
	span.Finish(tracer.WithError(err))
}

// NewMonitor creates a new mongodb event CommandMonitor.
func NewMonitor(opts ...Option) *event.CommandMonitor {
	cfg := new(config)
	defaults(cfg)
	for _, opt := range opts {
		opt.apply(cfg)
	}
	instr.Logger().Debug("contrib/go.mongodb.org/mongo-driver/mongo: Creating Monitor: %#v", cfg)
	m := &monitor{
		spans:   make(map[spanKey]*tracer.Span),
		cfg:     cfg,
		spanCfg: newSpanConfig(cfg),
	}
	return &event.CommandMonitor{
		Started:   m.Started,
		Succeeded: m.Succeeded,
		Failed:    m.Failed,
	}
}

// newSpanConfig builds the base StartSpanConfig holding the tags that stay
// constant for every command issued through a monitor with the given config,
// so per-command calls don't need to rebuild them.
func newSpanConfig(cfg *config) *tracer.StartSpanConfig {
	opts := []tracer.StartSpanOption{
		tracer.SpanType(ext.SpanTypeMongoDB),
		instrumentation.ServiceNameWithSource(cfg.serviceName, cfg.serviceSource),
		tracer.Tag(ext.DBType, "mongo"),
		tracer.Tag(ext.Component, componentName),
		tracer.Tag(ext.SpanKind, ext.SpanKindClient),
		tracer.Tag(ext.DBSystem, ext.DBSystemMongoDB),
	}
	if !math.IsNaN(cfg.analyticsRate) {
		opts = append(opts, tracer.Tag(ext.EventSampleRate, cfg.analyticsRate))
	}
	return tracer.NewStartSpanConfig(opts...)
}

func peerInfo(evt *event.CommandStartedEvent) (hostname, port string) {
	// The connection ID has the form "<address>[-<n>]", where an IPv6 address is
	// itself wrapped in brackets, as in "[::1]:27017[-3]".
	addr := evt.ConnectionID
	if idx := strings.LastIndex(addr, "[-"); idx >= 0 {
		addr = addr[:idx]
	}
	if host, p, err := net.SplitHostPort(addr); err == nil {
		return host, p
	}
	return addr, "27017"
}
