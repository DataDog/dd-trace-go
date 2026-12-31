// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// The app prints the type of each error it gets, and whether its stack names
// the function that returned it, one line per case.
package main

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"example.com/errortraceapp/store"
)

func local() (err error) {
	return errors.New("local failed")
}

//otelc:ignore
//orchestrion:ignore
func ignored() error {
	return errors.New("ignored failed")
}

//otelc:ignore
//orchestrion:ignore
func ignoredClosure() error {
	f := func() error {
		return errors.New("ignored closure failed")
	}
	return f()
}

//dd:span
func failSpan() error {
	return errors.New("span failed")
}

//dd:span
func outerSpan() error {
	return store.Open("")
}

func report(name string, err error, function string) {
	stack := "no stack"
	if f, ok := err.(interface{ Format() string }); ok && strings.Contains(f.Format(), function) {
		stack = "stack names " + function
		if strings.Contains(f.Format(), "<generated>") {
			stack = "stack has a generated frame"
		}
	}
	fmt.Printf("%s: %T: %v: %s\n", name, err, err, stack)
}

func main() {
	report("open", store.Open(""), "store.Open")
	_, err := store.DB{}.Get()
	report("get", err, "store.DB.Get")
	report("close", (&store.DB{}).Close(), "store.(*DB).Close")
	_, err = store.First[int](nil)
	report("first", err, "store.First")
	report("check", store.Check(), "store.init")
	report("run", store.Run(), "store.Run.func")
	err, _ = store.Swapped()
	report("swapped", err, "store.Swapped")
	_, err = store.Typed()
	report("typed", err, "store.Typed")
	report("concrete", store.Concrete(), "store.Concrete")
	_, err = store.Parse("x")
	report("parse", err, "store.Parse")
	report("local", local(), "main.local")
	closure := func() (int, error) {
		return 0, errors.New("closure failed")
	}
	_, err = closure()
	report("closure", err, "main.main.func")
	ok := func() error {
		return nil
	}
	report("nil", ok(), "main.main")
	_, err = strconv.Atoi("y")
	report("dependency", err, "strconv")
	report("span", failSpan(), "main.failSpan")
	report("outer span", outerSpan(), "store.Open")
	report("ignored", ignored(), "main.ignored")
	report("ignored closure", ignoredClosure(), "main.ignoredClosure")
}
