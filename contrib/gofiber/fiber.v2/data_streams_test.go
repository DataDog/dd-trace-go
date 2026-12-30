// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package fiber

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/middleware/adaptor"
	"github.com/gofiber/fiber/v2/middleware/recover"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/dd-trace-go/v2/datastreams"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/dsm"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/httptrace"
	"github.com/DataDog/dd-trace-go/v2/instrumentation/testutils/dsmtest"
)

func pathwayHeader(t *testing.T, topic string) (header string, hash uint64) {
	t.Helper()
	ctx, ok := tracer.SetDataStreamsCheckpoint(context.Background(), "direction:out", "type:kafka", "topic:"+topic)
	require.True(t, ok)
	carrier := http.Header{}
	datastreams.InjectToBase64Carrier(ctx, tracer.HTTPHeadersCarrier(carrier))
	return carrier.Get(dsmtest.Header), dsmtest.HeaderHash(t, carrier[dsmtest.Header])
}

func produce(ctx context.Context, t *testing.T) {
	t.Helper()
	_, ok := tracer.SetDataStreamsCheckpoint(ctx, "direction:out", "type:kafka", "topic:orders")
	require.True(t, ok)
}

func TestDataStreams(t *testing.T) {
	mt := dsmtest.Start(t)
	app := fiber.New()
	app.Use(Middleware())
	app.Get("/", func(c *fiber.Ctx) error {
		produce(c.UserContext(), t)
		return nil
	})
	header, hash := pathwayHeader(t, "upstream")
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("dd-pathway-ctx-base64", header)
	resp, err := app.Test(r)
	require.NoError(t, err)
	resp.Body.Close()

	in := mt.Only(dsmtest.HTTPIn)
	assert.Equal(t, 1, in.Count)
	assert.Equal(t, hash, in.Parent)
	assert.Equal(t, in.Hash, mt.Only("direction:out,topic:orders,type:kafka").Parent)
	assert.Equal(t, []string{in.SpanTag()}, mt.SpanHashes("server"))
}

func TestDataStreamsBothContexts(t *testing.T) {
	for name, pick := range map[string]func(c *fiber.Ctx) context.Context{
		"user context":     func(c *fiber.Ctx) context.Context { return c.UserContext() },
		"fasthttp context": func(c *fiber.Ctx) context.Context { return c.Context() },
	} {
		t.Run(name, func(t *testing.T) {
			mt := dsmtest.Start(t)
			app := fiber.New()
			app.Use(Middleware())
			app.Get("/", func(c *fiber.Ctx) error {
				_, _, done := dsm.ClientGRPC(pick(c), nil, nil, "/s/M", "")
				done()
				produce(dsm.RequestContext(pick(c)), t)
				return nil
			})
			resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/", nil))
			require.NoError(t, err)
			resp.Body.Close()
			in := mt.Only(dsmtest.HTTPIn)
			assert.Equal(t, in.Hash, mt.Only(dsmtest.GRPCOut).Parent)
			assert.Equal(t, in.Hash, mt.Only("direction:out,topic:orders,type:kafka").Parent)
		})
	}
}

func TestDataStreamsEveryOutcomeCounts(t *testing.T) {
	mt := dsmtest.Start(t)
	app := fiber.New()
	app.Use(recover.New(), Middleware())
	app.Get("/ok", func(*fiber.Ctx) error { return nil })
	app.Get("/error", func(*fiber.Ctx) error { return fiber.ErrBadGateway })
	app.Get("/panic", func(*fiber.Ctx) error { panic("handler") })
	for path, want := range map[string]int{"/ok": 200, "/error": 502, "/panic": 500, "/not-found": 404} {
		resp, err := app.Test(httptest.NewRequest(http.MethodGet, path, nil))
		require.NoError(t, err)
		resp.Body.Close()
		assert.Equal(t, want, resp.StatusCode)
	}
	assert.Equal(t, map[string]int{dsmtest.HTTPIn: 4}, mt.Counts())
}

func TestDataStreamsNested(t *testing.T) {
	traced := adaptor.HTTPHandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, ctx, finish := httptrace.StartRequestSpan(r, tracer.Tag("span.kind", "server"))
		defer finish(http.StatusOK, nil)
		produce(ctx, t)
	})
	for name, setup := range map[string]func(app *fiber.App){
		"two middlewares": func(app *fiber.App) {
			app.Use(Middleware(), Middleware())
			app.Get("/", func(c *fiber.Ctx) error { produce(c.UserContext(), t); return nil })
		},
		"mounted app": func(app *fiber.App) {
			app.Use(Middleware())
			mounted := fiber.New()
			mounted.Use(Middleware())
			mounted.Get("/", func(c *fiber.Ctx) error { produce(c.UserContext(), t); return nil })
			app.Mount("/", mounted)
		},
		"restarted routing": func(app *fiber.App) {
			app.Use(Middleware())
			app.Get("/", func(c *fiber.Ctx) error { c.Path("/next"); return c.RestartRouting() })
			app.Get("/next", func(c *fiber.Ctx) error { produce(c.UserContext(), t); return nil })
		},
		"net/http handler": func(app *fiber.App) {
			app.Use(Middleware())
			app.Get("/", traced)
		},
	} {
		t.Run(name, func(t *testing.T) {
			mt := dsmtest.Start(t)
			app := fiber.New()
			setup(app)
			resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/", nil))
			require.NoError(t, err)
			resp.Body.Close()
			in := mt.Only(dsmtest.HTTPIn)
			assert.Equal(t, 1, in.Count)
			assert.Equal(t, in.Hash, mt.Only("direction:out,topic:orders,type:kafka").Parent)
			hashes := mt.SpanHashes("server")
			require.Len(t, hashes, 2)
			assert.Equal(t, []string{in.SpanTag(), in.SpanTag()}, hashes)
		})
	}
}

func TestDataStreamsRequestsStayApart(t *testing.T) {
	mt := dsmtest.Start(t)
	app := fiber.New(fiber.Config{DisableStartupMessage: true})
	app.Use(Middleware())
	var seen sync.Map
	app.Get("/:id", func(c *fiber.Ctx) error {
		p, _ := datastreams.PathwayFromContext(c.UserContext())
		seen.Store(c.Path()[:1]+c.Query("id"), p.GetHash())
		return nil
	})
	li, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go app.Listener(li)
	defer app.Shutdown()

	const clients, requests = 8, 10
	parents := map[string]uint64{}
	var wg sync.WaitGroup
	for client := range clients {
		reqs := make([]*http.Request, 0, requests)
		for i := range requests {
			id := string(rune('a'+client)) + string(rune('0'+i))
			req, err := http.NewRequest(http.MethodGet, "http://"+li.Addr().String()+"/x?id="+id, nil)
			require.NoError(t, err)
			if i%2 == 0 {
				var header string
				header, parents["/"+id] = pathwayHeader(t, id)
				req.Header.Set(dsmtest.Header, header)
			} else {
				parents["/"+id] = 0
			}
			reqs = append(reqs, req)
		}
		wg.Go(func() {
			transport := &http.Transport{}
			defer transport.CloseIdleConnections()
			for _, req := range reqs {
				resp, err := transport.RoundTrip(req)
				if assert.NoError(t, err) {
					_, _ = io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
				}
			}
		})
	}
	wg.Wait()

	assert.Equal(t, clients*requests, mt.Counts()[dsmtest.HTTPIn])
	byHash := map[uint64]dsmtest.Checkpoint{}
	for _, c := range mt.Checkpoints() {
		byHash[c.Hash] = c
	}
	seen.Range(func(id, hash any) bool {
		assert.Equal(t, dsmtest.HTTPIn, byHash[hash.(uint64)].Tags)
		assert.Equal(t, parents[id.(string)], byHash[hash.(uint64)].Parent)
		delete(parents, id.(string))
		return true
	})
	assert.Empty(t, parents)
}

func TestDataStreamsNotRecorded(t *testing.T) {
	for _, tc := range []struct {
		name, dsm, http string
		opts            []Option
	}{
		{name: "ignored request", dsm: "true", opts: []Option{WithIgnoreRequest(func(*fiber.Ctx) bool { return true })}},
		{name: "dsm off", dsm: "false"},
		{name: "http off", dsm: "true", http: "false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DD_DATA_STREAMS_ENABLED", tc.dsm)
			if tc.http != "" {
				t.Setenv("DD_DATA_STREAMS_HTTP_ENABLED", tc.http)
			}
			mt := dsmtest.StartWithEnv(t)
			app := fiber.New()
			app.Use(Middleware(tc.opts...))
			app.Get("/", func(c *fiber.Ctx) error {
				_, ok := datastreams.PathwayFromContext(c.UserContext())
				assert.False(t, ok)
				return nil
			})
			resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/", nil))
			require.NoError(t, err)
			resp.Body.Close()
			assert.Empty(t, mt.Checkpoints())
			for _, hash := range mt.SpanHashes("server") {
				assert.Empty(t, hash)
			}
		})
	}
}
