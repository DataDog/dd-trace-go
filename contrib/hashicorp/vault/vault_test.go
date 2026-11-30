// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package vault

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"

	"github.com/hashicorp/vault/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const secretMountPath = "/ns1/ns2/secret"

func setupServer(t *testing.T) (*httptest.Server, func()) {
	storage := make(map[string]string)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			slurp, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Body.Close()
			storage[r.URL.Path] = string(slurp)
			fmt.Fprintln(w, "{}")
		case http.MethodGet:
			val, ok := storage[r.URL.Path]
			if !ok {
				http.Error(w, "No data for key.", http.StatusNotFound)
				return
			}
			secret := api.Secret{Data: make(map[string]interface{})}
			json.Unmarshal([]byte(val), &secret.Data)
			if err := json.NewEncoder(w).Encode(secret); err != nil {
				t.Fatal(err)
			}
		}
	}))
	return ts, func() {
		ts.Close()
	}
}

func setupClient(ts *httptest.Server) (*api.Client, error) {
	config := &api.Config{
		HttpClient: NewHTTPClient(),
		Address:    ts.URL,
	}
	client, err := api.NewClient(config)
	if err != nil {
		return nil, err
	}
	return client, nil
}

func TestNewHTTPClient(t *testing.T) {
	ts, cleanup := setupServer(t)
	defer cleanup()

	client, err := setupClient(ts)
	if err != nil {
		t.Fatal(err)
	}
	testMountReadWrite(client, t)
}

func TestWrapHTTPClient(t *testing.T) {
	ts, cleanup := setupServer(t)
	defer cleanup()

	httpClient := http.Client{}
	config := &api.Config{
		HttpClient: WrapHTTPClient(&httpClient),
		Address:    ts.URL,
	}
	client, err := api.NewClient(config)
	if err != nil {
		t.Fatal(err)
	}
	client.SetToken("myroot")

	testMountReadWrite(client, t)
}

// mountKV mounts the K/V engine on secretMountPath and returns a function to unmount it.
// See: https://www.vaultproject.io/docs/secrets/
func mountKV(c *api.Client, t *testing.T) func() {
	secretMount := api.MountInput{
		Type:        "kv",
		Description: "Test KV Store",
		Local:       true,
	}
	if err := c.Sys().Mount(secretMountPath, &secretMount); err != nil {
		t.Fatal(err)
	}
	return func() {
		c.Sys().Unmount(secretMountPath)
	}
}

func testMountReadWrite(c *api.Client, t *testing.T) {
	key := secretMountPath + "/test"
	fullPath := "/v1" + key
	data := map[string]interface{}{"Key1": "Val1", "Key2": "Val2"}

	hostname := ""
	url, err := url.Parse(c.Address())
	if err == nil {
		hostname = strings.TrimPrefix(url.Hostname(), "www.")
	}

	t.Run("mount", func(t *testing.T) {
		assert := assert.New(t)
		mt := mocktracer.Start()
		defer mt.Stop()
		defer mountKV(c, t)()

		spans := mt.FinishedSpans()
		assert.Len(spans, 1)
		span := spans[0]

		// Mount operation
		assert.Equal("vault", span.Tag(ext.ServiceName))
		assert.Equal("http.request", span.OperationName())
		assert.Equal("/v1/sys/mounts/ns1/ns2/secret", span.Tag(ext.HTTPURL))
		assert.Equal(http.MethodPost, span.Tag(ext.HTTPMethod))
		assert.Equal(http.MethodPost+" /v1/sys/mounts/ns1/ns2/secret", span.Tag(ext.ResourceName))
		assert.Equal(ext.SpanTypeHTTP, span.Tag(ext.SpanType))
		assert.Equal(float64(200), span.Tag(ext.HTTPCode))
		assert.Zero(span.Tag(ext.ErrorMsg))
		assert.Nil(span.Tag(ext.ErrorMsg))
		assert.Nil(span.Tag("vault.namespace"))
		assert.Equal("hashicorp/vault", span.Tag(ext.Component))
		assert.Equal(string(instrumentation.PackageHashicorpVaultAPI), span.Integration())
		assert.Equal(ext.SpanKindClient, span.Tag(ext.SpanKind))
		assert.Equal(hostname, span.Tag(ext.NetworkDestinationName))
	})

	t.Run("write", func(t *testing.T) {
		assert := assert.New(t)
		mt := mocktracer.Start()
		defer mt.Stop()
		defer mountKV(c, t)()

		// Write key
		_, err := c.Logical().Write(key, data)
		if err != nil {
			t.Fatal(err)
		}
		spans := mt.FinishedSpans()
		assert.Len(spans, 2)
		span := spans[1]

		assert.Equal("vault", span.Tag(ext.ServiceName))
		assert.Equal("http.request", span.OperationName())
		assert.Equal(fullPath, span.Tag(ext.HTTPURL))
		assert.Equal(http.MethodPut, span.Tag(ext.HTTPMethod))
		assert.Equal(http.MethodPut+" "+fullPath, span.Tag(ext.ResourceName))
		assert.Equal(ext.SpanTypeHTTP, span.Tag(ext.SpanType))
		assert.Equal(float64(200), span.Tag(ext.HTTPCode))
		assert.Zero(span.Tag(ext.ErrorMsg))
		assert.Nil(span.Tag(ext.ErrorMsg))
		assert.Nil(span.Tag("vault.namespace"))
		assert.Equal("hashicorp/vault", span.Tag(ext.Component))
		assert.Equal(string(instrumentation.PackageHashicorpVaultAPI), span.Integration())
		assert.Equal(ext.SpanKindClient, span.Tag(ext.SpanKind))
		assert.Equal(hostname, span.Tag(ext.NetworkDestinationName))
	})

	t.Run("read", func(t *testing.T) {
		assert := assert.New(t)
		mt := mocktracer.Start()
		defer mt.Stop()
		defer mountKV(c, t)()

		// Write the key first
		_, err := c.Logical().Write(key, data)
		if err != nil {
			t.Fatal(err)
		}
		// Read key
		secret, err := c.Logical().Read(key)
		if err != nil {
			t.Fatal(err)
		}
		spans := mt.FinishedSpans()
		assert.Len(spans, 3)
		span := spans[2]

		assert.Equal(secret.Data["Key1"], data["Key1"])
		assert.Equal(secret.Data["Key2"], data["Key2"])
		assert.Equal("vault", span.Tag(ext.ServiceName))
		assert.Equal("http.request", span.OperationName())
		assert.Equal(fullPath, span.Tag(ext.HTTPURL))
		assert.Equal(http.MethodGet, span.Tag(ext.HTTPMethod))
		assert.Equal(http.MethodGet+" "+fullPath, span.Tag(ext.ResourceName))
		assert.Equal(ext.SpanTypeHTTP, span.Tag(ext.SpanType))
		assert.Equal(float64(200), span.Tag(ext.HTTPCode))
		assert.Zero(span.Tag(ext.ErrorMsg))
		assert.Nil(span.Tag(ext.ErrorMsg))
		assert.Nil(span.Tag("vault.namespace"))
		assert.Equal("hashicorp/vault", span.Tag(ext.Component))
		assert.Equal(string(instrumentation.PackageHashicorpVaultAPI), span.Integration())
		assert.Equal(ext.SpanKindClient, span.Tag(ext.SpanKind))
		assert.Equal(hostname, span.Tag(ext.NetworkDestinationName))
	})
}

func TestReadError(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()

	ts, cleanup := setupServer(t)
	defer cleanup()
	client, err := setupClient(ts)
	if err != nil {
		t.Fatal(err)
	}
	defer mountKV(client, t)()

	hostname := ""
	url, err := url.Parse(client.Address())
	if err == nil {
		hostname = strings.TrimPrefix(url.Hostname(), "www.")
	}

	key := "/some/bad/key"
	fullPath := "/v1" + key
	secret, err := client.Logical().Read(key)
	if err == nil {
		t.Fatalf("Expected error when reading key from %s, but it returned: %#v", key, secret)
	}
	spans := mt.FinishedSpans()
	assert.Len(spans, 2)
	span := spans[1]

	// Read key error
	assert.Equal("vault", span.Tag(ext.ServiceName))
	assert.Equal("http.request", span.OperationName())
	assert.Equal(fullPath, span.Tag(ext.HTTPURL))
	assert.Equal(http.MethodGet, span.Tag(ext.HTTPMethod))
	assert.Equal(http.MethodGet+" "+fullPath, span.Tag(ext.ResourceName))
	assert.Equal(ext.SpanTypeHTTP, span.Tag(ext.SpanType))
	assert.Equal(float64(404), span.Tag(ext.HTTPCode))
	assert.Equal("404: Not Found", span.Tag(ext.ErrorMsg))
	assert.NotNil(span.Tag(ext.ErrorMsg))
	assert.Nil(span.Tag("vault.namespace"))
	assert.Equal("hashicorp/vault", span.Tag(ext.Component))
	assert.Equal(string(instrumentation.PackageHashicorpVaultAPI), span.Integration())
	assert.Equal(ext.SpanKindClient, span.Tag(ext.SpanKind))
	assert.Equal(hostname, span.Tag(ext.NetworkDestinationName))
}

func TestNamespace(t *testing.T) {
	ts, cleanup := setupServer(t)
	defer cleanup()
	client, err := setupClient(ts)
	if err != nil {
		t.Fatal(err)
	}
	defer mountKV(client, t)()

	namespace := "/some/namespace"
	client.SetNamespace(namespace)
	key := secretMountPath + "/testNamespace"
	fullPath := "/v1" + key

	hostname := ""
	url, err := url.Parse(client.Address())
	if err == nil {
		hostname = strings.TrimPrefix(url.Hostname(), "www.")
	}

	t.Run("write", func(t *testing.T) {
		assert := assert.New(t)
		mt := mocktracer.Start()
		defer mt.Stop()

		// Write key with namespace
		data := map[string]interface{}{"Key1": "Val1", "Key2": "Val2"}
		_, err = client.Logical().Write(key, data)
		if err != nil {
			t.Fatal(err)
		}
		spans := mt.FinishedSpans()
		assert.Len(spans, 1)
		span := spans[0]

		assert.Equal("vault", span.Tag(ext.ServiceName))
		assert.Equal("http.request", span.OperationName())
		assert.Equal("http.request", span.OperationName())
		assert.Equal(fullPath, span.Tag(ext.HTTPURL))
		assert.Equal(http.MethodPut, span.Tag(ext.HTTPMethod))
		assert.Equal(http.MethodPut+" "+fullPath, span.Tag(ext.ResourceName))
		assert.Equal(ext.SpanTypeHTTP, span.Tag(ext.SpanType))
		assert.Equal(float64(200), span.Tag(ext.HTTPCode))
		assert.Zero(span.Tag(ext.ErrorMsg))
		assert.Nil(span.Tag(ext.ErrorMsg))
		assert.Equal(namespace, span.Tag("vault.namespace"))
		assert.Equal("hashicorp/vault", span.Tag(ext.Component))
		assert.Equal(string(instrumentation.PackageHashicorpVaultAPI), span.Integration())
		assert.Equal(ext.SpanKindClient, span.Tag(ext.SpanKind))
		assert.Equal(hostname, span.Tag(ext.NetworkDestinationName))
	})

	t.Run("read", func(t *testing.T) {
		assert := assert.New(t)
		mt := mocktracer.Start()
		defer mt.Stop()

		// Write key with namespace first
		data := map[string]interface{}{"Key1": "Val1", "Key2": "Val2"}
		_, err = client.Logical().Write(key, data)
		if err != nil {
			t.Fatal(err)
		}
		// Read key with namespace
		_, err = client.Logical().Read(key)
		if err != nil {
			t.Fatal(err)
		}
		spans := mt.FinishedSpans()
		assert.Len(spans, 2)
		span := spans[1]

		assert.Equal("vault", span.Tag(ext.ServiceName))
		assert.Equal("http.request", span.OperationName())
		assert.Equal(fullPath, span.Tag(ext.HTTPURL))
		assert.Equal(http.MethodGet, span.Tag(ext.HTTPMethod))
		assert.Equal(http.MethodGet+" "+fullPath, span.Tag(ext.ResourceName))
		assert.Equal(ext.SpanTypeHTTP, span.Tag(ext.SpanType))
		assert.Equal(float64(200), span.Tag(ext.HTTPCode))
		assert.Zero(span.Tag(ext.ErrorMsg))
		assert.Nil(span.Tag(ext.ErrorMsg))
		assert.Equal(namespace, span.Tag("vault.namespace"))
		assert.Equal("hashicorp/vault", span.Tag(ext.Component))
		assert.Equal(string(instrumentation.PackageHashicorpVaultAPI), span.Integration())
		assert.Equal(ext.SpanKindClient, span.Tag(ext.SpanKind))
		assert.Equal(hostname, span.Tag(ext.NetworkDestinationName))
	})
}

func TestOption(t *testing.T) {
	ts, cleanup := setupServer(t)
	defer cleanup()

	for ttName, tt := range map[string]struct {
		opts []Option
		test func(assert *assert.Assertions, span *mocktracer.Span)
	}{
		"DefaultOptions": {
			opts: []Option{},
			test: func(assert *assert.Assertions, span *mocktracer.Span) {
				assert.Equal(defaultServiceName, span.Tag(ext.ServiceName))
				assert.Nil(span.Tag(ext.EventSampleRate))
			},
		},
		"CustomServiceName": {
			opts: []Option{WithService("someServiceName")},
			test: func(assert *assert.Assertions, span *mocktracer.Span) {
				assert.Equal("someServiceName", span.Tag(ext.ServiceName))
			},
		},
		"WithAnalyticsTrue": {
			opts: []Option{WithAnalytics(true)},
			test: func(assert *assert.Assertions, span *mocktracer.Span) {
				assert.Equal(1.0, span.Tag(ext.EventSampleRate))
			},
		},
		"WithAnalyticsFalse": {
			opts: []Option{WithAnalytics(false)},
			test: func(assert *assert.Assertions, span *mocktracer.Span) {
				assert.Nil(span.Tag(ext.EventSampleRate))
			},
		},
		"WithAnalyticsLastOptionWins": {
			opts: []Option{WithAnalyticsRate(0.7), WithAnalytics(true)},
			test: func(assert *assert.Assertions, span *mocktracer.Span) {
				assert.Equal(1.0, span.Tag(ext.EventSampleRate))
			},
		},
		"WithAnalyticsRateMax": {
			opts: []Option{WithAnalyticsRate(1.0)},
			test: func(assert *assert.Assertions, span *mocktracer.Span) {
				assert.Equal(1.0, span.Tag(ext.EventSampleRate))
			},
		},
		"WithAnalyticsRateMin": {
			opts: []Option{WithAnalyticsRate(0.0)},
			test: func(assert *assert.Assertions, span *mocktracer.Span) {
				assert.Equal(0.0, span.Tag(ext.EventSampleRate))
			},
		},
		"WithAnalyticsRateLastOptionWins": {
			opts: []Option{WithAnalytics(true), WithAnalyticsRate(0.7)},
			test: func(assert *assert.Assertions, span *mocktracer.Span) {
				assert.Equal(0.7, span.Tag(ext.EventSampleRate))
			},
		},
	} {
		t.Run(ttName, func(t *testing.T) {
			assert := assert.New(t)
			config := &api.Config{
				HttpClient: NewHTTPClient(tt.opts...),
				Address:    ts.URL,
			}
			client, err := api.NewClient(config)
			if err != nil {
				t.Fatal(err)
			}
			defer mountKV(client, t)()

			mt := mocktracer.Start()
			defer mt.Stop()

			_, err = client.Logical().Write(
				secretMountPath+"/key",
				map[string]interface{}{"Key1": "Val1", "Key2": "Val2"},
			)
			if err != nil {
				t.Fatal(err)
			}
			spans := mt.FinishedSpans()
			assert.Len(spans, 1)
			span := spans[0]
			tt.test(assert, span)
		})
	}
}

func newReadServer() *httptest.Server {
	return httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `{"data":{"value":"bar"}}`)
	}))
}

func startReadServer(t *testing.T) *httptest.Server {
	ts := newReadServer()
	ts.Start()
	t.Cleanup(ts.Close)
	return ts
}

// readSpans reads one key with c and returns the finished spans.
func readSpans(t *testing.T, c *api.Client) []*mocktracer.Span {
	mt := mocktracer.Start()
	defer mt.Stop()
	secret, err := c.Logical().Read("secret/key")
	require.NoError(t, err)
	require.NotNil(t, secret)
	return mt.FinishedSpans()
}

// baseTransport unwraps rt down to the *http.Transport it sends requests with.
func baseTransport(t *testing.T, rt http.RoundTripper) *http.Transport {
	for {
		switch v := rt.(type) {
		case *http.Transport:
			return v
		case interface{ Unwrap() http.RoundTripper }:
			rt = v.Unwrap()
		default:
			require.Failf(t, "unexpected round tripper", "%T", rt)
			return nil
		}
	}
}

func TestNewClient(t *testing.T) {
	t.Run("NilConfig", func(t *testing.T) {
		ts := startReadServer(t)
		c, err := NewClient(nil)
		require.NoError(t, err)
		require.NoError(t, c.SetAddress(ts.URL))

		spans := readSpans(t, c)
		require.Len(t, spans, 1)
		assert.Equal(t, defaultServiceName, spans[0].Tag(ext.ServiceName))
	})

	t.Run("NilHTTPClient", func(t *testing.T) {
		ts := startReadServer(t)
		c, err := NewClient(&api.Config{Address: ts.URL})
		require.NoError(t, err)

		spans := readSpans(t, c)
		require.Len(t, spans, 1)
		assert.Equal(t, "hashicorp/vault", spans[0].Tag(ext.Component))
	})

	t.Run("NilTransport", func(t *testing.T) {
		ts := startReadServer(t)
		cfg := &api.Config{Address: ts.URL, HttpClient: &http.Client{}}
		c, err := NewClient(cfg)
		require.NoError(t, err)

		tr := baseTransport(t, cfg.HttpClient.Transport)
		assert.NotSame(t, http.DefaultTransport, tr)
		require.NotNil(t, tr.TLSClientConfig)
		assert.Equal(t, uint16(tls.VersionTLS12), tr.TLSClientConfig.MinVersion)
		assert.Len(t, readSpans(t, c), 1)
	})

	t.Run("UnixAddress", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix:// addresses need a Unix socket path")
		}
		// os.MkdirTemp keeps the socket path under the 104 byte limit of macOS.
		dir, err := os.MkdirTemp("", "vault")
		require.NoError(t, err)
		t.Cleanup(func() { os.RemoveAll(dir) })
		sock := filepath.Join(dir, "vault.sock")
		l, err := net.Listen("unix", sock)
		require.NoError(t, err)
		ts := newReadServer()
		ts.Listener.Close()
		ts.Listener = l
		ts.Start()
		t.Cleanup(ts.Close)

		c, err := NewClient(&api.Config{Address: "unix://" + sock})
		require.NoError(t, err)
		assert.Len(t, readSpans(t, c), 1)
	})

	t.Run("TracedClientKeepsOptions", func(t *testing.T) {
		ts := startReadServer(t)
		c, err := NewClient(&api.Config{
			Address:    ts.URL,
			HttpClient: NewHTTPClient(WithService("my.vault")),
		})
		require.NoError(t, err)

		spans := readSpans(t, c)
		require.Len(t, spans, 1)
		assert.Equal(t, "my.vault", spans[0].Tag(ext.ServiceName))
	})

	t.Run("AddressError", func(t *testing.T) {
		_, err := NewClient(&api.Config{Address: "://"})
		assert.Error(t, err)
	})
}

func TestWrapHTTPClientTwice(t *testing.T) {
	ts := startReadServer(t)
	hc := WrapHTTPClient(WrapHTTPClient(&http.Client{}), WithService("my.vault"))
	c, err := api.NewClient(&api.Config{Address: ts.URL, HttpClient: hc})
	require.NoError(t, err)

	spans := readSpans(t, c)
	require.Len(t, spans, 1)
	assert.Equal(t, "my.vault", spans[0].Tag(ext.ServiceName))
}

func TestTransportSettings(t *testing.T) {
	for name, traced := range map[string]bool{"Traced": true, "Untraced": false} {
		t.Run(name, func(t *testing.T) {
			ts := startReadServer(t)
			cfg := &api.Config{Address: ts.URL}
			newClient := api.NewClient
			if traced {
				newClient = func(c *api.Config) (*api.Client, error) { return NewClient(c) }
			}
			c, err := newClient(cfg)
			require.NoError(t, err)
			_, isTraced := cfg.HttpClient.Transport.(*transport)
			require.Equal(t, traced, isTraced)
			tr := baseTransport(t, cfg.HttpClient.Transport)

			SetMaxIdleConnections(c, 7)
			assert.Equal(t, 7, MaxIdleConnections(c))
			assert.Equal(t, 7, tr.MaxIdleConns)

			SetDisableKeepAlives(c, true)
			assert.True(t, DisableKeepAlives(c))
			assert.True(t, tr.DisableKeepAlives)

			want := 0
			if traced {
				want = 1
			}
			assert.Len(t, readSpans(t, c), want)
		})
	}
}

func TestTransportSettingsConcurrent(t *testing.T) {
	ts := startReadServer(t)
	c, err := NewClient(&api.Config{Address: ts.URL})
	require.NoError(t, err)

	var wg sync.WaitGroup
	for i := range 10 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			SetMaxIdleConnections(c, i)
			SetDisableKeepAlives(c, i%2 == 0)
		}()
		go func() {
			defer wg.Done()
			_ = MaxIdleConnections(c)
			_ = DisableKeepAlives(c)
		}()
	}
	wg.Wait()
}
