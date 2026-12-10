// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package tracer

import (
	"fmt"
	"sort"
	"testing"

	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/internal/log"
)

// peerTagsForParity mirrors the agent /info peer_tags list (captured from
// Agent 7.80.3), trimmed to the keys the test scenarios use.
var peerTagsForParity = []string{
	"db.system", "db.name", "db.instance", "db.cassandra.contact.points",
	"messaging.system", "messaging.kafka.bootstrap.servers",
	"rpc.system", "rpc.service",
	"network.destination.name", "peer.hostname", "out.host", "peer.service",
	"bucketname", "queuename", "topicname", "streamname", "tablename",
	"_dd.base_service",
}

// groupedStats runs build against a fresh tracer and returns the grouped
// stats flushed at stop, normalized for comparison: duration-dependent
// fields are zeroed, everything else must match exactly.
func groupedStats(t *testing.T, filterAll bool, build func(trc *tracer)) []*pb.ClientGroupedStats {
	t.Helper()
	opts := []StartOption{WithLogger(log.DiscardLogger{})}
	if filterAll {
		opts = append(opts, WithFreeDrop(true), withFreeDropFilterAll())
	}
	trc, transport, _, stop, err := startTestTracer(t, opts...)
	require.NoError(t, err)
	af := trc.config.agent.load()
	af.peerTags = peerTagsForParity
	trc.config.agent.store(af)
	build(trc)
	stop()

	var out []*pb.ClientGroupedStats
	for _, p := range transport.Stats() {
		for _, b := range p.Stats {
			out = append(out, b.Stats...)
		}
	}
	for _, g := range out {
		g.Duration = 0
		g.OkSummary = nil
		g.ErrorSummary = nil
	}
	sort.Slice(out, func(i, j int) bool {
		return groupedStatsKey(out[i]) < groupedStatsKey(out[j])
	})
	return out
}

func groupedStatsKey(g *pb.ClientGroupedStats) string {
	return fmt.Sprintf("%s|%s|%s|%s|%s|%d|%s|%s|%s",
		g.Service, g.Name, g.Resource, g.Type, g.SpanKind, g.HTTPStatusCode, g.GRPCStatusCode, g.HTTPMethod, g.HTTPEndpoint)
}

// TestFreeDropStatsParity runs integration-shaped spans twice, once recording
// and once with every span non-recording, and requires the flushed client
// stats payloads to be identical, field by field. A difference means the
// whitelist is missing a key the stats path reads.
func TestFreeDropStatsParity(t *testing.T) {
	scenarios := map[string]func(trc *tracer){
		// instrumentation/httptrace server span, Datadog semantics.
		"httptrace": func(trc *tracer) {
			root := trc.StartSpan("http.request",
				Tag("span.type", "web"),
				Tag("_dd.measured", 1),
				Tag("component", "net/http"),
				Tag("span.kind", "server"),
				Tag("http.method", "GET"),
				Tag("http.url", "/io-bound?key=abc&data=foo"),
				Tag("http.useragent", "k6/0.46"),
				Tag("http.host", "go-prof-app:8080"),
				Tag("http.route", "/io-bound"),
				Tag("network.client.ip", "11.22.33.44"),
				Tag("http.request_id", "chaff-1"),
				Tag("custom.chaff", "drop-me"),
			)
			root.SetTag("http.status_code", 200)
			root.Finish()
		},
		// contrib/google.golang.org/grpc client span.
		"grpc": func(trc *tracer) {
			root := trc.StartSpan("root")
			child := trc.StartSpan("grpc.client",
				ChildOf(root.Context()),
				ServiceName("grpc-client"),
				Tag("component", "google.golang.org/grpc"),
				Tag("span.kind", "client"),
				Tag("peer.hostname", "grpc.svc"),
				Tag("out.host", "10.0.0.1"),
				Tag("out.port", 50051),
				Tag("grpc.target", "chaff"),
			)
			child.SetTag("rpc.grpc.status_code", "0")
			child.Finish()
			root.Finish()
		},
		// contrib/database/sql client span.
		"sql": func(trc *tracer) {
			root := trc.StartSpan("root")
			child := trc.StartSpan("sql.query",
				ChildOf(root.Context()),
				ServiceName("pgx.db"),
				Tag("component", "database/sql"),
				Tag("span.kind", "client"),
				Tag("db.system", "postgresql"),
				Tag("db.name", "users"),
				Tag("db.instance", "postgres"),
				Tag("out.host", "db"),
				Tag("sql.query_type", "Query"),
				Tag("db.user", "chaff"),
				ResourceName("SELECT * FROM users"),
			)
			child.Finish()
			root.Finish()
		},
		// contrib/redis/go-redis.v9 client span.
		"redis": func(trc *tracer) {
			root := trc.StartSpan("root")
			child := trc.StartSpan("redis.command",
				ChildOf(root.Context()),
				ServiceName("redis"),
				Tag("component", "redis/go-redis.v9"),
				Tag("span.kind", "client"),
				Tag("db.system", "redis"),
				Tag("out.host", "redis"),
				Tag("out.port", 6379),
				Tag("out.db", 0),
				Tag("db.user", "chaff"),
				Tag("db.redis.raw_command", "GET chaff"),
			)
			child.Finish()
			root.Finish()
		},
		// contrib/aws/aws-sdk-go-v2 client span (SQS).
		"aws": func(trc *tracer) {
			root := trc.StartSpan("root")
			child := trc.StartSpan("aws.request",
				ChildOf(root.Context()),
				ServiceName("sqs"),
				Tag("component", "aws-sdk-go-v2"),
				Tag("span.kind", "client"),
				Tag("aws_service", "SQS"),
				Tag("aws.service", "SQS"),
				Tag("region", "us-east-1"),
				Tag("aws.region", "us-east-1"),
				Tag("aws.operation", "SendMessage"),
				Tag("aws.partition", "aws"),
				Tag("queuename", "my-queue"),
				Tag("http.status_code", 200),
				Tag("http.method", "POST"),
				Tag("http.url", "https://sqs.us-east-1.amazonaws.com/"),
				Tag("aws.agent", "aws-sdk-go-v2/1.0"),
				Tag("aws.request_id", "chaff"),
			)
			child.Finish()
			root.Finish()
		},
	}

	for name, build := range scenarios {
		t.Run(name, func(t *testing.T) {
			recording := groupedStats(t, false, build)
			filtered := groupedStats(t, true, build)
			require.NotEmpty(t, recording, "scenario produced no stats")
			assert.Equal(t, recording, filtered)
		})
	}

	// The parity run above is only meaningful if the filter actually engages
	// and the peer-tag path is exercised.
	t.Run("filter engages", func(t *testing.T) {
		trc, _, _, stop, err := startTestTracer(t, WithLogger(log.DiscardLogger{}), WithFreeDrop(true), withFreeDropFilterAll())
		require.NoError(t, err)
		defer stop()
		s := trc.StartSpan("op", Tag("custom.chaff", "x"), Tag("http.method", "GET"), Tag("_dd.measured", 1))
		assert.True(t, s.nonRecording)
		_, ok := s.meta.Get("custom.chaff")
		assert.False(t, ok, "chaff key must be dropped")
		v, ok := s.meta.Get("http.method")
		assert.True(t, ok)
		assert.Equal(t, "GET", v)
		_, ok = s.metrics["custom.metric"]
		assert.False(t, ok, "custom metric must be dropped")
		m, mok := s.metrics["_dd.top_level"]
		assert.True(t, mok)
		assert.Equal(t, 1.0, m)
	})

	t.Run("peer tags exercised", func(t *testing.T) {
		got := groupedStats(t, true, scenarios["sql"])
		var child *pb.ClientGroupedStats
		for _, g := range got {
			if g.Name == "sql.query" {
				child = g
			}
		}
		require.NotNil(t, child)
		assert.Contains(t, child.PeerTags, "db.system:postgresql")
		assert.Contains(t, child.PeerTags, "db.name:users")
	})
}
