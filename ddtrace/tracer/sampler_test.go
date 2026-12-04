// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package tracer

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	tinternal "github.com/DataDog/dd-trace-go/v2/ddtrace/tracer/internal"
	internalconfig "github.com/DataDog/dd-trace-go/v2/internal/config"
	"github.com/DataDog/dd-trace-go/v2/internal/locking"
	"github.com/DataDog/dd-trace-go/v2/internal/samplernames"
	"github.com/DataDog/dd-trace-go/v2/internal/samplingrules"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
)

const defaultRateLimit = internalconfig.DefaultRateLimit

func TestParseServiceEnvKey(t *testing.T) {
	for _, tt := range []struct {
		in          string
		wantService string
		wantEnv     string
	}{
		{"service:web,env:prod", "web", "prod"},
		{"service:,env:", "", ""},
		{"service:web,env:", "web", ""},
		{"service:,env:prod", "", "prod"},
		// Env value containing ",env:" token — split at first occurrence.
		{"service:foo,env:bar,env:baz", "foo", "bar,env:baz"},
		// Malformed: missing prefix.
		{"web,env:prod", "", ""},
		// Malformed: missing ,env: separator.
		{"service:web", "", ""},
		// Malformed: fields out of order.
		{"env:prod,service:web", "", ""},
	} {
		t.Run(tt.in, func(t *testing.T) {
			k := parseServiceEnvKey(tt.in)
			assert.Equal(t, tt.wantService, k.service)
			assert.Equal(t, tt.wantEnv, k.env)
		})
	}
}

func TestPrioritySampler(t *testing.T) {
	// create a new span with given service/env
	mkSpan := func(svc, env string) *Span {
		s := &Span{service: svc}
		s.SetTag(ext.Environment, env)
		return s
	}

	t.Run("mkspan", func(t *testing.T) {
		assert := assert.New(t)
		s := mkSpan("my-service", "my-env")
		assert.Equal("my-service", s.service)
		v, _ := s.meta.Get(ext.Environment)
		assert.Equal("my-env", v)

		s = mkSpan("my-service2", "")
		assert.Equal("my-service2", s.service)
		v, ok := s.meta.Get(ext.Environment)
		assert.Equal("", v)
		// SetTag always sets the presence bit, even for empty string, so ok=true.
		// getRate uses only the string value, so "" and absent both fall through
		// to the default rate — the behaviour is unchanged from the old code.
		assert.True(ok)
	})

	t.Run("ops", func(t *testing.T) {
		ps := newPrioritySampler()
		assert := assert.New(t)

		type key struct{ service, env string }
		for _, tt := range []struct {
			in  string
			out map[key]float64
		}{
			{
				in: `{}`,
				out: map[key]float64{
					{"some-service", ""}:       1,
					{"obfuscate.http", "none"}: 1,
				},
			},
			{
				in: `{
					"rate_by_service":{
						"service:,env:":0.8,
						"service:obfuscate.http,env:":0.9,
						"service:obfuscate.http,env:none":0.9
					}
				}`,
				out: map[key]float64{
					{"obfuscate.http", ""}:      0.9,
					{"obfuscate.http", "none"}:  0.9,
					{"obfuscate.http", "other"}: 0.8,
					{"some-service", ""}:        0.8,
				},
			},
			{
				in: `{
					"rate_by_service":{
						"service:my-service,env:":0.2,
						"service:my-service,env:none":0.2
					}
				}`,
				out: map[key]float64{
					{"my-service", ""}:          0.2,
					{"my-service", "none"}:      0.2,
					{"obfuscate.http", ""}:      0.8,
					{"obfuscate.http", "none"}:  0.8,
					{"obfuscate.http", "other"}: 0.8,
					{"some-service", ""}:        0.8,
				},
			},
		} {
			assert.NoError(ps.readRatesJSON(io.NopCloser(strings.NewReader(tt.in))))
			for k, v := range tt.out {
				assert.Equal(v, ps.getRate(mkSpan(k.service, k.env)), k)
			}
		}
	})

	t.Run("race", func(t *testing.T) {
		ps := newPrioritySampler()
		assert := assert.New(t)

		var wg sync.WaitGroup

		wg.Go(func() {
			for range 500 {
				assert.NoError(ps.readRatesJSON(
					io.NopCloser(strings.NewReader(
						`{
							"rate_by_service":{
								"service:,env:":0.8,
								"service:obfuscate.http,env:none":0.9
							}
						}`,
					)),
				))
			}
		})

		wg.Go(func() {
			for range 500 {
				ps.getRate(mkSpan("obfuscate.http", "none"))
				ps.getRate(mkSpan("other.service", "none"))
			}
		})

		wg.Wait()
	})

	t.Run("apply", func(t *testing.T) {
		ps := newPrioritySampler()
		assert := assert.New(t)
		assert.NoError(ps.readRatesJSON(
			io.NopCloser(strings.NewReader(
				`{
					"rate_by_service":{
						"service:obfuscate.http,env:":0.5,
						"service:obfuscate.http,env:none":0.5
					}
				}`,
			)),
		))

		testSpan1 := newBasicSpan("http.request")
		testSpan1.service = "obfuscate.http"
		testSpan1.traceID = math.MaxUint64 - (math.MaxUint64 / 4)

		ps.apply(testSpan1)
		priority, _ := getMetric(testSpan1, keySamplingPriority)
		rate, _ := getMetric(testSpan1, keySamplingPriorityRate)
		assert.EqualValues(ext.PriorityAutoKeep, priority)
		assert.EqualValues(0.5, rate)

		testSpan1.traceID = math.MaxUint64 - (math.MaxUint64 / 3)
		ps.apply(testSpan1)
		priority, _ = getMetric(testSpan1, keySamplingPriority)
		rate, _ = getMetric(testSpan1, keySamplingPriorityRate)
		assert.EqualValues(ext.PriorityAutoReject, priority)
		assert.EqualValues(0.5, rate)

		testSpan1.service = "other-service"
		testSpan1.traceID = 1
		priority, _ = getMetric(testSpan1, keySamplingPriority)
		rate, _ = getMetric(testSpan1, keySamplingPriorityRate)
		assert.EqualValues(ext.PriorityAutoReject, priority)
		assert.EqualValues(0.5, rate)
	})

	t.Run("ksr-not-set-without-agent-rates", func(t *testing.T) {
		// When no agent rates have been received, the priority sampler uses
		// its initial default rate (1.0). This is a client-side fallback and
		// should NOT propagate as _dd.p.ksr to stay consistent with other
		// Datadog tracers.
		assert := assert.New(t)
		ps := newPrioritySampler()
		spn := newBasicSpan("http.request")
		spn.service = "my-service"
		spn.traceID = 1

		ps.apply(spn)
		_, ok := getMeta(spn, keyKnuthSamplingRate)
		assert.False(ok, "_dd.p.ksr must not be set when no agent rates have been received")

		// Sampling priority and rate metric should still be set normally
		priority, _ := getMetric(spn, keySamplingPriority)
		assert.EqualValues(ext.PriorityAutoKeep, priority)
		rate, _ := getMetric(spn, keySamplingPriorityRate)
		assert.EqualValues(1.0, rate)
	})

	t.Run("ksr-set-after-agent-rates-received", func(t *testing.T) {
		// After agent rates are received via readRatesJSON, apply should
		// set _dd.p.ksr — even when the span falls through to the default
		// rate provided by the agent.
		assert := assert.New(t)
		ps := newPrioritySampler()
		assert.NoError(ps.readRatesJSON(
			io.NopCloser(strings.NewReader(
				`{
					"rate_by_service":{
						"service:,env:":0.8,
						"service:obfuscate.http,env:":0.5
					}
				}`,
			)),
		))

		// Span matching a per-service rate
		spn1 := newBasicSpan("http.request")
		spn1.service = "obfuscate.http"
		spn1.traceID = 1

		ps.apply(spn1)
		ksr, ok := getMeta(spn1, keyKnuthSamplingRate)
		assert.True(ok, "_dd.p.ksr must be set when agent rates have been received (per-service)")
		assert.Equal("0.5", ksr)

		// Span falling through to agent-provided default rate
		spn2 := newBasicSpan("http.request")
		spn2.service = "unknown-service"
		spn2.traceID = 1

		ps.apply(spn2)
		ksr, ok = getMeta(spn2, keyKnuthSamplingRate)
		assert.True(ok, "_dd.p.ksr must be set when agent rates have been received (default)")
		assert.Equal("0.8", ksr)
	})
}

func TestOtelParentBasedAlwaysOnSampler(t *testing.T) {
	t.Run("no parent keeps at rate 1.0", func(t *testing.T) {
		assert := assert.New(t)
		tracer, err := newUnstartedTracer(func(c *config) { c.internalConfig.SetOTLPExportMode(true, internalconfig.OriginCode) })
		assert.NoError(err)
		defer tracer.Stop()
		for _, id := range []uint64{0, 1, math.MaxUint64 / 2, math.MaxUint64} {
			span := newBasicSpan("web.request")
			span.traceID = id
			tracer.sample(span)
			priority, ok := span.context.SamplingPriority()
			assert.True(ok, "traceID=%d should have sampling priority set", id)
			assert.EqualValues(ext.PriorityAutoKeep, priority, "traceID=%d should be kept", id)
			rate, ok := getMetric(span, keySamplingPriorityRate)
			assert.True(ok, "traceID=%d should have rate tag", id)
			assert.EqualValues(1.0, rate, "traceID=%d should have rate 1.0", id)
			rv, th, unknown := span.context.trace.otelTracestate()
			if assert.NotNil(rv, "traceID=%d should have ot.rv", id) {
				assert.EqualValues(deriveOtelRV(id), *rv, "traceID=%d should derive ot.rv from the trace ID", id)
			}
			if assert.NotNil(th, "traceID=%d should have ot.th", id) {
				assert.Zero(*th, "traceID=%d should have the rate-1.0 threshold", id)
			}
			assert.Empty(unknown, "traceID=%d should not have unknown ot fields", id)
		}
	})

	t.Run("inherits parent keep", func(t *testing.T) {
		assert := assert.New(t)
		tracer, err := newUnstartedTracer(func(c *config) { c.internalConfig.SetOTLPExportMode(true, internalconfig.OriginCode) })
		assert.NoError(err)
		defer tracer.Stop()
		span := newBasicSpan("http.request")
		span.context.setSamplingPriority(ext.PriorityAutoKeep, samplernames.Unknown)
		tracer.sample(span)
		priority, ok := span.context.SamplingPriority()
		assert.True(ok)
		assert.EqualValues(ext.PriorityAutoKeep, priority)
	})

	t.Run("inherits parent drop", func(t *testing.T) {
		assert := assert.New(t)
		tracer, err := newUnstartedTracer(func(c *config) { c.internalConfig.SetOTLPExportMode(true, internalconfig.OriginCode) })
		assert.NoError(err)
		defer tracer.Stop()
		span := newBasicSpan("http.request")
		span.context.setSamplingPriority(ext.PriorityAutoReject, samplernames.Unknown)
		tracer.sample(span)
		priority, ok := span.context.SamplingPriority()
		assert.True(ok)
		assert.EqualValues(ext.PriorityAutoReject, priority)
	})

	t.Run("DD_TRACE_SAMPLE_RATE takes precedence", func(t *testing.T) {
		assert := assert.New(t)
		t.Setenv("DD_TRACE_SAMPLE_RATE", "0")
		tracer, err := newUnstartedTracer(func(c *config) { c.internalConfig.SetOTLPExportMode(true, internalconfig.OriginCode) })
		assert.NoError(err)
		defer tracer.Stop()
		span := newBasicSpan("http.request")
		span.traceID = 1
		tracer.sample(span)
		priority, ok := span.context.SamplingPriority()
		assert.True(ok)
		assert.EqualValues(ext.PriorityUserReject, priority,
			"DD_TRACE_SAMPLE_RATE=0 should reject even in OTLP mode")
	})

	t.Run("DD_TRACE_SAMPLING_RULES takes precedence", func(t *testing.T) {
		assert := assert.New(t)
		t.Setenv("DD_TRACE_SAMPLING_RULES",
			`[{"service":"drop-me","sample_rate":0}]`)
		tracer, err := newUnstartedTracer(func(c *config) { c.internalConfig.SetOTLPExportMode(true, internalconfig.OriginCode) })
		assert.NoError(err)
		defer tracer.Stop()
		span := newBasicSpan("http.request")
		span.service = "drop-me"
		span.traceID = 1
		tracer.sample(span)
		priority, ok := span.context.SamplingPriority()
		assert.True(ok)
		assert.EqualValues(ext.PriorityUserReject, priority,
			"DD_TRACE_SAMPLING_RULES should reject matching spans even in OTLP mode")
	})

	t.Run("DD_TRACE_SAMPLING_RULES non-matching falls through to always_on", func(t *testing.T) {
		assert := assert.New(t)
		t.Setenv("DD_TRACE_SAMPLING_RULES",
			`[{"service":"other-service","sample_rate":0}]`)
		tracer, err := newUnstartedTracer(func(c *config) { c.internalConfig.SetOTLPExportMode(true, internalconfig.OriginCode) })
		assert.NoError(err)
		defer tracer.Stop()
		span := newBasicSpan("http.request")
		span.service = "my-service"
		span.traceID = 1
		tracer.sample(span)
		priority, ok := span.context.SamplingPriority()
		assert.True(ok)
		assert.EqualValues(ext.PriorityAutoKeep, priority,
			"non-matching rules should fall through to OTLP always_on sampler")
	})

	t.Run("satisfies defaultSampler interface", func(t *testing.T) {
		assert := assert.New(t)
		var ds defaultSampler = newOtelParentBasedAlwaysOnSampler()
		span := newBasicSpan("test.op")
		ds.apply(span)
		priority, ok := span.context.SamplingPriority()
		assert.True(ok)
		assert.EqualValues(ext.PriorityAutoKeep, priority)
	})
}

func BenchmarkPrioritySamplerGetRate(b *testing.B) {
	// Old approach: string-concatenation map key (causes 1 alloc per lookup).
	type oldPrioritySampler struct {
		mu          locking.RWMutex
		rates       map[string]float64
		defaultRate float64
	}
	oldGetRate := func(ops *oldPrioritySampler, spn *Span) float64 {
		// Allocation doesn't escape to the heap.
		v, _ := spn.meta.Get(ext.Environment)
		key := "service:" + spn.service + ",env:" + v
		if rate, ok := ops.rates[key]; ok {
			return rate
		}
		return ops.defaultRate
	}

	ops := &oldPrioritySampler{
		rates:       map[string]float64{"service:web,env:prod": 0.5},
		defaultRate: 1.0,
	}

	// New approach: struct map key via prioritySampler.getRate().
	ps := newPrioritySampler()
	ps.rates[serviceEnvKey{service: "web", env: "prod"}] = 0.5

	spnHit := newSpan("op", "web", "resource", 1, 1, 0)
	spnHit.SetTag(ext.Environment, "prod")

	spnMiss := newSpan("op", "other", "resource", 1, 1, 0)
	spnMiss.SetTag(ext.Environment, "staging")

	b.ResetTimer()
	b.Run("old/hit", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = oldGetRate(ops, spnHit)
		}
	})
	b.Run("new/hit", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = ps.getRate(spnHit)
		}
	})
	b.Run("old/miss", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = oldGetRate(ops, spnMiss)
		}
	})
	b.Run("new/miss", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = ps.getRate(spnMiss)
		}
	})
}

func TestRateSampler(t *testing.T) {
	assert := assert.New(t)
	assert.True(NewRateSampler(1).Sample(newBasicSpan("test")))
	assert.False(NewRateSampler(0).Sample(newBasicSpan("test")))
	assert.False(NewRateSampler(0).Sample(newBasicSpan("test")))
	assert.False(NewRateSampler(0.99).Sample(nil))
	assert.False(NewRateSampler(0.5).Sample(newSpan("test", "test", "test", 0, 12078589664685934330, 0)))
	assert.True(NewRateSampler(0.5).Sample(newSpan("test", "test", "test", 0, 13794769880582338323, 0)))
	// traceID 9223372036854775808 * knuthFactor = 9223372036854775808 (leveraging the overflow logic)
	// which is 0.5 * MaxUint64
	assert.True(NewRateSampler(0.5).Sample(newSpan("test", "test", "test", 0, 9223372036854775808, 0)))
}

func TestSamplerRates(t *testing.T) {
	assert := assert.New(t)
	assert.Equal(1.0, NewRateSampler(1).Rate())
	assert.Equal(0.0, NewRateSampler(0).Rate())
	assert.Equal(0.5, NewRateSampler(0.5).Rate())
	assert.Equal(0.0, NewRateSampler(-1).Rate()) // out of bounds
	assert.Equal(1.0, NewRateSampler(2).Rate())  // out of bounds
}

func TestRateSamplerSetting(t *testing.T) {
	assert := assert.New(t)
	rs := NewRateSampler(1)
	assert.Equal(1.0, rs.Rate())
	rs.SetRate(0.5)
	assert.Equal(0.5, rs.Rate())
}

func TestRuleEnvVars(t *testing.T) {
	t.Run("dd-sample-rate", func(t *testing.T) {
		assert := assert.New(t)
		for _, tt := range []struct {
			in  string
			out float64
		}{
			{in: "", out: math.NaN()},
			{in: "0.0", out: 0.0},
			{in: "0.5", out: 0.5},
			{in: "1.0", out: 1.0},
			{in: "42.0", out: math.NaN()},    // default if out of range
			{in: "1point0", out: math.NaN()}, // default if invalid value
		} {
			t.Setenv("DD_TRACE_SAMPLE_RATE", tt.in)
			c, err := newTestConfig()
			assert.NoError(err)
			res := c.internalConfig.GlobalSampleRate()
			if math.IsNaN(tt.out) {
				assert.True(math.IsNaN(res))
			} else {
				assert.Equal(tt.out, res)
			}
		}
	})

	t.Run("otel-sample-rate", func(t *testing.T) {
		for _, tt := range []struct {
			config string
			rate   float64
		}{
			{config: "parentbased_always_on", rate: 1.0},
			{config: "parentbased_always_off", rate: 0.0},
			{config: "parentbased_traceidratio", rate: 0.5},
			{config: "always_on", rate: 1.0},
			{config: "always_off", rate: 0.0},
			{config: "traceidratio", rate: 0.75},
		} {
			t.Run(tt.config, func(t *testing.T) {
				assert := assert.New(t)
				t.Setenv("OTEL_TRACES_SAMPLER", tt.config)
				t.Setenv("OTEL_TRACES_SAMPLER_ARG", fmt.Sprintf("%f", tt.rate))
				c, err := newTestConfig()
				assert.NoError(err)
				res := c.internalConfig.GlobalSampleRate()
				assert.Equal(tt.rate, res)
			})
		}
	})

	t.Run("rate-limit", func(t *testing.T) {
		assert := assert.New(t)
		for _, tt := range []struct {
			in  string
			out *rate.Limiter
		}{
			{in: "", out: rate.NewLimiter(100.0, 100)},
			{in: "0.0", out: rate.NewLimiter(0.0, 0)},
			{in: "0.5", out: rate.NewLimiter(0.5, 1)},
			{in: "1.0", out: rate.NewLimiter(1.0, 1)},
			{in: "42.0", out: rate.NewLimiter(42.0, 42)},
			{in: "-1.0", out: rate.NewLimiter(100.0, 100)},    // default if out of range
			{in: "1point0", out: rate.NewLimiter(100.0, 100)}, // default if invalid value
		} {
			t.Setenv("DD_TRACE_RATE_LIMIT", tt.in)
			c, err := newTestConfig()
			assert.NoError(err)
			res := samplingrules.NewRateLimiter(c.internalConfig.TraceRateLimitPerSecond())
			assert.InDelta(float64(tt.out.Limit()), res.Limit(), 0.001)
		}
	})

	t.Run("trace-sampling-rules", func(t *testing.T) {
		assert := assert.New(t)

		tests := []struct {
			value  string
			ruleN  int
			errStr string
		}{
			{
				value: "[]",
				ruleN: 0,
			},
			{
				value: `[{"service": "abcd", "sample_rate": 1.0}]`,
				ruleN: 1,
			},
			{
				value: `[{"service": "abcd", "sample_rate": 1.0},{"name": "wxyz", "sample_rate": 0.9},{"service": "efgh", "name": "lmnop", "sample_rate": 0.42}]`,
				ruleN: 3,
			},
			{
				value: `[{"sample_rate": 1.0,"tags": {"host":"h-1234"}}]`,
				ruleN: 1,
			},
			{
				value: `[{"resource": "root", "sample_rate": 1.0, "tags": {"host":"h-1234"}}]`,
				ruleN: 1,
			},
			{
				value: `[{"sample_rate": 1.0, "tags": {"host":"h-1234"}}]`,
				ruleN: 1,
			},
			{
				// invalid rule ignored
				value:  `[{"service": "abcd", "sample_rate": 42.0}, {"service": "abcd", "sample_rate": 0.2}]`,
				ruleN:  1,
				errStr: "\n\tat index 0: ignoring rule {Service:abcd Rate:42.0}: rate is out of [0.0, 1.0] range",
			},
			{
				// invalid rule ignored
				value:  `[{"service": "abcd", "sample_rate": 42.0}, {"service": "abcd", "sample_rate": 0.2}]`,
				ruleN:  1,
				errStr: "\n\tat index 0: ignoring rule {Service:abcd Rate:42.0}: rate is out of [0.0, 1.0] range",
			},
			{
				value:  `not JSON at all`,
				errStr: "\n\terror unmarshalling JSON: invalid character 'o' in literal null (expecting 'u')",
			},
		}
		for i, test := range tests {
			t.Run(fmt.Sprintf("test-%d", i), func(t *testing.T) {
				rules, _ := samplingrules.UnmarshalSamplingRules([]byte(test.value), samplingrules.SamplingRuleTrace)
				assert.Len(rules, test.ruleN, "failed at %d", i)
			})
		}
	})

	t.Run("span-sampling-rules", func(t *testing.T) {
		assert := assert.New(t)

		for i, tt := range []struct {
			value  string
			ruleN  int
			errStr string
		}{
			{
				value: "[]",
				ruleN: 0,
			},
			{
				value: `[{"service": "abcd", "sample_rate": 1.0}]`,
				ruleN: 1,
			},
			{
				value: `[{"sample_rate": 1.0}, {"service": "abcd"}, {"name": "abcd"}, {}]`,
				ruleN: 4,
			},
			{
				value: `[{"service": "abcd", "name": "wxyz"}]`,
				ruleN: 1,
			},
			{
				value: `[{"sample_rate": 1.0}]`,
				ruleN: 1,
			},
			{
				value: `[{"service": "abcd", "sample_rate": 1.0},{"name": "wxyz", "sample_rate": 0.9},{"service": "efgh", "name": "lmnop", "sample_rate": 0.42}]`,
				ruleN: 3,
			},
			{
				// invalid rule ignored
				value:  `[{"service": "abcd", "sample_rate": 42.0}, {"service": "abcd", "sample_rate": 0.2}]`,
				ruleN:  1,
				errStr: "\n\tat index 0: ignoring rule {Service:abcd Rate:42.0}: rate is out of [0.0, 1.0] range",
			},
			{
				value:  `not JSON at all`,
				errStr: "\n\terror unmarshalling JSON: invalid character 'o' in literal null (expecting 'u')",
			},
		} {
			t.Run(strconv.Itoa(i), func(t *testing.T) {
				rules, _ := samplingrules.UnmarshalSamplingRules([]byte(tt.value), samplingrules.SamplingRuleSpan)
				assert.Len(rules, tt.ruleN)
			})
		}
	})

	t.Run("span-sampling-rules-regex", func(t *testing.T) {
		assert := assert.New(t)

		for i, tt := range []struct {
			rules         string
			srvRegex      string
			nameRegex     string
			resourceRegex string
			tagsRegex     map[string]string
			rate          float64
		}{
			{
				rules:     `[{"name": "abcd?", "sample_rate": 1.0}]`,
				srvRegex:  "",
				nameRegex: "(?i)^abcd.$",
				rate:      1.0,
			},
			{
				rules:     `[{"sample_rate": 0.5}]`,
				srvRegex:  "",
				nameRegex: "",
				rate:      0.5,
			},
			{
				rules:     `[{"max_per_second":100}]`,
				srvRegex:  "",
				nameRegex: "",
				rate:      1,
			},
			{
				rules:     `[{"name": "abcd?"}]`,
				srvRegex:  "",
				nameRegex: "(?i)^abcd.$",
				rate:      1.0,
			},
			{
				rules:     `[{"service": "*abcd", "sample_rate":0.5}]`,
				nameRegex: "",
				srvRegex:  "(?i)^.*abcd$",
				rate:      0.5,
			},
			{
				rules:     `[{"service": "*abcd", "sample_rate": 0.5}]`,
				nameRegex: "",
				srvRegex:  "(?i)^.*abcd$",
				rate:      0.5,
			},
			{
				rules:         `[{"service": "*abcd", "sample_rate": 0.5,"resource": "root", "tags": {"host":"h-1234*"}}]`,
				resourceRegex: "(?i)^root$",
				tagsRegex:     map[string]string{"host": "(?i)^h-1234.*$"},
				nameRegex:     "",
				srvRegex:      "(?i)^.*abcd$",
				rate:          0.5,
			},
			{
				rules:         `[{"service": "*abcd", "sample_rate": 0.5,"resource": "rsc-[0-9]+" }]`,
				resourceRegex: "(?i)^rsc-\\[0-9\\]\\+$",
				nameRegex:     "",
				srvRegex:      "(?i)^.*abcd$",
				rate:          0.5,
			},
		} {
			t.Run(strconv.Itoa(i), func(t *testing.T) {
				rules, _ := samplingrules.UnmarshalSamplingRules([]byte(tt.rules), samplingrules.SamplingRuleSpan)
				if tt.srvRegex == "" {
					assert.Nil(rules[0].Service)
				} else {
					assert.Equal(tt.srvRegex, rules[0].Service.String())
				}
				if tt.nameRegex == "" {
					assert.Nil(rules[0].Name)
				} else {
					assert.Equal(tt.nameRegex, rules[0].Name.String())
				}
				if tt.resourceRegex != "" {
					assert.Equal(tt.resourceRegex, rules[0].Resource.String())
				}
				if tt.tagsRegex != nil {
					for k, v := range tt.tagsRegex {
						assert.Equal(v, rules[0].Tags[k].String())
					}
				}
				assert.Equal(tt.rate, rules[0].Rate)
			})
		}
	})
}

func TestRulesSampler(t *testing.T) {
	makeSpan := func(op string, svc string) *Span {
		s := newSpan(op, svc, "res-10", randUint64(), randUint64(), 0)
		s.SetTag("hostname", "hn-30")
		return s
	}
	makeFinishedSpan := func(op, svc, resource string, tags map[string]any) *Span {
		s := newSpan(op, svc, resource, randUint64(), randUint64(), 0)
		for k, v := range tags {
			s.SetTag(k, v)
		}
		s.finished = true
		return s
	}
	t.Run("no-rules", func(t *testing.T) {
		assert := assert.New(t)
		c, err := newTestConfig()
		assert.NoError(err)
		rs := newRulesSampler(nil, nil, c.internalConfig.GlobalSampleRate(), c.internalConfig.TraceRateLimitPerSecond())

		span := makeSpan("http.request", "test-service")
		result := rs.SampleTrace(span)
		assert.False(result)
	})

	t.Run("matching-trace-rules-env", func(t *testing.T) {
		for _, tt := range []struct {
			rules    string
			spanSrv  string
			spanName string
			spanRsc  string
			spanTags map[string]any
		}{
			{
				rules:   `[{"service": "web.non-matching*", "sample_rate": 0}, {"service": "web*", "sample_rate": 1}]`,
				spanSrv: "web.service",
			},
			{
				rules:    `[{"service": "web.srv", "name":"web.req","sample_rate": 1, "resource": "res/bar"}]`,
				spanSrv:  "web.srv",
				spanName: "web.req",
				spanRsc:  "res/bar",
			},
			{
				rules:   `[{"service": "web.service", "sample_rate": 1}]`,
				spanSrv: "web.service",
			},
			{
				rules:   `[{"resource": "http_*", "sample_rate": 1}]`,
				spanSrv: "web.service",
				spanRsc: "http_rec",
			},
			{
				rules:   `[{"service":"web*", "sample_rate": 1}]`,
				spanSrv: "web.service",
			},
			{
				rules:   `[{"service":"web*", "sample_rate": 1}]`,
				spanSrv: "web.service",
			},
			{
				rules:    `[{"resource": "http_*", "tags":{"host":"COMP-*"}, "sample_rate": 1}]`,
				spanSrv:  "web.service",
				spanRsc:  "http_rec",
				spanTags: map[string]any{"host": "COMP-1234"},
			},
			{
				rules:    `[{"tags":{"host":"COMP-*"}, "sample_rate": 1}]`,
				spanSrv:  "web.service",
				spanTags: map[string]any{"host": "COMP-1234"},
			},
			{
				rules:    `[{"tags":{"host":"COMP-*"}, "sample_rate": 1}]`,
				spanSrv:  "web.service",
				spanTags: map[string]any{"host": "COMP-1234"},
			},
		} {
			t.Run("", func(t *testing.T) {
				rules, _ := samplingrules.UnmarshalSamplingRules([]byte(tt.rules), samplingrules.SamplingRuleTrace)

				assert := assert.New(t)
				c, err := newTestConfig()
				assert.NoError(err)
				rs := newRulesSampler(rules, nil, c.internalConfig.GlobalSampleRate(), c.internalConfig.TraceRateLimitPerSecond())

				span := makeFinishedSpan(tt.spanName, tt.spanSrv, tt.spanRsc, tt.spanTags)

				result := rs.SampleTrace(span)
				assert.True(result)
			})
		}
	})

	t.Run("matching", func(t *testing.T) {
		traceRules := [][]SamplingRule{
			SpanSamplingRules(Rule{ServiceGlob: "test-service", Rate: 1.}),
			SpanSamplingRules(Rule{NameGlob: "http.request", Rate: 1.}),
			SpanSamplingRules(Rule{ServiceGlob: "test-service", NameGlob: "http.request", Rate: 1.}),
			SpanSamplingRules(Rule{ServiceGlob: "test-*", NameGlob: "http.*", Rate: 1.}),
			SpanSamplingRules(Rule{ServiceGlob: "other-service-1", Rate: 0.0}, Rule{ServiceGlob: "other-service-2", Rate: 0.0}, Rule{ServiceGlob: "test-service", Rate: 1.0}),
			SpanSamplingRules(Rule{Tags: map[string]string{"hostname": "hn-??"}, Rate: 1.0}),
			SpanSamplingRules(Rule{Tags: map[string]string{"hostname": "hn-3*"}, ResourceGlob: "res-1*", Rate: 1.0}),
			SpanSamplingRules(Rule{Tags: map[string]string{"hostname": "hn-?0"}, Rate: 1.0}),
		}
		for _, v := range traceRules {
			t.Run("", func(t *testing.T) {
				assert := assert.New(t)
				c, err := newTestConfig()
				assert.NoError(err)
				rs := newRulesSampler(v, nil, c.internalConfig.GlobalSampleRate(), c.internalConfig.TraceRateLimitPerSecond())

				span := makeSpan("http.request", "test-service")
				result := rs.SampleTrace(span)
				assert.True(result)
				samplerRate, _ := getMetric(span, keyRulesSamplerAppliedRate)
				assert.Equal(1.0, samplerRate)
				ruleRate, _ := getMetric(span, keyRulesSamplerLimiterRate)
				assert.Equal(1.0, ruleRate)
			})
		}
	})

	t.Run("not-matching", func(t *testing.T) {
		traceRules := [][]SamplingRule{
			SpanSamplingRules(Rule{ServiceGlob: "toast-service", Rate: 1.}),
			SpanSamplingRules(Rule{NameGlob: "grpc.request", Rate: 1.}),
			SpanSamplingRules(Rule{NameGlob: "grpc.request", ServiceGlob: "toast-service", Rate: 1.}),
			SpanSamplingRules(Rule{NameGlob: "http\\..*", ServiceGlob: "toast-", Rate: 1.}),
			SpanSamplingRules(Rule{NameGlob: "grpc\\..*", ServiceGlob: "test-", Rate: 1.}),
			SpanSamplingRules(Rule{ServiceGlob: "other-service-1", Rate: 0}, Rule{ServiceGlob: "other-service-2", Rate: 0}, Rule{ServiceGlob: "toast-service", Rate: 1.}),
			SpanSamplingRules(Rule{Tags: map[string]string{"hostname": "hn--1"}, Rate: 1.0}),
			SpanSamplingRules(Rule{Tags: map[string]string{"host": "hn-1"}, Rate: 1.0}),
			SpanSamplingRules(Rule{ResourceGlob: "res", Rate: 1.0}),
		}
		for _, v := range traceRules {
			t.Run("", func(t *testing.T) {
				assert := assert.New(t)
				c, err := newTestConfig()
				assert.NoError(err)
				rs := newRulesSampler(v, nil, c.internalConfig.GlobalSampleRate(), c.internalConfig.TraceRateLimitPerSecond())

				span := makeSpan("http.request", "test-service")
				result := rs.SampleTrace(span)
				assert.False(result)
			})
		}
	})

	t.Run("matching-span-rules-from-env", func(t *testing.T) {
		for _, tt := range []struct {
			rules    string
			spanSrv  string
			spanName string
		}{
			{
				rules:    `[{"name": "abcd?", "sample_rate": 1.0, "max_per_second":100}]`,
				spanSrv:  "test-service",
				spanName: "abcde",
			},
			{
				rules:    `[{"service": "*abcd","max_per_second":100, "sample_rate": 1.0}]`,
				spanSrv:  "xyzabcd",
				spanName: "abcde",
			},
			{
				rules:    `[{"service": "?*", "sample_rate": 1.0, "max_per_second":100}]`,
				spanSrv:  "test-service",
				spanName: "abcde",
			},
			{
				rules:    `[{"tags":{"hostname":"hn-3*"},"max_per_second":100}]`,
				spanSrv:  "test-service",
				spanName: "abcde",
			},
			{
				rules:    `[{"resource":"res-1*","max_per_second":100}]`,
				spanSrv:  "test-service",
				spanName: "abcde",
			},
		} {
			t.Run("", func(t *testing.T) {
				rules, _ := samplingrules.UnmarshalSamplingRules([]byte(tt.rules), samplingrules.SamplingRuleSpan)
				assert := assert.New(t)
				c, err := newTestConfig()
				assert.NoError(err)
				rs := newRulesSampler(nil, rules, c.internalConfig.GlobalSampleRate(), c.internalConfig.TraceRateLimitPerSecond())

				span := makeFinishedSpan(tt.spanName, tt.spanSrv, "res-10", map[string]any{"hostname": "hn-30"})

				result := rs.SampleSpan(span)
				assert.True(result)
				assert.Contains(span.metrics, keySpanSamplingMechanism)
				assert.Contains(span.metrics, keySingleSpanSamplingRuleRate)
				assert.Contains(span.metrics, keySingleSpanSamplingMPS)
			})
		}
	})

	t.Run("matching-span-rules", func(t *testing.T) {
		for i, tt := range []struct {
			rules    []SamplingRule
			spanSrv  string
			spanName string
			hasMPS   bool
		}{
			{
				rules:    SpanSamplingRules(Rule{NameGlob: "abcd?", Rate: 1, MaxPerSecond: 100}),
				spanSrv:  "test-service",
				spanName: "abcde",
				hasMPS:   true,
			},
			{
				rules:    SpanSamplingRules(Rule{NameGlob: "abcd?", Rate: 1}),
				spanSrv:  "test-service",
				spanName: "abcde",
			},
			{
				rules:    SpanSamplingRules(Rule{ServiceGlob: "*abcd", Rate: 1, MaxPerSecond: 100}),
				spanSrv:  "xyzabcd",
				spanName: "abcde",
				hasMPS:   true,
			},
			{
				rules:    SpanSamplingRules(Rule{ServiceGlob: "*abcd", Rate: 1.0}),
				spanSrv:  "xyzabcd",
				spanName: "abcde",
			},
			{
				rules:    SpanSamplingRules(Rule{NameGlob: "abcd?", ServiceGlob: "*service", Rate: 1.0, MaxPerSecond: 100}),
				spanSrv:  "test-service",
				spanName: "abcde",
				hasMPS:   true,
			},
			{
				rules:    SpanSamplingRules(Rule{NameGlob: "abcd?", ServiceGlob: "*service", Rate: 1}),
				spanSrv:  "test-service",
				spanName: "abcde",
			},
			{
				rules:    SpanSamplingRules(Rule{ServiceGlob: "?*", Rate: 1, MaxPerSecond: 100}),
				spanSrv:  "test-service",
				spanName: "abcde",
				hasMPS:   true,
			},
			{
				rules:    SpanSamplingRules(Rule{ServiceGlob: "?*", Rate: 1}),
				spanSrv:  "test-service",
				spanName: "abcde",
			},
			{
				rules:    SpanSamplingRules(Rule{Tags: map[string]string{"hostname": "hn*"}, Rate: 1}),
				spanSrv:  "test-service",
				spanName: "abcde",
			},
			{
				rules:    SpanSamplingRules(Rule{Tags: map[string]string{"hostname": "hn*"}, ResourceGlob: "res*", Rate: 1}),
				spanSrv:  "test-service",
				spanName: "abcde",
			},
			{
				rules:    SpanSamplingRules(Rule{Tags: map[string]string{"hostname": "hn*"}, NameGlob: "abc*", Rate: 1}),
				spanSrv:  "test-service",
				spanName: "abcde",
			},
			{
				rules:    SpanSamplingRules(Rule{Tags: map[string]string{"hostname": "hn*"}, ServiceGlob: "test*", Rate: 1}),
				spanSrv:  "test-service",
				spanName: "abcde",
			},
			{
				rules:    SpanSamplingRules(Rule{Tags: map[string]string{"hostname": "hn*"}, NameGlob: "abc*", ServiceGlob: "test*", Rate: 1}),
				spanSrv:  "test-service",
				spanName: "abcde",
			},
			{
				rules:    SpanSamplingRules(Rule{Tags: map[string]string{"hostname": "hn*", "tier": "20?"}, NameGlob: "abc*", ServiceGlob: "test*", Rate: 1}),
				spanSrv:  "test-service",
				spanName: "abcde",
			},
			{
				rules:    SpanSamplingRules(Rule{Tags: map[string]string{"hostname": "hn*", "tier": "2*"}, NameGlob: "abc*", ServiceGlob: "test*", Rate: 1}),
				spanSrv:  "test-service",
				spanName: "abcde",
			},
			{
				rules:    SpanSamplingRules(Rule{Tags: map[string]string{"hostname": "hn*", "tier": "*"}, NameGlob: "abc*", ServiceGlob: "test*", Rate: 1}),
				spanSrv:  "test-service",
				spanName: "abcde",
			},
			{
				rules:    SpanSamplingRules(Rule{Tags: map[string]string{"hostname": "hn*", "tag": "*"}, NameGlob: "abc*", ServiceGlob: "test*", Rate: 1}),
				spanSrv:  "test-service",
				spanName: "abcde",
			},
			{
				rules:    SpanSamplingRules(Rule{ServiceGlob: "web*", Rate: 1.0}),
				spanSrv:  "wEbServer",
				spanName: "web.reqUEst",
			},
			{
				rules:    SpanSamplingRules(Rule{Tags: map[string]string{"shall-pass": "true"}, NameGlob: "abc*", ServiceGlob: "test*", Rate: 1}),
				spanSrv:  "test-service",
				spanName: "abcde",
			},
		} {
			t.Run(strconv.Itoa(i), func(t *testing.T) {
				assert := assert.New(t)
				c, err := newTestConfig(WithSamplingRules(tt.rules))
				assert.NoError(err)
				rs := newRulesSampler(nil, c.internalConfig.SpanSamplingRules(), c.internalConfig.GlobalSampleRate(), c.internalConfig.TraceRateLimitPerSecond())

				span := makeFinishedSpan(tt.spanName, tt.spanSrv, "res-10", map[string]any{"hostname": "hn-30",
					"tag":        20.1,
					"tier":       209,
					"shall-pass": true,
				})
				result := rs.SampleSpan(span)
				assert.True(result)
				assert.Contains(span.metrics, keySpanSamplingMechanism)
				assert.Contains(span.metrics, keySingleSpanSamplingRuleRate)
				if tt.hasMPS {
					assert.Contains(span.metrics, keySingleSpanSamplingMPS)
				}
			})
		}
	})

	t.Run("not-matching-span-rules-from-env", func(t *testing.T) {
		for _, tt := range []struct {
			rules    string
			spanSrv  string
			spanName string
			resName  string
		}{
			{
				// first matching rule takes precedence
				rules:    `[{"name": "abcd?", "sample_rate": 0.0},{"name": "abcd?", "sample_rate": 1.0}]`,
				spanSrv:  "test-service",
				spanName: "abcdef",
				resName:  "res-10",
			},
			{
				rules:    `[{"service": "abcd", "sample_rate": 1.0}]`,
				spanSrv:  "xyzabcd",
				spanName: "abcde",
				resName:  "res-10",
			},
			{
				rules:    `[{"resource": "rc-100", "sample_rate": 1.0}]`,
				spanSrv:  "xyzabcd",
				spanName: "abcde",
				resName:  "external_api",
			},
			{
				rules:    `[{"resource": "rc-100", "sample_rate": 1.0}]`,
				spanSrv:  "xyzabcd",
				spanName: "abcde",
				resName:  "external_api",
			},
			{
				rules:    `[{"service": "?", "sample_rate": 1.0}]`,
				spanSrv:  "test-service",
				spanName: "abcde",
				resName:  "res-10",
			},
			{
				rules:    `[{"tags": {"*":"hs-30"}, "sample_rate": 1.0}]`,
				spanSrv:  "test-service",
				spanName: "abcde",
				resName:  "res-10",
			},
		} {
			t.Run("", func(t *testing.T) {
				rules, _ := samplingrules.UnmarshalSamplingRules([]byte(tt.rules), samplingrules.SamplingRuleSpan)

				assert := assert.New(t)
				c, err := newTestConfig()
				assert.NoError(err)
				rs := newRulesSampler(nil, rules, c.internalConfig.GlobalSampleRate(), c.internalConfig.TraceRateLimitPerSecond())

				span := makeFinishedSpan(tt.spanName, tt.spanSrv, tt.resName, map[string]any{"hostname": "hn-30"})
				result := rs.SampleSpan(span)
				assert.False(result)
				assert.NotContains(span.metrics, keySpanSamplingMechanism)
				assert.NotContains(span.metrics, keySingleSpanSamplingRuleRate)
				assert.NotContains(span.metrics, keySingleSpanSamplingMPS)
			})
		}
	})

	t.Run("not-matching-span-rules", func(t *testing.T) {
		for _, tt := range []struct {
			spanSrv  string
			spanName string
			rules    []SamplingRule
		}{
			{
				rules:    SpanSamplingRules(Rule{NameGlob: "[a-z]+\\d+", ServiceGlob: "^test-[a-z]+", Rate: 1.}),
				spanSrv:  "test-service",
				spanName: "abcde123",
			},
			{
				rules:    SpanSamplingRules(Rule{NameGlob: "[a-z]+\\d+", ServiceGlob: "^test-\\w+", Rate: 1.0}),
				spanSrv:  "test-service",
				spanName: "abcde123",
			},
			{
				rules:    SpanSamplingRules(Rule{NameGlob: "[a-z]+\\d+", ServiceGlob: "\\w+", Rate: 1.0}),
				spanSrv:  "test-service",
				spanName: "abcde123",
			},
			{
				rules:    SpanSamplingRules(Rule{ServiceGlob: "\\w+", Rate: 1.0}),
				spanSrv:  "test-service",
				spanName: "abcde123",
			},
			{
				rules:    SpanSamplingRules(Rule{Tags: map[string]string{"host": "hn-1"}, Rate: 1.0}),
				spanSrv:  "test-service",
				spanName: "abcde123",
			},
			{
				rules:    SpanSamplingRules(Rule{Tags: map[string]string{"hostname": "hn-100"}, ResourceGlob: "res-1*", Rate: 1.0}),
				spanSrv:  "test-service",
				spanName: "abcde123",
			},
			{
				rules:    SpanSamplingRules(Rule{Tags: map[string]string{"hostname": "hn-10"}, ResourceGlob: "res-100", Rate: 1.0}),
				spanSrv:  "test-service",
				spanName: "abcde123",
			},
			{
				rules:    SpanSamplingRules(Rule{ServiceGlob: "\\w+", Rate: 1.0}),
				spanSrv:  "test-service",
				spanName: "abcde123",
			},
			{
				rules:    SpanSamplingRules(Rule{Tags: map[string]string{"hostname": "incorrect*"}, Rate: 1.0}),
				spanSrv:  "test-service",
				spanName: "abcde",
			},
			{
				rules:    SpanSamplingRules(Rule{Tags: map[string]string{"hostname": "hn*"}, ResourceGlob: "resnope*", Rate: 1.0}),
				spanSrv:  "test-service",
				spanName: "abcde",
			},
			{
				rules:    SpanSamplingRules(Rule{Tags: map[string]string{"hostname": "hn*"}, NameGlob: "abcno", Rate: 1.0}),
				spanSrv:  "test-service",
				spanName: "abcde",
			},
			{
				rules:    SpanSamplingRules(Rule{Tags: map[string]string{"hostname": "hn*"}, ServiceGlob: "test234", Rate: 1.0}),
				spanSrv:  "test-service",
				spanName: "abcde",
			},
			{
				rules:    SpanSamplingRules(Rule{Tags: map[string]string{"hostname": "hn*"}, NameGlob: "abc234", ServiceGlob: "testno", Rate: 1.0}),
				spanSrv:  "test-service",
				spanName: "abcde",
			},

			{
				rules:    SpanSamplingRules(Rule{Tags: map[string]string{"tag": "20"}, Rate: 1}),
				spanSrv:  "wEbServer",
				spanName: "web.reqUEst",
			},
			{
				rules:    SpanSamplingRules(Rule{Tags: map[string]string{"tag": "2*"}, Rate: 1}),
				spanSrv:  "wEbServer",
				spanName: "web.reqUEst",
			},
			{
				rules:    SpanSamplingRules(Rule{Tags: map[string]string{"tag": "2?"}, Rate: 1}),
				spanSrv:  "wEbServer",
				spanName: "web.reqUEst",
			},
			{
				rules:    SpanSamplingRules(Rule{Tags: map[string]string{"hostname": "hn*", "tag": "2*"}, NameGlob: "abc*", ServiceGlob: "test*", Rate: 1}),
				spanSrv:  "test-service",
				spanName: "abcde",
			},
		} {
			t.Run("", func(t *testing.T) {
				assert := assert.New(t)
				c, err := newTestConfig(WithSamplingRules(tt.rules))
				assert.NoError(err)
				rs := newRulesSampler(nil, c.internalConfig.SpanSamplingRules(), c.internalConfig.GlobalSampleRate(), c.internalConfig.TraceRateLimitPerSecond())

				span := makeFinishedSpan(tt.spanName, tt.spanSrv, "res-10", map[string]any{"hostname": "hn-30",
					"tag": 20.1,
				})
				result := rs.SampleSpan(span)
				assert.False(result)
				assert.NotContains(span.metrics, keySpanSamplingMechanism)
				assert.NotContains(span.metrics, keySingleSpanSamplingRuleRate)
				assert.NotContains(span.metrics, keySingleSpanSamplingMPS)
			})
		}
	})

	t.Run("default-rate", func(t *testing.T) {
		ruleSets := [][]SamplingRule{
			{},
			TraceSamplingRules(Rule{ServiceGlob: "other-service"}),
		}
		for _, rules := range ruleSets {
			sampleRates := []float64{
				0.0,
				0.8,
				1.0,
			}
			for _, rate := range sampleRates {
				t.Run("", func(t *testing.T) {
					assert := assert.New(t)
					t.Setenv("DD_TRACE_SAMPLE_RATE", fmt.Sprint(rate))
					c, err := newTestConfig()
					assert.NoError(err)
					rs := newRulesSampler(nil, rules, c.internalConfig.GlobalSampleRate(), c.internalConfig.TraceRateLimitPerSecond())

					span := makeSpan("http.request", "test-service")
					result := rs.SampleTrace(span)
					assert.False(result)
					result = rs.SampleTraceGlobalRate(span)
					assert.True(result)
					ruleRate, _ := getMetric(span, keyRulesSamplerAppliedRate)
					assert.Equal(rate, ruleRate)
					priority, _ := getMetric(span, keySamplingPriority)
					if rate > 0.0 && (priority != ext.PriorityUserReject) {
						rateLimiter, _ := getMetric(span, keyRulesSamplerLimiterRate)
						assert.Equal(1.0, rateLimiter)
					}
				})
			}
		}
	})

	// this test actually starts the span to verify that tag sampling works regardless of how
	// the tags where set (during the Start func, or via s.SetTag())
	// previously, sampling was ran once during creation, so this test would fail.
	t.Run("rules-with-start-span", func(t *testing.T) {
		testEnvs := []struct {
			rules            string
			generalRate      string
			samplingPriority float64
			appliedRate      float64
		}{
			{
				rules:            `[{"tags": {"tag1": "non-matching"}, "sample_rate": 0}, {"resource": "/bar", "sample_rate": 1}]`,
				generalRate:      "0",
				samplingPriority: 2,
				appliedRate:      1,
			},
			{
				rules:            `[{"tags": {"tag1": "non-matching"}, "sample_rate": 0}, {"tags": {"tag1": "val1"}, "sample_rate": 1}]`,
				generalRate:      "0",
				samplingPriority: 2,
				appliedRate:      1,
			},
			{
				rules:            `[ {"tags": {"tag1": "val1"}, "sample_rate": 0}]`,
				generalRate:      "1",
				samplingPriority: -1,
				appliedRate:      0,
			},
			{
				rules:            `  [{"service": "webserver", "name": "web.request", "sample_rate": 0}]`,
				generalRate:      "1",
				samplingPriority: -1,
				appliedRate:      0,
			},
		}

		for _, test := range testEnvs {
			t.Run("", func(t *testing.T) {
				t.Setenv("DD_TRACE_SAMPLING_RULES", test.rules)
				t.Setenv("DD_TRACE_SAMPLE_RATE", test.generalRate)
				_, _, _, stop, err := startTestTracer(t)
				assert.NoError(t, err)
				defer stop()

				s, _ := StartSpanFromContext(context.Background(), "web.request",
					ServiceName("webserver"), ResourceName("/bar"))
				s.SetTag("tag1", "val1")
				s.SetTag("tag2", "val2")
				s.Finish()

				priority, _ := getMetric(s, keySamplingPriority)
				assert.EqualValues(t, priority, test.samplingPriority)
				ruleRate, _ := getMetric(s, keyRulesSamplerAppliedRate)
				assert.EqualValues(t, test.appliedRate, ruleRate)
			})
		}
	})

	t.Run("locked-sampling-before-propagating-context", func(t *testing.T) {
		t.Setenv("DD_TRACE_SAMPLING_RULES",
			`[{"tags": {"tag2": "val2"}, "sample_rate": 0},{"tags": {"tag1": "val1"}, "sample_rate": 1},{"tags": {"tag0": "val*"}, "sample_rate": 0}]`)
		t.Setenv("DD_TRACE_SAMPLE_RATE", "0")
		tr, _, _, stop, err := startTestTracer(t)
		assert.NoError(t, err)
		defer stop()

		originSpan, _ := StartSpanFromContext(context.Background(), "web.request",
			ServiceName("webserver"), ResourceName("/bar"), Tag("tag0", "val0"))
		originSpan.SetTag("tag1", "val1")
		// based on the  Tag("tag0", "val0") start span option, span sampling would be 'drop',
		// and setting the second pair of tags doesn't invoke sampling func
		priority, _ := getMetric(originSpan, keySamplingPriority)
		assert.EqualValues(t, -1, priority)
		ruleRate, _ := getMetric(originSpan, keyRulesSamplerAppliedRate)
		assert.EqualValues(t, 0, ruleRate)
		headers := TextMapCarrier(map[string]string{})

		// inject invokes resampling, since span satisfies rule #2, sampling will be 'keep'
		err = tr.Inject(originSpan.Context(), headers)
		assert.NoError(t, err)
		priority, _ = getMetric(originSpan, keySamplingPriority)
		ruleRate, _ = getMetric(originSpan, keyRulesSamplerAppliedRate)
		assert.EqualValues(t, 2, priority)
		assert.EqualValues(t, 1, ruleRate)

		// context already injected / propagated, and the sampling decision can no longer be changed
		originSpan.SetTag("tag2", "val2")
		originSpan.Finish()
		priority, _ = getMetric(originSpan, keySamplingPriority)
		ruleRate, _ = getMetric(originSpan, keyRulesSamplerAppliedRate)
		assert.EqualValues(t, 2, priority)
		assert.EqualValues(t, 1, ruleRate)

		w3cCtx, err := tr.Extract(headers)
		assert.Nil(t, err)

		w3cSpan, _ := StartSpanFromContext(context.Background(), "web.request", ChildOf(w3cCtx))
		w3cSpan.Finish()

		priority, _ = getMetric(w3cSpan, keySamplingPriority)
		assert.EqualValues(t, 2, priority)
	})

	t.Run("manual keep priority", func(t *testing.T) {
		t.Setenv("DD_TRACE_SAMPLING_RULES", `[{"resource": "keep_me", "sample_rate": 0}]`)
		_, _, _, stop, err := startTestTracer(t)
		assert.NoError(t, err)
		defer stop()

		s, _ := StartSpanFromContext(context.Background(), "whatever")
		s.SetTag(ext.ManualKeep, true)
		s.SetTag(ext.ResourceName, "keep_me")
		s.Finish()
		priority, _ := getMetric(s, keySamplingPriority)
		assert.EqualValues(t, 2, priority)
	})

	t.Run("no-agent_psr-with-rules-sampling", func(t *testing.T) {
		t.Setenv("DD_TRACE_SAMPLING_RULES", `[{"resource": "keep_me", "sample_rate": 0}]`)
		_, _, _, stop, err := startTestTracer(t)
		assert.NoError(t, err)
		defer stop()

		span, _ := StartSpanFromContext(context.Background(), "whatever")
		span.SetTag(ext.ResourceName, "keep_me")
		span.Finish()
		assert.NotContains(t, span.metrics, keySamplingPriorityRate)
		assert.Contains(t, span.metrics, keyRulesSamplerAppliedRate)
	})
}

func TestSamplingRuleUnmarshal(t *testing.T) {
	isEqual := func(actual, expected SamplingRule) error {
		if actual.Service != nil && actual.Service.String() != expected.Service.String() {
			return fmt.Errorf("service: %s != %s", actual.Service.String(), expected.Service.String())
		}
		if actual.Name != nil && actual.Name.String() != expected.Name.String() {
			return fmt.Errorf("name: %s != %s", actual.Name.String(), expected.Name.String())
		}
		if actual.Resource != nil && actual.Resource.String() != expected.Resource.String() {
			return fmt.Errorf("resource: %s != %s", actual.Resource.String(), expected.Resource.String())
		}
		if actual.Rate != expected.Rate {
			return fmt.Errorf("rate: %v != %v", actual.Rate, expected.Rate)
		}
		if len(actual.Tags) != len(expected.Tags) {
			return fmt.Errorf("tags length is not equal: %v != %v", len(actual.Tags), len(expected.Tags))
		}
		for k, v := range actual.Tags {
			if v.String() != expected.Tags[k].String() {
				return fmt.Errorf("tag %s: %s != %s", k, v.String(), expected.Tags[k].String())
			}
		}
		if actual.RuleType() != expected.RuleType() {
			return fmt.Errorf("ruleType: %v != %v", actual.RuleType(), expected.RuleType())
		}
		return nil
	}
	t.Run("unmarshal", func(t *testing.T) {
		for i, tt := range []struct {
			rule     string
			expected SamplingRule
		}{
			{
				rule: `{"service": "web.service", "sample_rate": 1.0}`,
				expected: SamplingRule{
					Service:  samplingrules.GlobMatch("web.service"),
					Name:     samplingrules.GlobMatch(""),
					Resource: samplingrules.GlobMatch(""),
					Tags:     map[string]*regexp.Regexp{},
					Rate:     1,
				},
			},
			{
				rule:     `{"service": "web.service","type":1, "sample_rate": 1.0}`,
				expected: TraceSamplingRules(Rule{ServiceGlob: "web.service", Rate: 1.0})[0],
			},
			{
				rule: `{"name": "web.request", "sample_rate": 1.0}`,
				expected: SamplingRule{
					Name:     samplingrules.GlobMatch("web.request"),
					Service:  samplingrules.GlobMatch(""),
					Resource: samplingrules.GlobMatch(""),
					Tags:     map[string]*regexp.Regexp{},
					Rate:     1,
				},
			},
			{
				rule: `{"resource": "web.resource", "sample_rate": 1.0}`,
				expected: SamplingRule{
					Service:  samplingrules.GlobMatch(""),
					Name:     samplingrules.GlobMatch(""),
					Resource: samplingrules.GlobMatch("web.resource"),
					Tags:     map[string]*regexp.Regexp{},
					Rate:     1,
				},
			},
			{
				rule: `{"tags": {"host": "hn-30"}, "sample_rate": 1.0}`,

				expected: SamplingRule{
					Service:  samplingrules.GlobMatch(""),
					Name:     samplingrules.GlobMatch(""),
					Resource: samplingrules.GlobMatch(""),
					Tags:     map[string]*regexp.Regexp{"host": samplingrules.GlobMatch("hn-30")},
					Rate:     1,
				},
			},
			{
				rule: `{"service": "web.service", "name": "web.request", "sample_rate": 1.0}`,
				expected: SamplingRule{
					Service:  samplingrules.GlobMatch("web.service"),
					Name:     samplingrules.GlobMatch("web.request"),
					Resource: samplingrules.GlobMatch(""),
					Tags:     nil,
					Rate:     1,
				},
			},
		} {
			t.Run(strconv.Itoa(i), func(t *testing.T) {
				var r SamplingRule
				err := r.UnmarshalJSON([]byte(tt.rule))
				assert.Nil(t, err)
				assert.NoError(t, isEqual(r, tt.expected))
			})
		}
	})

}

func TestIncident41436(t *testing.T) {
	t.Setenv("DD_TRACE_PROPAGATION_STYLE_EXTRACT", "datadog")

	extractAndStartChild := func(h http.Header) *Span {
		ctx, err := Extract(HTTPHeadersCarrier(h))
		assert.NoError(t, err)
		return StartSpan("web.request", ChildOf(ctx))
	}

	t.Run("rules-to-keep", func(t *testing.T) {
		t.Setenv("DD_SPAN_SAMPLING_RULES", `[{"name": "web.request", "sample_rate": 1.0}]`)
		t.Setenv("DD_TRACE_SAMPLING_RULES", `[{"name": "web.request", "sample_rate": 1.0}]`)

		_, _, _, stop, err := startTestTracer(t)
		assert.NoError(t, err)
		defer stop()

		s1 := extractAndStartChild(http.Header{
			"x-datadog-trace-id":          {"12345678901"},
			"x-datadog-parent-id":         {"98765432101"},
			"x-datadog-sampling-priority": {"1"},
			"x-datadog-origin":            {"rum"},
		})
		s1.Finish()

		s2 := extractAndStartChild(http.Header{
			"x-datadog-trace-id":          {"12345678902"},
			"x-datadog-parent-id":         {"98765432102"},
			"x-datadog-sampling-priority": {"0"},
			"x-datadog-origin":            {"rum"},
		})
		s2.Finish()

		stop()

		origin, _ := getMeta(s1, keyOrigin)
		assert.Equal(t, "rum", origin)
		priority, _ := getMetric(s1, keySamplingPriority)
		assert.Equal(t, float64(1), priority)

		_, hasKeyDecisionMaker := getMetric(s1, keyDecisionMaker)
		_, hasKeyRulesSamplerAppliedRate := getMetric(s1, keyRulesSamplerAppliedRate)
		_, hasKeySpanSamplingMechanism := getMetric(s1, keySpanSamplingMechanism)
		_, hasKeySingleSpanSamplingRuleRate := getMetric(s1, keySingleSpanSamplingRuleRate)
		_, hasKeySingleSpanSamplingMPS := getMetric(s1, keySingleSpanSamplingMPS)
		assert.False(t, hasKeyDecisionMaker)
		assert.False(t, hasKeyRulesSamplerAppliedRate)
		assert.False(t, hasKeySpanSamplingMechanism)
		assert.False(t, hasKeySingleSpanSamplingRuleRate)
		assert.False(t, hasKeySingleSpanSamplingMPS)

		origin, _ = getMeta(s2, keyOrigin)
		assert.Equal(t, "rum", origin)
		priority, _ = getMetric(s2, keySamplingPriority)
		assert.Equal(t, float64(0), priority)

		_, hasKeyDecisionMaker = getMetric(s2, keyDecisionMaker)
		_, hasKeyRulesSamplerAppliedRate = getMetric(s2, keyRulesSamplerAppliedRate)
		metric, _ := getMetric(s2, keySpanSamplingMechanism)
		metricRuleRate, _ := getMetric(s2, keySingleSpanSamplingRuleRate)
		assert.False(t, hasKeyDecisionMaker)
		assert.False(t, hasKeyRulesSamplerAppliedRate)
		assert.Equal(t, float64(8), metric)
		assert.Equal(t, float64(1), metricRuleRate)
	})

	t.Run("rules-to-drop", func(t *testing.T) {
		t.Setenv("DD_TRACE_PROPAGATION_STYLE_EXTRACT", "datadog")
		t.Setenv("DD_SPAN_SAMPLING_RULES", `[{"name": "web.request", "sample_rate": 0.0}]`)
		t.Setenv("DD_TRACE_SAMPLING_RULES", `[{"name": "web.request", "sample_rate": 0.0}]`)

		_, _, _, stop, err := startTestTracer(t)
		assert.NoError(t, err)
		defer stop()

		s1 := extractAndStartChild(http.Header{
			"x-datadog-trace-id":          {"12345678901"},
			"x-datadog-parent-id":         {"98765432101"},
			"x-datadog-sampling-priority": {"1"},
			"x-datadog-origin":            {"rum"},
		})
		s1.Finish()

		s2 := extractAndStartChild(http.Header{
			"x-datadog-trace-id":          {"12345678902"},
			"x-datadog-parent-id":         {"98765432102"},
			"x-datadog-sampling-priority": {"0"},
			"x-datadog-origin":            {"rum"},
		})
		s2.Finish()

		stop()

		origin, _ := getMeta(s1, keyOrigin)
		assert.Equal(t, "rum", origin)
		priority, _ := getMetric(s1, keySamplingPriority)
		assert.Equal(t, float64(1), priority)
		_, hasKeyDecisionMaker := getMetric(s1, keyDecisionMaker)
		_, hasKeyRulesSamplerAppliedRate := getMetric(s1, keyRulesSamplerAppliedRate)
		_, hasKeySpanSamplingMechanism := getMetric(s1, keySpanSamplingMechanism)
		_, hasKeySingleSpanSamplingRuleRate := getMetric(s1, keySingleSpanSamplingRuleRate)
		_, hasKeySingleSpanSamplingMPS := getMetric(s1, keySingleSpanSamplingMPS)
		assert.False(t, hasKeyDecisionMaker)
		assert.False(t, hasKeyRulesSamplerAppliedRate)
		assert.False(t, hasKeySpanSamplingMechanism)
		assert.False(t, hasKeySingleSpanSamplingRuleRate)
		assert.False(t, hasKeySingleSpanSamplingMPS)

		origin, _ = getMeta(s2, keyOrigin)
		assert.Equal(t, "rum", origin)
		priority, _ = getMetric(s2, keySamplingPriority)
		assert.Equal(t, float64(0), priority)
		_, hasKeyDecisionMaker = getMetric(s2, keyDecisionMaker)
		_, hasKeyRulesSamplerAppliedRate = getMetric(s2, keyRulesSamplerAppliedRate)
		_, hasKeySpanSamplingMechanism = getMetric(s2, keySpanSamplingMechanism)
		_, hasKeySingleSpanSamplingRuleRate = getMetric(s2, keySingleSpanSamplingRuleRate)
		_, hasKeySingleSpanSamplingMPS = getMetric(s2, keySingleSpanSamplingMPS)
		assert.False(t, hasKeyDecisionMaker)
		assert.False(t, hasKeyRulesSamplerAppliedRate)
		assert.False(t, hasKeySpanSamplingMechanism)
		assert.False(t, hasKeySingleSpanSamplingRuleRate)
		assert.False(t, hasKeySingleSpanSamplingMPS)
	})
}

func TestRulesSamplerConcurrency(t *testing.T) {
	rules := TraceSamplingRules(
		Rule{ServiceGlob: "test-service", Rate: 1.0},
		Rule{NameGlob: "db.query", ServiceGlob: "postgres.db", Rate: 1.0},
		Rule{NameGlob: "notweb.request", Rate: 1.0},
	)
	tracer, err := newTracer(WithSamplingRules(rules))
	assert.NoError(t, err)
	defer tracer.Stop()
	span := func(wg *sync.WaitGroup) {
		defer wg.Done()
		tracer.StartSpan("db.query", ServiceName("postgres.db")).Finish()
	}

	wg := &sync.WaitGroup{}
	for range 10 {
		wg.Add(1)
		go span(wg)
	}
	wg.Wait()
}

func TestRulesSamplerInternals(t *testing.T) {
	makeSpanAt := func(op string, svc string, ts time.Time) *Span {
		s := newSpan(op, svc, "", 0, 0, 0)
		s.start = ts.UnixNano()
		return s
	}

	t.Run("zero-rate", func(t *testing.T) {
		assert := assert.New(t)
		now := time.Now()
		span := makeSpanAt("http.request", "test-service", now)
		// rs.traces is nil here; the call exercises the nil-limiter path.
		span.applyTraceRuleSampling(nil, 0.0, samplernames.RuleRate, nil, now)
		rate, _ := getMetric(span, keyRulesSamplerAppliedRate)
		assert.Equal(float64(0), rate)
		_, ok := getMetric(span, keyRulesSamplerLimiterRate)
		assert.False(ok)
	})

	t.Run("full-rate", func(t *testing.T) {
		assert := assert.New(t)
		now := time.Now()
		c, err := newTestConfig()
		assert.NoError(err)
		rs := newRulesSampler(nil, nil, c.internalConfig.GlobalSampleRate(), c.internalConfig.TraceRateLimitPerSecond())
		// set samplingLimiter to specific state
		rs.traces.limiter.PrevTime = now.Add(-1 * time.Second)
		rs.traces.limiter.Allowed = 1
		rs.traces.limiter.Seen = 1

		span := makeSpanAt("http.request", "test-service", now)
		span.applyTraceRuleSampling(nil, 1.0, samplernames.RuleRate, rs.traces.limiter, now)
		rate, _ := getMetric(span, keyRulesSamplerAppliedRate)
		limiterRate, _ := getMetric(span, keyRulesSamplerLimiterRate)
		assert.Equal(1.0, rate)
		assert.Equal(1.0, limiterRate)
	})

	t.Run("limited-rate", func(t *testing.T) {
		assert := assert.New(t)
		now := time.Now()
		c, err := newTestConfig()
		assert.NoError(err)
		rs := newRulesSampler(nil, nil, c.internalConfig.GlobalSampleRate(), c.internalConfig.TraceRateLimitPerSecond())
		// force sampling limiter to 1.0 spans/sec
		rs.traces.limiter.Limiter = rate.NewLimiter(rate.Limit(1.0), 1)
		rs.traces.limiter.PrevTime = now.Add(-1 * time.Second)
		rs.traces.limiter.Allowed = 2
		rs.traces.limiter.Seen = 2
		// first span kept, second dropped
		span := makeSpanAt("http.request", "test-service", now)
		span.applyTraceRuleSampling(nil, 1.0, samplernames.RuleRate, rs.traces.limiter, now)
		priority, _ := getMetric(span, keySamplingPriority)
		assert.EqualValues(ext.PriorityUserKeep, priority)
		rate, _ := getMetric(span, keyRulesSamplerAppliedRate)
		limiterRate, _ := getMetric(span, keyRulesSamplerLimiterRate)
		assert.Equal(1.0, rate)
		assert.Equal(1.0, limiterRate)
		span = makeSpanAt("http.request", "test-service", now)
		span.applyTraceRuleSampling(nil, 1.0, samplernames.RuleRate, rs.traces.limiter, now)
		priority, _ = getMetric(span, keySamplingPriority)
		assert.EqualValues(ext.PriorityUserReject, priority)
		rate, _ = getMetric(span, keyRulesSamplerAppliedRate)
		limiterRate, _ = getMetric(span, keyRulesSamplerLimiterRate)
		assert.Equal(1.0, rate)
		assert.Equal(0.75, limiterRate)
	})
}

func BenchmarkRulesSampler(b *testing.B) {
	const batchSize = 500

	benchmarkStartSpan := func(b *testing.B, t *tracer) {
		setGlobalTracer(t)
		defer func() {
			setGlobalTracer(&NoopTracer{})
		}()
		ps := testPrioritySampler(t)
		ps.readRatesJSON(io.NopCloser(strings.NewReader(
			`{
                                        "rate_by_service":{
                                                "service:obfuscate.http,env:":0.5,
                                                "service:obfuscate.http,env:none":0.5
                                        }
                                }`,
		)),
		)
		spans := make([]*Span, batchSize)
		b.StopTimer()
		b.ResetTimer()
		for i := 0; i < b.N; i += batchSize {
			n := batchSize
			if i+batchSize > b.N {
				n = b.N - i
			}
			b.StartTimer()
			for j := 0; j < n; j++ {
				spans[j] = t.StartSpan("web.request")
			}
			b.StopTimer()
			for j := 0; j < n; j++ {
				spans[j].Finish()
			}
			d := 0
			for len(t.out) > 0 {
				<-t.out
				d++
			}
		}
	}

	b.Run("no-rules", func(b *testing.B) {
		tracer, err := newUnstartedTracer()
		assert.NoError(b, err)
		benchmarkStartSpan(b, tracer)
	})

	b.Run("unmatching-rules", func(b *testing.B) {
		rules := TraceSamplingRules(
			Rule{ServiceGlob: "test-service", Rate: 1.0},
			Rule{NameGlob: "db.query", ServiceGlob: "postgres.db", Rate: 1.0},
			Rule{NameGlob: "notweb.request", Rate: 1.0})
		tracer, err := newUnstartedTracer(WithSamplingRules(rules))
		assert.NoError(b, err)
		benchmarkStartSpan(b, tracer)
	})

	b.Run("matching-rules", func(b *testing.B) {
		rules := TraceSamplingRules(
			Rule{ServiceGlob: "test-service", Rate: 1.0},
			Rule{NameGlob: "db.query", ServiceGlob: "postgres.db", Rate: 1.0},
			Rule{NameGlob: "web.request", Rate: 1.0})
		tracer, err := newUnstartedTracer(WithSamplingRules(rules))
		assert.NoError(b, err)
		benchmarkStartSpan(b, tracer)
	})

	b.Run("mega-rules", func(b *testing.B) {
		rules := TraceSamplingRules([]Rule{
			{ServiceGlob: "test-service", Rate: 1.0},
			{ServiceGlob: "postgres.db", NameGlob: "db.query", Rate: 1.0},
			{NameGlob: "notweb.request", Rate: 1.0},
			{NameGlob: "notweb.request", Rate: 1.0},
			{NameGlob: "notweb.request", Rate: 1.0},
			{NameGlob: "notweb.request", Rate: 1.0},
			{NameGlob: "notweb.request", Rate: 1.0},
			{NameGlob: "notweb.request", Rate: 1.0},
			{NameGlob: "notweb.request", Rate: 1.0},
			{NameGlob: "notweb.request", Rate: 1.0},
			{NameGlob: "notweb.request", Rate: 1.0},
			{NameGlob: "notweb.request", Rate: 1.0},
			{NameGlob: "notweb.request", Rate: 1.0},
			{NameGlob: "notweb.request", Rate: 1.0},
			{NameGlob: "notweb.request", Rate: 1.0},
			{NameGlob: "notweb.request", Rate: 1.0},
			{NameGlob: "notweb.request", Rate: 1.0},
			{NameGlob: "notweb.request", Rate: 1.0},
			{NameGlob: "notweb.request", Rate: 1.0},
			{NameGlob: "notweb.request", Rate: 1.0},
			{NameGlob: "notweb.request", Rate: 1.0},
			{NameGlob: "notweb.request", Rate: 1.0},
			{NameGlob: "notweb.request", Rate: 1.0},
			{NameGlob: "web.request", Rate: 1.0},
		}...)

		tracer, err := newUnstartedTracer(WithSamplingRules(rules))
		assert.NoError(b, err)
		benchmarkStartSpan(b, tracer)
	})
}

func TestGlobMatch(t *testing.T) {
	for i, tt := range []struct {
		pattern     string
		input       string
		shouldMatch bool
	}{
		// pattern with *
		{"test*", "test", true},
		{"test*", "test-case", true},
		{"test*", "a-test", false},
		{"*test", "a-test", true},
		{"a*case", "acase", true},
		{"a*case", "a-test-case", true},
		{"a*test*case", "a-test-case", true},
		{"a*test*case", "atestcase", true},
		{"a*test*case", "abadcase", false},
		{"*a*a*a*a*a*a", "aaaaaaaaaaaaaaaaaaaaaaaaaax", false},
		{"*a*a*a*a*a*a", "aaaaaaaarrrrrrraaaraaarararaarararaarararaaa", true},
		// pattern with ?
		{"test?", "test", false},
		{"test?", "test-case", false},
		{"test?", "a-test", false},
		{"?test", "a-test", false},
		{"a?case", "acase", false},
		{"a?case", "a-case", true},
		{"a?test?case", "a-test-case", true},
		{"a?test?case", "a-test--case", false},
		// pattern with ? and *
		{"?test*", "atest", true},
		{"?test*", "atestcase", true},
		{"?test*", "testcase", false},
		{"?test*", "testcase", false},
		{"test*case", "testcase", true},
		{"a?test*", "a-test-case", true},
		{"a?test*", "atestcase", false},
		{"a*test?", "a-test-", true},
		{"a*test?", "atestcase", false},
		{"a*test?case", "a--test-case", true},
		{"a*test?case", "a--test--case", false},
		{"a?test*case", "a-testing--case", true},
		{"the?test*case", "the-test-cases", false},
		// valid non-glob regex pattern
		{`[a-z]+\\d+`, "abc123", false},
		{`[a-z]+\\d+`, `[a-z]+\\d+`, true},
		{`\\w+`, `\\w+`, true},
		{`\\w+`, `abc123`, false},
		{"*/*", `a/123`, true},
		{`*\/*`, `a\/123`, true},
	} {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			rg := samplingrules.GlobMatch(tt.pattern)
			if tt.shouldMatch {
				assert.Regexp(t, rg, tt.input)
			} else {
				assert.NotRegexp(t, rg, tt.input)
			}
		})
	}
}

func TestSamplingRuleMarshall(t *testing.T) {
	for i, tt := range []struct {
		in       Rule
		ruleType SamplingRuleType
		out      string
	}{
		{Rule{ServiceGlob: "srv.*"}, SamplingRuleTrace, `{"service":"srv.*","sample_rate":0}`},
		{Rule{NameGlob: "ops.*", ServiceGlob: "srv.*"}, SamplingRuleTrace, `{"service":"srv.*","name":"ops.*","sample_rate":0}`},
		{Rule{NameGlob: "ops.*", ServiceGlob: "srv.*", Rate: 0.55}, SamplingRuleTrace, `{"service":"srv.*","name":"ops.*","sample_rate":0.55}`},
		{Rule{Tags: nil, ResourceGlob: "http_get", Rate: 0.55}, SamplingRuleTrace, `{"resource":"http_get","sample_rate":0.55}`},
		{Rule{Tags: map[string]string{"host": "hn-*"}, ResourceGlob: "http_get", Rate: 0.35}, SamplingRuleTrace, `{"resource":"http_get","sample_rate":0.35,"tags":{"host":"hn-*"}}`},
		{Rule{NameGlob: "ops.*", ServiceGlob: "srv.*", Rate: 0.55}, SamplingRuleSpan, `{"service":"srv.*","name":"ops.*","sample_rate":0.55}`},
		{Rule{NameGlob: "ops.*", ServiceGlob: "srv.*", Rate: 0.55, MaxPerSecond: 1000}, SamplingRuleSpan, `{"service":"srv.*","name":"ops.*","sample_rate":0.55,"max_per_second":1000}`},
		{Rule{Tags: nil, ResourceGlob: "//bar", Rate: 1}, SamplingRuleTrace, `{"resource":"//bar","sample_rate":1}`},
		{Rule{Tags: map[string]string{"tag_key": "tag_value.*"}, ResourceGlob: "//bar", Rate: 1}, SamplingRuleTrace, `{"resource":"//bar","sample_rate":1,"tags":{"tag_key":"tag_value.*"}}`},
	} {
		var sr SamplingRule
		switch tt.ruleType {
		case SamplingRuleTrace:
			sr = TraceSamplingRules(tt.in)[0]
		case SamplingRuleSpan:
			sr = SpanSamplingRules(tt.in)[0]
		}
		m, err := sr.MarshalJSON()
		assert.Nil(t, err)
		assert.Equal(t, tt.out, string(m), "at %d index", i)
	}
}

func TestSamplingRuleMarshallGlob(t *testing.T) {
	for i, tt := range []struct {
		pattern string
		input   string
		rgx     *regexp.Regexp
		marshal string
	}{
		// pattern with *
		{"test*", "test", regexp.MustCompile("(?i)^test.*$"), `{"service":"test*","sample_rate":1}`},
		{"*test", "a-test", regexp.MustCompile("(?i)^.*test$"), `{"service":"*test","sample_rate":1}`},
		{"a*case", "acase", regexp.MustCompile("(?i)^a.*case$"), `{"service":"a*case","sample_rate":1}`},
		// pattern regexp.MustCompile(), ``, with ?
		{"a?case", "a-case", regexp.MustCompile("(?i)^a.case$"), `{"service":"a?case","sample_rate":1}`},
		{"a?test?case", "a-test-case", regexp.MustCompile("(?i)^a.test.case$"), `{"service":"a?test?case","sample_rate":1}`},
		//// pattern with ? regexp.MustCompile(), ``, and *
		{"?test*", "atest", regexp.MustCompile("(?i)^.test.*$"), `{"service":"?test*","sample_rate":1}`},
		{"test*case", "testcase", regexp.MustCompile("(?i)^test.*case$"), `{"service":"test*case","sample_rate":1}`},
		{"a?test*", "a-test-case", regexp.MustCompile("(?i)^a.test.*$"), `{"service":"a?test*","sample_rate":1}`},
		{"a*test?", "a-test-", regexp.MustCompile("(?i)^a.*test.$"), `{"service":"a*test?","sample_rate":1}`},
		{"a*test?case", "a--test-case", regexp.MustCompile("(?i)^a.*test.case$"), `{"service":"a*test?case","sample_rate":1}`},
		{"a?test*case", "a-testing--case", regexp.MustCompile("(?i)^a.test.*case$"), `{"service":"a?test*case","sample_rate":1}`},
		//// valid non-glob regex regexp.MustCompile(), ``, pattern
		{"*/*", `a/123`, regexp.MustCompile("(?i)^.*/.*$"), `{"service":"*/*","sample_rate":1}`},
		{`*\/*`, `a\/123`, regexp.MustCompile("(?i)^.*/.*$"), `{"service":"*/*","sample_rate":1}`},
	} {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			// the goal of this test is
			// 1. to verify that the glob pattern is correctly converted to a regex
			// 2. to verify that the rule is correctly marshalled

			rules, _ := samplingrules.UnmarshalSamplingRules(fmt.Appendf(nil, `[{"service": "%s", "sample_rate": 1.0}]`, tt.pattern),
				SamplingRuleTrace)
			rule := rules[0]

			assert.Regexp(t, rules[0].Service, tt.input)
			assert.Equal(t, tt.rgx.String(), rule.Service.String())

			m, err := rule.MarshalJSON()
			assert.Nil(t, err)
			assert.Equal(t, tt.marshal, string(m))
		})
	}
}

func BenchmarkGlobMatchSpan(b *testing.B) {
	spans := make([]*Span, 0, 1000)
	for range 1000 {
		spans = append(spans, newSpan("name.ops.date", "srv.name.ops.date", "", 0, 0, 0))
	}

	b.Run("no-regex", func(b *testing.B) {
		rules, _ := samplingrules.UnmarshalSamplingRules([]byte(`[{"service": "srv.name.ops.date", "name": "name.ops.date?", "sample_rate": 0.234}]`), samplingrules.SamplingRuleSpan)
		rs := newSingleSpanRulesSampler(rules)
		b.ResetTimer()
		for b.Loop() {
			for _, span := range spans {
				rs.apply(span)
			}
		}
	})

	b.Run("glob-match-?", func(b *testing.B) {
		rules, _ := samplingrules.UnmarshalSamplingRules([]byte(`[{"service": "srv?name?ops?date", "name": "name*ops*date*", "sample_rate": 0.234}]`), samplingrules.SamplingRuleSpan)
		rs := newSingleSpanRulesSampler(rules)
		b.ResetTimer()
		for b.Loop() {
			for _, span := range spans {
				rs.apply(span)
			}
		}
	})

	b.Run("glob-match-*", func(b *testing.B) {
		rules, _ := samplingrules.UnmarshalSamplingRules([]byte(`[{"service": "srv*name*ops*date", "name": "name?ops?date?", "sample_rate": 0.234}]`), samplingrules.SamplingRuleSpan)
		rs := newSingleSpanRulesSampler(rules)

		b.ResetTimer()
		for b.Loop() {
			for _, span := range spans {
				rs.apply(span)
			}
		}
	})
}

func TestSetGlobalSampleRate(t *testing.T) {
	rs := newTraceRulesSampler(nil, math.NaN(), defaultRateLimit)
	assert.True(t, math.IsNaN(rs.globalRate))

	// Comparing NaN values
	b := rs.setGlobalSampleRate(math.NaN())
	assert.True(t, math.IsNaN(rs.globalRate))
	assert.False(t, b)

	// valid
	b = rs.setGlobalSampleRate(0.5)
	assert.Equal(t, 0.5, rs.globalRate)
	assert.True(t, b)

	// valid
	b = rs.setGlobalSampleRate(0.0)
	assert.Equal(t, 0.0, rs.globalRate)
	assert.True(t, b)

	// ignore out of bound value
	b = rs.setGlobalSampleRate(2)
	assert.Equal(t, 0.0, rs.globalRate)
	assert.False(t, b)
}

func TestSampleTagsRootOnly(t *testing.T) {

	t.Run("no-ctx-propagation", func(t *testing.T) {
		assert := assert.New(t)
		Start(WithSamplingRules(TraceSamplingRules(
			Rule{Tags: map[string]string{"tag": "20"}, Rate: 1},
			Rule{ResourceGlob: "root"},
		)))
		tr := getGlobalTracer()
		defer tr.Stop()

		root := tr.StartSpan("mysql.root", ResourceName("root"))
		child := tr.StartSpan("mysql.child", ChildOf(root.Context()))
		child.SetTag("tag", 20)

		// root span should be sampled with the second rule
		// sampling decision is 0, thus "_dd.limit_psr" is not present
		assert.Contains(root.metrics, keyRulesSamplerAppliedRate)
		assert.Equal(0., root.metrics[keyRulesSamplerAppliedRate])
		assert.NotContains(root.metrics, keyRulesSamplerLimiterRate)
		// Knuth sampling rate tag should be set even when rate is 0
		assert.True(root.meta.Has(keyKnuthSamplingRate))
		v, _ := root.meta.Get(keyKnuthSamplingRate)
		assert.Equal("0", v)

		// neither"_dd.limit_psr", nor "_dd.rule_psr" should be present
		// on the child span
		assert.NotContains(child.metrics, keyRulesSamplerAppliedRate)
		assert.NotContains(child.metrics, keyRulesSamplerLimiterRate)

		// setting this tag would change the result of sampling,
		// which will occur after the span is finished
		root.SetTag("tag", 20)
		child.Finish()

		// first sampling rule is applied, the sampling decision is 1
		// and the "_dd.limit_psr" is present
		root.Finish()
		ruleRate, _ := getMetric(root, keyRulesSamplerAppliedRate)
		assert.Equal(1., ruleRate)
		_, hasLimiterRate := getMetric(root, keyRulesSamplerLimiterRate)
		assert.True(hasLimiterRate)
		// Knuth sampling rate tag should be set with rate 1.0
		rate, ok := getMeta(root, keyKnuthSamplingRate)
		assert.True(ok)
		assert.Equal("1", rate)

		// neither"_dd.limit_psr", nor "_dd.rule_psr" should be present
		// on the child span
		assert.NotContains(child.metrics, keyRulesSamplerAppliedRate)
		assert.NotContains(child.metrics, keyRulesSamplerLimiterRate)
		// child span should not have Knuth sampling rate tag
		_, ok = getMeta(child, keyKnuthSamplingRate)
		assert.False(ok)
	})

	t.Run("with-ctx-propagation", func(t *testing.T) {
		assert := assert.New(t)
		Start(WithSamplingRules(TraceSamplingRules(
			Rule{Tags: map[string]string{"tag": "20"}, Rate: 1},
			Rule{Tags: nil, ResourceGlob: "root"},
		)))
		tr := getGlobalTracer()
		defer tr.Stop()

		root := tr.StartSpan("mysql.root", ResourceName("root"))
		child := tr.StartSpan("mysql.child", ChildOf(root.Context()))
		child.SetTag("tag", 20)

		// root span should be sampled with the second rule
		// sampling decision is 0, thus "_dd.limit_psr" is not present
		assert.Equal(0., root.metrics[keyRulesSamplerAppliedRate])
		assert.Contains(root.metrics, keyRulesSamplerAppliedRate)
		assert.NotContains(root.metrics, keyRulesSamplerLimiterRate)
		// Knuth sampling rate tag should be set even when rate is 0
		assert.True(root.meta.Has(keyKnuthSamplingRate))
		v, _ := root.meta.Get(keyKnuthSamplingRate)
		assert.Equal("0", v)

		// neither"_dd.limit_psr", nor "_dd.rule_psr" should be present
		// on the child span
		assert.NotContains(child.metrics, keyRulesSamplerAppliedRate)
		assert.NotContains(child.metrics, keyRulesSamplerLimiterRate)
		// child span should not have Knuth sampling rate tag
		assert.False(child.meta.Has(keyKnuthSamplingRate))

		// context propagation locks the span, so no re-sampling should occur
		tr.Inject(root.Context(), TextMapCarrier(map[string]string{}))
		root.SetTag("tag", 20)

		child.Finish()

		// re-sampling should not occur
		root.Finish()

		_, hasRulesRate := getMetric(child, keyRulesSamplerAppliedRate)
		assert.False(hasRulesRate)
		_, hasLimiterRate := getMetric(root, keyRulesSamplerLimiterRate)
		assert.False(hasLimiterRate)
		// Knuth sampling rate tag should still be "0" since no re-sampling occurred
		rate, ok := getMeta(root, keyKnuthSamplingRate)
		assert.True(ok)
		assert.Equal("0", rate)

		// neither"_dd.limit_psr", nor "_dd.rule_psr" should be present
		// on the child span
		_, hasRulesRate = getMetric(child, keyRulesSamplerAppliedRate)
		assert.False(hasRulesRate)
		_, hasLimiterRate = getMetric(child, keyRulesSamplerLimiterRate)
		assert.False(hasLimiterRate)
		// child span should not have Knuth sampling rate tag
		_, ok = getMeta(child, keyKnuthSamplingRate)
		assert.False(ok)
	})
}

func TestKnuthSamplingRateWithFloatRules(t *testing.T) {
	assert := assert.New(t)

	testCases := []struct {
		name     string
		rate     float64
		expected string
	}{
		{"half", 0.5, "0.5"},
		{"precision_six_digits", 0.7654321, "0.765432"},
		{"six_decimals", 0.123456, "0.123456"},
		{"seven_decimals_rounded", 0.1234567, "0.123457"},
		{"trailing_zeros", 0.100000, "0.1"},
		{"rate_1_strips_trailing_zeros", 1.0, "1"},
		{"six_decimal_precision_boundary", 0.000001, "0.000001"},
		{"below_precision_rounds_to_zero", 0.0000001, "0"},
		{"rounds_up_to_one_millionth", 0.00000051, "0.000001"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			Start(WithSamplingRules(TraceSamplingRules(
				Rule{ServiceGlob: "test-service-" + tc.name, Rate: tc.rate},
			)))
			tr := getGlobalTracer()
			defer tr.Stop()

			root := tr.StartSpan("test.operation", ServiceName("test-service-"+tc.name))
			child := tr.StartSpan("child.operation", ChildOf(root.Context()))
			child.Finish()
			root.Finish()

			// Root span should have the sampling rule applied
			rate, ok := getMetric(root, keyRulesSamplerAppliedRate)
			assert.True(ok)
			assert.Equal(tc.rate, rate)

			// Root span should have the Knuth sampling rate tag with correctly formatted value
			knuthRate, ok := getMeta(root, keyKnuthSamplingRate)
			assert.True(ok)
			assert.Equal(tc.expected, knuthRate)

			// Child span should not have sampling tags
			assert.NotContains(child.metrics, keyRulesSamplerAppliedRate)
			_, ok = getMeta(child, keyKnuthSamplingRate)
			assert.False(ok)
		})
	}
}

func BenchmarkFormatKnuthSamplingRate(b *testing.B) {
	rates := []float64{1.0, 0.5, 0.000001, 0.0000001, 0.00000051, 0.7654321}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		formatKnuthSamplingRate(rates[i%len(rates)])
	}
}

func TestCappedRate(t *testing.T) {
	tests := []struct {
		name        string
		oldRate     float64
		newRate     float64
		canIncrease bool
		wantRate    float64
		wantApplied bool
	}{
		{
			name:        "decrease applied immediately",
			oldRate:     0.8,
			newRate:     0.2,
			canIncrease: true,
			wantRate:    0.2,
			wantApplied: false,
		},
		{
			name:        "equal rate unchanged",
			oldRate:     0.5,
			newRate:     0.5,
			canIncrease: true,
			wantRate:    0.5,
			wantApplied: false,
		},
		{
			name:        "increase from zero applied immediately",
			oldRate:     0,
			newRate:     0.5,
			canIncrease: true,
			wantRate:    0.5,
			wantApplied: false,
		},
		{
			name:        "increase capped at 2x",
			oldRate:     0.1,
			newRate:     1.0,
			canIncrease: true,
			wantRate:    0.2,
			wantApplied: true,
		},
		{
			name:        "increase within 2x not capped",
			oldRate:     0.3,
			newRate:     0.5,
			canIncrease: true,
			wantRate:    0.5,
			wantApplied: true,
		},
		{
			name:        "increase exactly 2x",
			oldRate:     0.25,
			newRate:     0.5,
			canIncrease: true,
			wantRate:    0.5,
			wantApplied: true,
		},
		{
			name:        "increase blocked during cooldown",
			oldRate:     0.1,
			newRate:     1.0,
			canIncrease: false,
			wantRate:    0.1,
			wantApplied: false,
		},
		{
			name:        "decrease during cooldown still applied",
			oldRate:     0.8,
			newRate:     0.2,
			canIncrease: false,
			wantRate:    0.2,
			wantApplied: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rate, applied := cappedRate(tt.oldRate, tt.newRate, tt.canIncrease)
			assert.Equal(t, tt.wantRate, rate)
			assert.Equal(t, tt.wantApplied, applied)
		})
	}
}

func TestPrioritySamplerRampCooldownNoReset(t *testing.T) {
	// When a rate increase arrives during cooldown, lastCapped must NOT be
	// updated. Otherwise each blocked increase would push out the cooldown
	// window and delay subsequent ramp-up steps indefinitely.
	synctest.Test(t, func(t *testing.T) {
		ps := newPrioritySampler()
		assert := assert.New(t)

		mkSpan := func(svc, env string) *Span {
			a := new(tinternal.SpanAttributes)
			a.Set(tinternal.AttrEnv, env)
			return &Span{service: svc, meta: tinternal.NewSpanMeta(a)}
		}

		// Set initial low rate.
		assert.NoError(ps.readRatesJSON(io.NopCloser(strings.NewReader(
			`{"rate_by_service":{"service:web,env:prod":0.01}}`,
		))))
		assert.Equal(0.01, ps.getRate(mkSpan("web", "prod")))

		// Wait for cooldown, apply increase: 0.01 → 0.02.
		time.Sleep(rampUpInterval)
		assert.NoError(ps.readRatesJSON(io.NopCloser(strings.NewReader(
			`{"rate_by_service":{"service:web,env:prod":1.0}}`,
		))))
		assert.Equal(0.02, ps.getRate(mkSpan("web", "prod")))

		// Before rampUpInterval elapses, send another increase.
		// Rate should be held at 0.02 (cooldown) and lastCapped should
		// NOT be reset.
		time.Sleep(rampUpInterval / 2)
		assert.NoError(ps.readRatesJSON(io.NopCloser(strings.NewReader(
			`{"rate_by_service":{"service:web,env:prod":1.0}}`,
		))))
		assert.Equal(0.02, ps.getRate(mkSpan("web", "prod")))

		// Wait for the remaining half of rampUpInterval from the original
		// cap. Since lastCapped was NOT reset by the blocked increase,
		// this should allow the next ramp-up step.
		time.Sleep(rampUpInterval / 2)
		assert.NoError(ps.readRatesJSON(io.NopCloser(strings.NewReader(
			`{"rate_by_service":{"service:web,env:prod":1.0}}`,
		))))
		assert.Equal(0.04, ps.getRate(mkSpan("web", "prod")))
	})
}

func TestPrioritySamplerRampUp(t *testing.T) {
	// When rates increase, each readRatesJSON call caps the increase at 2x
	// provided at least rampUpInterval has elapsed.
	synctest.Test(t, func(t *testing.T) {
		ps := newPrioritySampler()
		assert := assert.New(t)

		mkSpan := func(svc, env string) *Span {
			a := new(tinternal.SpanAttributes)
			a.Set(tinternal.AttrEnv, env)
			return &Span{service: svc, meta: tinternal.NewSpanMeta(a)}
		}

		// Set initial low rate (decrease from default 1.0, applied immediately).
		assert.NoError(ps.readRatesJSON(io.NopCloser(strings.NewReader(
			`{"rate_by_service":{"service:web,env:prod":0.01}}`,
		))))
		assert.Equal(0.01, ps.getRate(mkSpan("web", "prod")))

		// Simulate agent restart: rate jumps to 1.0.
		// First update: capped at 0.01 * 2 = 0.02.
		time.Sleep(rampUpInterval)
		assert.NoError(ps.readRatesJSON(io.NopCloser(strings.NewReader(
			`{"rate_by_service":{"service:web,env:prod":1.0}}`,
		))))
		assert.Equal(0.02, ps.getRate(mkSpan("web", "prod")))

		// Second update: capped at 0.02 * 2 = 0.04.
		time.Sleep(rampUpInterval)
		assert.NoError(ps.readRatesJSON(io.NopCloser(strings.NewReader(
			`{"rate_by_service":{"service:web,env:prod":1.0}}`,
		))))
		assert.Equal(0.04, ps.getRate(mkSpan("web", "prod")))

		// Third: 0.08, Fourth: 0.16, Fifth: 0.32, Sixth: 0.64, Seventh: 1.0 (capped at target).
		for _, expected := range []float64{0.08, 0.16, 0.32, 0.64, 1.0} {
			time.Sleep(rampUpInterval)
			assert.NoError(ps.readRatesJSON(io.NopCloser(strings.NewReader(
				`{"rate_by_service":{"service:web,env:prod":1.0}}`,
			))))
			assert.Equal(expected, ps.getRate(mkSpan("web", "prod")))
		}
	})
}

func TestPrioritySamplerRampDown(t *testing.T) {
	// Rate decreases are applied immediately (no ramp).
	ps := newPrioritySampler()
	assert := assert.New(t)

	mkSpan := func(svc, env string) *Span {
		a := new(tinternal.SpanAttributes)
		a.Set(tinternal.AttrEnv, env)
		return &Span{service: svc, meta: tinternal.NewSpanMeta(a)}
	}

	// Set initial rate (decrease from default 1.0).
	assert.NoError(ps.readRatesJSON(io.NopCloser(strings.NewReader(
		`{"rate_by_service":{"service:web,env:prod":0.8}}`,
	))))

	// Decrease: applied immediately.
	assert.NoError(ps.readRatesJSON(io.NopCloser(strings.NewReader(
		`{"rate_by_service":{"service:web,env:prod":0.1}}`,
	))))
	assert.Equal(0.1, ps.getRate(mkSpan("web", "prod")))
}

func TestPrioritySamplerRampConverges(t *testing.T) {
	// After enough update cycles, the rate reaches the target.
	synctest.Test(t, func(t *testing.T) {
		ps := newPrioritySampler()
		assert := assert.New(t)

		mkSpan := func(svc, env string) *Span {
			a := new(tinternal.SpanAttributes)
			a.Set(tinternal.AttrEnv, env)
			return &Span{service: svc, meta: tinternal.NewSpanMeta(a)}
		}

		// Start at 0.1, target 0.5.
		assert.NoError(ps.readRatesJSON(io.NopCloser(strings.NewReader(
			`{"rate_by_service":{"service:web,env:prod":0.1}}`,
		))))
		// 0.1 -> 0.2 -> 0.4 -> 0.5 (capped at target)
		for _, expected := range []float64{0.2, 0.4, 0.5} {
			time.Sleep(rampUpInterval)
			assert.NoError(ps.readRatesJSON(io.NopCloser(strings.NewReader(
				`{"rate_by_service":{"service:web,env:prod":0.5}}`,
			))))
			assert.Equal(expected, ps.getRate(mkSpan("web", "prod")))
		}
	})
}

func TestPrioritySamplerRampDefaultRate(t *testing.T) {
	// The default rate also gets capped on increase.
	synctest.Test(t, func(t *testing.T) {
		ps := newPrioritySampler()
		assert := assert.New(t)

		mkSpan := func(svc, env string) *Span {
			a := new(tinternal.SpanAttributes)
			a.Set(tinternal.AttrEnv, env)
			return &Span{service: svc, meta: tinternal.NewSpanMeta(a)}
		}

		// Set default rate to 0.1 (decrease from initial 1.0, applied immediately).
		assert.NoError(ps.readRatesJSON(io.NopCloser(strings.NewReader(
			`{"rate_by_service":{"service:,env:":0.1}}`,
		))))
		assert.Equal(0.1, ps.getRate(mkSpan("unknown-service", "")))

		// Increase default to 1.0: capped at 0.1 * 2 = 0.2.
		time.Sleep(rampUpInterval)
		assert.NoError(ps.readRatesJSON(io.NopCloser(strings.NewReader(
			`{"rate_by_service":{"service:,env:":1.0}}`,
		))))
		assert.Equal(0.2, ps.getRate(mkSpan("unknown-service", "")))
	})
}

func TestRulesSamplerRateLimitNoDoubleConsumption(t *testing.T) {
	t.Run("single-trace-rate-limit-1", func(t *testing.T) {
		t.Setenv("DD_TRACE_SAMPLING_RULES", `[{"sample_rate":1}]`)
		t.Setenv("DD_TRACE_RATE_LIMIT", "1")
		tr, _, _, stop, err := startTestTracer(t)
		assert.NoError(t, err)
		defer stop()

		s := tr.StartSpan("web.request")
		s.Finish()

		priority, ok := getMetric(s, keySamplingPriority)
		assert.True(t, ok)
		assert.EqualValues(t, ext.PriorityUserKeep, priority)

		limiter := tr.rulesSampling.traces.limiter
		assert.Equal(t, 1.0, limiter.Seen)
		assert.Equal(t, 1.0, limiter.Allowed)
	})

	t.Run("sustained-load-preserves-rate-limit", func(t *testing.T) {
		const (
			rateLimit    = 20
			workers      = 20
			spansPerWork = 25
			spanDuration = 5 * time.Millisecond
			totalSpans   = workers * spansPerWork
		)
		t.Setenv("DD_TRACE_SAMPLING_RULES", `[{"sample_rate":1}]`)
		t.Setenv("DD_TRACE_RATE_LIMIT", strconv.Itoa(rateLimit))
		tr, _, _, stop, err := startTestTracer(t)
		assert.NoError(t, err)
		defer stop()

		// Run 500 overlapping spans across 20 workers.
		limiter := tr.rulesSampling.traces.limiter
		initTime := limiter.PrevTime
		start := time.Now()
		var wg sync.WaitGroup
		keptCh := make(chan int, workers)
		for range workers {
			wg.Go(func() {
				kept := 0
				for range spansPerWork {
					s := tr.StartSpan("web.request")
					time.Sleep(spanDuration)
					s.Finish()
					if p, ok := s.Context().SamplingPriority(); ok && p == ext.PriorityUserKeep {
						kept++
					}
					time.Sleep(spanDuration)
				}
				keptCh <- kept
			})
		}
		wg.Wait()
		close(keptCh)
		elapsed := time.Since(start)

		totalKept := 0
		for k := range keptCh {
			totalKept += k
		}

		// The token bucket starts full at rateLimit and refills at rateLimit per second.
		expectedMax := float64(rateLimit) + elapsed.Seconds()*float64(rateLimit)
		// Every trace consumes one limiter check, so at least the initial burst stays kept.
		assert.GreaterOrEqual(t, totalKept, rateLimit,
			"kept %d traces out of %d in %v (budget ~%.1f)", totalKept, totalSpans, elapsed, expectedMax)
		assert.LessOrEqual(t, float64(totalKept), expectedMax+2,
			"kept %d traces out of %d in %v (budget ~%.1f)", totalKept, totalSpans, elapsed, expectedMax)

		if time.Since(initTime) < 1800*time.Millisecond {
			assert.Equal(t, float64(totalSpans), limiter.PrevSeen+limiter.Seen)
			assert.Equal(t, float64(totalKept), limiter.PrevAllowed+limiter.Allowed)
		}
	})

	t.Run("child-span-does-not-leak-rejected-trace", func(t *testing.T) {
		t.Setenv("DD_TRACE_SAMPLING_RULES", `[{"sample_rate":1}]`)
		t.Setenv("DD_TRACE_RATE_LIMIT", "1")
		tr, _, _, stop, err := startTestTracer(t)
		assert.NoError(t, err)
		defer stop()

		root := tr.StartSpan("web.request")
		child := tr.StartSpan("db.query", ChildOf(root.Context()))
		child.Finish()
		root.Finish()

		priority, ok := root.Context().SamplingPriority()
		assert.True(t, ok)
		assert.Equal(t, ext.PriorityUserKeep, priority)
		assert.Equal(t, decisionKeep, root.context.trace.samplingDecision)
	})

	t.Run("inject-does-not-double-consume-and-locks-trace", func(t *testing.T) {
		t.Setenv("DD_TRACE_SAMPLING_RULES", `[{"tags":{"override":"true"},"sample_rate":0},{"sample_rate":1}]`)
		t.Setenv("DD_TRACE_RATE_LIMIT", "1")
		tr, _, _, stop, err := startTestTracer(t)
		assert.NoError(t, err)
		defer stop()

		root := tr.StartSpan("web.request")
		headers := TextMapCarrier(map[string]string{})
		assert.NoError(t, tr.Inject(root.Context(), headers))

		priority, ok := root.Context().SamplingPriority()
		assert.True(t, ok)
		assert.Equal(t, ext.PriorityUserKeep, priority)
		assert.Equal(t, 1.0, tr.rulesSampling.traces.limiter.Seen)
		assert.True(t, root.context.trace.isLocked())

		// Inject locked the trace, so a later matching tag does not override priority.
		root.SetTag("override", "true")
		root.Finish()

		priority, ok = root.Context().SamplingPriority()
		assert.True(t, ok)
		assert.Equal(t, ext.PriorityUserKeep, priority)
		assert.Equal(t, 1.0, tr.rulesSampling.traces.limiter.Seen)
	})

	t.Run("concurrent-inject-and-finish", func(t *testing.T) {
		t.Setenv("DD_TRACE_SAMPLING_RULES", `[{"sample_rate":1}]`)
		t.Setenv("DD_TRACE_RATE_LIMIT", "1")
		tr, _, _, stop, err := startTestTracer(t)
		assert.NoError(t, err)
		defer stop()

		root := tr.StartSpan("web.request")
		var wg sync.WaitGroup
		for range 10 {
			wg.Go(func() {
				_ = tr.Inject(root.Context(), TextMapCarrier(map[string]string{}))
			})
		}
		wg.Go(func() {
			root.Finish()
		})
		wg.Wait()

		priority, ok := root.Context().SamplingPriority()
		assert.True(t, ok)
		assert.Equal(t, ext.PriorityUserKeep, priority)
		assert.Equal(t, 1.0, tr.rulesSampling.traces.limiter.Seen)
	})

	t.Run("concurrent-inject-and-finish-after-rule-change", func(t *testing.T) {
		const iterations = 100
		t.Setenv("DD_TRACE_SAMPLING_RULES", `[{"tags":{"vip":"true"},"sample_rate":1},{"sample_rate":0}]`)
		t.Setenv("DD_TRACE_RATE_LIMIT", strconv.Itoa(iterations))
		tr, _, _, stop, err := startTestTracer(t)
		assert.NoError(t, err)
		defer stop()

		limiter := tr.rulesSampling.traces.limiter
		initTime := limiter.PrevTime
		for range iterations {
			root := tr.StartSpan("web.request")
			root.SetTag("vip", "true")

			headers := TextMapCarrier(map[string]string{})
			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Go(func() {
				<-start
				_ = tr.Inject(root.Context(), headers)
			})
			wg.Go(func() {
				<-start
				root.Finish()
			})
			close(start)
			wg.Wait()

			priority, ok := root.Context().SamplingPriority()
			assert.True(t, ok)
			assert.Equal(t, ext.PriorityUserKeep, priority)
			assert.Equal(t, strconv.Itoa(ext.PriorityUserKeep), headers[DefaultPriorityHeader])
		}
		if time.Since(initTime) < 1800*time.Millisecond {
			assert.Equal(t, float64(iterations), limiter.PrevSeen+limiter.Seen)
		}
	})
}

func TestRulesSamplerLateEvaluationPreserved(t *testing.T) {
	t.Run("no-match-at-start-matches-tag-on-finish", func(t *testing.T) {
		t.Setenv("DD_TRACE_SAMPLING_RULES", `[{"tags":{"env_tag":"match"},"sample_rate":1}]`)
		t.Setenv("DD_TRACE_SAMPLE_RATE", "0")
		t.Setenv("DD_TRACE_RATE_LIMIT", "1")
		tr, _, _, stop, err := startTestTracer(t)
		assert.NoError(t, err)
		defer stop()

		s := tr.StartSpan("web.request")
		priority, _ := s.Context().SamplingPriority()
		assert.Equal(t, ext.PriorityUserReject, priority)

		s.SetTag("env_tag", "match")
		s.Finish()

		priority, _ = s.Context().SamplingPriority()
		assert.Equal(t, ext.PriorityUserKeep, priority)
		appliedRate, _ := getMetric(s, keyRulesSamplerAppliedRate)
		assert.Equal(t, 1.0, appliedRate)
		assert.Equal(t, 1.0, tr.rulesSampling.traces.limiter.Seen)
	})

	t.Run("lower-precedence-at-start-higher-precedence-on-finish", func(t *testing.T) {
		t.Setenv("DD_TRACE_SAMPLING_RULES", `[{"tags":{"vip":"true"},"sample_rate":1},{"sample_rate":0}]`)
		t.Setenv("DD_TRACE_RATE_LIMIT", "1")
		tr, _, _, stop, err := startTestTracer(t)
		assert.NoError(t, err)
		defer stop()

		s := tr.StartSpan("web.request")
		priority, _ := s.Context().SamplingPriority()
		assert.Equal(t, ext.PriorityUserReject, priority)
		assert.Equal(t, 0.0, tr.rulesSampling.traces.limiter.Seen)

		s.SetTag("vip", "true")
		s.Finish()

		priority, _ = s.Context().SamplingPriority()
		assert.Equal(t, ext.PriorityUserKeep, priority)
		appliedRate, _ := getMetric(s, keyRulesSamplerAppliedRate)
		assert.Equal(t, 1.0, appliedRate)
		assert.Equal(t, 1.0, tr.rulesSampling.traces.limiter.Seen)
	})

	t.Run("rule-changes-from-keep-to-drop-on-finish", func(t *testing.T) {
		t.Setenv("DD_TRACE_SAMPLING_RULES", `[{"resource":"drop_me","sample_rate":0},{"sample_rate":1}]`)
		t.Setenv("DD_TRACE_RATE_LIMIT", "1")
		tr, _, _, stop, err := startTestTracer(t)
		assert.NoError(t, err)
		defer stop()

		s := tr.StartSpan("web.request", ResourceName("keep_me"))
		priority, _ := s.Context().SamplingPriority()
		assert.Equal(t, ext.PriorityUserKeep, priority)
		assert.Equal(t, 1.0, tr.rulesSampling.traces.limiter.Seen)

		s.SetTag(ext.ResourceName, "drop_me")
		s.Finish()

		priority, _ = s.Context().SamplingPriority()
		assert.Equal(t, ext.PriorityUserReject, priority)
		appliedRate, _ := getMetric(s, keyRulesSamplerAppliedRate)
		assert.Equal(t, 0.0, appliedRate)
		assert.Equal(t, 1.0, tr.rulesSampling.traces.limiter.Seen)
	})

	t.Run("remote-config-rule-change-reevaluates-on-finish", func(t *testing.T) {
		t.Setenv("DD_TRACE_SAMPLING_RULES", `[{"service":"web","sample_rate":1}]`)
		t.Setenv("DD_TRACE_RATE_LIMIT", "1")
		tr, _, _, stop, err := startTestTracer(t)
		assert.NoError(t, err)
		defer stop()

		s := tr.StartSpan("web.request", ServiceName("web"))
		priority, _ := s.Context().SamplingPriority()
		assert.Equal(t, ext.PriorityUserKeep, priority)

		tr.rulesSampling.traces.setTraceSampleRules(TraceSamplingRules(Rule{ServiceGlob: "web", Rate: 0}))
		s.Finish()

		priority, _ = s.Context().SamplingPriority()
		assert.Equal(t, ext.PriorityUserReject, priority)
		appliedRate, _ := getMetric(s, keyRulesSamplerAppliedRate)
		assert.Equal(t, 0.0, appliedRate)
	})
}

func TestRulesSamplerCachedDecisionKeepsMetrics(t *testing.T) {
	t.Run("root-emits-metrics-when-child-applied-the-rule", func(t *testing.T) {
		// A custom sampler that synchronously starts a child span makes the
		// child apply the trace sampling rule before root sampling resumes.
		// The root must still carry its sampling-rate metrics when it reuses
		// the child's cached decision, without consuming another limiter token.
		t.Setenv("DD_TRACE_SAMPLING_RULES", `[{"sample_rate":1}]`)
		t.Setenv("DD_TRACE_RATE_LIMIT", "1")
		sampler := &childStartingSampler{}
		tr, _, _, stop, err := startTestTracer(t, WithSampler(sampler))
		assert.NoError(t, err)
		defer stop()
		sampler.tr = tr

		root := tr.StartSpan("web.request")
		root.Finish()
		require.NotNil(t, sampler.child)

		priority, ok := getMetric(root, keySamplingPriority)
		assert.True(t, ok)
		assert.EqualValues(t, ext.PriorityUserKeep, priority)
		appliedRate, ok := getMetric(root, keyRulesSamplerAppliedRate)
		assert.True(t, ok)
		assert.Equal(t, 1.0, appliedRate)
		limiterRate, ok := getMetric(root, keyRulesSamplerLimiterRate)
		assert.True(t, ok)
		assert.Equal(t, 1.0, limiterRate)
		assert.Equal(t, 1.0, tr.rulesSampling.traces.limiter.Seen)
	})

	t.Run("finish-reuses-cached-decision-and-keeps-metrics", func(t *testing.T) {
		t.Setenv("DD_TRACE_SAMPLING_RULES", `[{"sample_rate":1}]`)
		t.Setenv("DD_TRACE_RATE_LIMIT", "1")
		tr, _, _, stop, err := startTestTracer(t)
		assert.NoError(t, err)
		defer stop()

		s := tr.StartSpan("web.request")
		assert.Equal(t, 1.0, tr.rulesSampling.traces.limiter.Seen)
		s.Finish()

		// Finish matched the same rule. The cached decision is reused, so the
		// limiter still counted one token, and the span kept its metrics.
		priority, ok := getMetric(s, keySamplingPriority)
		assert.True(t, ok)
		assert.EqualValues(t, ext.PriorityUserKeep, priority)
		appliedRate, ok := getMetric(s, keyRulesSamplerAppliedRate)
		assert.True(t, ok)
		assert.Equal(t, 1.0, appliedRate)
		limiterRate, ok := getMetric(s, keyRulesSamplerLimiterRate)
		assert.True(t, ok)
		assert.Equal(t, 1.0, limiterRate)
		assert.Equal(t, 1.0, tr.rulesSampling.traces.limiter.Seen)
	})

	t.Run("locked-trace-with-different-rule-writes-nothing", func(t *testing.T) {
		t.Setenv("DD_TRACE_SAMPLING_RULES", `[{"sample_rate":1}]`)
		t.Setenv("DD_TRACE_RATE_LIMIT", "1")
		tr, _, _, stop, err := startTestTracer(t)
		assert.NoError(t, err)
		defer stop()

		s := tr.StartSpan("web.request", ResourceName("mine"))
		s.context.trace.setLocked(true)
		tr.rulesSampling.traces.setTraceSampleRules(TraceSamplingRules(Rule{ResourceGlob: "mine", Rate: 0}))

		// The rule changed while the trace was locked. Applying the new rule
		// must not touch the locked trace decision or this span's metrics.
		assert.True(t, tr.rulesSampling.SampleTrace(s))
		appliedRate, ok := getMetric(s, keyRulesSamplerAppliedRate)
		assert.True(t, ok)
		assert.Equal(t, 1.0, appliedRate)
		_, ok = getMetric(s, keyRulesSamplerLimiterRate)
		assert.True(t, ok)
		priority, ok := getMetric(s, keySamplingPriority)
		assert.True(t, ok)
		assert.EqualValues(t, ext.PriorityUserKeep, priority)
		assert.Equal(t, 1.0, tr.rulesSampling.traces.limiter.Seen)
	})

	t.Run("cached-reuse-preserves-original-limiter-rate", func(t *testing.T) {
		t.Setenv("DD_TRACE_SAMPLING_RULES", `[{"sample_rate":1}]`)
		t.Setenv("DD_TRACE_RATE_LIMIT", "0.1")
		tr, _, _, stop, err := startTestTracer(t)
		assert.NoError(t, err)
		defer stop()

		// First trace consumes the single burst token and records _dd.limit_psr=1.
		s1 := tr.StartSpan("web.request")
		priority, ok := getMetric(s1, keySamplingPriority)
		assert.True(t, ok)
		assert.EqualValues(t, ext.PriorityUserKeep, priority)
		limiterRate, ok := getMetric(s1, keyRulesSamplerLimiterRate)
		assert.True(t, ok)
		assert.Equal(t, 1.0, limiterRate)

		// Move the limiter window past two seconds so the next trace rolls the
		// window, gets rejected, and drives the current effective rate to 0.
		tr.rulesSampling.traces.limiter.PrevTime = time.Now().Add(-3 * time.Second)
		s2 := tr.StartSpan("web.request")
		s2.Finish()
		p2, ok := getMetric(s2, keySamplingPriority)
		assert.True(t, ok)
		assert.EqualValues(t, ext.PriorityUserReject, p2)
		lr2, ok := getMetric(s2, keyRulesSamplerLimiterRate)
		assert.True(t, ok)
		assert.Equal(t, 0.0, lr2)

		// Finishing s1 reuses the cached decision and must keep the original
		// limiter rate (1.0) rather than the current window rate (0.0).
		s1.Finish()
		p1, ok := getMetric(s1, keySamplingPriority)
		assert.True(t, ok)
		assert.EqualValues(t, ext.PriorityUserKeep, p1)
		lr1, ok := getMetric(s1, keyRulesSamplerLimiterRate)
		assert.True(t, ok)
		assert.Equal(t, 1.0, lr1)
	})

	t.Run("concurrent-spans-publish-rule-and-decision-atomically", func(t *testing.T) {
		const iterations = 100
		t.Setenv("DD_TRACE_SAMPLING_RULES", `[{"name":"child.op","sample_rate":1},{"name":"root.op","sample_rate":0}]`)
		t.Setenv("DD_TRACE_RATE_LIMIT", strconv.Itoa(iterations))

		// Custom sampler spawns a goroutine that starts a child span concurrently
		// before the root receives a priority, so root (rate 0) and child (rate 1)
		// race in applyTraceRuleSampling under different span mutexes.
		sampler := &concurrentChildSampler{}
		tr, _, _, stop, err := startTestTracer(t, WithSampler(sampler))
		assert.NoError(t, err)
		defer stop()
		sampler.tr = tr

		for range iterations {
			root := tr.StartSpan("root.op")
			sampler.wg.Wait()
			root.Finish()

			// Finish re-evaluates root.op (rate 0). Because rule and priority are
			// published atomically under the trace mutex, Finish can never reuse a
			// rate-0 rule paired with a child's rate-1 keep priority.
			priority, ok := root.Context().SamplingPriority()
			assert.True(t, ok)
			assert.Equal(t, ext.PriorityUserReject, priority)
			appliedRate, ok := getMetric(root, keyRulesSamplerAppliedRate)
			assert.True(t, ok)
			assert.Equal(t, 0.0, appliedRate)
		}
	})
}

type concurrentChildSampler struct {
	tr *tracer
	wg sync.WaitGroup
}

func (s *concurrentChildSampler) Sample(span *Span) bool {
	if span.name == "root.op" {
		s.wg.Go(func() {
			child := s.tr.StartSpan("child.op", ChildOf(span.Context()))
			child.Finish()
		})
	}
	return true
}
