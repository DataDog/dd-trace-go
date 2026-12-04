// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package grpcutil // import "github.com/DataDog/dd-trace-go/contrib/google.golang.org/grpc/v2/internal/grpcutil"

import (
	"strings"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"

	"google.golang.org/grpc/metadata"
)

// MDCarrier implements tracer.TextMapWriter and tracer.TextMapReader on top
// of gRPC's metadata, allowing it to be used as a span context carrier for
// distributed tracing.
type MDCarrier metadata.MD

var _ tracer.TextMapWriter = (*MDCarrier)(nil)
var _ tracer.TextMapReader = (*MDCarrier)(nil)

// Get will return the first entry in the metadata at the given key.
func (mdc MDCarrier) Get(key string) string {
	if m := mdc[key]; len(m) > 0 {
		return m[0]
	}
	return ""
}

// normalizeMetadataKey validates key against gRPC's metadata key rules:
// non-empty ASCII consisting only of [0-9a-z_.-] (case-insensitive) and
// returns its lowercased form. Already-lowercase valid keys take a single pass
// with zero allocations. Keys outside this set (for example, legacy
// ot-baggage-* headers derived from opaque W3C baggage keys containing '%' or
// other RFC 7230 token characters) cause gRPC to fail the outbound call with
// codes.Internal and return ("", false).
func normalizeMetadataKey(key string) (string, bool) {
	if key == "" {
		return "", false
	}
	hasUpper := false
	for i := 0; i < len(key); i++ {
		c := key[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '_' {
			continue
		}
		if c >= 'A' && c <= 'Z' {
			hasUpper = true
			continue
		}
		return "", false
	}
	if !hasUpper {
		return key, true
	}
	return strings.ToLower(key), true
}

// Set adds val under the lowercased metadata key, matching gRPC's metadata
// implementation. Keys that gRPC cannot represent as metadata names are
// omitted so they cannot fail an outbound call.
func (mdc MDCarrier) Set(key, val string) {
	k, ok := normalizeMetadataKey(key) // as per google.golang.org/grpc/metadata/metadata.go
	if !ok {
		return
	}
	mdc[k] = append(mdc[k], val)
}

// MDWriter implements tracer.TextMapWriter and tracer.TextMapReader on top of
// gRPC's metadata.MD, batching single-value slice allocations from a small
// inline slab to reduce per-RPC allocations during outbound context injection.
type MDWriter struct {
	md   metadata.MD
	slab [8]string
	n    int
}

var _ tracer.TextMapWriter = (*MDWriter)(nil)
var _ tracer.TextMapReader = (*MDWriter)(nil)

// NewMDWriter initializes an MDWriter backed by md.
func NewMDWriter(md metadata.MD) MDWriter {
	return MDWriter{md: md}
}

// Set adds val under the lowercased metadata key, matching MDCarrier.Set.
// New single-value entries are backed by a 3-index subslice of w.slab so any
// later append to the slice allocates independently without aliasing w.slab.
func (w *MDWriter) Set(key, val string) {
	k, ok := normalizeMetadataKey(key)
	if !ok {
		return
	}
	if existing := w.md[k]; existing == nil && w.n < len(w.slab) {
		i := w.n
		w.n++
		w.slab[i] = val
		w.md[k] = w.slab[i : i+1 : i+1]
	} else {
		w.md[k] = append(existing, val)
	}
}

// ForeachKey iterates over all key/value pairs in the underlying metadata.
func (w *MDWriter) ForeachKey(handler func(key, val string) error) error {
	return MDCarrier(w.md).ForeachKey(handler)
}

// ForeachKey will iterate over all key/value pairs in the metadata.
func (mdc MDCarrier) ForeachKey(handler func(key, val string) error) error {
	for k, vs := range mdc {
		for _, v := range vs {
			if err := handler(k, v); err != nil {
				return err
			}
		}
	}
	return nil
}
