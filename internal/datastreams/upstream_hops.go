// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package datastreams

import (
	"math"
	"time"
)

const (
	maxUpstreamHops             = 8
	upstreamHopsEncodingVersion = byte(1)
	hopQuantizeGamma            = 1.1
	hopQuantizeUnit             = float64(time.Microsecond)
)

var (
	hopQuantizeLogGamma = math.Log(hopQuantizeGamma)
	hopLatencySeconds   = func() (t [math.MaxUint8 + 1]float64) {
		for i := range t {
			t[i] = hopQuantizeUnit * 2 * math.Pow(hopQuantizeGamma, float64(i)) / (hopQuantizeGamma + 1) / float64(time.Second)
		}
		return t
	}()
)

// upstreamHops holds the quantized edge latencies of the most recent checkpoints, most recent first.
type upstreamHops struct {
	latencies [maxUpstreamHops]uint8
	count     uint8
}

func (h upstreamHops) push(edgeLatency time.Duration) upstreamHops {
	copy(h.latencies[1:], h.latencies[:maxUpstreamHops-1])
	h.latencies[0] = quantizeHopLatency(edgeLatency)
	if h.count < maxUpstreamHops {
		h.count++
	}
	return h
}

func quantizeHopLatency(d time.Duration) uint8 {
	if float64(d) <= hopQuantizeUnit {
		return 0
	}
	return uint8(min(math.Ceil(math.Log(float64(d)/hopQuantizeUnit)/hopQuantizeLogGamma), math.MaxUint8))
}

func dequantizeHopLatency(index uint8) time.Duration {
	return time.Duration(hopLatencySeconds[index] * float64(time.Second))
}

func (h upstreamHops) appendEncoded(data []byte) []byte {
	if h.count == 0 {
		return data
	}
	data = append(data, upstreamHopsEncodingVersion, h.count)
	return append(data, h.latencies[:h.count]...)
}

func decodeUpstreamHops(data []byte) upstreamHops {
	var h upstreamHops
	if len(data) < 2 || data[0] != upstreamHopsEncodingVersion {
		return h
	}
	count := min(int(data[1]), maxUpstreamHops, len(data)-2)
	copy(h.latencies[:], data[2:2+count])
	h.count = uint8(count)
	return h
}
