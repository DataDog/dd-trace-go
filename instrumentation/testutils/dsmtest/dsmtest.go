// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package dsmtest

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/DataDog/sketches-go/ddsketch"
	"github.com/DataDog/sketches-go/ddsketch/pb/sketchpb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/internal/datastreams"
)

const (
	HTTPIn  = "direction:in,type:http"
	HTTPOut = "direction:out,type:http"
	GRPCIn  = "direction:in,type:grpc"
	GRPCOut = "direction:out,type:grpc"

	Header = "Dd-Pathway-Ctx-Base64"
)

type Checkpoint struct {
	Tags           string
	Hash           uint64
	Parent         uint64
	Count          int
	EdgeLatency    float64
	PathwayLatency float64
	PayloadSize    float64
}

type Tracer struct {
	mocktracer.Tracer
	tb testing.TB
}

func Start(tb testing.TB) *Tracer {
	tb.Helper()
	tb.Setenv("DD_DATA_STREAMS_ENABLED", "true")
	return StartWithEnv(tb)
}

func StartWithEnv(tb testing.TB) *Tracer {
	tb.Helper()
	mt := mocktracer.Start()
	tb.Cleanup(mt.Stop)
	return &Tracer{Tracer: mt, tb: tb}
}

func (t *Tracer) Checkpoints() []Checkpoint {
	t.tb.Helper()
	sent, ok := t.Tracer.(interface {
		SentDSMPoints() []datastreams.StatsPoint
	})
	require.True(t.tb, ok)
	var all []Checkpoint
	for _, p := range sent.SentDSMPoints() {
		if p.TimestampType != datastreams.TimestampTypeCurrent {
			continue
		}
		count, edge := t.sketch(p.EdgeLatency)
		_, pathway := t.sketch(p.PathwayLatency)
		_, size := t.sketch(p.PayloadSize)
		c := Checkpoint{strings.Join(slices.Sorted(slices.Values(p.EdgeTags)), ","), p.Hash, p.ParentHash, count, edge, pathway, size}
		i := slices.IndexFunc(all, func(o Checkpoint) bool { return o.Hash == c.Hash })
		if i < 0 {
			all = append(all, c)
			continue
		}
		all[i].Count += c.Count
		all[i].EdgeLatency = max(all[i].EdgeLatency, c.EdgeLatency)
		all[i].PathwayLatency = max(all[i].PathwayLatency, c.PathwayLatency)
		all[i].PayloadSize = max(all[i].PayloadSize, c.PayloadSize)
	}
	return all
}

func (t *Tracer) sketch(data []byte) (count int, highest float64) {
	t.tb.Helper()
	var pb sketchpb.DDSketch
	require.NoError(t.tb, proto.Unmarshal(data, &pb))
	s, err := ddsketch.FromProto(&pb)
	require.NoError(t.tb, err)
	highest, err = s.GetMaxValue()
	require.NoError(t.tb, err)
	return int(s.GetCount()), highest
}

func (t *Tracer) Counts() map[string]int {
	t.tb.Helper()
	counts := map[string]int{}
	for _, c := range t.Checkpoints() {
		counts[c.Tags] += c.Count
	}
	return counts
}

func (t *Tracer) Only(tags string) Checkpoint {
	t.tb.Helper()
	var found []Checkpoint
	for _, c := range t.Checkpoints() {
		if c.Tags == tags {
			found = append(found, c)
		}
	}
	require.Len(t.tb, found, 1, "groups with the tags %s", tags)
	return found[0]
}

func (t *Tracer) SpanHashes(spanKind string) []string {
	t.tb.Helper()
	var hashes []string
	for _, s := range t.FinishedSpans() {
		if s.Tag("span.kind") == spanKind {
			hash, _ := s.Tag("pathway.hash").(string)
			hashes = append(hashes, hash)
		}
	}
	return hashes
}

func (c Checkpoint) SpanTag() string {
	return strconv.FormatUint(c.Hash, 10)
}

func HeaderHash(tb testing.TB, values []string) uint64 {
	tb.Helper()
	require.Len(tb, values, 1)
	p, _, err := datastreams.DecodeBase64(tb.Context(), values[0])
	require.NoError(tb, err)
	assert.NotZero(tb, p.GetHash())
	return p.GetHash()
}
