// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package mongo

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.mongodb.org/mongo-driver/v2/event"
)

func TestPeerInfo(t *testing.T) {
	for _, tc := range []struct {
		connectionID string
		host, port   string
	}{
		{"localhost:27017[-1]", "localhost", "27017"},
		{"db.example.com:27018[-12]", "db.example.com", "27018"},
		{"10.0.0.5:27019[-3]", "10.0.0.5", "27019"},
		{"[::1]:27017[-3]", "::1", "27017"},
		{"[2001:db8::2]:28000[-7]", "2001:db8::2", "28000"},
		{"mongo[-2]", "mongo", "27017"},
	} {
		t.Run(tc.connectionID, func(t *testing.T) {
			host, port := peerInfo(&event.CommandStartedEvent{ConnectionID: tc.connectionID})
			assert.Equal(t, tc.host, host)
			assert.Equal(t, tc.port, port)
		})
	}
}
