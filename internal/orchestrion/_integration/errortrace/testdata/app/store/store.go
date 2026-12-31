// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package store returns errors in each of the ways error tracking must reach:
// functions, methods, generic functions, and function literals.
package store

import (
	"errors"
	"strconv"
)

type DB struct{}

type NotFoundError struct{}

func (*NotFoundError) Error() string { return "not found" }

func Open(name string) error {
	if name == "" {
		return errors.New("empty name")
	}
	return nil
}

func (DB) Get() (string, error) {
	return "", errors.New("no rows")
}

func (*DB) Close() error {
	return errors.New("closed")
}

func First[T any](xs []T) (T, error) {
	var zero T
	if len(xs) == 0 {
		return zero, errors.New("no elements")
	}
	return xs[0], nil
}

// Check is a function literal in a package-level variable.
var Check = func() error {
	return errors.New("check failed")
}

// Run returns the error of a nested function literal.
func Run() error {
	inner := func() error {
		return errors.New("inner failed")
	}
	return inner()
}

// Swapped has an error that is not its last result.
func Swapped() (error, int) {
	return errors.New("swapped"), 0
}

// Typed has a result of a concrete error type before the error.
func Typed() (*NotFoundError, error) {
	return &NotFoundError{}, errors.New("typed")
}

// Concrete has no result of type error, so its error is not wrapped.
func Concrete() *NotFoundError {
	return &NotFoundError{}
}

// Parse returns the error of a function outside the application. The error is
// wrapped in Parse.
func Parse(s string) (int, error) {
	return strconv.Atoi(s)
}
