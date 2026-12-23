// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package otlpjson

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/DataDog/dd-trace-go/v2/internal"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
	"github.com/DataDog/dd-trace-go/v2/internal/version"
)

// Retry settings, the same as the ones used for the upstream HTTP exporters.
const (
	// Start with 1s to recover quickly from transient failures.
	defaultInitialInterval = 1 * time.Second
	// Grow the wait by 1.5x after each failure.
	backoffMultiplier = 1.5
	// Cap each wait at 30s to avoid excessive delays.
	defaultMaxInterval = 30 * time.Second
	// Give up after 5 minutes to prevent indefinite hangs.
	defaultMaxElapsedTime = 5 * time.Minute

	// maxResponseBytes is the largest response body accepted, the same limit as the upstream HTTP exporters.
	maxResponseBytes = 4 << 20
)

// SenderConfig configures a Sender.
type SenderConfig struct {
	// URL is the complete endpoint, for example http://localhost:4318/v1/logs.
	URL string
	// Headers are added to every request.
	Headers map[string]string
	// Timeout is the deadline of one Send call, retries included.
	Timeout time.Duration
	// Gzip compresses the body and sets Content-Encoding: gzip.
	Gzip bool
	// Signal names the signal ("logs" or "metrics") in messages.
	Signal string
	// RejectedField is the partialSuccess member counting rejected items
	// ("rejectedLogRecords" or "rejectedDataPoints").
	RejectedField string
	// TLS sets the server CA and the client certificate. Nil keeps the system trust
	// store and no client certificate. It requires an https URL.
	TLS *tls.Config
}

// Sender POSTs OTLP/JSON bodies, retrying the failures the OTLP spec marks as retryable.
type Sender struct {
	cfg    SenderConfig
	client *http.Client

	initialInterval time.Duration
	maxInterval     time.Duration
	maxElapsedTime  time.Duration
}

// Buffer returns an empty buffer to encode a request into, and a function to call once Send returned.
//
// Without gzip, Send hands the buffer itself to the HTTP transport, which can still read
// the request body after Send returns (for example when the context is canceled).
// Reusing it from a pool could then race with that read, so the buffer is left to the GC.
// With gzip, the transport only sees a compressed copy, so the buffer is safe to pool.
func (s *Sender) Buffer() (buf *[]byte, release func()) {
	if !s.cfg.Gzip {
		return new([]byte), func() {}
	}
	buf = GetBuffer()
	return buf, func() { PutBuffer(buf) }
}

// Close releases the idle connections of the underlying HTTP client.
func (s *Sender) Close() { s.client.CloseIdleConnections() }

// NewSender returns a Sender using dd-trace-go's default HTTP client settings:
// proxy from the environment, and the system trust store unless cfg.TLS says otherwise.
//
// It fails when cfg.TLS is set and the URL is plain http, since the TLS settings
// would silently never be used. The error does not contain the URL, which can hold credentials.
func NewSender(cfg SenderConfig) (*Sender, error) {
	client := internal.DefaultHTTPClient(cfg.Timeout, false)
	if cfg.TLS != nil {
		if u, err := url.Parse(cfg.URL); err == nil && u.Scheme == "http" {
			return nil, fmt.Errorf("OTLP %s exporter: OTEL_EXPORTER_OTLP_*CERTIFICATE/CLIENT_CERTIFICATE/CLIENT_KEY are set but the endpoint is not https", cfg.Signal)
		}
		// DefaultHTTPClient always returns an *http.Transport.
		client.Transport.(*http.Transport).TLSClientConfig = cfg.TLS
	}
	return &Sender{
		cfg:             cfg,
		client:          client,
		initialInterval: defaultInitialInterval,
		maxInterval:     defaultMaxInterval,
		maxElapsedTime:  defaultMaxElapsedTime,
	}, nil
}

// Send posts body, an encoded OTLP/JSON request. It retries on 429, 502, 503
// and 504 and on temporary or timeout network errors, with randomized exponential backoff, and
// honors Retry-After. Timeout bounds the whole call.
func (s *Sender) Send(ctx context.Context, body []byte) error {
	if s.cfg.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.cfg.Timeout)
		defer cancel()
	}
	payload := body
	if s.cfg.Gzip {
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		if _, err := zw.Write(body); err != nil {
			return fmt.Errorf("compressing OTLP %s request: %w", s.cfg.Signal, err)
		}
		if err := zw.Close(); err != nil {
			return fmt.Errorf("compressing OTLP %s request: %w", s.cfg.Signal, err)
		}
		payload = buf.Bytes()
	}

	start := time.Now()
	interval := s.initialInterval
	for {
		retryAfter, err := s.attempt(ctx, payload)
		if err == nil {
			return nil
		}
		_, ok := errors.AsType[*retryableError](err)
		if !ok {
			return err
		}
		// Randomize the wait by +-50% so exporters that failed together do not retry together.
		wait := time.Duration(float64(interval) * (0.5 + rand.Float64()))
		// A server-requested delay never shortens the backoff.
		wait = max(wait, retryAfter)
		if time.Since(start)+wait > s.maxElapsedTime {
			return fmt.Errorf("giving up sending OTLP %s after %s: %w", s.cfg.Signal, s.maxElapsedTime, err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("sending OTLP %s: %w (last error: %v)", s.cfg.Signal, ctx.Err(), err)
		case <-time.After(wait):
		}
		interval = min(time.Duration(float64(interval)*backoffMultiplier), s.maxInterval)
	}
}

// retryableError marks a failure worth retrying.
type retryableError struct{ err error }

func (e *retryableError) Error() string { return e.err.Error() }
func (e *retryableError) Unwrap() error { return e.err }

// attempt sends payload once. A non-nil retryAfter is the server-requested wait.
func (s *Sender) attempt(ctx context.Context, payload []byte) (retryAfter time.Duration, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.URL, bytes.NewReader(payload))
	if err != nil {
		return 0, fmt.Errorf("creating OTLP %s request: %w", s.cfg.Signal, err)
	}
	req.Header.Set("User-Agent", "dd-trace-go/"+version.Tag)
	for k, v := range s.cfg.Headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")
	if s.cfg.Gzip {
		req.Header.Set("Content-Encoding", "gzip")
	}

	resp, err := s.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return 0, fmt.Errorf("sending OTLP %s: %w", s.cfg.Signal, err)
		}
		err = fmt.Errorf("sending OTLP %s: %w", s.cfg.Signal, err)
		// Like the upstream exporters, only temporary failures are retried: a refused
		// connection or an unresolvable host fails fast instead of blocking the exporter.
		var netErr net.Error
		if errors.As(err, &netErr) && (netErr.Timeout() || isTemporary(netErr)) {
			return 0, &retryableError{err}
		}
		return 0, err
	}
	defer resp.Body.Close()
	// Read one byte past the limit to tell a body of exactly maxResponseBytes from a larger one.
	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if len(respBody) > maxResponseBytes {
		// Fails whatever the status, and is not retried: a retry would get the same response.
		return 0, fmt.Errorf("OTLP %s response body too large: exceeded %d bytes", s.cfg.Signal, maxResponseBytes)
	}

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		// A truncated body means the connection broke before the response was complete,
		// so the export cannot be reported as successful.
		if readErr != nil {
			return 0, fmt.Errorf("reading OTLP %s response: %w", s.cfg.Signal, readErr)
		}
		s.logPartialSuccess(respBody)
		return 0, nil
	case resp.StatusCode == http.StatusTooManyRequests,
		resp.StatusCode == http.StatusBadGateway,
		resp.StatusCode == http.StatusServiceUnavailable,
		resp.StatusCode == http.StatusGatewayTimeout:
		err := fmt.Errorf("OTLP %s endpoint returned %s", s.cfg.Signal, resp.Status)
		return parseRetryAfter(resp.Header.Get("Retry-After")), &retryableError{err}
	default:
		// The body only enriches the message, so a failed read is not reported.
		return 0, fmt.Errorf("OTLP %s endpoint returned %s: %s", s.cfg.Signal, resp.Status, truncate(string(respBody), 256))
	}
}

// isTemporary reports whether err advertises itself as temporary. net.Error.Temporary
// is deprecated, but it is what the upstream exporters rely on to decide on retries.
func isTemporary(err error) bool {
	t, ok := err.(interface{ Temporary() bool })
	return ok && t.Temporary()
}

// parseRetryAfter reads a Retry-After header holding seconds or an HTTP date; 0 means absent or invalid.
func parseRetryAfter(v string) time.Duration {
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		return max(0, time.Until(t))
	}
	return 0
}

// logPartialSuccess warns when the server accepted the request but rejected some items.
// A body that is not a valid response is ignored.
func (s *Sender) logPartialSuccess(body []byte) {
	if len(body) == 0 {
		return
	}
	var resp struct {
		PartialSuccess map[string]json.RawMessage `json:"partialSuccess"`
	}
	if json.Unmarshal(body, &resp) != nil || resp.PartialSuccess == nil {
		return
	}
	// 64-bit counters are strings in OTLP/JSON, but servers may send numbers.
	rejected := strings.Trim(string(resp.PartialSuccess[s.cfg.RejectedField]), `"`)
	var msg string
	_ = json.Unmarshal(resp.PartialSuccess["errorMessage"], &msg)
	if (rejected == "" || rejected == "0") && msg == "" {
		return
	}
	log.Warn("OTLP %s export was partially rejected by the server: rejected=%q message=%q", s.cfg.Signal, rejected, truncate(msg, 256)) //errtrack:ignore server-reported rejection
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
