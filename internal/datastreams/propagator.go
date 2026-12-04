// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package datastreams

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"time"

	"github.com/DataDog/sketches-go/ddsketch/encoding"
)

type contextKey struct{}

var activePathwayKey = contextKey{}

const (
	// PropagationKeyBase64 is the key to use to propagate the pathway between services.
	PropagationKeyBase64 = "dd-pathway-ctx-base64"

	// maxEncodedPathwayLen is the maximum encoded byte length of a Pathway:
	// 8-byte hash + two varint64 millisecond timestamps (up to encoding.MaxVarLen64 bytes each).
	maxEncodedPathwayLen = 8 + 2*encoding.MaxVarLen64
	// maxBase64PathwayLen is base64.StdEncoding.EncodedLen(maxEncodedPathwayLen).
	maxBase64PathwayLen = (maxEncodedPathwayLen + 2) / 3 * 4
	// stackDecodeBase64Limit bounds inputs decoded into stack buffers in DecodeBase64.
	// 64 base64 bytes decode to at most 48 raw bytes, covering all standard pathways.
	stackDecodeBase64Limit = 64
	stackDecodeRawLen      = 48
)

// pathwayCtx carries a Pathway directly on the context node without boxing it
// into an interface value.
type pathwayCtx struct {
	context.Context
	pathway Pathway
}

func (c *pathwayCtx) Value(key any) any {
	if key == activePathwayKey {
		return &c.pathway
	}
	return c.Context.Value(key)
}

// putVarint64 writes v using the same zig-zag varint encoding as
// ddsketch/encoding.EncodeVarint64 (up to encoding.MaxVarLen64 bytes) directly
// into dst without taking a slice pointer that escapes to the heap.
func putVarint64(dst []byte, v int64) int {
	u := uint64((v >> 63) ^ (v << 1))
	n := 0
	for range encoding.MaxVarLen64 - 1 {
		if u < 0x80 {
			break
		}
		dst[n] = byte(u) | 0x80
		n++
		u >>= 7
	}
	dst[n] = byte(u)
	return n + 1
}

func (p Pathway) encodeInto(buf *[maxEncodedPathwayLen]byte) int {
	binary.LittleEndian.PutUint64(buf[:8], p.hash)
	n := 8
	n += putVarint64(buf[n:], p.pathwayStart/int64(time.Millisecond))
	n += putVarint64(buf[n:], p.edgeStart/int64(time.Millisecond))
	return n
}

// Encode encodes the pathway
func (p Pathway) Encode() []byte {
	var rawBuf [maxEncodedPathwayLen]byte
	n := p.encodeInto(&rawBuf)
	out := make([]byte, n)
	copy(out, rawBuf[:n])
	return out
}

// Decode decodes a pathway
func Decode(ctx context.Context, data []byte) (p Pathway, outCtx context.Context, err error) {
	if len(data) < 8 {
		return p, ctx, errors.New("hash smaller than 8 bytes")
	}
	p.hash = binary.LittleEndian.Uint64(data)
	data = data[8:]
	pathwayStart, err := encoding.DecodeVarint64(&data)
	if err != nil {
		return p, ctx, err
	}
	edgeStart, err := encoding.DecodeVarint64(&data)
	if err != nil {
		return p, ctx, err
	}
	p.pathwayStart = pathwayStart * int64(time.Millisecond)
	p.edgeStart = edgeStart * int64(time.Millisecond)
	return p, ContextWithPathway(ctx, p), nil
}

// EncodeBase64 encodes a pathway context into a string using base64 encoding.
func (p Pathway) EncodeBase64() string {
	var rawBuf [maxEncodedPathwayLen]byte
	nRaw := p.encodeInto(&rawBuf)
	var b64Buf [maxBase64PathwayLen]byte
	nB64 := base64.StdEncoding.EncodedLen(nRaw)
	base64.StdEncoding.Encode(b64Buf[:nB64], rawBuf[:nRaw])
	return string(b64Buf[:nB64])
}

// DecodeBase64 decodes a pathway context from a string using base64 encoding.
func DecodeBase64(ctx context.Context, str string) (p Pathway, outCtx context.Context, err error) {
	var data []byte
	if len(str) <= stackDecodeBase64Limit {
		var srcBuf [stackDecodeBase64Limit]byte
		var dstBuf [stackDecodeRawLen]byte
		nSrc := copy(srcBuf[:], str)
		nDst, err := base64.StdEncoding.Decode(dstBuf[:], srcBuf[:nSrc])
		if err != nil {
			return p, ctx, err
		}
		data = dstBuf[:nDst]
	} else {
		data, err = base64.StdEncoding.DecodeString(str)
		if err != nil {
			return p, ctx, err
		}
	}
	return Decode(ctx, data)
}

// ContextWithPathway returns a copy of the given context which includes the pathway p.
func ContextWithPathway(ctx context.Context, p Pathway) context.Context {
	if ctx == nil {
		panic("cannot create context from nil parent")
	}
	if pc, ok := ctx.(*pathwayCtx); ok {
		ctx = pc.Context
	}
	return &pathwayCtx{Context: ctx, pathway: p}
}

// PathwayFromContext returns the pathway contained in the given context, and whether a
// pathway is found in ctx.
func PathwayFromContext(ctx context.Context) (p Pathway, ok bool) {
	if ctx == nil {
		return p, false
	}
	if pc, ok := ctx.(*pathwayCtx); ok {
		return pc.pathway, true
	}
	if v, ok := ctx.Value(activePathwayKey).(*Pathway); ok {
		return *v, true
	}
	return p, false
}
