// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package kratos

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"syscall"

	"github.com/felixge/httpsnoop"

	"github.com/DataDog/dd-trace-go/v2/instrumentation/httptrace"
)

type httpResponseKey struct{}

type responseSource struct {
	io.Reader
	readData bool
}

func (r *responseSource) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if n > 0 {
		r.readData = true
	}
	return n, err
}

type httpResponseState struct {
	mu       sync.Mutex
	status   int
	hijacked bool
	finished bool
	pending  []func(int)
}

func (s *httpResponseState) record(code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.status == 0 && (code >= 200 || code == http.StatusSwitchingProtocols) {
		s.status = code
	}
}

func (s *httpResponseState) register(fn func(int)) {
	s.mu.Lock()
	if !s.finished {
		s.pending = append(s.pending, fn)
		s.mu.Unlock()
		return
	}
	code := s.status
	s.mu.Unlock()
	fn(code)
}

func (s *httpResponseState) finish(completed bool) {
	s.mu.Lock()
	if completed && !s.hijacked && s.status == 0 {
		s.status = http.StatusOK
	}
	s.finished = true
	pending, code := s.pending, s.status
	s.pending = nil
	s.mu.Unlock()
	for _, fn := range pending {
		fn(code)
	}
}

// HTTPServerFilter observes the final HTTP response and finishes Server spans
// after response encoding. Register it with the Kratos HTTP Filter option in
// addition to Server middleware. Orchestrion and otelc install both automatically.
// Without this filter, successful responses whose status is unavailable omit
// the status tag instead of assuming 200.
func HTTPServerFilter(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := r.Context().Value(httpResponseKey{}).(*httpResponseState); ok {
			next.ServeHTTP(w, r)
			return
		}
		state := new(httpResponseState)
		completed := false
		defer func() { state.finish(completed) }()
		wrapped := httpsnoop.Wrap(w, httpsnoop.Hooks{
			WriteHeader: func(next httpsnoop.WriteHeaderFunc) httpsnoop.WriteHeaderFunc {
				return func(code int) {
					next(code)
					state.record(code)
				}
			},
			Write: func(next httpsnoop.WriteFunc) httpsnoop.WriteFunc {
				return func(p []byte) (int, error) {
					state.record(http.StatusOK)
					return next(p)
				}
			},
			ReadFrom: func(next httpsnoop.ReadFromFunc) httpsnoop.ReadFromFunc {
				return func(r io.Reader) (int64, error) {
					state.mu.Lock()
					committed := state.status != 0
					state.mu.Unlock()
					if committed {
						return next(r)
					}
					// Preserve the concrete reader for net/http's sendfile path.
					// CopyN and ServeContent expose the bytes read via LimitedReader.N.
					limited, ok := r.(*io.LimitedReader)
					var before int64
					var source *responseSource
					if ok {
						before = limited.N
					} else if w.Header().Get("Content-Length") != "" {
						source = &responseSource{Reader: r}
						// net/http can switch to sendfile after sniffing the first
						// bytes, even for io.Copy without a LimitedReader.
						if conn, ok := r.(syscall.Conn); ok {
							r = struct {
								io.Reader
								syscall.Conn
							}{source, conn}
						} else {
							r = source
						}
					}
					n, err := next(r)
					// net/http commits 200 before rejecting an oversized first write.
					// A reader may return both data and the same error in one call.
					readData := (ok && limited.N < before) || (source != nil && source.readData)
					if n > 0 || (readData && errors.Is(err, http.ErrContentLength)) {
						state.record(http.StatusOK)
					}
					return n, err
				}
			},
			Flush: func(next httpsnoop.FlushFunc) httpsnoop.FlushFunc {
				return func() {
					next()
					if httptrace.KnownServerWriter(w) {
						state.record(http.StatusOK)
					} else if monitor, ok := w.(interface {
						Committed() bool
						Status() int
					}); ok && monitor.Committed() {
						state.record(monitor.Status())
					}
				}
			},
			Hijack: func(next httpsnoop.HijackFunc) httpsnoop.HijackFunc {
				return func() (net.Conn, *bufio.ReadWriter, error) {
					conn, rw, err := next()
					if err == nil {
						state.mu.Lock()
						state.hijacked = true
						state.mu.Unlock()
					}
					return conn, rw, err
				}
			},
		})
		next.ServeHTTP(wrapped, r.WithContext(context.WithValue(r.Context(), httpResponseKey{}, state)))
		completed = true
	})
}
