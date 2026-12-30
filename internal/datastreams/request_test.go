// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package datastreams

import (
	"context"
	"encoding/base64"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRequestHashes(t *testing.T) {
	httpIn, httpOut := []string{"direction:in", "type:http"}, []string{"direction:out", "type:http"}
	grpcIn, grpcOut := []string{"direction:in", "type:grpc"}, []string{"direction:out", "type:grpc"}
	for _, tc := range []struct {
		name    string
		service string
		tags    []string
		parent  uint64
		want    uint64
	}{
		{"http out, parent 0", "service-a", httpOut, 0, 11849898521937609503},
		{"http in after http out", "service-b", httpIn, 11849898521937609503, 11291553564431990061},
		{"http out after http in", "service-b", httpOut, 11291553564431990061, 1707038938570633554},
		{"http in, parent 0", "service-b", httpIn, 0, 11375375775841093325},
		{"largest parent", "service-b", httpIn, 18446744073709551615, 15269273945615725685},
		{"non-ASCII service", "café", httpIn, 0, 9272693943626983658},
		{"grpc out, parent 0", "service-a", grpcOut, 0, 2543441123684456248},
		{"grpc in after grpc out", "service-b", grpcIn, 2543441123684456248, 14268339172143092818},
		{"grpc in after http out", "service-b", grpcIn, 11849898521937609503, 16758378654916900540},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, pathwayHash(nodeHash(tc.service, "test", tc.tags, nil, ""), tc.parent))
		})
	}
}

func TestDecodeRequestPathway(t *testing.T) {
	const hash uint64 = 11849898521937609503
	start, edge := time.UnixMilli(1794500000000), time.UnixMilli(1794500000250)
	now := edge.Add(time.Second)
	for _, tc := range []struct {
		name   string
		header string
		ok     bool
	}{
		{"normal", "H4OEGOxLc6SA5MeIumj058eIumg=", true},
		{"no padding", "H4OEGOxLc6SA5MeIumj058eIumg", true},
		{"extra bytes", "H4OEGOxLc6SA5MeIumj058eIumjXAQEBAQEBAQE=", true},
		{"empty", "", false},
		{"only padding", "====", false},
		{"not base64", "%%%not-base64%%%", false},
		{"nine bytes", "AQEBAQEBAQEB", false},
		{"second time cut off", "H4OEGOxLc6SA5MeIumg=", false},
		{"64 characters", "H4OEGOxLc6SA5MeIumj058eIumgAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", true},
		{"68 characters", "H4OEGOxLc6SA5MeIumj058eIumgAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", false},
		{"over 64 characters", "H4OEGOxLc6SA5MeIumj058eIumgAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, ok := decodeRequestPathway(tc.header, now)
			require.Equal(t, tc.ok, ok)
			if !tc.ok {
				return
			}
			assert.Equal(t, hash, p.hash)
			assert.True(t, start.Equal(p.pathwayStart))
			assert.True(t, edge.Equal(p.edgeStart))
		})
	}
}

func TestDecodeRequestPathwayFromTheFuture(t *testing.T) {
	now := time.UnixMilli(1794500000000)
	sent := Pathway{hash: 1, pathwayStart: now.Add(time.Minute), edgeStart: now.Add(time.Hour)}
	p, ok := decodeRequestPathway(sent.EncodeBase64(), now)
	require.True(t, ok)
	assert.True(t, now.Equal(p.pathwayStart))
	assert.True(t, now.Equal(p.edgeStart))

	sent = Pathway{hash: 1, pathwayStart: now.Add(-time.Hour), edgeStart: now.Add(time.Hour)}
	p, ok = decodeRequestPathway(sent.EncodeBase64(), now)
	require.True(t, ok)
	assert.True(t, now.Add(-time.Hour).Equal(p.pathwayStart))
	assert.True(t, now.Equal(p.edgeStart))
}

func TestDecodeRequestPathwayRandom(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for range 20_000 {
		data := make([]byte, r.Intn(48))
		r.Read(data)
		header := base64.StdEncoding.EncodeToString(data)
		if r.Intn(4) == 0 {
			header = string(data)
		}
		assert.NotPanics(t, func() { decodeRequestPathway(header, time.Now()) })
	}
}

func TestContextWithRequestPathway(t *testing.T) {
	sent := testPathway()
	p, ok := PathwayFromContext(ContextWithRequestPathway(sent.EncodeBase64()))
	require.True(t, ok)
	assert.Equal(t, sent, p)

	for _, header := range []string{"", "nope", strings.Repeat("A", 65)} {
		assert.Equal(t, context.Background(), ContextWithRequestPathway(header))
	}
}
