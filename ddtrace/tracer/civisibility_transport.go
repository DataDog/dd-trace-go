// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024 Datadog, Inc.

package tracer

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"
	"time"

	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace"

	"github.com/DataDog/dd-trace-go/v2/internal"
	"github.com/DataDog/dd-trace-go/v2/internal/bazel"
	"github.com/DataDog/dd-trace-go/v2/internal/civisibility/utils/telemetry"
	internalconfig "github.com/DataDog/dd-trace-go/v2/internal/config"
	"github.com/DataDog/dd-trace-go/v2/internal/dsmhttp"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
	"github.com/DataDog/dd-trace-go/v2/internal/urlsanitizer"
	"github.com/DataDog/dd-trace-go/v2/internal/version"
)

// Constants for CI Visibility API paths and subdomains.
const (
	TestCycleSubdomain = "citestcycle-intake" // Subdomain for test cycle intake.
	TestCyclePath      = "api/v2/citestcycle" // API path for test cycle.
	EvpProxyPath       = "evp_proxy/v2"       // Path for EVP proxy.
)

// Ensure that ciVisibilityTransport implements the ddTransport interface.
var _ ddTransport = (*ciVisibilityTransport)(nil)

// ciVisibilityTransport is a structure that handles sending CI Visibility payloads
// to the Datadog endpoint, either in agentless mode or through the EVP proxy.
type ciVisibilityTransport struct {
	config           *config           // Configuration for the tracer.
	httpClient       *http.Client      // HTTP client selected for the configured destination.
	testCycleURLPath string            // URL path for the test cycle endpoint.
	headers          map[string]string // HTTP headers to be included in the requests.
	agentless        bool              // Gets if the transport is configured in agentless mode (eg: Gzip support)
}

// newCiVisibilityTransport creates and initializes a new civisibilityTransport
// based on the provided tracer configuration. It sets up the appropriate headers
// and determines the URL path based on whether agentless mode is enabled.
//
// Parameters:
//
//	config - The tracer configuration.
//
// Returns:
//
//	A pointer to an initialized civisibilityTransport instance.
func newCiVisibilityTransport(config *config) *ciVisibilityTransport {
	// Initialize the default headers with encoder metadata.
	defaultHeaders := map[string]string{
		"Datadog-Meta-Lang":             "go",
		"Datadog-Meta-Lang-Version":     strings.TrimPrefix(runtime.Version(), "go"),
		"Datadog-Meta-Lang-Interpreter": runtime.Compiler + "-" + runtime.GOARCH + "-" + runtime.GOOS,
		"Datadog-Meta-Tracer-Version":   version.Tag,
		"Content-Type":                  "application/msgpack",
	}
	if cid := internal.ContainerID(); cid != "" {
		defaultHeaders["Datadog-Container-ID"] = cid
	}
	if eid := internal.EntityID(); eid != "" {
		defaultHeaders["Datadog-Entity-ID"] = eid
	}

	// Determine if agentless mode is enabled (sourced from internal/config).
	agentlessEnabled := config.internalConfig.CIVisibilityAgentless()
	httpClient := config.httpClient

	testCycleURL := ""
	if agentlessEnabled {
		// Agentless mode is enabled.
		httpClient = internal.DefaultHTTPClient(config.internalConfig.AgentTimeout(), false)
		APIKeyValue := config.internalConfig.APIKey()
		if APIKeyValue == "" {
			log.Error("An API key is required for agentless mode. Use the DD_API_KEY env variable to set it") //errtrack:ignore missing user configuration
		}

		defaultHeaders["dd-api-key"] = APIKeyValue

		// Check for a custom agentless URL.
		agentlessURL := ""
		if v := config.internalConfig.CIVisibilityAgentlessURL(); v != "" {
			agentlessURL = v
		}

		if agentlessURL == "" {
			// Use the standard agentless URL format.
			site := internalconfig.Get().Site()

			testCycleURL = fmt.Sprintf("https://%s.%s/%s", TestCycleSubdomain, site, TestCyclePath)
		} else {
			// Use the custom agentless URL.
			testCycleURL = fmt.Sprintf("%s/%s", agentlessURL, TestCyclePath)
		}
	} else {
		// Use agent mode with the EVP proxy.
		defaultHeaders["X-Datadog-EVP-Subdomain"] = TestCycleSubdomain
		testCycleURL = fmt.Sprintf("%s/%s/%s", config.internalConfig.AgentURL().String(), EvpProxyPath, TestCyclePath)
	}
	log.Debug("ciVisibilityTransport: creating transport instance [agentless: %t, testcycleurl: %s]", agentlessEnabled, urlsanitizer.SanitizeURL(testCycleURL))

	return &ciVisibilityTransport{
		config:           config,
		httpClient:       httpClient,
		testCycleURLPath: testCycleURL,
		headers:          defaultHeaders,
		agentless:        agentlessEnabled,
	}
}

// ciVisibilityPayloadError marks a failure to build the CI Visibility request
// payload itself — envelope serialization or the msgpack-to-JSON conversion —
// rather than a filesystem or network failure that happens while sending it.
// The trace writer reports this type at its final drop point so an SDK
// serialization defect reaches Error Tracking, while sending failures stay
// local-only.
type ciVisibilityPayloadError struct {
	op  string
	err error
}

func (e *ciVisibilityPayloadError) Error() string { return e.op + ": " + e.err.Error() }
func (e *ciVisibilityPayloadError) Unwrap() error { return e.err }

// send sends the CI Visibility payload to the Datadog endpoint.
// It prepares the payload, creates the HTTP request, and handles the response.
//
// Parameters:
//
//	p - The payload to be sent.
//
// Returns:
//
//	An io.ReadCloser for reading the response body, and an error if the operation fails.
func (t *ciVisibilityTransport) send(p payload) (body io.ReadCloser, err error) {
	defer p.Close()
	ciVisibilityPayload := &ciVisibilityPayload{payload: p, serializationTime: 0}
	buffer, bufferErr := ciVisibilityPayload.getBuffer(t.config)
	if bufferErr != nil {
		return nil, &ciVisibilityPayloadError{op: "cannot create buffer payload", err: bufferErr}
	}

	if bazel.IsPayloadFilesModeEnabled() {
		log.Debug("civisibility: test event payload transport mode is file; converting msgpack payload to JSON before writing to disk")
		jsonPayload, err := bazel.MsgpackToJSON(buffer.Bytes())
		if err != nil {
			return nil, &ciVisibilityPayloadError{op: "cannot convert payload to json", err: err}
		}
		if err := bazel.WritePayloadFile(bazel.PayloadKindTests, jsonPayload); err != nil {
			// filesystem failure, not a serialization defect — keep it local-only
			return nil, fmt.Errorf("cannot write test payload file: %w", err)
		}
		return http.NoBody, nil
	}

	log.Debug("civisibility: test event payload transport mode is http; sending payload to %s", urlsanitizer.SanitizeURL(t.testCycleURLPath))

	if t.agentless {
		// Compress payload
		var gzipBuffer bytes.Buffer
		gzipWriter := gzip.NewWriter(&gzipBuffer)
		_, err = io.Copy(gzipWriter, buffer)
		if err != nil {
			return nil, fmt.Errorf("cannot compress request body: %s", err.Error())
		}
		err = gzipWriter.Close()
		if err != nil {
			return nil, fmt.Errorf("cannot compress request body: %s", err.Error())
		}
		buffer = &gzipBuffer
	}

	req, err := http.NewRequest("POST", t.testCycleURLPath, buffer)
	if err != nil {
		return nil, fmt.Errorf("cannot create http request: %s", err.Error())
	}
	req.ContentLength = int64(buffer.Len())
	for header, value := range t.headers {
		req.Header.Set(header, value)
	}
	if t.agentless {
		req.Header.Set("Content-Encoding", "gzip")
	}
	log.Debug("ciVisibilityTransport: sending transport request: %d bytes", buffer.Len())

	startTime := time.Now()
	response, err := t.httpClient.Do(dsmhttp.SkipRequest(req))
	telemetry.EndpointPayloadRequestsMs(telemetry.TestCycleEndpointType, float64(time.Since(startTime).Milliseconds()))
	if err != nil {
		return nil, err
	}
	if code := response.StatusCode; code >= 400 {
		// error, check the body for context information and
		// return a nice error.
		msg := make([]byte, 1000)
		n, _ := response.Body.Read(msg)
		_ = response.Body.Close()
		txt := http.StatusText(code)
		telemetry.EndpointPayloadRequestsErrors(telemetry.TestCycleEndpointType, telemetry.GetErrorTypeFromStatusCode(code))
		if n > 0 {
			return nil, fmt.Errorf("%s (Status: %s)", msg[:n], txt)
		}
		return nil, fmt.Errorf("%s", txt)
	}
	return response.Body, nil
}

// sendStats is a no-op for CI Visibility transport as it does not support sending stats payloads.
//
// Parameters:
//
//	payload - The stats payload to be sent.
//
// Returns:
//
//	An error indicating that stats are not supported.
func (t *ciVisibilityTransport) sendStats(*pb.ClientStatsPayload, int) error {
	// Stats are not supported by CI Visibility agentless / EVP proxy.
	return nil
}

// endpoint returns the URL path of the test cycle endpoint. CI Visibility does
// not use the Datadog trace protocol, so the protocol argument is ignored.
//
// Returns:
//
//	The URL path as a string.
func (t *ciVisibilityTransport) endpoint(float64) string {
	return t.testCycleURLPath
}
