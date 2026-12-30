// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025 Datadog, Inc.

package internal

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/internal/bazel"
	"github.com/DataDog/dd-trace-go/v2/internal/dsmhttp"
	"github.com/DataDog/dd-trace-go/v2/internal/processtags"
	"github.com/DataDog/dd-trace-go/v2/internal/telemetry/internal/transport"
)

func TestNewWriter_ValidConfig(t *testing.T) {
	config := WriterConfig{
		TracerConfig: TracerConfig{
			Service: "test-service",
			Env:     "test-env",
			Version: "1.0.0",
		},
		Endpoints: []*http.Request{
			{Method: http.MethodPost, URL: &url.URL{Scheme: "http", Host: "localhost", Path: "/telemetry"}},
		},
	}

	writer, err := NewWriter(config)
	assert.NoError(t, err)
	assert.NotNil(t, writer)
}

func TestNewWriter_CapsHTTPTimeout(t *testing.T) {
	for _, timeout := range []time.Duration{0, -time.Second, time.Minute} {
		w, err := NewWriter(WriterConfig{
			HTTPClient: &http.Client{Timeout: timeout},
			Endpoints: []*http.Request{
				{Method: http.MethodPost, URL: &url.URL{Scheme: "http", Host: "localhost", Path: "/telemetry"}},
			},
		})
		require.NoError(t, err)
		assert.Equal(t, 5*time.Second, w.(*writer).httpClient.Timeout, "timeout %v", timeout)
	}
}

func TestNewWriter_NoEndpoints(t *testing.T) {
	config := WriterConfig{
		TracerConfig: TracerConfig{
			Service: "test-service",
			Env:     "test-env",
			Version: "1.0.0",
		},
		Endpoints: []*http.Request{},
	}

	writer, err := NewWriter(config)
	assert.Error(t, err)
	assert.Nil(t, writer)
}

func TestNewWriter_ProcessTags(t *testing.T) {
	cfg := WriterConfig{
		TracerConfig: TracerConfig{
			Service: "test-service",
			Env:     "test-env",
			Version: "1.0.0",
		},
		Endpoints: []*http.Request{
			{Method: http.MethodPost, URL: &url.URL{Scheme: "http", Host: "localhost", Path: "/telemetry"}},
		},
	}

	t.Run("enabled", func(t *testing.T) {
		w, err := NewWriter(cfg)
		require.NoError(t, err)

		body := w.(*writer).body
		assert.NotEmpty(t, body.Application.ProcessTags)
	})
	t.Run("disabled", func(t *testing.T) {
		t.Setenv("DD_EXPERIMENTAL_PROPAGATE_PROCESS_TAGS_ENABLED", "false")
		processtags.Reload()

		w, err := NewWriter(cfg)
		require.NoError(t, err)

		body := w.(*writer).body
		assert.Empty(t, body.Application.ProcessTags)
	})
}

type testPayload struct {
	RequestTypeValue transport.RequestType `json:"request_type"`
	marshalJSON      func() ([]byte, error)
}

func (p *testPayload) MarshalJSON() ([]byte, error) {
	return p.marshalJSON()
}

func (p *testPayload) RequestType() transport.RequestType {
	return p.RequestTypeValue
}

func TestWriter_Flush_Success(t *testing.T) {
	config := WriterConfig{
		TracerConfig: TracerConfig{
			Service: "test-service",
			Env:     "test-env",
			Version: "1.0.0",
		},
	}

	var (
		marshalJSONCalled atomic.Bool
		payloadReceived   atomic.Bool
	)

	payload := testPayload{
		RequestTypeValue: "test",
		marshalJSON: func() ([]byte, error) {
			marshalJSONCalled.Store(true)
			return []byte(`{"request_type":"test"}`), nil
		},
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.ReadAll(r.Body)
		r.Body.Close()
		payloadReceived.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	req, err := http.NewRequest(http.MethodPost, server.URL, nil)
	require.NoError(t, err)

	config.Endpoints = append(config.Endpoints, req)
	writer, _ := NewWriter(config)

	bytesSent, err := writer.Flush(&payload)
	require.NoError(t, err)

	assert.NotZero(t, bytesSent)
	assert.True(t, marshalJSONCalled.Load())
	assert.True(t, payloadReceived.Load())
}

func TestWriter_Flush_Failure(t *testing.T) {
	config := WriterConfig{
		TracerConfig: TracerConfig{
			Service: "test-service",
			Env:     "test-env",
			Version: "1.0.0",
		},
	}

	var (
		marshalJSONCalled atomic.Bool
		payloadReceived   atomic.Bool
	)

	payload := testPayload{
		RequestTypeValue: "test",
		marshalJSON: func() ([]byte, error) {
			marshalJSONCalled.Store(true)
			return []byte(`{"request_type":"test"}`), nil
		},
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.ReadAll(r.Body)
		r.Body.Close()
		payloadReceived.Store(true)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()

	req, err := http.NewRequest(http.MethodPost, server.URL, nil)
	require.NoError(t, err)

	config.Endpoints = append(config.Endpoints, req)
	writer, _ := NewWriter(config)

	results, err := writer.Flush(&payload)
	require.Error(t, err)
	assert.Len(t, results, 1)
	assert.ErrorContains(t, err, `400 Bad Request`)
	assert.True(t, results[0].RequestAttempted)
	assert.Equal(t, http.StatusBadRequest, results[0].StatusCode)
	assert.True(t, marshalJSONCalled.Load())
	assert.True(t, payloadReceived.Load())
}

// TestWriter_Flush_UnresponsiveEndpointZeroTimeout covers an HTTP client with
// no timeout talking to an endpoint that accepts the request but never
// responds. Flush must still return, so shutdown can't wait on it forever.
func TestWriter_Flush_UnresponsiveEndpointZeroTimeout(t *testing.T) {
	received := make(chan struct{}, 1)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case received <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	defer close(release)

	req, err := http.NewRequest(http.MethodPost, server.URL, nil)
	require.NoError(t, err)
	writer, err := NewWriter(WriterConfig{
		HTTPClient: &http.Client{},
		Endpoints:  []*http.Request{req},
	})
	require.NoError(t, err)

	payload := testPayload{
		RequestTypeValue: "test",
		marshalJSON:      func() ([]byte, error) { return []byte(`{"request_type":"test"}`), nil },
	}
	done := make(chan error, 1)
	go func() {
		_, err := writer.Flush(&payload)
		done <- err
	}()
	<-received
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(15 * time.Second):
		t.Fatal("Flush blocked on an endpoint that never responds")
	}
}

func TestWriter_Flush_MultipleEndpoints(t *testing.T) {
	config := WriterConfig{
		TracerConfig: TracerConfig{
			Service: "test-service",
			Env:     "test-env",
			Version: "1.0.0",
		},
	}

	var (
		marshalJSONCalled atomic.Int64
		payloadReceived1  atomic.Bool
		payloadReceived2  atomic.Bool
	)

	payload := testPayload{
		RequestTypeValue: "test",
		marshalJSON: func() ([]byte, error) {
			marshalJSONCalled.Add(1)
			return []byte(`{"request_type":"test"}`), nil
		},
	}

	server1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.ReadAll(r.Body)
		r.Body.Close()
		payloadReceived1.Store(true)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server1.Close()

	server2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.ReadAll(r.Body)
		r.Body.Close()
		assert.True(t, payloadReceived1.Load())
		payloadReceived2.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer server2.Close()

	req1, err := http.NewRequest(http.MethodPost, server1.URL, nil)
	require.NoError(t, err)

	config.Endpoints = append(config.Endpoints, req1)
	req2, err := http.NewRequest(http.MethodPost, server2.URL, nil)
	require.NoError(t, err)

	config.Endpoints = append(config.Endpoints, req2)
	writer, _ := NewWriter(config)

	results, err := writer.Flush(&payload)
	assert.NoError(t, err)

	assert.Len(t, results, 2)
	assert.ErrorContains(t, results[0].Error, `500 Internal Server Error`)
	assert.Equal(t, http.StatusInternalServerError, results[0].StatusCode)
	assert.Equal(t, time.Duration(0), results[0].CallDuration)
	assert.Zero(t, results[0].PayloadByteSize)

	assert.Equal(t, http.StatusOK, results[1].StatusCode)
	assert.InDelta(t, time.Duration(1), results[1].CallDuration, float64(time.Second))
	assert.NotZero(t, results[1].PayloadByteSize)
	assert.NoError(t, results[1].Error)

	assert.EqualValues(t, 2, marshalJSONCalled.Load())
	assert.True(t, payloadReceived2.Load())
}

func TestWriter_Flush_FileSinkWritesTelemetryPayload(t *testing.T) {
	t.Setenv(bazel.PayloadsInFilesEnv, "true")
	outputsDir := t.TempDir()
	t.Setenv(bazel.UndeclaredOutputsDirEnv, outputsDir)
	bazel.ResetForTesting()
	t.Cleanup(bazel.ResetForTesting)

	var httpCalls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpCalls.Add(1)
		io.ReadAll(r.Body)
		r.Body.Close()
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	req, err := http.NewRequest(http.MethodPost, server.URL, nil)
	require.NoError(t, err)

	writer, err := NewWriter(WriterConfig{
		TracerConfig: TracerConfig{
			Service: "test-service",
			Env:     "test-env",
			Version: "1.0.0",
		},
		Endpoints: []*http.Request{req},
	})
	require.NoError(t, err)

	results, err := writer.Flush(&transport.AppStarted{})
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.False(t, results[0].RequestAttempted)
	assert.Zero(t, results[0].StatusCode)
	assert.NotZero(t, results[0].PayloadByteSize)
	assert.Zero(t, httpCalls.Load())

	payloadDir := filepath.Join(outputsDir, "payloads", "telemetry")
	files, err := os.ReadDir(payloadDir)
	require.NoError(t, err)
	require.Len(t, files, 1)

	payloadPath := filepath.Join(payloadDir, files[0].Name())
	payloadBytes, err := os.ReadFile(payloadPath)
	require.NoError(t, err)
	assert.Equal(t, results[0].PayloadByteSize, len(payloadBytes))

	var body transport.Body
	require.NoError(t, json.Unmarshal(payloadBytes, &body))
	assert.Equal(t, transport.RequestTypeAppStarted, body.RequestType)
	assert.Equal(t, int64(1), body.SeqID)
	assert.Equal(t, "v2", body.APIVersion)
	require.IsType(t, &transport.AppStarted{}, body.Payload)
}

func TestWriter_Flush_FileSinkMissingOutputsDir(t *testing.T) {
	t.Setenv(bazel.PayloadsInFilesEnv, "true")
	t.Setenv(bazel.UndeclaredOutputsDirEnv, "")
	bazel.ResetForTesting()
	t.Cleanup(bazel.ResetForTesting)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.ReadAll(r.Body)
		r.Body.Close()
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	req, err := http.NewRequest(http.MethodPost, server.URL, nil)
	require.NoError(t, err)

	writer, err := NewWriter(WriterConfig{
		TracerConfig: TracerConfig{
			Service: "test-service",
			Env:     "test-env",
			Version: "1.0.0",
		},
		Endpoints: []*http.Request{req},
	})
	require.NoError(t, err)

	results, err := writer.Flush(&transport.AppClosing{})
	require.Error(t, err)
	require.Len(t, results, 1)
	assert.False(t, results[0].RequestAttempted)
	assert.ErrorContains(t, err, bazel.UndeclaredOutputsDirEnv)
}

func TestWriter_Flush_FileSinkOrdering(t *testing.T) {
	t.Setenv(bazel.PayloadsInFilesEnv, "true")
	outputsDir := t.TempDir()
	t.Setenv(bazel.UndeclaredOutputsDirEnv, outputsDir)
	bazel.ResetForTesting()
	t.Cleanup(bazel.ResetForTesting)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.ReadAll(r.Body)
		r.Body.Close()
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	req, err := http.NewRequest(http.MethodPost, server.URL, nil)
	require.NoError(t, err)

	writer, err := NewWriter(WriterConfig{
		TracerConfig: TracerConfig{
			Service: "test-service",
			Env:     "test-env",
			Version: "1.0.0",
		},
		Endpoints: []*http.Request{req},
	})
	require.NoError(t, err)

	_, err = writer.Flush(&transport.AppStarted{})
	require.NoError(t, err)
	_, err = writer.Flush(&transport.AppClosing{})
	require.NoError(t, err)

	payloadDir := filepath.Join(outputsDir, "payloads", "telemetry")
	files, err := os.ReadDir(payloadDir)
	require.NoError(t, err)
	require.Len(t, files, 2)

	names := []string{files[0].Name(), files[1].Name()}
	sortedNames := append([]string(nil), names...)
	sort.Strings(sortedNames)
	assert.Equal(t, sortedNames, names)

	firstBytes, err := os.ReadFile(filepath.Join(payloadDir, names[0]))
	require.NoError(t, err)
	secondBytes, err := os.ReadFile(filepath.Join(payloadDir, names[1]))
	require.NoError(t, err)

	var firstBody, secondBody transport.Body
	require.NoError(t, json.Unmarshal(firstBytes, &firstBody))
	require.NoError(t, json.Unmarshal(secondBytes, &secondBody))

	assert.Equal(t, int64(1), firstBody.SeqID)
	assert.Equal(t, int64(2), secondBody.SeqID)
	assert.Equal(t, transport.RequestTypeAppStarted, firstBody.RequestType)
	assert.Equal(t, transport.RequestTypeAppClosing, secondBody.RequestType)
}

func TestWriterParallel(t *testing.T) {
	config := WriterConfig{
		TracerConfig: TracerConfig{
			Service: "test-service",
			Env:     "test-env",
			Version: "1.0.0",
		},
	}

	var (
		marshalJSONCalled atomic.Int64
		payloadReceived   atomic.Int64
	)

	payload := testPayload{
		RequestTypeValue: "test",
		marshalJSON: func() ([]byte, error) {
			marshalJSONCalled.Add(1)
			return []byte(`{"request_type":"test"}`), nil
		},
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.ReadAll(r.Body)
		r.Body.Close()
		payloadReceived.Add(1)
		w.WriteHeader(http.StatusTeapot)
	}))
	defer server.Close()

	req, err := http.NewRequest(http.MethodPost, server.URL, nil)
	require.NoError(t, err)

	// 2 endpoints that just happens to be the same
	config.Endpoints = append(config.Endpoints, req)
	config.Endpoints = append(config.Endpoints, req)

	writer, _ := NewWriter(config)

	const numRequests = 100
	var wg sync.WaitGroup
	wg.Add(numRequests)
	for range numRequests {
		go func() {
			defer wg.Done()
			_, err := writer.Flush(&payload)
			require.Error(t, err)
		}()
	}

	wg.Wait()

	time.Sleep(50 * time.Millisecond) // ensure all marshalJSON calls are done

	assert.EqualValues(t, numRequests*2, marshalJSONCalled.Load())
	assert.EqualValues(t, numRequests*2, payloadReceived.Load())
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestWriter_Flush_SkipsDataStreams(t *testing.T) {
	dsmhttp.SetEnabled(true)
	defer dsmhttp.SetEnabled(false)
	req, err := http.NewRequest(http.MethodPost, "http://agent.test/telemetry", nil)
	require.NoError(t, err)
	var allowed []bool
	w, err := NewWriter(WriterConfig{
		HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			allowed = append(allowed, dsmhttp.Allowed(r.Context()))
			_, _ = io.Copy(io.Discard, r.Body)
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		})},
		Endpoints: []*http.Request{req},
	})
	require.NoError(t, err)
	_, err = w.Flush(&testPayload{
		RequestTypeValue: "test",
		marshalJSON:      func() ([]byte, error) { return []byte(`{}`), nil },
	})
	require.NoError(t, err)
	assert.Equal(t, []bool{false}, allowed)
}
