// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package chi

import (
	"net/http"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// routeTable is a router whose route table is table.
type routeTable struct {
	*chi.Mux
	table []chi.Route
}

func (r routeTable) Routes() []chi.Route { return r.table }

// TestServedMountRouteTable checks that servedMount finds the handler of Mount in
// the route table of chi v5.3.0, which lists it for each method, and of chi
// v5.5.0, which lists it for "*" only.
func TestServedMountRouteTable(t *testing.T) {
	sub := chi.NewRouter()
	sub.Get("/known", func(http.ResponseWriter, *http.Request) {})
	router := chi.NewRouter()
	router.Mount("/api", sub)
	mount := router.Routes()[0]
	require.Equal(t, "/api/*", mount.Pattern)
	starOnly, other := mount, mount
	starOnly.Handlers = map[string]http.Handler{"*": mount.Handlers["*"]}
	other.Handlers = map[string]http.Handler{"*": http.NotFoundHandler()}
	for name, tc := range map[string]struct {
		route chi.Route
		want  mountServed
	}{
		"per method":    {mount, mountServed{mount: true, router: true}},
		"star only":     {starOnly, mountServed{mount: true, router: true}},
		"other handler": {other, mountServed{}},
	} {
		rctx := chi.NewRouteContext()
		rctx.Routes = routeTable{Mux: router, table: []chi.Route{tc.route}}
		rctx.RouteMethod = http.MethodGet
		rctx.RoutePatterns = []string{"/api/*"}
		assert.Equal(t, tc.want, servedMount(rctx, new(sync.Map)), name)
	}
}

func TestKnownParams(t *testing.T) {
	rctx := chi.NewRouteContext()
	assert.Nil(t, knownParams(rctx))
	rctx.URLParams.Keys, rctx.URLParams.Values = []string{"id", "*", "id"}, []string{"parent", "x", "child"}
	assert.Equal(t, map[string]string{"id": "parent", "*": "x"}, knownParams(rctx))
	rctx.URLParams.Values = rctx.URLParams.Values[:2]
	assert.Nil(t, knownParams(rctx), "the lengths differ")
}
