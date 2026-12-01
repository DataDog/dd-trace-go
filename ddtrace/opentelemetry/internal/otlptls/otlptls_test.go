// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package otlptls

import (
	"crypto/x509"
	"encoding/pem"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/opentelemetry/internal/otlptls/otlptlstest"
	"github.com/DataDog/dd-trace-go/v2/internal/config"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
)

// caOf returns the pool that trusts only the CA file at path.
func caOf(t *testing.T, path string) *x509.CertPool {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	block, _ := pem.Decode(data)
	cert, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return pool
}

// clientDER returns the DER bytes of the certificate file at path.
func clientDER(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	block, _ := pem.Decode(data)
	return block.Bytes
}

func recordWarnings(t *testing.T) *log.RecordLogger {
	t.Helper()
	rec := new(log.RecordLogger)
	t.Cleanup(log.UseLogger(rec))
	return rec
}

func TestLoadTLSConfig(t *testing.T) {
	generic := otlptlstest.New(t)
	perSignal := otlptlstest.New(t)

	t.Run("signal CA wins over generic CA", func(t *testing.T) {
		got := LoadTLSConfig("LOGS",
			config.OTLPTLSFiles{Certificate: perSignal.CA},
			config.OTLPTLSFiles{Certificate: generic.CA})

		require.NotNil(t, got)
		assert.True(t, got.RootCAs.Equal(caOf(t, perSignal.CA)))
	})

	t.Run("signal client pair wins over generic pair", func(t *testing.T) {
		got := LoadTLSConfig("LOGS",
			config.OTLPTLSFiles{ClientCertificate: perSignal.ClientCertificate, ClientKey: perSignal.ClientKey},
			config.OTLPTLSFiles{ClientCertificate: generic.ClientCertificate, ClientKey: generic.ClientKey})

		require.NotNil(t, got)
		require.Len(t, got.Certificates, 1)
		assert.Equal(t, clientDER(t, perSignal.ClientCertificate), got.Certificates[0].Certificate[0])
	})

	t.Run("generic keys apply when the signal ones are unset", func(t *testing.T) {
		got := LoadTLSConfig("METRICS", config.OTLPTLSFiles{}, config.OTLPTLSFiles{
			Certificate: generic.CA, ClientCertificate: generic.ClientCertificate, ClientKey: generic.ClientKey,
		})

		require.NotNil(t, got)
		assert.True(t, got.RootCAs.Equal(caOf(t, generic.CA)))
		require.Len(t, got.Certificates, 1)
		assert.Equal(t, clientDER(t, generic.ClientCertificate), got.Certificates[0].Certificate[0])
	})

	t.Run("half-set signal pair is ignored with one warning and the generic pair is used", func(t *testing.T) {
		rec := recordWarnings(t)

		got := LoadTLSConfig("LOGS",
			config.OTLPTLSFiles{ClientCertificate: perSignal.ClientCertificate},
			config.OTLPTLSFiles{ClientCertificate: generic.ClientCertificate, ClientKey: generic.ClientKey})

		require.NotNil(t, got)
		require.Len(t, got.Certificates, 1)
		assert.Equal(t, clientDER(t, generic.ClientCertificate), got.Certificates[0].Certificate[0])
		require.Len(t, rec.Logs(), 1)
		assert.Contains(t, rec.Logs()[0], "OTEL_EXPORTER_OTLP_LOGS_CLIENT_CERTIFICATE")
		assert.Contains(t, rec.Logs()[0], "OTEL_EXPORTER_OTLP_LOGS_CLIENT_KEY")
	})

	t.Run("half-set generic pair is ignored with one warning", func(t *testing.T) {
		rec := recordWarnings(t)

		got := LoadTLSConfig("LOGS", config.OTLPTLSFiles{}, config.OTLPTLSFiles{ClientKey: generic.ClientKey})

		assert.Nil(t, got)
		require.Len(t, rec.Logs(), 1)
		assert.Contains(t, rec.Logs()[0], "OTEL_EXPORTER_OTLP_CLIENT_CERTIFICATE")
		assert.Contains(t, rec.Logs()[0], "OTEL_EXPORTER_OTLP_CLIENT_KEY")
	})

	t.Run("a certificate and a key from different levels are not combined", func(t *testing.T) {
		recordWarnings(t)

		got := LoadTLSConfig("LOGS",
			config.OTLPTLSFiles{ClientCertificate: perSignal.ClientCertificate},
			config.OTLPTLSFiles{ClientKey: generic.ClientKey})

		assert.Nil(t, got)
	})

	t.Run("missing signal CA warns once and the generic CA is used", func(t *testing.T) {
		rec := recordWarnings(t)

		got := LoadTLSConfig("LOGS",
			config.OTLPTLSFiles{Certificate: "/does/not/exist.pem"},
			config.OTLPTLSFiles{Certificate: generic.CA})

		require.NotNil(t, got)
		assert.True(t, got.RootCAs.Equal(caOf(t, generic.CA)))
		require.Len(t, rec.Logs(), 1)
		assert.Contains(t, rec.Logs()[0], "OTEL_EXPORTER_OTLP_LOGS_CERTIFICATE")
	})

	t.Run("signal CA that is not PEM warns once and the generic CA is used", func(t *testing.T) {
		rec := recordWarnings(t)
		notPEM := otlptlstest.WriteFile(t, "ca.pem", "not a certificate")

		got := LoadTLSConfig("METRICS",
			config.OTLPTLSFiles{Certificate: notPEM},
			config.OTLPTLSFiles{Certificate: generic.CA})

		require.NotNil(t, got)
		assert.True(t, got.RootCAs.Equal(caOf(t, generic.CA)))
		require.Len(t, rec.Logs(), 1)
		assert.Contains(t, rec.Logs()[0], "OTEL_EXPORTER_OTLP_METRICS_CERTIFICATE")
	})

	t.Run("a bad CA keeps a valid client pair", func(t *testing.T) {
		recordWarnings(t)

		got := LoadTLSConfig("LOGS", config.OTLPTLSFiles{
			Certificate: "/does/not/exist.pem", ClientCertificate: generic.ClientCertificate, ClientKey: generic.ClientKey,
		}, config.OTLPTLSFiles{})

		require.NotNil(t, got)
		assert.Nil(t, got.RootCAs)
		assert.Len(t, got.Certificates, 1)
	})

	t.Run("a bad client pair keeps a valid CA", func(t *testing.T) {
		rec := recordWarnings(t)
		// The key does not belong to the certificate.
		got := LoadTLSConfig("LOGS", config.OTLPTLSFiles{
			Certificate: generic.CA, ClientCertificate: generic.ClientCertificate, ClientKey: perSignal.ClientKey,
		}, config.OTLPTLSFiles{})

		require.NotNil(t, got)
		assert.True(t, got.RootCAs.Equal(caOf(t, generic.CA)))
		assert.Empty(t, got.Certificates)
		require.Len(t, rec.Logs(), 1)
	})

	t.Run("a bad signal pair falls back to the generic pair", func(t *testing.T) {
		recordWarnings(t)

		got := LoadTLSConfig("LOGS",
			config.OTLPTLSFiles{ClientCertificate: "/does/not/exist.pem", ClientKey: perSignal.ClientKey},
			config.OTLPTLSFiles{ClientCertificate: generic.ClientCertificate, ClientKey: generic.ClientKey})

		require.NotNil(t, got)
		require.Len(t, got.Certificates, 1)
		assert.Equal(t, clientDER(t, generic.ClientCertificate), got.Certificates[0].Certificate[0])
	})

	t.Run("all files invalid returns nil", func(t *testing.T) {
		rec := recordWarnings(t)

		got := LoadTLSConfig("LOGS",
			config.OTLPTLSFiles{Certificate: "/missing-1.pem", ClientCertificate: "/missing-2.pem", ClientKey: "/missing-3.pem"},
			config.OTLPTLSFiles{Certificate: "/missing-4.pem"})

		assert.Nil(t, got)
		assert.Len(t, rec.Logs(), 3)
	})

	t.Run("nothing set returns nil without warning", func(t *testing.T) {
		rec := recordWarnings(t)

		got := LoadTLSConfig("LOGS", config.OTLPTLSFiles{}, config.OTLPTLSFiles{})

		assert.Nil(t, got)
		assert.Empty(t, rec.Logs())
	})

	t.Run("warnings never contain file content", func(t *testing.T) {
		rec := recordWarnings(t)
		secret := "SECRET-CONTENT-OF-THE-FILE"
		bad := otlptlstest.WriteFile(t, "bad.pem", secret)

		LoadTLSConfig("LOGS", config.OTLPTLSFiles{Certificate: bad, ClientCertificate: bad, ClientKey: bad}, config.OTLPTLSFiles{})

		assert.NotContains(t, strings.Join(rec.Logs(), "\n"), secret)
	})

	t.Run("never skips server verification", func(t *testing.T) {
		got := LoadTLSConfig("LOGS", config.OTLPTLSFiles{Certificate: generic.CA}, config.OTLPTLSFiles{})

		require.NotNil(t, got)
		assert.False(t, got.InsecureSkipVerify)
	})
}
