// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package profiler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	internalconfig "github.com/DataDog/dd-trace-go/v2/internal/config"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
	"github.com/DataDog/dd-trace-go/v2/internal/version"
	"github.com/DataDog/dd-trace-go/v2/profiler/internal/otlplite"
	"github.com/DataDog/dd-trace-go/v2/profiler/internal/pprof2otlp"
)

var errOTLPProfilesUnsupported = errors.New("endpoint does not support OTLP/HTTP profiles")

type otlpProfileExporter struct {
	endpoint string
	headers  http.Header
	client   http.Client
	resource map[string]otlplite.Value
	encoder  pprof2otlp.Encoder
}

func configureOTLPProfiles(cfg *config) (*otlpProfileExporter, error) {
	if cfg.agentless {
		return nil, errors.New("DD_PROFILING_AGENTLESS=true is not supported with OTEL_PROFILES_EXPORTER=otlp")
	}
	for pt := range cfg.types {
		if pt != CPUProfile && pt != HeapProfile {
			delete(cfg.types, pt)
		}
	}
	if cfg.enabled && len(cfg.types) == 0 {
		return nil, errors.New("OTLP profiling requires CPUProfile or HeapProfile")
	}
	cfg.traceConfig.Enabled = false
	cfg.endpointCountEnabled = false
	cfg.customProfilerLabels = nil
	// TODO: this assuming for now that we will only over want deltas for
	// OTel profiles.
	cfg.deltaProfiles = true
	// The OTLP converter accepts gzip pprof, not the native exporter's
	// default zstd format.
	// TODO(nick): the main point is that what comes out of the runtime
	// is gzip. What goes into OTLP conversion should be either still gzip
	// (e.g. CPU if we didn't modify it) or uncompressed (if we did delta)
	cfg.compressionConfig = "legacy"

	endpoint, configuredHeaders := internalconfig.OTLPProfilesHTTPConfig(cfg.rawAgentURL)
	cfg.targetURL = endpoint
	headers := make(http.Header)
	for k, v := range configuredHeaders {
		headers.Set(k, v)
	}
	headers.Set("Content-Type", internalconfig.OTLPContentTypeHeader)
	// The collector handles compression for onward uploads.
	headers.Del("Content-Encoding")
	if headers.Get("User-Agent") == "" {
		headers.Set("User-Agent", "dd-trace-go/"+version.Tag)
	}
	client := *cfg.otlpHTTPClient
	// Don't forward exporter headers (which may contain credentials) to a redirect.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &otlpProfileExporter{endpoint: endpoint, headers: headers, client: client, resource: otlpResource(cfg)}, nil
}

func (e *otlpProfileExporter) prepare(bat batch) (*preparedUpload, error) {
	payloads := make([][]byte, 0, len(bat.profiles))
	for _, p := range bat.profiles {
		if p.pt == CPUProfile || p.pt == HeapProfile {
			payloads = append(payloads, p.data)
		}
	}
	if len(payloads) == 0 {
		return nil, nil
	}
	wire, err := e.encoder.Encode(payloads, e.resource, "github.com/DataDog/dd-trace-go/v2/profiler", version.Tag)
	if err != nil {
		return nil, err
	}
	return &preparedUpload{body: wire}, nil
}

func (e *otlpProfileExporter) send(ctx context.Context, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.endpoint, bytes.NewReader(body))
	if err != nil {
		return errors.New("invalid OTLP profiles request URL")
	}
	req.Header = e.headers.Clone()
	resp, err := e.client.Do(req)
	if err != nil {
		// net/http includes the endpoint in *url.Error; it may carry secrets.
		if uerr, ok := errors.AsType[*url.Error](err); ok {
			err = uerr.Err
		}
		return &retriableError{err: err}
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return readOTLPProfilesResponse(resp.Body)
	case http.StatusNotFound, http.StatusMethodNotAllowed:
		return fmt.Errorf("%w (HTTP %d)", errOTLPProfilesUnsupported, resp.StatusCode)
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return &retriableError{
			err:        fmt.Errorf("OTLP profiles endpoint returned HTTP %d", resp.StatusCode),
			retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
		}
	default:
		return fmt.Errorf("OTLP profiles endpoint returned HTTP %d", resp.StatusCode)
	}
}

func readOTLPProfilesResponse(body io.Reader) error {
	// ExportProfilesServiceResponse is empty on full success and only carries
	// a count and message on partial success. Bound the latter.
	const maxResponseSize = 64 << 10
	data, err := io.ReadAll(io.LimitReader(body, maxResponseSize+1))
	if err != nil {
		return fmt.Errorf("read OTLP profiles response: %w", err)
	}
	if len(data) > maxResponseSize {
		return errors.New("OTLP profiles response too large")
	}
	result, err := otlplite.DecodeResponse(data)
	if err != nil {
		return errors.New("invalid OTLP profiles response")
	}
	if result.RejectedProfiles != 0 {
		return fmt.Errorf("OTLP endpoint rejected %d profiles", result.RejectedProfiles)
	}
	if result.HasMessage {
		log.Warn("OTLP profiles endpoint returned a warning with no rejected profiles.")
	}
	return nil
}

// parseRetryAfter parses an HTTP Retry-After header as defined in RFC 9110 §10.2.3:
// https://www.rfc-editor.org/rfc/rfc9110.html#section-10.2.3
//
// TODO(nick): this signature is awkward, but we return a pointer to fit in with the
// existing retry logic in upload.go. We should also consider unifying this with
// the two other Retry-After parsers in this library...
func parseRetryAfter(v string, now time.Time) *time.Duration {
	v = strings.TrimSpace(v)
	if d, err := strconv.ParseInt(v, 10, 64); err == nil && d >= 0 {
		return new(time.Duration(d) * time.Second)
	}
	if when, err := http.ParseTime(v); err == nil {
		return new(max(0, when.Sub(now)))
	}
	return nil
}
