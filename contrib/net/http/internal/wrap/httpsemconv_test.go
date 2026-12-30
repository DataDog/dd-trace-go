// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package wrap

import (
	"io"
	"math"
	"net/http"
	"strings"
	"testing"

	"github.com/DataDog/dd-trace-go/contrib/net/http/v2/internal/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/mocktracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation"
)

type fakeRecorder struct {
	instrumentation.HTTPSemconvRecorder
	activeAttrs    []instrumentation.HTTPClientAttrs
	activeDeltas   []int64
	responseAttrs  []instrumentation.HTTPClientRequestAttrs
	responseVolume []int64
}

func (f *fakeRecorder) AddClientActiveRequests(attrs instrumentation.HTTPClientAttrs, delta int64) {
	f.activeAttrs = append(f.activeAttrs, attrs)
	f.activeDeltas = append(f.activeDeltas, delta)
}

func (f *fakeRecorder) RecordClientResponseBodySize(attrs instrumentation.HTTPClientRequestAttrs, bytes int64) {
	f.responseAttrs = append(f.responseAttrs, attrs)
	f.responseVolume = append(f.responseVolume, bytes)
}

func useRecorder(t *testing.T) *fakeRecorder {
	t.Helper()
	rec := &fakeRecorder{}
	previous := semconvRecorder
	semconvRecorder = func() instrumentation.HTTPSemconvRecorder { return rec }
	t.Cleanup(func() { semconvRecorder = previous })
	return rec
}

func observedConfig() *config.RoundTripperConfig {
	return &config.RoundTripperConfig{
		CommonConfig: config.CommonConfig{
			AnalyticsRate: math.NaN(),
			IgnoreRequest: func(*http.Request) bool { return false },
			ResourceNamer: func(*http.Request) string { return "resource" },
			IsStatusError: func(status int) bool { return status >= 500 },
		},
		SpanNamer:            func(*http.Request) string { return "http.request" },
		QueryString:          false,
		OTelSemanticsEnabled: true,
	}
}

func TestObserveRoundTripSemconvMetrics(t *testing.T) {
	const responseBody = "response"

	// roundTrip observes one request, reading its body as a transport would.
	roundTrip := func(t *testing.T, req *http.Request, resp *http.Response) *http.Response {
		t.Helper()
		sent, after, err := ObserveRoundTrip(observedConfig(), req)
		require.NoError(t, err)
		if sent.Body != nil {
			_, err = io.Copy(io.Discard, sent.Body)
			require.NoError(t, err)
		}
		resp, err = after(resp, nil)
		require.NoError(t, err)
		return resp
	}
	newRequest := func(t *testing.T, body io.Reader) *http.Request {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, "http://example.com:8080/path", body)
		require.NoError(t, err)
		return req
	}
	newResponse := func(status int) *http.Response {
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(responseBody))}
	}

	t.Run("a request is active until the response arrives", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()
		rec := useRecorder(t)

		_, after, err := ObserveRoundTrip(observedConfig(), newRequest(t, nil))
		require.NoError(t, err)
		want := instrumentation.HTTPClientAttrs{Address: "example.com", Port: 8080}
		assert.Equal(t, []instrumentation.HTTPClientAttrs{want}, rec.activeAttrs)
		assert.Equal(t, []int64{1}, rec.activeDeltas)

		_, err = after(nil, io.ErrUnexpectedEOF) //nolint:bodyclose // nothing to close
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		assert.Equal(t, []instrumentation.HTTPClientAttrs{want, want}, rec.activeAttrs)
		assert.Equal(t, []int64{1, -1}, rec.activeDeltas)
	})

	for _, tt := range []struct {
		name string
		body io.Reader
		want float64
	}{
		{name: "request size from Content-Length", body: strings.NewReader("hello"), want: 5},
		{name: "request size of a chunked body", body: io.MultiReader(strings.NewReader("hello")), want: 5},
		{name: "request size without a body", want: 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mt := mocktracer.Start()
			defer mt.Stop()
			useRecorder(t)

			roundTrip(t, newRequest(t, tt.body), newResponse(http.StatusOK)) //nolint:bodyclose // nothing to close

			spans := mt.FinishedSpans()
			require.Len(t, spans, 1)
			assert.Equal(t, tt.want, spans[0].Tag(ext.HTTPRequestBodySize))
		})
	}

	t.Run("response size is recorded once at EOF", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()
		rec := useRecorder(t)

		resp := roundTrip(t, newRequest(t, nil), newResponse(http.StatusInternalServerError))
		assert.Empty(t, rec.responseVolume)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())

		assert.Equal(t, responseBody, string(body))
		assert.Equal(t, []int64{int64(len(responseBody))}, rec.responseVolume)
		assert.Equal(t, []instrumentation.HTTPClientRequestAttrs{{
			Method:     http.MethodPost,
			Address:    "example.com",
			Port:       8080,
			StatusCode: http.StatusInternalServerError,
			ErrorType:  "500",
		}}, rec.responseAttrs)
	})

	t.Run("response size on early close", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()
		rec := useRecorder(t)

		resp := roundTrip(t, newRequest(t, nil), newResponse(http.StatusOK))
		_, err := io.ReadFull(resp.Body, make([]byte, 3))
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.NoError(t, resp.Body.Close())

		assert.Equal(t, []int64{3}, rec.responseVolume)
	})

	t.Run("response without a body", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()
		rec := useRecorder(t)

		resp := roundTrip(t, newRequest(t, nil), &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}) //nolint:bodyclose // nothing to close

		assert.Equal(t, http.NoBody, resp.Body)
		assert.Equal(t, []int64{0}, rec.responseVolume)
	})

	t.Run("an upgraded connection stays writable", func(t *testing.T) {
		mt := mocktracer.Start()
		defer mt.Stop()
		rec := useRecorder(t)

		upgraded := struct {
			io.ReadCloser
			io.Writer
		}{io.NopCloser(strings.NewReader("")), io.Discard}
		resp := roundTrip(t, newRequest(t, nil), &http.Response{StatusCode: http.StatusSwitchingProtocols, Body: upgraded}) //nolint:bodyclose // nothing to close

		assert.Implements(t, (*io.ReadWriteCloser)(nil), resp.Body)
		assert.Empty(t, rec.responseVolume)
	})
}
