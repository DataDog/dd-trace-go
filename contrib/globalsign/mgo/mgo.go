// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

// Package mgo provides functions and types which allow tracing of the MGO MongoDB client (https://github.com/globalsign/mgo).
//
// Deprecated: github.com/globalsign/mgo is unmaintained, please migrate to the official MongoDB driver
// https://github.com/mongodb/mongo-go-driver. This integration will be removed in a future release.
package mgo // import "github.com/DataDog/dd-trace-go/contrib/globalsign/mgo/v2"

import (
	"maps"
	"math"
	"net"
	"strings"

	"github.com/globalsign/mgo"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"
)

const componentName = "globalsign/mgo"

var instr *instrumentation.Instrumentation

func init() {
	instr = instrumentation.Load(instrumentation.PackageGlobalsignMgo)
}

// Dial opens a connection to a MongoDB server and configures it
// for tracing.
func Dial(url string, opts ...DialOption) (*Session, error) {
	session, err := mgo.Dial(url)
	if err != nil {
		return nil, err
	}
	version := "unknown"
	if info, err := session.BuildInfo(); err == nil {
		version = info.Version
	}

	tags := map[string]string{
		"mgo_version": version,
	}
	if ls := session.LiveServers(); len(ls) > 0 {
		tags["hosts"] = strings.Join(ls, ",")
		// Note that these are all currently known hosts that are alive
		// This is not guaranteed to be the exact server involved in the communication
		for _, addr := range ls {
			host, _, err := net.SplitHostPort(addr)
			if err == nil {
				tags[ext.NetworkDestinationName] = host
				break
			}
		}
	}
	s := &Session{
		Session: session,
		cfg:     newConfig(),
		tags:    tags,
	}
	for _, fn := range opts {
		fn.apply(s.cfg)
	}
	instr.Logger().Debug("contrib/globalsign/mgo: Dialing: %s, %#v", url, s.cfg)
	return s, err
}

// Session is an mgo.Session instance that will be traced.
type Session struct {
	*mgo.Session
	cfg  *mongoConfig
	tags map[string]string
}

func newChildSpanFromContext(cfg *mongoConfig, tags map[string]string) *tracer.Span {
	opts := []tracer.StartSpanOption{
		tracer.SpanType(ext.SpanTypeMongoDB),
		instrumentation.ServiceNameWithSource(cfg.serviceName, cfg.serviceSource),
		tracer.ResourceName(cfg.spanName),
		tracer.Tag(ext.Component, componentName),
		tracer.Tag(ext.DBSystem, ext.DBSystemMongoDB),
	}

	if _, ok := tags["createChild"]; !ok {
		opts = append(opts, tracer.Tag(ext.SpanKind, ext.SpanKindClient))
	}

	if !math.IsNaN(cfg.analyticsRate) {
		opts = append(opts, tracer.Tag(ext.EventSampleRate, cfg.analyticsRate))
	}
	span, _ := tracer.StartSpanFromContext(cfg.ctx, cfg.spanName, opts...)
	for key, value := range tags {
		span.SetTag(key, value)
	}
	return span
}

// newIterSpan starts the span for creating an iterator, which does not get a
// span.kind tag. It copies tags because queries share their collection's map.
func newIterSpan(cfg *mongoConfig, tags map[string]string) *tracer.Span {
	t := maps.Clone(tags)
	t["createChild"] = "true" // flag to tell newChildSpanFromContext not to set span.kind
	return newChildSpanFromContext(cfg, t)
}

// Run invokes and traces Session.Run
func (s *Session) Run(cmd interface{}, result interface{}) (err error) {
	span := newChildSpanFromContext(s.cfg, s.tags)
	err = s.Session.Run(cmd, result)
	span.Finish(tracer.WithError(err))
	return
}

// Database is an mgo.Database along with the data necessary for tracing.
type Database struct {
	*mgo.Database
	cfg  *mongoConfig
	tags map[string]string
}

// DB returns a new database for this Session.
func (s *Session) DB(name string) *Database {
	tags := make(map[string]string, len(s.tags)+1)
	for k, v := range s.tags {
		tags[k] = v
	}
	tags["name"] = name
	return &Database{
		Database: s.Session.DB(name),
		cfg:      s.cfg,
		tags:     tags,
	}
}

// C returns a new Collection from this Database.
func (db *Database) C(name string) *Collection {
	tags := make(map[string]string, len(db.tags)+1)
	for k, v := range db.tags {
		tags[k] = v
	}
	tags[ext.MongoDBCollection] = name
	return &Collection{
		Collection: db.Database.C(name),
		cfg:        db.cfg,
		tags:       tags,
	}
}

// Iter is an mgo.Iter instance that will be traced.
type Iter struct {
	*mgo.Iter
	cfg  *mongoConfig
	tags map[string]string
}

// Next invokes and traces Iter.Next
func (iter *Iter) Next(result interface{}) bool {
	span := newChildSpanFromContext(iter.cfg, iter.tags)
	r := iter.Iter.Next(result)
	span.Finish()
	return r
}

// For invokes and traces Iter.For
func (iter *Iter) For(result interface{}, f func() error) (err error) {
	span := newChildSpanFromContext(iter.cfg, iter.tags)
	err = iter.Iter.For(result, f)
	span.Finish(tracer.WithError(err))
	return err
}

// All invokes and traces Iter.All
func (iter *Iter) All(result interface{}) (err error) {
	span := newChildSpanFromContext(iter.cfg, iter.tags)
	err = iter.Iter.All(result)
	span.Finish(tracer.WithError(err))
	return err
}

// Close invokes and traces Iter.Close
func (iter *Iter) Close() (err error) {
	span := newChildSpanFromContext(iter.cfg, iter.tags)
	err = iter.Iter.Close()
	span.Finish(tracer.WithError(err))
	return err
}

// Bulk is an mgo.Bulk instance that will be traced.
type Bulk struct {
	*mgo.Bulk
	tags map[string]string
	cfg  *mongoConfig
}

// Run invokes and traces Bulk.Run
func (b *Bulk) Run() (result *mgo.BulkResult, err error) {
	span := newChildSpanFromContext(b.cfg, b.tags)
	result, err = b.Bulk.Run()
	span.Finish(tracer.WithError(err))

	return result, err
}
