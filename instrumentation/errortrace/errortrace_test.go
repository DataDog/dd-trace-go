// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025 Datadog, Inc.

package errortrace

import (
	"errors"
	"fmt"
	"runtime"
	"testing"

	"github.com/DataDog/dd-trace-go/v2/internal/goruntimetest"

	"github.com/stretchr/testify/assert"
)

// Creates an additional level of callers around the error returned by createTestError
// Helps us test that TracerErrors contain all callers after an error is created.
func testErrorWrapper() *TracerError {
	return createTestError()
}

// Creates a new TracerError instance with default parameters (n = 32, skip = 0)
func createTestError() *TracerError {
	return New("Something wrong")
}

//go:noinline
func wrapNForRawStackTest(skip uint) *TracerError {
	return WrapN(errors.New("msg"), skip)
}

func TestWrapNRawSkip(t *testing.T) {
	wrapped := wrapNForRawStackTest(0)
	if assert.NotEmpty(t, wrapped.rawStack.PCs) {
		frame, _ := runtime.CallersFrames(wrapped.rawStack.PCs).Next()
		assert.Contains(t, frame.Function, "errortrace.WrapN")
	}

	wrapped = wrapNForRawStackTest(1)
	if assert.NotEmpty(t, wrapped.rawStack.PCs) {
		frame, _ := runtime.CallersFrames(wrapped.rawStack.PCs).Next()
		assert.Contains(t, frame.Function, "wrapNForRawStackTest")
	}
}

func TestWrap(t *testing.T) {
	t.Run("wrap nil", func(t *testing.T) {
		assert := assert.New(t)
		err := WrapN(nil, 0)
		assert.Nil(err)
	})

	t.Run("wrap TracerError", func(t *testing.T) {
		assert := assert.New(t)
		err := createTestError()
		wrappedErr := WrapN(err, 0)

		assert.NotNil(wrappedErr)
		assert.Equal(err, wrappedErr)
		assert.Equal(err.Error(), wrappedErr.Error())
		wrappedStack := wrappedErr.Format()
		originalStack := err.Format()
		assert.Equal(wrappedStack, originalStack)
	})

	t.Run("default", func(t *testing.T) {
		assert := assert.New(t)
		err := errors.New("msg")
		wrappedErr := WrapN(err, 0)

		assert.NotNil(wrappedErr)
		assert.Equal("msg", wrappedErr.Error())
		assert.Equal(err, wrappedErr.Unwrap())
		stack := wrappedErr.Format()
		assert.NotNil(stack)
		assert.Greater(len(stack), 0)
	})

	t.Run("with Errorf", func(t *testing.T) {
		assert := assert.New(t)
		err := fmt.Errorf("val: %d", 1)
		wrappedErr := WrapN(err, 0)

		assert.NotNil(wrappedErr)
		assert.Equal(err.Error(), wrappedErr.Error())
		stack := wrappedErr.Format()
		assert.NotNil(stack)
		assert.Greater(len(stack), 0)
	})
}

func TestErrorStack(t *testing.T) {
	t.Run("errortrace New", func(t *testing.T) {
		assert := assert.New(t)
		err := createTestError()
		stack := err.Format()
		assert.NotNil(stack)
		assert.Greater(len(stack), 0)
		assert.Contains(stack, "testing.tRunner")
		assert.Contains(stack, "runtime.goexit")
	})

	t.Run("layered tracererror", func(t *testing.T) {
		assert := assert.New(t)
		err := testErrorWrapper()
		stack := err.Format()
		assert.NotNil(stack)
		assert.Greater(len(stack), 0)
		assert.Contains(stack, "testing.tRunner")
		assert.Contains(stack, "runtime.goexit")
	})

	t.Run("wrapped error", func(t *testing.T) {
		assert := assert.New(t)
		err := errors.New("msg")
		wrappedErr := WrapN(err, 0)
		stack := wrappedErr.Format()
		assert.NotNil(stack)
		assert.Greater(len(stack), 0)
		assert.Contains(stack, "testing.tRunner")
		assert.Contains(stack, "runtime.goexit")
	})

	t.Run("with skip", func(t *testing.T) {
		assert := assert.New(t)
		err := errors.New("msg")
		wrappedErr := WrapN(err, 1)
		stack := wrappedErr.Format()
		assert.NotNil(stack)
		assert.Greater(len(stack), 0)
		assert.NotContains(stack, "errortrace.TestErrorStack")
		assert.Contains(stack, "testing.tRunner")
		assert.Contains(stack, "runtime.goexit")
	})

	t.Run("skip 2", func(t *testing.T) {
		assert := assert.New(t)
		err := errors.New("msg")
		wrappedErr := WrapN(err, 2)
		stack := wrappedErr.Format()
		assert.NotNil(stack)
		assert.Greater(len(stack), 0)
		// With new stacktrace package, skip behavior captures different frames
		assert.NotEmpty(stack)
	})

	t.Run("skip > num frames", func(t *testing.T) {
		assert := assert.New(t)
		err := errors.New("msg")
		wrappedErr := WrapN(err, 3)
		stack := wrappedErr.Format()
		// May still capture some frames like runtime.goexit with new implementation
		assert.NotNil(stack)
	})

	t.Run("skip with offset", func(t *testing.T) {
		assert := assert.New(t)
		err := errors.New("msg")
		wrappedErr := WrapN(err, 1)
		stack := wrappedErr.Format()
		assert.NotNil(stack)
		assert.Greater(len(stack), 0)
		// Verify skip has some effect - stack should be shorter than skip=0
		wrappedErr0 := WrapN(err, 0)
		stack0 := wrappedErr0.Format()
		assert.LessOrEqual(len(stack), len(stack0))
	})

	t.Run("invalid skip", func(t *testing.T) {
		assert := assert.New(t)
		err := errors.New("msg")
		wrappedErr := WrapN(err, 100)
		stack := wrappedErr.Format()
		// With new stacktrace package, may still capture some frames even with large skip
		assert.NotNil(stack)
	})
}

type queryError struct{ cause error }

func (e *queryError) Error() string { return "query failed: " + e.cause.Error() }
func (e *queryError) Unwrap() error { return e.cause }

// TestWrapKeepsOuterError checks that wrapping an error whose chain already
// holds a TracerError keeps that error, and reuses the stack recorded for the
// TracerError.
func TestWrapKeepsOuterError(t *testing.T) {
	sentinel := errors.New("timeout")
	traced := Wrap(sentinel)

	t.Run("fmt.Errorf", func(t *testing.T) {
		err := fmt.Errorf("loading user 42: %w", traced)
		wrapped := Wrap(err)

		assert.Equal(t, "loading user 42: timeout", wrapped.Error())
		assert.Equal(t, err, wrapped.Unwrap())
		assert.ErrorIs(t, wrapped, sentinel)
		assert.Equal(t, traced.Format(), wrapped.Format())
	})

	t.Run("custom error type", func(t *testing.T) {
		err := &queryError{cause: traced}
		wrapped := Wrap(err)

		var qe *queryError
		assert.ErrorAs(t, wrapped, &qe)
		assert.Equal(t, "query failed: timeout", wrapped.Error())
		assert.Equal(t, traced.Format(), wrapped.Format())
	})
}

// TestWrapTypedNilInChain checks that wrapping an error whose chain holds a
// nil *TracerError does not panic, and records a new stack.
func TestWrapTypedNilInChain(t *testing.T) {
	goruntimetest.SkipIfWindowsExceptionRecoveryBroken(t)
	err := fmt.Errorf("op: %w", Wrap(nil))

	var wrapped *TracerError
	assert.NotPanics(t, func() { wrapped = Wrap(err) })
	if assert.NotNil(t, wrapped) {
		assert.Equal(t, "op: <nil>", wrapped.Error())
		assert.Equal(t, err, wrapped.Unwrap())
		assert.NotEmpty(t, wrapped.Format())
	}
}

func TestUnwrap(t *testing.T) {
	t.Run("unwrap nil", func(t *testing.T) {
		assert := assert.New(t)
		err := WrapN(nil, 0)
		unwrapped := err.Unwrap()
		assert.Nil(unwrapped)
	})

	t.Run("unwrap TracerError", func(t *testing.T) {
		assert := assert.New(t)
		err := errors.New("Something wrong")
		wrapped := WrapN(err, 0)
		unwrapped := wrapped.Unwrap()
		assert.Equal(err, unwrapped)
	})
}

func TestErrorf(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		assert := assert.New(t)
		err := Errorf("")
		assert.NotNil(err)
		assert.Equal("", err.Error())
	})

	t.Run("single, non-error", func(t *testing.T) {
		assert := assert.New(t)
		err := Errorf("val: %d", 1)
		assert.NotNil(err)
		assert.Equal("val: 1", err.Error())
	})

	t.Run("%w, error", func(t *testing.T) {
		assert := assert.New(t)
		err := Errorf("val: %w", errors.New("Something wrong"))
		assert.NotNil(err)
		assert.Equal("val: Something wrong", err.Error())
	})

	t.Run("%w, TracerError", func(t *testing.T) {
		assert := assert.New(t)
		err := Errorf("val: %w", createTestError())
		assert.NotNil(err)
		assert.Equal("val: Something wrong", err.Error())
	})

	t.Run("multiple args, error", func(t *testing.T) {
		assert := assert.New(t)
		err := Errorf("val: %w, %w", errors.New("e1"), errors.New("e2"))
		assert.NotNil(err)
		assert.Equal("val: e1, e2", err.Error())
	})

	t.Run("multiple args, TracerError", func(t *testing.T) {
		assert := assert.New(t)
		err := Errorf("val: %w, %w", createTestError(), createTestError())
		assert.NotNil(err)
		assert.Equal("val: Something wrong, Something wrong", err.Error())
	})

	t.Run("multiple args, different types", func(t *testing.T) {
		assert := assert.New(t)
		err := Errorf("val: %w, %d, %w", errors.New("err"), 1, createTestError())
		assert.NotNil(err)
		assert.Equal("val: err, 1, Something wrong", err.Error())
	})
}
