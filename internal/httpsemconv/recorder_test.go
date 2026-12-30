// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package httpsemconv

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

type namedRecorder struct {
	Recorder
	name string
}

func TestRegister(t *testing.T) {
	assert.Nil(t, Get())

	unregisterFirst := Register(namedRecorder{name: "first"})
	assert.Equal(t, namedRecorder{name: "first"}, Get())

	unregisterSecond := Register(namedRecorder{name: "second"})
	unregisterFirst()
	assert.Equal(t, namedRecorder{name: "second"}, Get(), "a replaced recorder must not clear its successor")

	unregisterSecond()
	assert.Nil(t, Get())
}
