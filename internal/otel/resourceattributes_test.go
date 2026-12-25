// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package otel

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParseResourceAttributes(t *testing.T) {
	t.Run("empty string returns no attributes", func(t *testing.T) {
		attrs, err := ParseResourceAttributes("")

		assert.NoError(t, err)
		assert.Empty(t, attrs)
	})

	t.Run("single attribute", func(t *testing.T) {
		attrs, err := ParseResourceAttributes("key=value")

		assert.NoError(t, err)
		assert.Equal(t, [][2]string{{"key", "value"}}, attrs)
	})

	t.Run("multiple attributes keep their order", func(t *testing.T) {
		attrs, err := ParseResourceAttributes("key1=value1,key2=value2,key3=value3")

		assert.NoError(t, err)
		assert.Equal(t, [][2]string{{"key1", "value1"}, {"key2", "value2"}, {"key3", "value3"}}, attrs)
	})

	t.Run("spaces around commas are trimmed", func(t *testing.T) {
		attrs, err := ParseResourceAttributes(" a=b , c=d ")

		assert.NoError(t, err)
		assert.Equal(t, [][2]string{{"a", "b"}, {"c", "d"}}, attrs)
	})

	t.Run("members are separated by spaces when there is no comma", func(t *testing.T) {
		attrs, err := ParseResourceAttributes("a=b c=d")

		assert.NoError(t, err)
		assert.Equal(t, [][2]string{{"a", "b"}, {"c", "d"}}, attrs)
	})

	t.Run("dots and underscores in keys", func(t *testing.T) {
		attrs, err := ParseResourceAttributes("service.name=my-service,host_name=my-host")

		assert.NoError(t, err)
		assert.Equal(t, [][2]string{{"service.name", "my-service"}, {"host_name", "my-host"}}, attrs)
	})

	t.Run("special characters in values", func(t *testing.T) {
		attrs, err := ParseResourceAttributes("key=value-with-dash_and_underscore.and.dot")

		assert.NoError(t, err)
		assert.Equal(t, [][2]string{{"key", "value-with-dash_and_underscore.and.dot"}}, attrs)
	})

	t.Run("empty members are skipped and empty values are kept", func(t *testing.T) {
		attrs, err := ParseResourceAttributes("a=,b=c,")

		assert.NoError(t, err)
		assert.Equal(t, [][2]string{{"a", ""}, {"b", "c"}}, attrs)
	})

	t.Run("decodes percent-encoded separators", func(t *testing.T) {
		attrs, err := ParseResourceAttributes("resource.test=comma%2Cequals%3Dvalue")

		assert.NoError(t, err)
		assert.Equal(t, [][2]string{{"resource.test", "comma,equals=value"}}, attrs)
	})

	t.Run("a member without '=' discards the entire value", func(t *testing.T) {
		attrs, err := ParseResourceAttributes("service.name=svc,invalid")

		assert.Nil(t, attrs)
		assert.ErrorContains(t, err, "the entire value is discarded")
		assert.ErrorContains(t, err, "invalid")
	})

	t.Run("an empty key discards the entire value", func(t *testing.T) {
		attrs, err := ParseResourceAttributes("=v,a=b")

		assert.Nil(t, attrs)
		assert.Error(t, err)
	})

	t.Run("an invalid percent-encoding discards the entire value", func(t *testing.T) {
		attrs, err := ParseResourceAttributes("a=50%,b=c")

		assert.Nil(t, attrs)
		assert.ErrorContains(t, err, "cannot be decoded")
	})
}
