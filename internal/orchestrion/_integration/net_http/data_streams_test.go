// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package nethttp

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/DataDog/orchestrion/runtime/built"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	httptrace "github.com/DataDog/dd-trace-go/contrib/net/http/v2"

	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils/dsmtest"
	"github.com/DataDog/dd-trace-go/v2/internal/otelc"
)

func TestDataStreams(t *testing.T) {
	require.True(t, built.WithOrchestrion || otelc.Enabled(),
		"this test must be run with either orchestrion or otelc enabled")
	for _, tc := range []struct {
		name   string
		client *http.Client
		want   map[string]int
	}{
		{"woven client", &http.Client{}, map[string]int{dsmtest.HTTPIn: 2, dsmtest.HTTPOut: 2}},
		{"client wrapped by hand", httptrace.WrapClient(&http.Client{}), map[string]int{dsmtest.HTTPIn: 2, dsmtest.HTTPOut: 2}},
		{"client without propagation", httptrace.WrapClient(&http.Client{}, httptrace.WithPropagation(false)), map[string]int{dsmtest.HTTPIn: 2, dsmtest.HTTPOut: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mt := dsmtest.Start(t)
			var received []string
			mux := http.NewServeMux()
			srv := httptest.NewServer(mux)
			defer srv.Close()
			mux.HandleFunc("/front", func(w http.ResponseWriter, r *http.Request) {
				req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, srv.URL+"/back", nil)
				if !assert.NoError(t, err) {
					return
				}
				resp, err := tc.client.Do(req)
				if assert.NoError(t, err) {
					resp.Body.Close()
				}
			})
			mux.HandleFunc("/back", func(_ http.ResponseWriter, r *http.Request) {
				received = r.Header.Values(dsmtest.Header)
			})
			resp, err := http.Get(srv.URL + "/front")
			require.NoError(t, err)
			resp.Body.Close()
			srv.Close()

			assert.Equal(t, tc.want, mt.Counts())
			parents := map[uint64]uint64{}
			for _, c := range mt.Checkpoints() {
				parents[c.Hash] = c.Parent
			}
			if tc.want[dsmtest.HTTPOut] == 1 {
				assert.Empty(t, received)
				assert.Len(t, parents, 3)
				return
			}
			assert.Len(t, parents, 4)
			steps := 0
			for hash := dsmtest.HeaderHash(t, received); hash != 0 && steps < 4; steps++ {
				require.Contains(t, parents, hash)
				hash = parents[hash]
			}
			assert.Equal(t, 3, steps)
		})
	}
}
