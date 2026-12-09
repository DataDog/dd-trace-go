// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package profiler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
	"time"

	"github.com/DataDog/dd-trace-go/v2/internal/env"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
	"github.com/DataDog/dd-trace-go/v2/internal/orchestrion"
	"github.com/DataDog/dd-trace-go/v2/internal/processtags"
	"github.com/DataDog/dd-trace-go/v2/internal/version"
)

// maxRetries specifies the maximum number of retries to have when an error occurs.
const maxRetries = 2

// headerEVPOrigin and evpOrigin identify the dd-trace-go profiler as the origin
// of profile uploads in the shared profiling ingestion pipeline.
// headerEVPOriginVersion carries the dd-trace-go release version.
const (
	headerEVPOrigin        = "DD-EVP-ORIGIN"
	evpOrigin              = "dd-trace-go"
	headerEVPOriginVersion = "DD-EVP-ORIGIN-VERSION"
)

var errOldAgent = errors.New("Datadog Agent is not accepting profiles. Agent-based profiling deployments " +
	"require Datadog Agent >= 7.20")

// A preparedUpload holds the encoded batch and is reused across retries.
type preparedUpload struct {
	body        []byte
	contentType string
}

// upload tries to upload a batch of profiles. It has retry and backoff mechanisms.
func (p *profiler) upload(bat batch) error {
	statsd := p.cfg.statsd
	var payload *preparedUpload
	var err error
	for n := range maxRetries {
		select {
		case <-p.exit:
			if !p.cfg.flushOnExit {
				return nil
			}
		default:
		}

		if payload == nil {
			payload, err = p.prepareUpload(bat)
			if err != nil {
				statsd.Count("datadog.profiling.go.upload_error", 1, nil, 1)
				return err
			}
			if payload == nil {
				return nil // no exportable profiles
			}
		}
		err = p.tryUpload(payload)
		if rerr, ok := err.(*retriableError); ok {
			statsd.Count("datadog.profiling.go.upload_retry", 1, nil, 1)
			if n == maxRetries-1 {
				break
			}
			var wait time.Duration
			if rerr.retryAfter != nil {
				wait = *rerr.retryAfter
			} else {
				wait = time.Duration(rand.Int63n(p.cfg.period.Nanoseconds())) * time.Nanosecond
			}
			log.Error("Uploading profile failed: %s. Trying again in %s...", rerr.Error(), wait)
			p.interruptibleSleep(wait)
			continue
		}
		if err != nil {
			statsd.Count("datadog.profiling.go.upload_error", 1, nil, 1)
		} else {
			statsd.Count("datadog.profiling.go.upload_success", 1, nil, 1)
			var b int64
			for _, p := range bat.profiles {
				b += int64(len(p.data))
			}
			statsd.Count("datadog.profiling.go.uploaded_profile_bytes", b, nil, 1)
		}
		return err
	}
	return fmt.Errorf("failed after %d retries, last error was: %v", maxRetries, err)
}

// retriableError is an error returned by the server which may be retried at a later time.
type retriableError struct {
	err        error
	retryAfter *time.Duration
}

// Error implements error.
func (e retriableError) Error() string { return e.err.Error() }

func (p *profiler) prepareUpload(bat batch) (*preparedUpload, error) {
	if p.cfg.otlp {
		return p.otlpExporter.prepare(bat)
	}
	return p.prepareDatadogUpload(bat)
}

func (p *profiler) tryUpload(payload *preparedUpload) error {
	ctx, cancel := context.WithTimeout(context.Background(), p.cfg.uploadTimeout)
	defer cancel()
	if !p.cfg.flushOnExit {
		go func() {
			select {
			case <-p.exit:
				cancel()
			case <-ctx.Done():
			}
		}()
	}
	if p.cfg.otlp {
		return p.otlpExporter.send(ctx, payload.body)
	}
	return p.sendDatadogUpload(ctx, payload.contentType, bytes.NewReader(payload.body))
}

func (p *profiler) prepareDatadogUpload(bat batch) (*preparedUpload, error) {
	contentType, body, err := encode(bat, p.cfg)
	if err != nil {
		return nil, err
	}
	return &preparedUpload{body: body.Bytes(), contentType: contentType}, nil
}

func (p *profiler) sendDatadogUpload(ctx context.Context, contentType string, body io.Reader) error {
	req, err := http.NewRequestWithContext(ctx, "POST", p.cfg.targetURL, body)
	if err != nil {
		return err
	}
	if p.cfg.apiKey != "" {
		req.Header.Set("DD-API-KEY", p.cfg.apiKey)
	}
	if cid := containerID.Load(); cid != nil && *cid != "" {
		req.Header.Set("Datadog-Container-ID", *cid)
	}
	if eid := entityID.Load(); eid != nil && *eid != "" {
		req.Header.Set("Datadog-Entity-ID", *eid)
	}
	req.Header.Set(headerEVPOrigin, evpOrigin)
	req.Header.Set(headerEVPOriginVersion, version.Tag)
	req.Header.Set("Content-Type", contentType)

	resp, err := p.cfg.httpClient.Do(req)
	if err != nil {
		return &retriableError{err: err}
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 == 5 {
		// 5xx can be retried
		return &retriableError{err: errors.New(resp.Status)}
	}
	if resp.StatusCode == 404 && p.cfg.targetURL == p.cfg.agentURL {
		// 404 from the agent means we have an old agent version without profiling endpoint
		return errOldAgent
	}
	if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
		// Success!
		return nil
	}
	return errors.New(resp.Status)
}

type uploadEvent struct {
	Start            string            `json:"start"`
	End              string            `json:"end"`
	Attachments      []string          `json:"attachments"`
	Tags             string            `json:"tags_profiler"`
	Family           string            `json:"family"`
	Version          string            `json:"version"`
	EndpointCounts   map[string]uint64 `json:"endpoint_counts,omitempty"`
	CustomAttributes []string          `json:"custom_attributes,omitempty"`
	Info             struct {
		Profiler profilerInfo `json:"profiler"`
	} `json:"info"`
	ProcessTags string `json:"process_tags,omitempty"`
}

// profilerInfo holds profiler-specific information which should be attached to
// the event for backend consumption
type profilerInfo struct {
	SSI struct {
		Mechanism string `json:"mechanism,omitempty"`
	} `json:"ssi"`
	// Activation distinguishes how the profiler was enabled, either "auto"
	// (env var set via admission controller) or "manual"
	Activation string         `json:"activation"`
	Settings   map[string]any `json:"settings"`
}

// encode encodes the profile as a multipart mime request.
func encode(bat batch, cfg *config) (contentType string, body *bytes.Buffer, err error) {
	tags := append(cfg.tags.Slice(),
		"service:"+cfg.service,
		// The profile_seq tag can be used to identify the first profile
		// uploaded by a given runtime-id, identify missing profiles, etc.. See
		// PROF-5612 (internal) for more details.
		fmt.Sprintf("profile_seq:%d", bat.seq),
		"runtime:go",
	)
	tags = append(tags, bat.extraTags...)
	// If the user did not configure an "env" in the client, we should omit
	// the tag so that the agent has a chance to supply a default tag.
	// Otherwise, the tag supplied by the client will have priority.
	if cfg.env != "" {
		tags = append(tags, "env:"+cfg.env)
	}
	if bat.host != "" {
		tags = append(tags, "host:"+bat.host)
	}

	var buf bytes.Buffer

	mw := multipart.NewWriter(&buf)

	event := &uploadEvent{
		Version:          "4",
		Family:           "go",
		Start:            bat.start.Format(time.RFC3339Nano),
		End:              bat.end.Format(time.RFC3339Nano),
		Tags:             strings.Join(tags, ","),
		EndpointCounts:   bat.endpointCounts,
		CustomAttributes: bat.customAttributes,
		ProcessTags:      processtags.GlobalTags().String(),
	}

	// DD_PROFILING_ENABLED is only used to enable profiling when added with
	// Orchestrion. The "auto" value comes from the Datadog Kubernetes
	// admission controller. Otherwise, the client library doesn't care
	// about the value and assumes it was something "truthy", or this code
	// wouldn't run. We just track it to be consistent with other languages
	if env.Get("DD_PROFILING_ENABLED") == "auto" {
		event.Info.Profiler.Activation = "auto"
	} else {
		event.Info.Profiler.Activation = "manual"
	}
	if orchestrion.Enabled() {
		event.Info.Profiler.SSI.Mechanism = "orchestrion"
	} else {
		event.Info.Profiler.SSI.Mechanism = "none"
	}
	event.Info.Profiler.Settings = map[string]any{}
	for _, tc := range telemetryConfiguration(cfg) {
		event.Info.Profiler.Settings[tc.Name] = tc.Value
	}

	for _, p := range bat.profiles {
		event.Attachments = append(event.Attachments, p.name)
		f, err := mw.CreateFormFile(p.name, p.name)
		if err != nil {
			return "", nil, err
		}
		if _, err := f.Write(p.data); err != nil {
			return "", nil, err
		}
	}

	f, err := mw.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": []string{`form-data; name="event"; filename="event.json"`},
		"Content-Type":        []string{"application/json"},
	})
	if err != nil {
		return "", nil, err
	}
	if err := json.NewEncoder(f).Encode(event); err != nil {
		return "", nil, err
	}

	if err := mw.Close(); err != nil {
		return "", nil, err
	}
	return mw.FormDataContentType(), &buf, nil
}
