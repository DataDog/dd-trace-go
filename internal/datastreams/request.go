// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package datastreams

import (
	"context"
	"encoding/base64"
	"strings"
	"time"
)

const maxRequestPathwayChars = 64

func ContextWithRequestPathway(header string) context.Context {
	ctx := context.Background()
	if p, ok := decodeRequestPathway(header, time.Now()); ok {
		ctx = ContextWithPathway(ctx, p)
	}
	return ctx
}

func decodeRequestPathway(header string, now time.Time) (Pathway, bool) {
	if header == "" || len(header) > maxRequestPathwayChars {
		return Pathway{}, false
	}
	data, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(header, "="))
	if err != nil {
		return Pathway{}, false
	}
	p, _, err := Decode(context.Background(), data)
	if err != nil {
		return Pathway{}, false
	}
	if p.pathwayStart.After(now) {
		p.pathwayStart = now
	}
	if p.edgeStart.After(now) {
		p.edgeStart = now
	}
	return p, true
}
