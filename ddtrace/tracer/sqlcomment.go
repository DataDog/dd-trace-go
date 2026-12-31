// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package tracer

import (
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	internalconfig "github.com/DataDog/dd-trace-go/v2/internal/config"
	"github.com/DataDog/dd-trace-go/v2/internal/datastreams"
	"github.com/DataDog/dd-trace-go/v2/internal/globalconfig"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
	"github.com/DataDog/dd-trace-go/v2/internal/processtags"
	"github.com/DataDog/dd-trace-go/v2/internal/samplernames"
)

// DBMPropagationMode represents the mode of dbm propagation.
//
// Note that enabling sql comment propagation results in potentially confidential data (service names)
// being stored in the databases which can then be accessed by other 3rd parties that have been granted
// access to the database.
type DBMPropagationMode string

const (
	// DBMPropagationModeUndefined represents the dbm propagation mode not being set. This is the same as DBMPropagationModeDisabled.
	DBMPropagationModeUndefined DBMPropagationMode = ""
	// DBMPropagationModeDisabled represents the dbm propagation mode where all propagation is disabled.
	DBMPropagationModeDisabled DBMPropagationMode = "disabled"
	// DBMPropagationModeService represents the dbm propagation mode where only service tags (name, env, version) are propagated to dbm.
	DBMPropagationModeService DBMPropagationMode = "service"
	// DBMPropagationModeFull represents the dbm propagation mode where both service tags and tracing tags are propagated. Tracing tags include span id, trace id and the sampled flag.
	DBMPropagationModeFull DBMPropagationMode = "full"
	// DBMPropagationModeDynamicService is like DBMPropagationModeService but also injects a
	// base service hash (ddsh) and tags the span with _dd.propagated_hash. It does not inject
	// traceparent. The hash is only injected once process tags are enabled
	// (DD_EXPERIMENTAL_PROPAGATE_PROCESS_TAGS_ENABLED) and the Agent has returned a container
	// tags hash; until then this mode behaves like DBMPropagationModeService.
	DBMPropagationModeDynamicService DBMPropagationMode = "dynamic_service"
)

// Key names for SQL comment tags.
const (
	sqlCommentTraceParent   = "traceparent"
	sqlCommentParentService = "ddps"
	sqlCommentDBService     = "dddbs"
	sqlCommentParentVersion = "ddpv"
	sqlCommentEnv           = "dde"
	// These keys are for the database we are connecting to, instead of the service we are running in.
	// "Peer" is the OpenTelemetry nomenclature for "thing I am talking to"
	sqlCommentPeerHostname = "ddh"
	sqlCommentPeerDBName   = "dddb"
	// This is for when peer.service is explicitly set as a tag
	sqlCommentPeerService = "ddprs"
	sqlCommentBaseHash    = "ddsh"
)

// Current trace context version (see https://www.w3.org/TR/trace-context/#version)
const w3cContextVersion = "00"

// SQLCommentCarrier is a carrier implementation that injects a span context in a SQL query in the form
// of a sqlcommenter formatted comment prepended to the original query text.
// See https://google.github.io/sqlcommenter/spec/ for more details.
type SQLCommentCarrier struct {
	Query          string
	Mode           DBMPropagationMode
	DBServiceName  string
	SpanID         uint64
	PeerDBHostname string
	PeerDBName     string
	PeerService    string
	BaseHash       string
}

// Inject injects a span context in the carrier's Query field as a comment.
func (c *SQLCommentCarrier) Inject(ctx *SpanContext) error {
	c.inject(ctx, now())
	return nil
}

// InjectForSpan injects a SQL comment and returns the ID option for the SQL span
// that will be created after the driver returns. Use start as the span start time.
func (c *SQLCommentCarrier) InjectForSpan(ctx *SpanContext, start time.Time) StartSpanOption {
	upper := c.inject(ctx, start.UnixNano())
	if ctx != nil || c.Mode != DBMPropagationModeFull {
		return WithSpanID(c.SpanID)
	}
	// Keep the ID sent to the database even if the tracer is restarted with a
	// different trace ID width while the driver is running.
	id := c.SpanID
	return func(cfg *StartSpanConfig) {
		cfg.SpanID = id
		cfg.rootTraceIDUpper = &upper
	}
}

func (c *SQLCommentCarrier) inject(ctx *SpanContext, start int64) uint64 {
	var upper uint64
	c.SpanID = generateSpanID(start)
	tags := make(map[string]string)
	mode := c.Mode
	if mode == DBMPropagationModeFull && ctx == nil && traceID128BitEnabled.Load() {
		// The SQL span starts after the driver returns. Its root trace ID
		// uses the original start time and the span ID reserved here.
		var id traceID
		upper = rootTraceIDUpper(start)
		id.SetUpper(upper)
		id.SetLower(c.SpanID)
		tid := id.HexEncoded()
		tags[sqlCommentTraceParent] = w3cContextVersion + "-" + tid + "-" + tid[16:] + "-00"
		mode = DBMPropagationModeService // Only service tags remain to be injected.
	}
	switch mode {
	case DBMPropagationModeUndefined:
		fallthrough
	case DBMPropagationModeDisabled:
		return 0
	case DBMPropagationModeFull:
		var sampled int64
		traceID := c.SpanID
		if ctx != nil {
			if sp, ok := ctx.SamplingPriority(); ok && sp > 0 {
				sampled = 1
			}
			traceID = ctx.traceID.Lower()
		}
		tags[sqlCommentTraceParent] = encodeTraceParent(traceID, c.SpanID, sampled)
		c.injectServiceTags(ctx, tags)
	case DBMPropagationModeDynamicService:
		if hash := computeBaseHash(); hash != "" {
			tags[sqlCommentBaseHash] = hash
			c.BaseHash = hash
		}
		c.injectServiceTags(ctx, tags)
	case DBMPropagationModeService:
		c.injectServiceTags(ctx, tags)
	}
	c.Query = commentQuery(c.Query, tags)
	return upper
}

func (c *SQLCommentCarrier) injectServiceTags(ctx *SpanContext, tags map[string]string) {
	if ctx != nil {
		spanSnapshot := ctx.getSpanSnapshot()
		if spanSnapshot.env != "" {
			tags[sqlCommentEnv] = spanSnapshot.env
		}
		if spanSnapshot.version != "" {
			tags[sqlCommentParentVersion] = spanSnapshot.version
		}
		if spanSnapshot.peerService != "" {
			tags[sqlCommentPeerService] = spanSnapshot.peerService
		}
	}
	if c.PeerDBName != "" {
		tags[sqlCommentPeerDBName] = c.PeerDBName
	}
	if c.PeerDBHostname != "" {
		tags[sqlCommentPeerHostname] = c.PeerDBHostname
	}
	if tags[sqlCommentPeerService] == "" && c.PeerService != "" {
		tags[sqlCommentPeerService] = c.PeerService
	}
	if globalconfig.ServiceName() != "" {
		tags[sqlCommentParentService] = globalconfig.ServiceName()
	}
	tags[sqlCommentDBService] = c.DBServiceName
}

type baseHashEntry struct {
	containerHash string
	result        string
}

var cachedBaseHash atomic.Pointer[baseHashEntry]

// computeBaseHash returns the DBM base hash as a signed decimal string.
func computeBaseHash() string {
	svc := globalconfig.ServiceName()
	if svc == "" {
		return ""
	}
	pTags := processtags.GlobalTags()
	if pTags == nil {
		return ""
	}
	containerTagsHash := processtags.ContainerTagsHash()
	if containerTagsHash == "" {
		return ""
	}
	// The cache is keyed only on containerTagsHash, yet the result also depends on svc, env
	// and process tags. This is safe because those are assumed immutable for the cache's
	// lifetime: svc/env are installed during newTracer and process tags are stable, while
	// resetBaseHashCache() runs on every Start to drop stale values across tracer restarts.
	if entry := cachedBaseHash.Load(); entry != nil && entry.containerHash == containerTagsHash {
		return entry.result
	}
	env := internalconfig.Get().Env()
	result := strconv.FormatInt(int64(datastreams.BaseHash(svc, env, pTags.Slice(), containerTagsHash)), 10)
	cachedBaseHash.Store(&baseHashEntry{containerHash: containerTagsHash, result: result})
	return result
}

func resetBaseHashCache() {
	cachedBaseHash.Store(nil)
}

// encodeTraceParent encodes trace parent as per the w3c trace context spec (https://www.w3.org/TR/trace-context/#version).
func encodeTraceParent(traceID uint64, spanID uint64, sampled int64) string {
	var b strings.Builder
	// traceparent has a fixed length of 55:
	// 2 bytes for the version, 32 for the trace id, 16 for the span id, 2 for the sampled flag and 3 for separators
	b.Grow(55)
	b.WriteString(w3cContextVersion)
	b.WriteRune('-')
	tid := strconv.FormatUint(traceID, 16)
	for i := 0; i < 32-len(tid); i++ {
		b.WriteRune('0')
	}
	b.WriteString(tid)
	b.WriteRune('-')
	sid := strconv.FormatUint(spanID, 16)
	for i := 0; i < 16-len(sid); i++ {
		b.WriteRune('0')
	}
	b.WriteString(sid)
	b.WriteRune('-')
	b.WriteRune('0')
	b.WriteString(strconv.FormatInt(sampled, 16))
	return b.String()
}

var (
	keyReplacer   = strings.NewReplacer(" ", "%20", "!", "%21", "#", "%23", "$", "%24", "%", "%25", "&", "%26", "'", "%27", "(", "%28", ")", "%29", "*", "%2A", "+", "%2B", ",", "%2C", "/", "%2F", ":", "%3A", ";", "%3B", "=", "%3D", "?", "%3F", "@", "%40", "[", "%5B", "]", "%5D")
	valueReplacer = strings.NewReplacer(" ", "%20", "!", "%21", "#", "%23", "$", "%24", "%", "%25", "&", "%26", "'", "%27", "(", "%28", ")", "%29", "*", "%2A", "+", "%2B", ",", "%2C", "/", "%2F", ":", "%3A", ";", "%3B", "=", "%3D", "?", "%3F", "@", "%40", "[", "%5B", "]", "%5D", "'", "\\'")
)

// commentQuery returns the given query with the tags from the SQLCommentCarrier applied to it as a
// prepended SQL comment. The format of the comment follows the sqlcommenter spec.
// See https://google.github.io/sqlcommenter/spec/ for more details.
func commentQuery(query string, tags map[string]string) string {
	if len(tags) == 0 {
		return ""
	}
	var b strings.Builder
	// the sqlcommenter specification dictates that tags should be sorted. Since we know all injected keys,
	// we skip a sorting operation by specifying the order of keys statically
	orderedKeys := []string{sqlCommentDBService, sqlCommentEnv, sqlCommentParentService, sqlCommentParentVersion, sqlCommentBaseHash, sqlCommentTraceParent, sqlCommentPeerHostname, sqlCommentPeerDBName, sqlCommentPeerService}
	first := true
	for _, k := range orderedKeys {
		if v, ok := tags[k]; ok {
			// we need to URL-encode both keys and values and escape single quotes in values
			// https://google.github.io/sqlcommenter/spec/
			key := keyReplacer.Replace(k)
			val := valueReplacer.Replace(v)
			if first {
				b.WriteString("/*")
			} else {
				b.WriteRune(',')
			}
			b.WriteString(key)
			b.WriteRune('=')
			b.WriteRune('\'')
			b.WriteString(val)
			b.WriteRune('\'')
			first = false
		}
	}
	if b.Len() == 0 {
		return query
	}
	b.WriteString("*/")
	if query == "" {
		return b.String()
	}
	log.Debug("Injected sql comment: %s", b.String())
	b.WriteRune(' ')
	b.WriteString(query)
	return b.String()
}

// Extract parses for key value attributes in a sql query injected with trace information in order to build a span context
func (c *SQLCommentCarrier) Extract() (*SpanContext, error) {
	var ctx *SpanContext
	// There may be multiple comments within the sql query, so we must identify which one contains trace information.
	// We look at each comment until we find one that contains a traceparent
	if traceComment, found := findTraceComment(c.Query); found {
		var err error
		if ctx, err = spanContextFromTraceComment(traceComment); err != nil {
			return nil, err
		}
	} else {
		return nil, ErrSpanContextNotFound
	}
	if ctx.traceID.Empty() || ctx.spanID == 0 {
		return nil, ErrSpanContextNotFound
	}
	return ctx, nil
}

// spanContextFromTraceComment looks for specific kv pairs in a comment containing trace information.
// It returns a span context with the appropriate attributes
func spanContextFromTraceComment(c string) (*SpanContext, error) {
	var ctx SpanContext
	kvs := strings.SplitSeq(c, ",")
	for unparsedKV := range kvs {
		splitKV := strings.Split(unparsedKV, "=")
		if len(splitKV) != 2 {
			return nil, ErrSpanContextCorrupted
		}
		key := splitKV[0]
		value := strings.Trim(splitKV[1], "'")
		switch key {
		case sqlCommentTraceParent:
			traceIDLower, traceIDUpper, spanID, sampled, err := decodeTraceParent(value)
			if err != nil {
				return nil, err
			}
			ctx.traceID.SetLower(traceIDLower)
			ctx.traceID.SetUpper(traceIDUpper)
			ctx.spanID = spanID
			ctx.setSamplingPriority(sampled, samplernames.Unknown)
		default:
		}
	}
	ctx.traceID.cacheHex()
	return &ctx, nil
}

// decodeTraceParent decodes trace parent as per the w3c trace context spec (https://www.w3.org/TR/trace-context/#version).
// this also supports decoding traceparents from open telemetry sql comments which are 128 bit
func decodeTraceParent(traceParent string) (traceIDLower uint64, traceIDUpper uint64, spanID uint64, sampled int, err error) {
	if len(traceParent) < 55 {
		return 0, 0, 0, 0, ErrSpanContextCorrupted
	}
	version := traceParent[0:2]
	switch version {
	case w3cContextVersion:
		if traceIDUpper, err = strconv.ParseUint(traceParent[3:19], 16, 64); err != nil {
			return 0, 0, 0, 0, ErrSpanContextCorrupted
		}
		if traceIDLower, err = strconv.ParseUint(traceParent[19:35], 16, 64); err != nil {
			return 0, 0, 0, 0, ErrSpanContextCorrupted
		}
		if spanID, err = strconv.ParseUint(traceParent[36:52], 16, 64); err != nil {
			return 0, 0, 0, 0, ErrSpanContextCorrupted
		}
		if sampled, err = strconv.Atoi(traceParent[53:55]); err != nil {
			return 0, 0, 0, 0, ErrSpanContextCorrupted
		}
	default:
	}
	return traceIDLower, traceIDUpper, spanID, sampled, err
}

// findTraceComment looks for a sql comment that contains trace information by looking for the keyword traceparent
func findTraceComment(query string) (traceComment string, found bool) {
	startIndex := -1
	containsTrace := false
	keyLength := len(sqlCommentTraceParent)
	qLength := len(query)
	for i := 0; i < qLength-1; {
		if query[i] == '/' && query[i+1] == '*' {
			// look for leading /*
			startIndex = i
			i += 2
			containsTrace = false
		} else if query[i] == '*' && query[i+1] == '/' {
			// look for closing */
			if startIndex == -1 {
				// malformed comment, it did not have a leading /*
				return "", false
			}
			if !containsTrace {
				// ignore this comment, it was not a trace comment
				startIndex = -1
				i += 2
			} else {
				// do not return the query with the leading /* or trailing */
				return query[startIndex+2 : i], true
			}
		} else if !containsTrace && i+keyLength < qLength && query[i:i+keyLength] == sqlCommentTraceParent {
			// look for occurrence of keyword in the query if not yet found and make sure we don't go out of range
			containsTrace = true
			i += keyLength
		} else {
			i++
		}
	}
	return "", false
}
