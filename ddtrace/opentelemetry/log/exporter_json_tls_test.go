// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package log

import (
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/opentelemetry/internal/otlptls/otlptlstest"
	"github.com/DataDog/dd-trace-go/v2/internal/config"
)

// newTLSCollector starts a test collector over https and returns its URL and the number of
// exports it accepted. With mTLS, it rejects clients without a certificate signed by the CA.
func newTLSCollector(t *testing.T, files *otlptlstest.Files, mTLS bool) (url string, accepted *int) {
	t.Helper()
	var count int
	var mu sync.Mutex
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		count++
		mu.Unlock()
	}))
	srv.TLS = files.ServerConfig(mTLS)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv.URL, &count
}

// setJSONLogsEnv selects the http/json logs exporter with a short timeout, so failures end fast.
func setJSONLogsEnv(t *testing.T, endpoint string) {
	t.Helper()
	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_PROTOCOL", "http/json")
	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_TIMEOUT", "3000")
	if endpoint != "" {
		t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", endpoint)
	}
}

func TestJSONExporterTLS(t *testing.T) {
	t.Cleanup(func() { config.CreateNew() })

	t.Run("exports to an https endpoint signed by the CA file", func(t *testing.T) {
		files := otlptlstest.New(t)
		url, accepted := newTLSCollector(t, files, false)
		setJSONLogsEnv(t, url)
		t.Setenv("OTEL_EXPORTER_OTLP_LOGS_CERTIFICATE", files.CA)
		config.CreateNew()

		exporter, err := newOTLPExporter(t.Context(), nil, nil)
		require.NoError(t, err)
		defer exporter.Shutdown(t.Context())

		require.NoError(t, exporter.Export(t.Context(), oneLogRecord(t)))
		assert.Equal(t, 1, *accepted)
	})

	t.Run("rejects an unknown authority without the CA file", func(t *testing.T) {
		files := otlptlstest.New(t)
		url, accepted := newTLSCollector(t, files, false)
		setJSONLogsEnv(t, url)
		config.CreateNew()

		exporter, err := newOTLPExporter(t.Context(), nil, nil)
		require.NoError(t, err)
		defer exporter.Shutdown(t.Context())

		err = exporter.Export(t.Context(), oneLogRecord(t))
		// The concrete cause depends on the platform verifier, but it is always wrapped in this type.
		var verifyErr *tls.CertificateVerificationError
		assert.ErrorAs(t, err, &verifyErr)
		assert.Zero(t, *accepted)
	})

	t.Run("presents the client certificate to an mTLS endpoint", func(t *testing.T) {
		files := otlptlstest.New(t)
		url, accepted := newTLSCollector(t, files, true)
		setJSONLogsEnv(t, url)
		t.Setenv("OTEL_EXPORTER_OTLP_LOGS_CERTIFICATE", files.CA)
		t.Setenv("OTEL_EXPORTER_OTLP_LOGS_CLIENT_CERTIFICATE", files.ClientCertificate)
		t.Setenv("OTEL_EXPORTER_OTLP_LOGS_CLIENT_KEY", files.ClientKey)
		config.CreateNew()

		exporter, err := newOTLPExporter(t.Context(), nil, nil)
		require.NoError(t, err)
		defer exporter.Shutdown(t.Context())

		require.NoError(t, exporter.Export(t.Context(), oneLogRecord(t)))
		assert.Equal(t, 1, *accepted)
	})

	t.Run("an mTLS endpoint rejects the export without the client certificate", func(t *testing.T) {
		files := otlptlstest.New(t)
		url, accepted := newTLSCollector(t, files, true)
		setJSONLogsEnv(t, url)
		t.Setenv("OTEL_EXPORTER_OTLP_LOGS_CERTIFICATE", files.CA)
		config.CreateNew()

		exporter, err := newOTLPExporter(t.Context(), nil, nil)
		require.NoError(t, err)
		defer exporter.Shutdown(t.Context())

		assert.Error(t, exporter.Export(t.Context(), oneLogRecord(t)))
		assert.Zero(t, *accepted)
	})

	t.Run("a bad logs CA falls back to the shared CA", func(t *testing.T) {
		files := otlptlstest.New(t)
		url, accepted := newTLSCollector(t, files, false)
		setJSONLogsEnv(t, url)
		t.Setenv("OTEL_EXPORTER_OTLP_LOGS_CERTIFICATE", "/does/not/exist.pem")
		t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", files.CA)
		config.CreateNew()

		exporter, err := newOTLPExporter(t.Context(), nil, nil)
		require.NoError(t, err)
		defer exporter.Shutdown(t.Context())

		require.NoError(t, exporter.Export(t.Context(), oneLogRecord(t)))
		assert.Equal(t, 1, *accepted)
	})

	t.Run("an http endpoint with TLS files fails without leaking the URL", func(t *testing.T) {
		files := otlptlstest.New(t)
		setJSONLogsEnv(t, "http://user:secret@collector.example.com:4318/v1/logs")
		t.Setenv("OTEL_EXPORTER_OTLP_LOGS_CERTIFICATE", files.CA)
		config.CreateNew()

		_, err := newOTLPExporter(t.Context(), nil, nil)

		require.Error(t, err)
		assert.NotContains(t, err.Error(), "collector.example.com")
		assert.NotContains(t, err.Error(), "secret")
	})

	t.Run("the agent default http endpoint with TLS files fails the provider", func(t *testing.T) {
		files := otlptlstest.New(t)
		setJSONLogsEnv(t, "")
		t.Setenv("OTEL_EXPORTER_OTLP_LOGS_CERTIFICATE", files.CA)
		t.Setenv("DD_LOGS_OTEL_ENABLED", "true")
		config.CreateNew()
		t.Cleanup(func() {
			// A failed init leaves the once consumed, and there is no provider to shut down.
			globalLoggerProviderMu.Lock()
			defer globalLoggerProviderMu.Unlock()
			globalLoggerProviderOnce = sync.Once{}
		})

		err := InitGlobalLoggerProvider(t.Context())

		assert.Error(t, err)
		assert.Nil(t, GetGlobalLoggerProvider())
	})

	t.Run("an unusable file leaves a plain http endpoint working", func(t *testing.T) {
		url, requests := newCollector(t, nil)
		setJSONLogsEnv(t, url)
		t.Setenv("OTEL_EXPORTER_OTLP_LOGS_CERTIFICATE", "/does/not/exist.pem")
		config.CreateNew()

		exporter, err := newOTLPExporter(t.Context(), nil, nil)
		require.NoError(t, err)
		defer exporter.Shutdown(t.Context())

		require.NoError(t, exporter.Export(t.Context(), oneLogRecord(t)))
		assert.NotNil(t, <-requests)
	})
}
