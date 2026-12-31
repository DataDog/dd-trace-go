// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package elastic

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/olivere/elastic.v5"
)

const debug = false

const (
	elasticURL     = "http://127.0.0.1:9201"
	elasticFakeURL = "http://127.0.0.1:29201"
)

func TestMain(m *testing.M) {
	_, ok := os.LookupEnv("INTEGRATION")
	if !ok {
		fmt.Println("--- SKIP: to enable integration test, set the INTEGRATION environment variable")
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestClient(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()

	tc := NewHTTPClient(WithService("my-es-service"))
	client, err := elastic.NewClient(
		elastic.SetURL(elasticURL),
		elastic.SetHttpClient(tc),
		elastic.SetSniff(false),
		elastic.SetHealthcheck(false),
	)
	assert.NoError(err)

	_, err = client.Index().
		Index("twitter").Id("1").
		Type("tweet").
		BodyString(`{"user": "test", "message": "hello"}`).
		Do(context.TODO())
	assert.NoError(err)
	checkPUTTrace(assert, mt, "127.0.0.1")

	mt.Reset()
	_, err = client.Get().Index("twitter").Type("tweet").
		Id("1").Do(context.TODO())
	assert.NoError(err)
	checkGETTrace(assert, mt, "127.0.0.1")

	mt.Reset()
	_, err = client.Get().Index("not-real-index").
		Id("1").Do(context.TODO())
	assert.Error(err)
	checkErrTrace(assert, mt, "127.0.0.1")
}

func TestClientGzip(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()

	tc := NewHTTPClient(WithService("my-es-service"))
	client, err := elastic.NewClient(
		elastic.SetURL(elasticURL),
		elastic.SetHttpClient(tc),
		elastic.SetSniff(false),
		elastic.SetHealthcheck(false),
		elastic.SetGzip(true),
	)
	assert.NoError(err)

	_, err = client.Index().
		Index("twitter").Id("1").
		Type("tweet").
		BodyString(`{"user": "test", "message": "hello"}`).
		Do(context.TODO())
	assert.NoError(err)
	checkPUTTrace(assert, mt, "127.0.0.1")

	mt.Reset()
	_, err = client.Get().Index("twitter").Type("tweet").
		Id("1").Do(context.TODO())
	assert.NoError(err)
	checkGETTrace(assert, mt, "127.0.0.1")

	mt.Reset()
	_, err = client.Get().Index("not-real-index").
		Id("1").Do(context.TODO())
	assert.Error(err)
	checkErrTrace(assert, mt, "127.0.0.1")
}

func TestClientErrorCutoff(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()
	oldCutoff := bodyCutoff
	defer func() {
		bodyCutoff = oldCutoff
	}()
	bodyCutoff = 10

	tc := NewHTTPClient(WithService("my-es-service"))
	client, err := elastic.NewClient(
		elastic.SetURL(elasticURL),
		elastic.SetHttpClient(tc),
		elastic.SetSniff(false),
		elastic.SetHealthcheck(false),
	)
	assert.NoError(err)

	_, err = client.Get().Index("not-real-index").
		Id("1").Do(context.TODO())
	assert.Error(err)

	span := mt.FinishedSpans()[0]
	assert.NotEmpty(span.Tag(ext.ErrorMsg))
}

func TestClientFailure(t *testing.T) {
	assert := assert.New(t)
	mt := mocktracer.Start()
	defer mt.Stop()

	tc := NewHTTPClient(WithService("my-es-service"))
	client, err := elastic.NewClient(
		// inexistent service, it must fail
		elastic.SetURL(elasticFakeURL),
		elastic.SetHttpClient(tc),
		elastic.SetSniff(false),
		elastic.SetHealthcheck(false),
	)
	assert.NoError(err)

	_, err = client.Index().
		Index("twitter").Id("1").
		Type("tweet").
		BodyString(`{"user": "test", "message": "hello"}`).
		Do(context.TODO())
	assert.Error(err)

	spans := mt.FinishedSpans()
	checkPUTTrace(assert, mt, "127.0.0.1")

	assert.NotEmpty(spans[0].Tag(ext.ErrorMsg))
}

func checkPUTTrace(assert *assert.Assertions, mt mocktracer.Tracer, host string) {
	span := mt.FinishedSpans()[0]
	assert.Equal("my-es-service", span.Tag(ext.ServiceName))
	assert.Equal("PUT /twitter/tweet/?", span.Tag(ext.ResourceName))
	assert.Equal("/twitter/tweet/1", span.Tag("elasticsearch.url"))
	assert.Equal("PUT", span.Tag("elasticsearch.method"))
	assert.Equal(`{"user": "test", "message": "hello"}`, span.Tag("elasticsearch.body"))
	assert.Equal("olivere/elastic", span.Tag(ext.Component))
	assert.Equal(componentName, span.Integration())
	assert.Equal(ext.SpanKindClient, span.Tag(ext.SpanKind))
	assert.Equal("elasticsearch", span.Tag(ext.DBSystem))
	assert.Equal(host, span.Tag(ext.NetworkDestinationName))
}

func checkGETTrace(assert *assert.Assertions, mt mocktracer.Tracer, host string) {
	span := mt.FinishedSpans()[0]
	assert.Equal("my-es-service", span.Tag(ext.ServiceName))
	assert.Equal("GET /twitter/tweet/?", span.Tag(ext.ResourceName))
	assert.Equal("/twitter/tweet/1", span.Tag("elasticsearch.url"))
	assert.Equal("GET", span.Tag("elasticsearch.method"))
	assert.Equal("olivere/elastic", span.Tag(ext.Component))
	assert.Equal(componentName, span.Integration())
	assert.Equal(ext.SpanKindClient, span.Tag(ext.SpanKind))
	assert.Equal("elasticsearch", span.Tag(ext.DBSystem))
	assert.Equal(host, span.Tag(ext.NetworkDestinationName))
}

func checkErrTrace(assert *assert.Assertions, mt mocktracer.Tracer, host string) {
	span := mt.FinishedSpans()[0]
	assert.Equal("my-es-service", span.Tag(ext.ServiceName))
	assert.Equal("GET /not-real-index/_all/?", span.Tag(ext.ResourceName))
	assert.Equal("/not-real-index/_all/1", span.Tag("elasticsearch.url"))
	assert.NotEmpty(span.Tag(ext.ErrorMsg))
	assert.Equal("olivere/elastic", span.Tag(ext.Component))
	assert.Equal(componentName, span.Integration())
	assert.Equal(ext.SpanKindClient, span.Tag(ext.SpanKind))
	assert.Equal("elasticsearch", span.Tag(ext.DBSystem))
	assert.Equal(host, span.Tag(ext.NetworkDestinationName))
}

func TestQuantize(t *testing.T) {
	for _, tc := range []struct {
		url, method string
		expected    string
	}{
		{
			url:      "/twitter/tweets",
			method:   "POST",
			expected: "POST /twitter/tweets",
		},
		{
			url:      "/logs_2016_05/event/_search",
			method:   "GET",
			expected: "GET /logs_?_?/event/_search",
		},
		{
			url:      "/twitter/tweets/123",
			method:   "GET",
			expected: "GET /twitter/tweets/?",
		},
		{
			url:      "/logs_2016_05/event/123",
			method:   "PUT",
			expected: "PUT /logs_?_?/event/?",
		},
	} {
		assert.Equal(t, tc.expected, quantize(tc.url, tc.method))
	}
}

func TestResourceNamerSettings(t *testing.T) {
	staticName := "static resource name"
	staticNamer := func(_, _ string) string {
		return staticName
	}

	t.Run("default", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		tc := NewHTTPClient()
		client, err := elastic.NewClient(
			elastic.SetURL(elasticURL),
			elastic.SetHttpClient(tc),
			elastic.SetSniff(false),
			elastic.SetHealthcheck(false),
		)
		assert.NoError(t, err)

		_, err = client.Get().
			Index("logs_2016_05/event/_search").
			Type("tweet").
			Id("1").Do(context.TODO())

		span := mt.FinishedSpans()[0]
		assert.Equal(t, "GET /logs_?_?/event/_search/tweet/?", span.Tag(ext.ResourceName))
	})

	t.Run("custom", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		tc := NewHTTPClient(WithResourceNamer(staticNamer))
		client, err := elastic.NewClient(
			elastic.SetURL(elasticURL),
			elastic.SetHttpClient(tc),
			elastic.SetSniff(false),
			elastic.SetHealthcheck(false),
		)
		assert.NoError(t, err)

		_, err = client.Get().
			Index("logs_2016_05/event/_search").
			Type("tweet").
			Id("1").Do(context.TODO())

		span := mt.FinishedSpans()[0]
		assert.Equal(t, staticName, span.Tag(ext.ResourceName))
	})
}

func TestPeek(t *testing.T) {
	assert := assert.New(t)

	for _, tt := range [...]struct {
		max  int    // content length
		txt  string // stream
		n    int    // bytes to peek at
		snip string // expected snippet
		err  error  // expected error
	}{
		0: {
			// extract 3 bytes from a content of length 7
			txt:  "ABCDEFG",
			max:  7,
			n:    3,
			snip: "ABC",
		},
		1: {
			// extract 7 bytes from a content of length 7
			txt:  "ABCDEFG",
			max:  7,
			n:    7,
			snip: "ABCDEFG",
		},
		2: {
			// extract 100 bytes from a content of length 9 (impossible scenario)
			txt:  "ABCDEFG",
			max:  9,
			n:    100,
			snip: "ABCDEFG",
		},
		3: {
			// extract 5 bytes from a content of length 2 (impossible scenario)
			txt:  "ABCDEFG",
			max:  2,
			n:    5,
			snip: "AB",
		},
		4: {
			txt:  "ABCDEFG",
			max:  0,
			n:    1,
			snip: "A",
		},
		5: {
			n:   4,
			max: 4,
			err: errors.New("empty stream"),
		},
		6: {
			txt:  "ABCDEFG",
			n:    4,
			max:  -1,
			snip: "ABCD",
		},
	} {
		var readcloser io.ReadCloser
		if tt.txt != "" {
			readcloser = io.NopCloser(bytes.NewBufferString(tt.txt))
		}
		snip, rc, err := peek(readcloser, "", tt.max, tt.n)
		assert.Equal(tt.err, err)
		assert.Equal(tt.snip, snip)

		if readcloser != nil {
			// if a non-nil io.ReadCloser was sent, the returned io.ReadCloser
			// must always return the entire original content.
			all, err := io.ReadAll(rc)
			assert.Nil(err)
			assert.Equal(tt.txt, string(all))
		}
	}
}

// gzipped returns b compressed as a single gzip member.
func gzipped(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	require.NoError(t, err)
	_, err = zw.Write(b)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

func TestPeekGzip(t *testing.T) {
	t.Run("bomb fits in the peek window", func(t *testing.T) {
		gz := gzipped(t, make([]byte, 4<<20))
		require.Less(t, len(gz), bodyCutoff)

		snip, _, err := peek(io.NopCloser(bytes.NewReader(gz)), "gzip", len(gz), bodyCutoff)
		require.NoError(t, err)
		assert.Len(t, snip, bodyCutoff)
	})

	t.Run("bomb exceeds the peek window", func(t *testing.T) {
		gz := gzipped(t, make([]byte, 8<<20))
		require.Greater(t, len(gz), bodyCutoff)

		snip, _, err := peek(io.NopCloser(bytes.NewReader(gz)), "gzip", len(gz), bodyCutoff)
		require.NoError(t, err)
		assert.Len(t, snip, bodyCutoff)
	})

	t.Run("small body decodes in full", func(t *testing.T) {
		body := `{"error":{"type":"index_not_found_exception"}}`
		gz := gzipped(t, []byte(body))

		snip, _, err := peek(io.NopCloser(bytes.NewReader(gz)), "gzip", len(gz), bodyCutoff)
		require.NoError(t, err)
		assert.Equal(t, body, snip)
	})

	t.Run("encoding casing is ignored", func(t *testing.T) {
		// Content-Encoding is a case-insensitive HTTP token (RFC 9110 8.4.1).
		body := `{"error":{"type":"index_not_found_exception"}}`
		gz := gzipped(t, []byte(body))

		snip, _, err := peek(io.NopCloser(bytes.NewReader(gz)), "GZip", len(gz), bodyCutoff)
		require.NoError(t, err)
		assert.Equal(t, body, snip)
	})
}

func TestHTTPClientGzipBodyCutoff(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	bomb := gzipped(t, make([]byte, 4<<20))
	require.Less(t, len(bomb), bodyCutoff)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Length", strconv.Itoa(len(bomb)))
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write(bomb)
	}))
	defer srv.Close()

	reqBody := `{"query":{"match_all":{}}}`
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/twitter/_search", bytes.NewReader(gzipped(t, []byte(reqBody))))
	require.NoError(t, err)
	req.Header.Set("Content-Encoding", "gzip")
	// Set explicitly: otherwise net/http adds it itself, transparently inflates the
	// response, and strips Content-Encoding before peek() ever sees a gzip stream.
	req.Header.Set("Accept-Encoding", "gzip")

	res, err := NewHTTPClient().Do(req)
	require.NoError(t, err)
	defer res.Body.Close()

	span := mt.FinishedSpans()[0]
	assert.Equal(t, reqBody, span.Tag("elasticsearch.body"))
	assert.Len(t, span.Tag(ext.ErrorMsg).(string), bodyCutoff)
}

// TestHTTPClientGzipErrorResponseUncompressedRequest is a regression test: peek() must use
// each body's own Content-Encoding header. A gzip-compressed error response must be decoded
// even when the request itself was not gzip-compressed.
func TestHTTPClientGzipErrorResponseUncompressedRequest(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	errBody := `{"error":{"type":"index_not_found_exception"}}`
	gz := gzipped(t, []byte(errBody))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write(gz)
	}))
	defer srv.Close()

	req, err := http.NewRequest(http.MethodGet, srv.URL+"/twitter/_search", nil)
	require.NoError(t, err)
	// Set explicitly: otherwise net/http requests gzip on its own, transparently
	// inflates the response, and strips Content-Encoding before peek() sees it.
	req.Header.Set("Accept-Encoding", "gzip")

	res, err := NewHTTPClient().Do(req)
	require.NoError(t, err)
	defer res.Body.Close()

	span := mt.FinishedSpans()[0]
	assert.Equal(t, errBody, span.Tag(ext.ErrorMsg))
}

// TestHTTPClientGzipBodyCutoffUncompressedRequest covers the path TestHTTPClientGzipBodyCutoff
// doesn't: a gzip-bomb response arriving on an uncompressed request. Content-Encoding is now read
// from the response's own header, so this path decodes gzip where it previously wouldn't have; it
// must still respect bodyCutoff.
func TestHTTPClientGzipBodyCutoffUncompressedRequest(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	bomb := gzipped(t, make([]byte, 4<<20))
	require.Less(t, len(bomb), bodyCutoff)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Length", strconv.Itoa(len(bomb)))
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write(bomb)
	}))
	defer srv.Close()

	req, err := http.NewRequest(http.MethodGet, srv.URL+"/twitter/_search", nil)
	require.NoError(t, err)
	// Set explicitly: otherwise net/http requests gzip on its own, transparently
	// inflates the response, and strips Content-Encoding before peek() sees it.
	req.Header.Set("Accept-Encoding", "gzip")

	res, err := NewHTTPClient().Do(req)
	require.NoError(t, err)
	defer res.Body.Close()

	span := mt.FinishedSpans()[0]
	assert.Len(t, span.Tag(ext.ErrorMsg).(string), bodyCutoff)
}

// TestHTTPClientGzipResponseCaseInsensitiveEncoding is a regression test: peek() must treat
// Content-Encoding as case-insensitive per RFC 9110 8.4.1. A gzip-compressed request must not
// prevent decoding a gzip-compressed response whose header uses different casing.
func TestHTTPClientGzipResponseCaseInsensitiveEncoding(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	errBody := `{"error":{"type":"index_not_found_exception"}}`
	gz := gzipped(t, []byte(errBody))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Encoding", "GZip")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write(gz)
	}))
	defer srv.Close()

	reqBody := `{"query":{"match_all":{}}}`
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/twitter/_search", bytes.NewReader(gzipped(t, []byte(reqBody))))
	require.NoError(t, err)
	req.Header.Set("Content-Encoding", "gzip")
	// Set explicitly: otherwise net/http adds it itself, transparently inflates the
	// response, and strips Content-Encoding before peek() ever sees a gzip stream.
	req.Header.Set("Accept-Encoding", "gzip")

	res, err := NewHTTPClient().Do(req)
	require.NoError(t, err)
	defer res.Body.Close()

	span := mt.FinishedSpans()[0]
	assert.Equal(t, reqBody, span.Tag("elasticsearch.body"))
	assert.Equal(t, errBody, span.Tag(ext.ErrorMsg))
}

// TestHTTPClientEmptyErrorBody checks that an error response without a body still gets an
// error message.
func TestHTTPClientEmptyErrorBody(t *testing.T) {
	mt := mocktracer.Start()
	defer mt.Stop()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	req, err := http.NewRequest(http.MethodHead, srv.URL+"/twitter", nil)
	require.NoError(t, err)

	res, err := NewHTTPClient().Do(req)
	require.NoError(t, err)
	defer res.Body.Close()

	spans := mt.FinishedSpans()
	require.Len(t, spans, 1)
	assert.Equal(t, http.StatusText(http.StatusNotFound), spans[0].Tag(ext.ErrorMsg))
}

func TestAnalyticsSettings(t *testing.T) {
	assertRate := func(t *testing.T, mt mocktracer.Tracer, rate interface{}, opts ...ClientOption) {
		tc := NewHTTPClient(opts...)
		client, err := elastic.NewClient(
			elastic.SetURL(elasticURL),
			elastic.SetHttpClient(tc),
			elastic.SetSniff(false),
			elastic.SetHealthcheck(false),
		)
		assert.NoError(t, err)

		_, err = client.Index().
			Index("twitter").Id("1").
			Type("tweet").
			BodyString(`{"user": "test", "message": "hello"}`).
			Do(context.TODO())
		assert.NoError(t, err)

		spans := mt.FinishedSpans()
		assert.Len(t, spans, 1)
		s := spans[0]
		assert.Equal(t, rate, s.Tag(ext.EventSampleRate))
	}

	t.Run("defaults", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		assertRate(t, mt, nil)
	})

	t.Run("global", func(t *testing.T) {
		t.Skip("global flag disabled")
		mt := mocktracer.Start()
		defer mt.Stop()

		testutils.SetGlobalAnalyticsRate(t, 0.4)

		assertRate(t, mt, 0.4)
	})

	t.Run("enabled", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		assertRate(t, mt, 1.0, WithAnalytics(true))
	})

	t.Run("disabled", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		assertRate(t, mt, nil, WithAnalytics(false))
	})

	t.Run("override", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()

		testutils.SetGlobalAnalyticsRate(t, 0.4)

		assertRate(t, mt, 0.23, WithAnalyticsRate(0.23))
	})
}
