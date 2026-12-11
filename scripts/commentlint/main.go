// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

// Command commentlint enforces function body comment budgets across Go files
// in the repository using github.com/samgozman/maxcomments-lint.
package main

import (
	"flag"
	"fmt"
	"os"
)

func main() {
	root := flag.String("root", ".", "repository root directory")
	bodyLines := flag.Int("body-lines", defaultBodyLines, "max body comment lines per function")
	ratio := flag.Int("ratio", defaultRatio, "allow 1 body comment line per N code lines")
	ratioMinLines := flag.Int("ratio-min-lines", defaultRatioMinLines, "minimum code lines for ratio check")
	flag.Parse()

	cfg := Config{
		Root:          *root,
		Paths:         flag.Args(),
		BodyLines:     *bodyLines,
		Ratio:         *ratio,
		RatioMinLines: *ratioMinLines,
	}

	findings, err := Run(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "commentlint:", err)
		os.Exit(2)
	}

	for _, f := range findings {
		fmt.Println(f)
	}

	if len(findings) > 0 {
		os.Exit(1)
	}
}
