// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

// Package otlptls turns the OTLP TLS environment keys (OTEL_EXPORTER_OTLP_CERTIFICATE,
// OTEL_EXPORTER_OTLP_CLIENT_CERTIFICATE and OTEL_EXPORTER_OTLP_CLIENT_KEY, with their
// per-signal variants) into a *tls.Config. It is shared by every OTLP exporter, so it
// knows nothing about a specific signal or exporter.
package otlptls

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"

	"github.com/DataDog/dd-trace-go/v2/internal/config"
	"github.com/DataDog/dd-trace-go/v2/internal/log"
)

// level is one configuration level: the per-signal keys or the generic ones.
type level struct {
	// keyPrefix is the env var prefix of the level, for example OTEL_EXPORTER_OTLP_LOGS_.
	keyPrefix string
	files     config.OTLPTLSFiles
}

// LoadTLSConfig builds the TLS configuration of one OTLP signal from its TLS files.
//
// signal is the env var token of the signal, for example "LOGS" or "METRICS". It is only
// used to name the keys in warnings. specific holds the signal keys and generic the
// shared ones; the signal level wins over the generic one.
//
// The CA file replaces the system roots. The client certificate and key are only used
// together, and only when both come from the same level. A file that cannot be used is
// reported with one warning (key name and error, never the file content) and the next
// level is tried. It returns nil when nothing could be loaded, which keeps the system
// trust store and no client certificate.
func LoadTLSConfig(signal string, specific, generic config.OTLPTLSFiles) *tls.Config {
	levels := []level{
		{keyPrefix: "OTEL_EXPORTER_OTLP_" + signal + "_", files: specific},
		{keyPrefix: "OTEL_EXPORTER_OTLP_", files: generic},
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}

	for _, l := range levels {
		if l.files.Certificate == "" {
			continue
		}
		pool, err := loadCertPool(l.files.Certificate)
		if err != nil {
			log.Warn("OTLP TLS: ignoring %sCERTIFICATE: %s", l.keyPrefix, err.Error()) //errtrack:ignore invalid user configuration
			continue
		}
		tlsConfig.RootCAs = pool
		break
	}

	for _, l := range levels {
		certFile, keyFile := l.files.ClientCertificate, l.files.ClientKey
		if certFile == "" && keyFile == "" {
			continue
		}
		// A certificate without its key (or the opposite) is useless, and mixing it with
		// the other level could present an identity nobody configured.
		if certFile == "" || keyFile == "" {
			log.Warn("OTLP TLS: ignoring %sCLIENT_CERTIFICATE and %sCLIENT_KEY: both must be set", l.keyPrefix, l.keyPrefix) //errtrack:ignore invalid user configuration
			continue
		}
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			log.Warn("OTLP TLS: ignoring %sCLIENT_CERTIFICATE and %sCLIENT_KEY: %s", l.keyPrefix, l.keyPrefix, err.Error()) //errtrack:ignore invalid user configuration
			continue
		}
		tlsConfig.Certificates = []tls.Certificate{cert}
		break
	}

	if tlsConfig.RootCAs == nil && len(tlsConfig.Certificates) == 0 {
		return nil
	}
	return tlsConfig
}

func loadCertPool(path string) (*x509.CertPool, error) {
	pem, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("no PEM certificate found in %s", path)
	}
	return pool, nil
}
