// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016 Datadog, Inc.

package samplingrules

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

const testDefaultRateLimit = 100.0

func TestSamplingLimiterHistory(t *testing.T) {
	limiter := NewRateLimiter(100)
	now := limiter.PrevTime
	for range 50000 {
		ok, _ := limiter.AllowOne(now)
		if !assert.True(t, ok) {
			break
		}
		now = now.Add(10*time.Millisecond - time.Microsecond)
	}
	assert.Nil(t, limiter.tail)

	// A single outstanding decision must not retain a history of
	// already committed spans, even when the bucket never fills.
	pending, _ := limiter.Decide(now)
	assert.True(t, pending.Allowed)
	for range 50000 {
		now = now.Add(10*time.Millisecond - time.Microsecond)
		d, _ := limiter.Decide(now)
		d.Commit()
	}
	assert.Same(t, pending.debit, limiter.tail)
	assert.Nil(t, pending.debit.next)
	before := limiter.tokens
	pending.Cancel()
	assert.Equal(t, before+1, limiter.tokens)
	assert.Nil(t, limiter.tail)
}

func TestSamplingLimiterRefund(t *testing.T) {
	for _, tc := range []struct {
		name string
		wait time.Duration
		want int
	}{
		{"same-burst", 0, 1},
		{"partial-refill", 500 * time.Millisecond, 2},
		{"full-refill", time.Second, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limiter := NewRateLimiter(2)
			now := limiter.PrevTime
			first, _ := limiter.Decide(now)
			assert.True(t, first.Allowed)
			ok, _ := limiter.AllowOne(now)
			assert.True(t, ok)
			first.Cancel()
			first.Cancel() // idempotent
			for i := range 3 {
				ok, _ := limiter.AllowOne(now.Add(tc.wait))
				assert.Equal(t, i < tc.want, ok)
			}
			assert.Equal(t, 2.0, limiter.Limit())
		})
	}
}

func TestSamplingLimiterDelayedRefund(t *testing.T) {
	for _, delay := range []time.Duration{0, time.Second, 2 * time.Second} {
		t.Run(delay.String(), func(t *testing.T) {
			limiter := NewRateLimiter(1)
			start := limiter.PrevTime
			first, _ := limiter.Decide(start)
			assert.True(t, first.Allowed)
			now := start.Add(delay)
			if delay == 0 {
				first.Cancel()
			}
			ok, _ := limiter.AllowOne(now)
			assert.True(t, ok)
			if delay != 0 {
				first.Cancel()
			}
			ok, effective := limiter.AllowOne(now)
			assert.False(t, ok)
			assert.Equal(t, 0.5, effective)
		})
	}
}

func TestSamplingLimiterPartialRefill(t *testing.T) {
	limiter := NewRateLimiter(2)
	start := limiter.PrevTime
	first, _ := limiter.Decide(start)
	assert.True(t, first.Allowed)
	now := start.Add(250 * time.Millisecond)
	ok, _ := limiter.AllowOne(now)
	assert.True(t, ok)
	first.Cancel()
	ok, _ = limiter.AllowOne(now)
	assert.True(t, ok)
	ok, _ = limiter.AllowOne(now)
	assert.False(t, ok)
}

func TestSamplingLimiterCancelAfterPartialRefill(t *testing.T) {
	for _, delay := range []time.Duration{500 * time.Millisecond, 750 * time.Millisecond, time.Second} {
		t.Run(delay.String(), func(t *testing.T) {
			limiter, control := NewRateLimiter(2), NewRateLimiter(2)
			start := limiter.PrevTime
			first, _ := limiter.Decide(start)
			assert.True(t, first.Allowed)
			now := start.Add(delay)
			for _, at := range []time.Time{start, now} {
				for _, l := range []*RateLimiter{limiter, control} {
					ok, _ := l.AllowOne(at)
					assert.True(t, ok)
				}
			}
			first.Cancel()
			for _, at := range []time.Time{now, now.Add(250 * time.Millisecond), now.Add(500 * time.Millisecond)} {
				want, _ := control.AllowOne(at)
				got, _ := limiter.AllowOne(at)
				assert.Equal(t, want, got)
			}
		})
	}
}

func TestSamplingLimiterInterleavedRefund(t *testing.T) {
	limiter := NewRateLimiter(2)
	start := limiter.PrevTime
	first, _ := limiter.Decide(start)
	second, _ := limiter.Decide(start)
	now := start.Add(500 * time.Millisecond)
	ok, _ := limiter.AllowOne(now)
	assert.True(t, ok)
	second.Cancel()
	first.Cancel()
	ok, _ = limiter.AllowOne(now)
	assert.True(t, ok)
	ok, effective := limiter.AllowOne(now)
	assert.False(t, ok)
	assert.Equal(t, 2.0/3, effective)
}

func TestSamplingLimiter(t *testing.T) {
	t.Run("resets-every-second", func(t *testing.T) {
		assert := assert.New(t)
		sl := NewRateLimiter(testDefaultRateLimit)
		sl.PrevSeen = 100
		sl.PrevAllowed = 99
		sl.Allowed = 42
		sl.Seen = 100
		// exact point it should reset
		now := time.Now().Add(1 * time.Second)

		sampled, _ := sl.AllowOne(now)
		assert.True(sampled)
		assert.Equal(42.0, sl.PrevAllowed)
		assert.Equal(100.0, sl.PrevSeen)
		assert.Equal(now, sl.PrevTime)
		assert.Equal(1.0, sl.Seen)
		assert.Equal(1.0, sl.Allowed)
	})

	t.Run("averages-rates", func(t *testing.T) {
		assert := assert.New(t)
		sl := NewRateLimiter(testDefaultRateLimit)
		sl.PrevSeen = 100
		sl.PrevAllowed = 42
		sl.Allowed = 41
		sl.Seen = 99
		// this event occurs within the current period
		now := sl.PrevTime

		sampled, rate := sl.AllowOne(now)
		assert.True(sampled)
		assert.Equal(0.42, rate)
		assert.Equal(now, sl.PrevTime)
		assert.Equal(100.0, sl.Seen)
		assert.Equal(42.0, sl.Allowed)
	})

	t.Run("discards-rate", func(t *testing.T) {
		assert := assert.New(t)
		sl := NewRateLimiter(testDefaultRateLimit)
		sl.PrevSeen = 100
		sl.PrevAllowed = 42
		sl.Allowed = 42
		sl.Seen = 100
		// exact point it should discard previous rate
		now := time.Now().Add(2 * time.Second)

		sampled, _ := sl.AllowOne(now)
		assert.True(sampled)
		assert.Equal(0.0, sl.PrevSeen)
		assert.Equal(0.0, sl.PrevAllowed)
		assert.Equal(now, sl.PrevTime)
		assert.Equal(1.0, sl.Seen)
		assert.Equal(1.0, sl.Allowed)
	})
}
