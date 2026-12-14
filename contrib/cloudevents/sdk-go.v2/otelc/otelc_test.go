// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package otelc

import (
	"context"
	"errors"
	"testing"

	cloudevents "github.com/cloudevents/sdk-go/v2"
	"github.com/cloudevents/sdk-go/v2/binding"
	"github.com/cloudevents/sdk-go/v2/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
)

type sender struct{}

func (sender) Send(context.Context, binding.Message, ...binding.Transformer) error {
	return nil
}

func TestWrapClient(t *testing.T) {
	t.Run("traced", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		c, err := WrapClient(client.New(sender{}))
		require.NoError(t, err)

		event := cloudevents.NewEvent()
		event.SetID("event-id")
		event.SetType("com.example.created")
		event.SetSource("https://example.test/source")
		require.True(t, cloudevents.IsACK(c.Send(context.Background(), event)))

		spans := mt.FinishedSpans()
		require.Len(t, spans, 1)
		assert.Equal(t, "cloudevents.send", spans[0].OperationName())
		assert.Equal(t, "com.example.created", spans[0].Tag("resource.name"))
	})

	t.Run("error", func(t *testing.T) {
		errOption := errors.New("option failed")
		c, err := WrapClient(client.New(sender{}, func(any) error { return errOption }))
		assert.Nil(t, c)
		assert.ErrorIs(t, err, errOption)
	})
}
