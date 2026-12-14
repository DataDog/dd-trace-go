// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package tracing

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
)

func TestSetConsumeDSMCheckpointCommitOffset(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	tr := NewTracer(KafkaConfig{ConsumerGroupID: "group-1"}, WithDataStreams())
	tr.SetConsumeDSMCheckpoint(&simpleMessage{topic: "notify", partition: 0, offset: 79})

	var commits []int64
	for _, b := range mt.SentDSMBacklogs() {
		if slices.Contains(b.Tags, "type:kafka_commit") {
			commits = append(commits, b.Value)
		}
	}
	assert.Equal(t, []int64{80}, commits)
}
