// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package internal

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSpanMetaMapHintAndReserve(t *testing.T) {
	// Ceiling of expectedEntries * (4/3) using integer arithmetic: (5*4+2)/3 == 7.
	assert.Equal(t, 7, metaMapHint)

	var sm SpanMeta
	sm.ReserveIfLargeEnough(8)
	assert.Nil(t, sm.m, "ReserveIfLargeEnough must stay lazy for n <= 8")

	sm.ReserveIfLargeEnough(9)
	require.NotNil(t, sm.m, "ReserveIfLargeEnough must pre-allocate for n > 8")

	sm.Set("k", "v")
	sm.ReserveIfLargeEnough(32)
	got, ok := sm.Get("k")
	assert.True(t, ok)
	assert.Equal(t, "v", got, "ReserveIfLargeEnough must not clobber existing entries")
}

func TestSpanMetaDeleteNilMap(t *testing.T) {
	t.Run("zero value", func(t *testing.T) {
		var sm SpanMeta
		// Non-promoted and promoted-length keys must not panic or allocate sm.m.
		for _, k := range []string{"_sampling_priority_v1", "_top_level", "custom", "env", "version", "language", "abc"} {
			assert.NotPanics(t, func() { sm.Delete(k) })
		}
		assert.Nil(t, sm.m)
		assert.True(t, sm.IsZero())
	})

	t.Run("shared promoted attrs without flat map", func(t *testing.T) {
		var shared SpanAttributes
		shared.Set(AttrEnv, "prod")
		shared.Set(AttrLanguage, "go")
		shared.MarkReadOnly()

		sm := NewSpanMeta(&shared)
		sm.Delete("env")
		assert.Nil(t, sm.m, "deleting promoted key must not allocate flat map")
		_, hasEnv := sm.Env()
		assert.False(t, hasEnv)
		lang, hasLang := sm.Language()
		assert.True(t, hasLang)
		assert.Equal(t, "go", lang)

		// Shared read-only attributes must remain unmodified (COW).
		sharedEnv, ok := shared.Get(AttrEnv)
		assert.True(t, ok)
		assert.Equal(t, "prod", sharedEnv)
	})
}
