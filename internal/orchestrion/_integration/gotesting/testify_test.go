// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package gotesting

import (
	"testing"

	"github.com/stretchr/testify/suite"
)

type testifySuite struct {
	suite.Suite
}

func (s *testifySuite) TestFirst() {
	s.Equal(1, 1)
}

func (s *testifySuite) TestSecond() {
	s.True(true)
}

func TestTestifySuite(t *testing.T) {
	suite.Run(t, new(testifySuite))
}
