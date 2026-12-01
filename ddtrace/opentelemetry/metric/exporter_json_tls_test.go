// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package metric

import (
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/opentelemetry/internal/otlptls/otlptlstest"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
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

func TestJSONExporterTLS(t *testing.T) {
	t.Run("exports to an https endpoint signed by the CA file", func(t *testing.T) {
		files := otlptlstest.New(t)
		url, accepted := newTLSCollector(t, files, false)
		t.Setenv("OTEL_EXPORTER_OTLP_METRICS_CERTIFICATE", files.CA)
		useJSONProtocol(t, url)

		exp, err := newDatadogOTLPExporter(t.Context(), nil, nil, nil)
		require.NoError(t, err)
		defer exp.Shutdown(t.Context())

		require.NoError(t, exp.Export(t.Context(), oneMetric()))
		assert.Equal(t, 1, *accepted)
	})

	t.Run("rejects an unknown authority without the CA file", func(t *testing.T) {
		files := otlptlstest.New(t)
		url, accepted := newTLSCollector(t, files, false)
		useJSONProtocol(t, url)

		exp, err := newDatadogOTLPExporter(t.Context(), nil, nil, nil)
		require.NoError(t, err)
		defer exp.Shutdown(t.Context())

		err = exp.Export(t.Context(), oneMetric())
		// The concrete cause depends on the platform verifier, but it is always wrapped in this type.
		var verifyErr *tls.CertificateVerificationError
		assert.ErrorAs(t, err, &verifyErr)
		assert.Zero(t, *accepted)
	})

	t.Run("presents the client certificate to an mTLS endpoint", func(t *testing.T) {
		files := otlptlstest.New(t)
		url, accepted := newTLSCollector(t, files, true)
		t.Setenv("OTEL_EXPORTER_OTLP_METRICS_CERTIFICATE", files.CA)
		t.Setenv("OTEL_EXPORTER_OTLP_METRICS_CLIENT_CERTIFICATE", files.ClientCertificate)
		t.Setenv("OTEL_EXPORTER_OTLP_METRICS_CLIENT_KEY", files.ClientKey)
		useJSONProtocol(t, url)

		exp, err := newDatadogOTLPExporter(t.Context(), nil, nil, nil)
		require.NoError(t, err)
		defer exp.Shutdown(t.Context())

		require.NoError(t, exp.Export(t.Context(), oneMetric()))
		assert.Equal(t, 1, *accepted)
	})

	t.Run("an mTLS endpoint rejects the export without the client certificate", func(t *testing.T) {
		files := otlptlstest.New(t)
		url, accepted := newTLSCollector(t, files, true)
		t.Setenv("OTEL_EXPORTER_OTLP_METRICS_CERTIFICATE", files.CA)
		useJSONProtocol(t, url)

		exp, err := newDatadogOTLPExporter(t.Context(), nil, nil, nil)
		require.NoError(t, err)
		defer exp.Shutdown(t.Context())

		assert.Error(t, exp.Export(t.Context(), oneMetric()))
		assert.Zero(t, *accepted)
	})

	t.Run("a bad metrics CA falls back to the shared CA", func(t *testing.T) {
		files := otlptlstest.New(t)
		url, accepted := newTLSCollector(t, files, false)
		t.Setenv("OTEL_EXPORTER_OTLP_METRICS_CERTIFICATE", "/does/not/exist.pem")
		t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", files.CA)
		useJSONProtocol(t, url)

		exp, err := newDatadogOTLPExporter(t.Context(), nil, nil, nil)
		require.NoError(t, err)
		defer exp.Shutdown(t.Context())

		require.NoError(t, exp.Export(t.Context(), oneMetric()))
		assert.Equal(t, 1, *accepted)
	})

	t.Run("an insecure endpoint with TLS files fails the meter provider without leaking the URL", func(t *testing.T) {
		files := otlptlstest.New(t)
		t.Setenv("OTEL_EXPORTER_OTLP_METRICS_CERTIFICATE", files.CA)
		t.Setenv("OTEL_EXPORTER_OTLP_METRICS_INSECURE", "true")
		useJSONProtocol(t, "https://user:secret@collector.example.com:4318/v1/metrics")

		_, err := NewMeterProvider()

		require.Error(t, err)
		assert.NotContains(t, err.Error(), "collector.example.com")
		assert.NotContains(t, err.Error(), "secret")
	})

	t.Run("an unusable file leaves a plain http endpoint working", func(t *testing.T) {
		url, requests := newCollector(t, nil)
		t.Setenv("OTEL_EXPORTER_OTLP_METRICS_CERTIFICATE", "/does/not/exist.pem")
		useJSONProtocol(t, url)

		exp, err := newDatadogOTLPExporter(t.Context(), nil, nil, nil)
		require.NoError(t, err)
		defer exp.Shutdown(t.Context())

		require.NoError(t, exp.Export(t.Context(), oneMetric()))
		assert.NotNil(t, <-requests)
	})
}

func TestJSONExporterTLSIgnoresWithHTTPExporterTLS(t *testing.T) {
	warnHTTPOptionsIgnored = sync.Once{}
	logger := new(log.RecordLogger)
	defer log.UseLogger(logger)()
	files := otlptlstest.New(t)
	url, accepted := newTLSCollector(t, files, false)
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_CERTIFICATE", files.CA)
	useJSONProtocol(t, url)

	// An empty TLS config would reject the test server if it was used.
	opts := []otlpmetrichttp.Option{otlpmetrichttp.WithTLSClientConfig(&tls.Config{MinVersion: tls.VersionTLS12})}
	exp, err := newDatadogOTLPExporter(t.Context(), opts, nil, nil)
	require.NoError(t, err)
	defer exp.Shutdown(t.Context())

	require.NoError(t, exp.Export(t.Context(), oneMetric()))
	assert.Equal(t, 1, *accepted)
	assert.Equal(t, 1, strings.Count(strings.Join(logger.Logs(), "\n"), "WithHTTPExporter options are ignored"))
}
